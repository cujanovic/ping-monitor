package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// AlertState represents the persisted alert state for a target
type AlertState struct {
	IsDown           bool          `json:"is_down"`
	DownSince        time.Time     `json:"down_since,omitempty"`
	DownAlertPending bool          `json:"down_alert_pending,omitempty"`
	DownRetryAt      time.Time     `json:"down_retry_at,omitzero"`
	DownRetryDelay   time.Duration `json:"down_retry_delay,omitempty"`
	IsSlow           bool          `json:"is_slow"`
	SlowSince        time.Time     `json:"slow_since,omitempty"`
	HasPacketLoss    bool          `json:"has_packet_loss"`
	PacketLossSince  time.Time     `json:"packet_loss_since,omitempty"`
}

// Delivery records contain only the fields needed for quotas and cooldowns.
type deliveredEmailState struct {
	TargetAddr string    `json:"target,omitempty"`
	AlertType  string    `json:"type"`
	At         time.Time `json:"at"`
}

// StateFile persists confirmed incidents. A restart breaks probe continuity,
// so unconfirmed streaks start at zero even if a legacy snapshot contains
// consecutive_counters from before a later failed recovery.
type StateFile struct {
	LastSaved       time.Time                 `json:"last_saved"`
	Events          map[string][]EventRecord  `json:"events"`           // key: target address
	TargetStats     map[string]*TargetStats   `json:"target_stats"`     // key: target address
	StatsStartTime  time.Time                 `json:"stats_start_time"` // When stats collection started
	LatencyHistory  map[string][]LatencyPoint `json:"latency_history"`  // key: target address, for graphs
	AlertStates     map[string]*AlertState    `json:"alert_states"`     // key: target address
	DisabledTargets map[string]bool           `json:"disabled_targets"` // key: target address
	Deliveries      []deliveredEmailState     `json:"deliveries,omitempty"`
}

// Keep all deliveries from the rolling hour, even for targets since removed.
// For longer cooldowns only the last successful send per key is needed.
func (pm *PingMonitor) deliveryStateLocked(now time.Time) []deliveredEmailState {
	hour := now.Add(-time.Hour)
	cooldown := now.Add(-time.Duration(pm.config.AlertCooldownMinutes) * time.Minute)
	var deliveries []deliveredEmailState
	for _, alert := range pm.alertsSent {
		if alert.at.After(hour) {
			deliveries = append(deliveries, deliveredEmailState{alert.key.TargetAddr, alert.key.AlertType, alert.at})
		}
	}
	if cooldown.Before(hour) {
		for key, at := range pm.lastAlertTime {
			if at.After(cooldown) && !at.After(hour) {
				deliveries = append(deliveries, deliveredEmailState{key.TargetAddr, key.AlertType, at})
			}
		}
	}
	return deliveries
}

func (pm *PingMonitor) restoreDeliveriesLocked(deliveries []deliveredEmailState, now time.Time) {
	hour := now.Add(-time.Hour)
	cooldown := now.Add(-time.Duration(pm.config.AlertCooldownMinutes) * time.Minute)
	pm.alertsSent = nil
	clear(pm.lastAlertTime)
	for _, delivery := range deliveries {
		if delivery.AlertType == "" || delivery.At.After(now) {
			continue
		}
		key := AlertKey{TargetAddr: delivery.TargetAddr, AlertType: delivery.AlertType}
		if delivery.At.After(hour) {
			pm.alertsSent = append(pm.alertsSent, sentAlert{key: key, at: delivery.At})
		}
		if key.TargetAddr != "" && delivery.At.After(cooldown) && delivery.At.After(pm.lastAlertTime[key]) {
			pm.lastAlertTime[key] = delivery.At
		}
	}
}

func (pm *PingMonitor) markStateDirtyLocked() {
	if pm.stateDirtySince.IsZero() {
		pm.stateDirtySince = time.Now()
	}
}

// savePendingState throttles attempts, including retries, without reporting
// a failed write as a successful save or losing events arriving during I/O.
func (pm *PingMonitor) savePendingState(throttle time.Duration) error {
	pm.mu.Lock()
	if pm.stateDirtySince.IsZero() || time.Since(pm.lastSaveAttempt) < throttle {
		pm.mu.Unlock()
		return nil
	}
	pm.lastSaveAttempt = time.Now()
	pendingSince := pm.stateDirtySince
	pm.stateDirtySince = time.Time{}
	pm.mu.Unlock()

	if err := pm.saveState(); err != nil {
		pm.mu.Lock()
		pm.stateDirtySince = pendingSince
		pm.mu.Unlock()
		return err
	}
	return nil
}

// saveState saves the current incidents to disk
func (pm *PingMonitor) saveState() error {
	if pm.config.StateFilePath == "" {
		return nil // State persistence disabled
	}

	// Serialize startup restoration, scheduled saves and the final save.
	pm.stateSaveMu.Lock()
	defer pm.stateSaveMu.Unlock()
	// Stop can arrive before Start calls loadState. A first write may
	// create a new state file, but must never overwrite an unread one.
	if !pm.stateInitialized {
		if _, err := os.Stat(pm.config.StateFilePath); !os.IsNotExist(err) {
			return fmt.Errorf("refusing to overwrite state before a successful initial read")
		}
	}
	pm.mu.RLock()

	// Collect all events and stats from all targets
	state := StateFile{
		LastSaved:       time.Now(),
		Events:          make(map[string][]EventRecord),
		TargetStats:     make(map[string]*TargetStats),
		StatsStartTime:  pm.statsStartTime,
		LatencyHistory:  make(map[string][]LatencyPoint),
		AlertStates:     make(map[string]*AlertState),
		DisabledTargets: make(map[string]bool),
	}

	state.Deliveries = pm.deliveryStateLocked(state.LastSaved)
	cutoffTime := time.Now().Add(-time.Duration(pm.config.RecentIncidentsHours) * time.Hour)
	
	for addr, stats := range pm.targetStats {
		if stats == nil {
			continue
		}
		
		// Make a deep copy of stats to avoid race conditions
		statsCopy := &TargetStats{
			TotalChecks:       stats.TotalChecks,
			SuccessfulChecks:  stats.SuccessfulChecks,
			FailedChecks:      stats.FailedChecks,
			TotalLatency:      stats.TotalLatency,
			MinLatency:        stats.MinLatency,
			MaxLatency:        stats.MaxLatency,
			TotalPacketLoss:   stats.TotalPacketLoss,
			MaxPacketLoss:     stats.MaxPacketLoss,
			HighLatencyCount:  stats.HighLatencyCount,
			PacketLossEvents:  stats.PacketLossEvents,
			LatencyM2:         stats.LatencyM2,
			LastSeen:          stats.LastSeen,
			RecentEvents:      nil, // Don't duplicate events here, saved separately
		}
		state.TargetStats[addr] = statsCopy
		
		// Filter events within the time window
		if len(stats.RecentEvents) > 0 {
			validEvents := make([]EventRecord, 0, len(stats.RecentEvents))
		for _, event := range stats.RecentEvents {
			if event.Timestamp.After(cutoffTime) {
				validEvents = append(validEvents, event)
			}
		}
		
		if len(validEvents) > 0 {
			state.Events[addr] = validEvents
			}
		}
		
		// Save alert states
		alertState := &AlertState{
			IsDown:        pm.downTargets[addr],
			IsSlow:        pm.slowTargets[addr],
			HasPacketLoss: pm.packetLossTargets[addr],
		}
		if alertState.IsDown {
			alertState.DownSince = pm.downSince[addr]
			if retry := pm.pendingDownAlerts[addr]; retry != nil {
				alertState.DownAlertPending = true
				alertState.DownRetryAt = retry.next
				alertState.DownRetryDelay = retry.delay
			}
		}
		if alertState.IsSlow {
			alertState.SlowSince = pm.slowSince[addr]
		}
		if alertState.HasPacketLoss {
			alertState.PacketLossSince = pm.packetLossSince[addr]
		}
		// Only save if there's any alert state
		if alertState.IsDown || alertState.IsSlow || alertState.HasPacketLoss {
			state.AlertStates[addr] = alertState
		}
	}
	
	// Points are immutable. Reuse the seven-day suffix without allocating
	// a second backing array for every target's full seven-week history.
	persistCutoff := state.LastSaved.Add(-savedGraphWindow)
	for addr, points := range pm.latencyHistory {
		if validPoints := pointsSince(points, persistCutoff); len(validPoints) > 0 {
			state.LatencyHistory[addr] = validPoints
		}
	}
	
	// Save disabled targets (all entries in map are true, but check for safety)
	// Only save targets that still exist in config (handles removed targets)
	for addr := range pm.disabledTargets {
		// Verify target still exists in config before saving
		for _, target := range pm.config.Targets {
			if target.TargetAddr == addr {
				state.DisabledTargets[addr] = true
				break
			}
		}
	}
	
	pm.mu.RUnlock()

	if err := publishAtomic(pm.config.StateFilePath, func(file *os.File) error {
		return json.NewEncoder(file).Encode(&state)
	}); err != nil {
		return fmt.Errorf("failed to write state file: %w", err)
	}
	pm.stateInitialized = true
	pm.mu.Lock()
	pm.stateReadFailed = false
	pm.lastStateSave = time.Now()
	pm.mu.Unlock()
	return nil
}

func writeAtomic(path string, data []byte) error {
	return publishAtomic(path, func(file *os.File) error {
		_, err := file.Write(data)
		return err
	})
}

// publishAtomic publishes a complete, owner-only file in a single rename.
func publishAtomic(path string, write func(*os.File) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ping-monitor-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	writeErr := write(tmp)
	closeErr := tmp.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), path)
}

// loadState loads previously saved incidents from disk
func (pm *PingMonitor) loadState() error {
	pm.stateSaveMu.Lock()
	defer pm.stateSaveMu.Unlock()
	err := pm.readState()
	pm.stateInitialized = err == nil
	pm.mu.Lock()
	pm.stateReadFailed = err != nil
	pm.mu.Unlock()
	return err
}

func (pm *PingMonitor) readState() error {
	if pm.config.StateFilePath == "" {
		return nil // State persistence disabled
	}

	file, err := os.Open(pm.config.StateFilePath)
	if os.IsNotExist(err) {
		log.Printf("📝 No previous state file found, starting fresh")
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to open state file: %w", err)
	}
	defer file.Close()

	if info, err := file.Stat(); err == nil && info.Size() == 0 {
		log.Printf("⚠️ State file is empty, starting fresh")
		return nil
	}

	state, err := decodeState(file, pm.config)
	if err != nil {
		// Keep an unrelated or malformed file intact, even on shutdown.
		return fmt.Errorf("cannot restore state, leaving %q untouched: %w", pm.config.StateFilePath, err)
	}

	// Restore events and stats
	pm.mu.Lock()
	defer pm.mu.Unlock()

	pm.restoreDeliveriesLocked(state.Deliveries, time.Now())
	cutoffTime := time.Now().Add(-time.Duration(pm.config.RecentIncidentsHours) * time.Hour)
	restoredEventsCount := 0
	restoredStatsCount := 0
	
	// The retention window only applies to events. Cumulative counters
	// must keep their original start time across restarts.
	if !state.StatsStartTime.IsZero() && !state.StatsStartTime.After(time.Now()) {
		pm.statsStartTime = state.StatsStartTime
		log.Printf("📊 Restored stats start time: %s", state.StatsStartTime.Format("2006-01-02 15:04:05"))
	} else {
		// Stats start time is missing or in the future, start fresh
		pm.statsStartTime = time.Now()
		log.Printf("📊 Stats start time invalid or missing, starting fresh: %s", pm.statsStartTime.Format("2006-01-02 15:04:05"))
	}
	
	// Restore target statistics
	for addr, savedStats := range state.TargetStats {
		stats, exists := pm.targetStats[addr]
		if !exists {
			// Target may have been removed from config, skip
			continue
		}
		
		if savedStats != nil {
			// Restore the statistics counters
			stats.TotalChecks = savedStats.TotalChecks
			stats.SuccessfulChecks = savedStats.SuccessfulChecks
			stats.FailedChecks = savedStats.FailedChecks
			stats.TotalLatency = savedStats.TotalLatency
			stats.MinLatency = savedStats.MinLatency
			stats.MaxLatency = savedStats.MaxLatency
			stats.TotalPacketLoss = savedStats.TotalPacketLoss
			stats.MaxPacketLoss = savedStats.MaxPacketLoss
			stats.HighLatencyCount = savedStats.HighLatencyCount
			stats.PacketLossEvents = savedStats.PacketLossEvents
			stats.LatencyM2 = savedStats.LatencyM2   // For jitter calculation
			stats.LastSeen = savedStats.LastSeen     // Last successful ping
			restoredStatsCount++
		}
	}
	
	// Restore events
	for addr, events := range state.Events {
		stats, exists := pm.targetStats[addr]
		if !exists {
			// Target may have been removed from config, skip
			continue
		}

		// Filter events within the time window
		validEvents := make([]EventRecord, 0)
		for _, event := range events {
			if event.Timestamp.After(cutoffTime) {
				validEvents = append(validEvents, event)
				restoredEventsCount++
			}
		}

		if len(validEvents) > 0 {
			stats.RecentEvents = validEvents
		}
	}

	// History was filtered and compacted while decoding.
	restoredLatencyPoints := 0
	for addr, points := range state.LatencyHistory {
		pm.latencyHistory[addr] = points
		restoredLatencyPoints += len(points)
	}

	// Restore alert states
	restoredAlertStates := 0
	for addr, alertState := range state.AlertStates {
		if alertState == nil {
			continue
		}
		// Only restore if target still exists
		if _, exists := pm.targetStats[addr]; !exists {
			continue
		}
		
		if alertState.IsDown {
			pm.downTargets[addr] = true
			pm.downSince[addr] = alertState.DownSince
			if alertState.DownAlertPending {
				// A clock adjustment during downtime must not stall retries.
				next := alertState.DownRetryAt
				if limit := time.Now().Add(maxDownRetryDelay); next.After(limit) {
					next = limit
				}
				pm.pendingDownAlerts[addr] = &downAlertRetry{
					next:  next,
					delay: min(maxDownRetryDelay, max(0, alertState.DownRetryDelay)),
				}
			}
			log.Printf("🔴 Restored DOWN state for %s (since %s)", addr, alertState.DownSince.Format("15:04:05"))
			restoredAlertStates++
		}
		if alertState.IsSlow {
			pm.slowTargets[addr] = true
			pm.slowSince[addr] = alertState.SlowSince
			log.Printf("🟡 Restored HIGH LATENCY state for %s (since %s)", addr, alertState.SlowSince.Format("15:04:05"))
			restoredAlertStates++
		}
		if alertState.HasPacketLoss {
			pm.packetLossTargets[addr] = true
			pm.packetLossSince[addr] = alertState.PacketLossSince
			log.Printf("🟠 Restored PACKET LOSS state for %s (since %s)", addr, alertState.PacketLossSince.Format("15:04:05"))
			restoredAlertStates++
		}
	}

	// Restore disabled targets (backward compatible - handle nil for old state files)
	restoredDisabledCount := 0
	if state.DisabledTargets != nil {
		for addr, isDisabled := range state.DisabledTargets {
			// Only restore if target still exists in config
			targetExists := false
			for _, target := range pm.config.Targets {
				if target.TargetAddr == addr {
					targetExists = true
					break
				}
			}
			
			if targetExists && isDisabled {
				pm.disabledTargets[addr] = true
				restoredDisabledCount++
				log.Printf("⏸️  Restored disabled state for target: %s", addr)
			}
		}
	}

	log.Printf("💾 Restored %d events, %d target stats, %d latency points, %d alert states, %d disabled targets from state file (saved: %s)",
		restoredEventsCount, restoredStatsCount, restoredLatencyPoints, restoredAlertStates, restoredDisabledCount, state.LastSaved.Format("2006-01-02 15:04:05"))

	return nil
}

// cleanupOldStats removes event data that falls outside the configured time window
// Note: Stats counters (TotalChecks, SuccessfulChecks, etc.) are cumulative since
// service start and are NOT time-windowed, as we cannot accurately recalculate them
// from events alone (events only record failures, not successes).
func (pm *PingMonitor) cleanupOldStats() {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	
	cutoffTime := time.Now().Add(-time.Duration(pm.config.RecentIncidentsHours) * time.Hour)
	
	// Clean up old events only - do NOT reset counters
	// Counters represent cumulative stats since service start
	cleanedTargets := 0
	for _, stats := range pm.targetStats {
		if stats == nil || len(stats.RecentEvents) == 0 {
			continue
		}
		
		originalCount := len(stats.RecentEvents)
		validEvents := make([]EventRecord, 0, len(stats.RecentEvents))
		for _, event := range stats.RecentEvents {
			if event.Timestamp.After(cutoffTime) {
				validEvents = append(validEvents, event)
			}
		}
		
		if len(validEvents) < originalCount {
			stats.RecentEvents = validEvents
			cleanedTargets++
		}
	}
	
	if cleanedTargets > 0 {
		log.Printf("🧹 Cleaned old events from %d targets", cleanedTargets)
	}
}

// startStatsCleanupScheduler periodically cleans up old statistics
func (pm *PingMonitor) startStatsCleanupScheduler() {
	pm.runBackground(func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		
		for {
			select {
			case <-ticker.C:
				pm.cleanupOldStats()
			case <-pm.stopChan:
				return // Graceful shutdown
			}
		}
	})
}
