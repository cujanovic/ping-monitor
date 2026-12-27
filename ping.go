package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/go-ping/ping"
)

// pingTarget returns a completed check, or false if it was cancelled.
func (pm *PingMonitor) pingTarget(target Target, updateStats bool) (LatencyPoint, bool) {
	return pm.runProbe(target, updateStats, nil)
}

// Only network I/O uses a worker. Record the sample and apply all its state
// changes under one lock, discarding probes that straddled a pause.
func (pm *PingMonitor) runProbe(target Target, updateStats bool, applyLocked func(Target, LatencyPoint)) (LatencyPoint, bool) {
	pm.mu.RLock()
	generation := pm.pauseGeneration[target.TargetAddr]
	pm.mu.RUnlock()
	var completed, success bool
	var loss int
	var latency float64
	var pending *DNSCacheEntry
	pm.workerPool.Run(func() {
		resolvedAddr, entry, err := pm.lookupTarget(target, generation)
		pm.mu.RLock()
		active := pm.probeCurrentLocked(target, generation)
		pm.mu.RUnlock()
		if !active {
			return
		}
		if err != nil {
			LogWarn("DNS resolution failed", "target", formatTargetInfo(target), "error", err)
			msg := fmt.Sprintf("⚠️  DNS resolution failed for %s: %v", formatTargetInfo(target), err)
			log.Print(msg)
			pm.addLog(msg)
			loss = 100
		} else {
			pending = entry
			success, loss, latency = pm.pingResolved(target, resolvedAddr)
		}
		completed = true
	})
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if !completed || !pm.probeCurrentLocked(target, generation) {
		return LatencyPoint{}, false
	}
	if pm.dnsCache.publish(pending) {
		msg := fmt.Sprintf("🔄 DDNS IP changed for %s: now resolves to %s",
			formatTargetInfo(target), pending.ResolvedIP)
		LogInfo("DDNS IP changed", "target", formatTargetInfo(target), "new_ip", pending.ResolvedIP)
		log.Print(msg)
		pm.addLog(msg)
		pm.recordEventLocked(target, "ddns_ip_changed", 0, 0, 0, pending.CachedAt)
	}
	point := pm.recordPingResultLocked(target, success, loss, latency, updateStats)
	if applyLocked != nil {
		applyLocked(target, point)
	}
	return point, true
}

func (pm *PingMonitor) monitoringEnabled(target Target) bool {
	select {
	case <-pm.stopChan:
		return false
	default:
	}
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return !pm.disabledTargets[target.TargetAddr]
}

// The caller holds pm.mu for reading or writing.
func (pm *PingMonitor) probeCurrentLocked(target Target, generation uint64) bool {
	return pm.stopCtx.Err() == nil && !pm.disabledTargets[target.TargetAddr] &&
		generation == pm.pauseGeneration[target.TargetAddr]
}

func (pm *PingMonitor) pingResolved(target Target, resolvedAddr string) (bool, int, float64) {
	pinger, err := ping.NewPinger(resolvedAddr)
	if err != nil {
		LogError("Error creating pinger", "target", formatTargetInfo(target), "resolved_addr", resolvedAddr, "error", err)
		log.Printf("⚠️  Error creating pinger for %s (%s): %v",
			formatTargetInfo(target), resolvedAddr, err)
		return false, 100, 0
	}

	pinger.Count = pm.config.PingCount
	pinger.Timeout = pm.getTargetTimeout(target)
	pinger.SetPrivileged(pm.config.UseRawSockets) // Configurable: raw sockets for better performance

	// Stop also wakes go-ping when shutdown arrives between echo requests.
	unregister := context.AfterFunc(pm.stopCtx, pinger.Stop)
	defer unregister()
	err = pinger.Run()
	if pm.stopCtx.Err() != nil {
		return false, 0, 0
	}
	if err != nil {
		LogError("Error pinging target", "target", formatTargetInfo(target), "error", err)
		log.Printf("⚠️  Error pinging %s: %v", formatTargetInfo(target), err)
		return false, 100, 0
	}

	stats := pinger.Statistics()
	packetsRecv := stats.PacketsRecv
	packetsSent := stats.PacketsSent

	var packetLossPercent int
	if packetsSent > 0 {
		packetLossPercent = int(100 * (packetsSent - packetsRecv) / packetsSent)
	} else {
		packetLossPercent = 100
	}

	success := packetsRecv > 0
	avgRttMs := float64(stats.AvgRtt) / float64(time.Millisecond)

	// Log the result
	if success {
		logMsg := fmt.Sprintf("✓ %s - %d/%d packets received (%.0f%% loss), avg %.2fms",
			formatTargetInfo(target), packetsRecv, packetsSent, float64(packetLossPercent), avgRttMs)
		log.Println(logMsg)
		pm.addLog(logMsg)
	} else {
		logMsg := fmt.Sprintf("✗ %s - 0/%d packets received (100%% loss)",
			formatTargetInfo(target), packetsSent)
		log.Println(logMsg)
		pm.addLog(logMsg)
	}

	return success, packetLossPercent, avgRttMs
}

func (pm *PingMonitor) recordPingResult(target Target, success bool, packetLossPercent int, avgRttMs float64, updateStats bool) LatencyPoint {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.recordPingResultLocked(target, success, packetLossPercent, avgRttMs, updateStats)
}

func (pm *PingMonitor) recordPingResultLocked(target Target, success bool, packetLossPercent int, avgRttMs float64, updateStats bool) LatencyPoint {
	if pm.disabledTargets[target.TargetAddr] {
		return LatencyPoint{}
	}
	if success {
		pm.lastLatency[target.TargetAddr] = avgRttMs
	}

	// Record latency point for graphs (always, for accurate graph data)
	point := LatencyPoint{
		Timestamp:  time.Now(),
		LatencyMs:  avgRttMs,
		Success:    success,
		PacketLoss: packetLossPercent,
	}
	pm.latencyHistory[target.TargetAddr] = appendHistory(pm.latencyHistory[target.TargetAddr], point, pm.config.historyLimit())
	// Extra probes update live status and graphs without weighting cumulative stats.
	pm.updateTargetStatsLocked(target, success, packetLossPercent, avgRttMs, updateStats)
	return point
}

// monitorTarget monitors a single target with graceful degradation
// updateStats marks a sample due at the normal polling cadence.
func (pm *PingMonitor) monitorTarget(target Target, updateStats bool) {
	// Panic recovery (concurrency now handled by worker pool)
	defer func() {
		if r := recover(); r != nil {
			LogError("Recovered from panic in monitorTarget", "target", formatTargetInfo(target), "panic", r)
			log.Printf("🆘 Recovered from panic in monitorTarget for %s: %v",
				formatTargetInfo(target), r)
		}
	}()

	pm.runProbe(target, updateStats, pm.applyProbeLocked)
}

func (pm *PingMonitor) applyProbeLocked(target Target, point LatencyPoint) {
	success, packetLoss, rttMs := point.Success, point.PacketLoss, point.LatencyMs
	detectionTime := point.Timestamp

	// Check if status changed (down/up)
	wasDown := pm.downTargets[target.TargetAddr]
	requiredRecoveryCount := pm.config.RecoveryConfirmationCount
	var recovery probeAlert

	if !success && !wasDown {
		// Target just went down
		pm.recoveryConsecutiveCount[target.TargetAddr] = 0 // Reset recovery counter
		delete(pm.recoveryStartedAt, target.TargetAddr)    // Clear any recovery start time
		pm.handleTargetDown(target, packetLoss, detectionTime)
	} else if !success && wasDown {
		// Target still down - reset recovery counter
		pm.recoveryConsecutiveCount[target.TargetAddr] = 0
		delete(pm.recoveryStartedAt, target.TargetAddr)
		if retry := pm.pendingDownAlerts[target.TargetAddr]; retry != nil && !detectionTime.Before(retry.next) {
			pm.sendAlertLocked(target, "down", 0, packetLoss, 0)
		}
	} else if success && wasDown {
		// Target was down, now responding - check recovery confirmation
		pm.recoveryConsecutiveCount[target.TargetAddr]++
		currentCount := pm.recoveryConsecutiveCount[target.TargetAddr]

		// Track when recovery started (first successful ping)
		if currentCount == 1 {
			pm.recoveryStartedAt[target.TargetAddr] = detectionTime
		}

		if currentCount >= requiredRecoveryCount {
			// Confirmed recovery - use recoveryStartedAt for accurate timing
			recoveryTime, exists := pm.recoveryStartedAt[target.TargetAddr]
			if !exists {
				// Fallback: use detection time (shouldn't happen, but safety check)
				log.Printf("⚠️  Warning: recoveryStartedAt not found for %s, using detectionTime as fallback", formatTargetInfo(target))
				recoveryTime = detectionTime
			}
			pm.recoveryConsecutiveCount[target.TargetAddr] = 0
			delete(pm.recoveryStartedAt, target.TargetAddr)
			recovery = pm.handleTargetRecovered(target, rttMs, packetLoss, recoveryTime)
		} else {
			log.Printf("🔄 %s responding but confirming recovery [%d/%d]",
				formatTargetInfo(target), currentCount, requiredRecoveryCount)
		}
	}

	// Complete both threshold decisions before any email releases pm.mu.
	if success && !pm.downTargets[target.TargetAddr] {
		loss := pm.checkPacketLossThreshold(target, packetLoss, rttMs, detectionTime)
		latency := pm.checkLatencyThreshold(target, rttMs, packetLoss, detectionTime)
		pm.sendProbeAlertsLocked(target, rttMs, packetLoss, recovery, loss, latency)
	}
}

// handleTargetDown handles when a target goes down
func (pm *PingMonitor) handleTargetDown(target Target, packetLoss int, now time.Time) {
	pm.downTargets[target.TargetAddr] = true
	pm.cancelConfirmationsLocked(target.TargetAddr)
	// An outage breaks any sequence of partial-loss or latency readings.
	delete(pm.slowConsecutiveCount, target.TargetAddr)
	delete(pm.packetLossConsecutiveCount, target.TargetAddr)
	// Only set downSince if it doesn't already exist (preserve from state restoration)
	// This ensures accurate downtime calculation even after monitor restarts
	if _, exists := pm.downSince[target.TargetAddr]; !exists {
		pm.downSince[target.TargetAddr] = now
	} else {
		// Log if we're detecting a new down event but downSince already exists
		// This shouldn't happen in normal flow, but helps debug state issues
		log.Printf("⚠️  Warning: %s detected as down but downSince already exists (%s), preserving original timestamp",
			formatTargetInfo(target), pm.downSince[target.TargetAddr].Format("2006-01-02 15:04:05"))
	}
	logMsg := fmt.Sprintf("🔴 ALERT: %s is now DOWN", formatTargetInfo(target))
	log.Print(logMsg)

	pm.addLog(logMsg)
	pm.recordEventLocked(target, "down", 0, 0, 0, now) // Use precise timestamp when target went down

	pm.sendAlertLocked(target, "down", 0, packetLoss, 0)
}

// handleTargetRecovered handles when a target comes back up
// recoveryTime is when the first successful ping was received during recovery confirmation
func (pm *PingMonitor) handleTargetRecovered(target Target, rttMs float64, packetLoss int, recoveryTime time.Time) probeAlert {
	downSince, exists := pm.downSince[target.TargetAddr]
	if !exists {
		// Fallback: use recoveryTime as start (shouldn't happen, but safety check)
		log.Printf("⚠️  Warning: downSince not found for %s, using recoveryTime as fallback", formatTargetInfo(target))
		downSince = recoveryTime
	}
	// Calculate accurate downtime: from when it went down to when first successful ping was received
	downtime := recoveryTime.Sub(downSince)

	// Log detailed timing information for debugging
	log.Printf("🔍 Downtime calculation for %s: downSince=%s, recoveryTime=%s, downtime=%s",
		formatTargetInfo(target),
		downSince.Format("2006-01-02 15:04:05.000"),
		recoveryTime.Format("2006-01-02 15:04:05.000"),
		formatDuration(downtime))

	delete(pm.downTargets, target.TargetAddr)
	delete(pm.downSince, target.TargetAddr)
	delete(pm.pendingDownAlerts, target.TargetAddr)
	logMsg := fmt.Sprintf("🟢 RECOVERY: %s is now UP (was down for %s)",
		formatTargetInfo(target), formatDuration(downtime))
	log.Print(logMsg)

	pm.addLog(logMsg)
	pm.recordEventLocked(target, "up", rttMs, 0, downtime, recoveryTime) // Use precise recovery timestamp

	return probeAlert{kind: "up", duration: downtime}
}

// Threshold recoveries take effect on the first normal observation. Only
// outage recovery requires a streak, keyed by the actual target address.
func (pm *PingMonitor) checkPacketLossThreshold(target Target, packetLoss int, rttMs float64, now time.Time) probeAlert {
	addr := target.TargetAddr
	threshold := pm.getPacketLossThreshold(target)
	if packetLoss >= threshold {
		if !pm.packetLossTargets[addr] && pm.config.PacketLossRapidConfirmEnabled && pm.packetLossConsecutiveCount[addr] == 0 {
			pm.startConfirmationLocked(target, "packet_loss", rttMs, packetLoss, now)
			return probeAlert{}
		}
		return pm.countPacketLossLocked(target, packetLoss, now)
	}

	delete(pm.confirmations, AlertKey{addr, "packet_loss"})
	if count := pm.packetLossConsecutiveCount[addr]; count > 0 && !pm.packetLossTargets[addr] {
		log.Printf("✓ %s packet loss returned to normal before alerting threshold (was %d/%d consecutive)", formatTargetInfo(target), count, pm.config.PacketLossConsecutiveCount)
	}
	delete(pm.packetLossConsecutiveCount, addr)
	if !pm.packetLossTargets[addr] {
		return probeAlert{}
	}
	var duration time.Duration
	if start := pm.packetLossSince[addr]; !start.IsZero() {
		duration = now.Sub(start)
	}
	delete(pm.packetLossTargets, addr)
	delete(pm.packetLossSince, addr)
	log.Printf("🟢 RECOVERY: %s packet loss is now NORMAL (%d%% < %d%%)", formatTargetInfo(target), packetLoss, threshold)
	pm.recordEventLocked(target, "packet_loss_normal", float64(packetLoss), float64(threshold), duration, now)
	return probeAlert{kind: "packet_loss_normal", duration: duration}
}

func (pm *PingMonitor) countPacketLossLocked(target Target, packetLoss int, now time.Time) probeAlert {
	packetLossThreshold := pm.getPacketLossThreshold(target)
	hadPacketLoss := pm.packetLossTargets[target.TargetAddr]
	requiredConsecutive := pm.config.PacketLossConsecutiveCount
	// Increment consecutive packet loss counter
	pm.packetLossConsecutiveCount[target.TargetAddr]++
	currentCount := pm.packetLossConsecutiveCount[target.TargetAddr]

	if !hadPacketLoss && currentCount >= requiredConsecutive {
		// Reached threshold - trigger alert
		pm.packetLossTargets[target.TargetAddr] = true
		pm.packetLossSince[target.TargetAddr] = now
		logMsg := fmt.Sprintf("🟠 ALERT: %s has PACKET LOSS (%d%% >= %d%%) for %d consecutive checks",
			formatTargetInfo(target), packetLoss, packetLossThreshold, currentCount)
		log.Print(logMsg)

		pm.addLog(logMsg)
		pm.recordEventLocked(target, "packet_loss", float64(packetLoss), float64(packetLossThreshold), 0, now) // Use precise timestamp

		return probeAlert{kind: "packet_loss"}
	} else if !hadPacketLoss && currentCount < requiredConsecutive {
		// Packet loss detected but not enough consecutive occurrences yet
		log.Printf("⚠️  %s packet loss detected (%d%% >= %d%%) [%d/%d consecutive]",
			formatTargetInfo(target), packetLoss, packetLossThreshold, currentCount, requiredConsecutive)
	}
	return probeAlert{}
}

func (pm *PingMonitor) checkLatencyThreshold(target Target, rttMs float64, packetLoss int, now time.Time) probeAlert {
	addr := target.TargetAddr
	threshold := pm.getTargetThreshold(target)
	if rttMs > float64(threshold) {
		if !pm.slowTargets[addr] && pm.config.HighLatencyRapidConfirmEnabled && pm.slowConsecutiveCount[addr] == 0 {
			pm.startConfirmationLocked(target, "slow", rttMs, packetLoss, now)
			return probeAlert{}
		}
		return pm.countHighLatencyLocked(target, rttMs, now)
	}

	delete(pm.confirmations, AlertKey{addr, "slow"})
	if count := pm.slowConsecutiveCount[addr]; count > 0 && !pm.slowTargets[addr] {
		log.Printf("✓ %s latency returned to normal before alerting threshold (was %d/%d consecutive)", formatTargetInfo(target), count, pm.config.HighLatencyConsecutiveCount)
	}
	delete(pm.slowConsecutiveCount, addr)
	if !pm.slowTargets[addr] {
		return probeAlert{}
	}
	var duration time.Duration
	if start := pm.slowSince[addr]; !start.IsZero() {
		duration = now.Sub(start)
	}
	delete(pm.slowTargets, addr)
	delete(pm.slowSince, addr)
	log.Printf("🟢 RECOVERY: %s latency is now NORMAL (%.2fms <= %dms)", formatTargetInfo(target), rttMs, threshold)
	pm.recordEventLocked(target, "latency_normal", rttMs, float64(threshold), duration, now)
	return probeAlert{kind: "normal", duration: duration}
}

func (pm *PingMonitor) countHighLatencyLocked(target Target, rttMs float64, now time.Time) probeAlert {
	threshold := pm.getTargetThreshold(target)
	wasSlow := pm.slowTargets[target.TargetAddr]
	requiredConsecutive := pm.config.HighLatencyConsecutiveCount
	// Increment consecutive high latency counter
	pm.slowConsecutiveCount[target.TargetAddr]++
	currentCount := pm.slowConsecutiveCount[target.TargetAddr]

	if !wasSlow && currentCount >= requiredConsecutive {
		// Reached threshold - trigger alert
		pm.slowTargets[target.TargetAddr] = true
		pm.slowSince[target.TargetAddr] = now
		logMsg := fmt.Sprintf("🟡 ALERT: %s has HIGH LATENCY (%.2fms > %dms) for %d consecutive checks",
			formatTargetInfo(target), rttMs, threshold, currentCount)
		log.Print(logMsg)

		pm.addLog(logMsg)
		pm.recordEventLocked(target, "high_latency", rttMs, float64(threshold), 0, now) // Use precise timestamp

		return probeAlert{kind: "slow"}
	} else if !wasSlow && currentCount < requiredConsecutive {
		// High latency detected but not enough consecutive occurrences yet
		log.Printf("⚠️  %s high latency detected (%.2fms > %dms) [%d/%d consecutive]",
			formatTargetInfo(target), rttMs, threshold, currentCount, requiredConsecutive)
	}
	return probeAlert{}
}

// A pause breaks consecutive measurements but preserves confirmed incidents.
func (pm *PingMonitor) pauseTargetLocked(addr string) {
	pm.disabledTargets[addr] = true
	pm.pauseGeneration[addr]++
	delete(pm.lastLatency, addr) // Wait for a fresh observation after resume.
	pm.cancelConfirmationsLocked(addr)
	delete(pm.slowConsecutiveCount, addr)
	delete(pm.packetLossConsecutiveCount, addr)
	delete(pm.recoveryConsecutiveCount, addr)
	delete(pm.recoveryStartedAt, addr)
}

// A new normal sample, a down transition or disabling the target invalidates
// the outstanding check. An older batch must never confirm a later incident.
func (pm *PingMonitor) cancelConfirmationsLocked(addr string) {
	delete(pm.confirmations, AlertKey{addr, "slow"})
	delete(pm.confirmations, AlertKey{addr, "packet_loss"})
}

func (pm *PingMonitor) startConfirmationLocked(target Target, kind string, latency float64, loss int, detected time.Time) {
	key := AlertKey{target.TargetAddr, kind}
	if pm.confirmations[key] != nil {
		return
	}
	sample := &LatencyPoint{Timestamp: detected, Success: true, LatencyMs: latency, PacketLoss: loss}
	pm.confirmations[key] = sample
	pm.runBackground(func() { pm.rapidConfirm(target, key, sample) })
}

func (pm *PingMonitor) rapidConfirm(target Target, key AlertKey, sample *LatencyPoint) {
	// Canceled probes must not block later batches, or remove a newer one.
	confirmed := false
	defer func() {
		pm.mu.Lock()
		defer pm.mu.Unlock()
		pm.finishConfirmationLocked(target, key, sample, confirmed)
	}()
	delay := pm.config.HighLatencyRapidConfirmDelaySeconds
	interval := pm.config.HighLatencyRapidConfirmIntervalSeconds
	count := pm.config.HighLatencyRapidConfirmCount
	if key.AlertType == "packet_loss" {
		delay = pm.config.PacketLossRapidConfirmDelaySeconds
		interval = pm.config.PacketLossRapidConfirmIntervalSeconds
		count = pm.config.PacketLossRapidConfirmCount
	}

	exceededCount := 0
	for i := 0; i < count; i++ {
		select {
		case <-pm.stopChan:
			return
		case <-time.After(time.Duration(delay) * time.Second):
		}
		delay = interval
		pm.mu.RLock()
		current := pm.confirmations[key] == sample
		pm.mu.RUnlock()
		if !current {
			return
		}
		point, checked := pm.pingTarget(target, false)
		if !checked {
			return
		}
		exceeded := point.LatencyMs > float64(pm.getTargetThreshold(target))
		if key.AlertType == "packet_loss" {
			exceeded = point.PacketLoss >= pm.getPacketLossThreshold(target)
		}
		if point.Success && exceeded {
			exceededCount++
		}
	}

	confirmed = exceededCount > count/2
}

func (pm *PingMonitor) finishConfirmationLocked(target Target, key AlertKey, sample *LatencyPoint, confirmed bool) {
	if pm.confirmations[key] != sample {
		return
	}
	delete(pm.confirmations, key)
	if !confirmed || pm.disabledTargets[key.TargetAddr] || pm.downTargets[key.TargetAddr] {
		return
	}
	// Report the measured value from the first detection, not the threshold.
	var alert probeAlert
	if key.AlertType == "packet_loss" {
		alert = pm.countPacketLossLocked(target, sample.PacketLoss, sample.Timestamp)
	} else {
		alert = pm.countHighLatencyLocked(target, sample.LatencyMs, sample.Timestamp)
	}
	pm.sendProbeAlertsLocked(target, sample.LatencyMs, sample.PacketLoss, alert)
}
