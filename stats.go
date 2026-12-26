package main

import (
	"fmt"
	"log"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

func (c Config) reportLocation() *time.Location {
	return time.FixedZone("", c.ReportTimeOffsetHours*3600)
}

// Extra probes update live status but must not give an incident more weight
// than an equally long healthy period in the cumulative statistics.
func (pm *PingMonitor) updateTargetStatsLocked(target Target, success bool, packetLoss int, latencyMs float64, countSample bool) {
	stats, exists := pm.targetStats[target.TargetAddr]
	if !exists {
		stats = &TargetStats{MinLatency: -1, RecentEvents: make([]EventRecord, 0)}
		pm.targetStats[target.TargetAddr] = stats
	}

	if success {
		stats.LastSeen = time.Now()
	}
	if !countSample {
		return
	}

	stats.TotalChecks++
	if success {
		stats.SuccessfulChecks++
		
		// Welford's online algorithm for variance/jitter calculation
		// https://en.wikipedia.org/wiki/Algorithms_for_calculating_variance#Welford's_online_algorithm
		n := float64(stats.SuccessfulChecks)
		var oldMean float64
		if n > 1 {
			oldMean = stats.TotalLatency / (n - 1)
		} // else oldMean = 0 (first data point)
		stats.TotalLatency += latencyMs
		newMean := stats.TotalLatency / n
		// Update M2 for variance: M2 = M2 + (x - oldMean) * (x - newMean)
		stats.LatencyM2 += (latencyMs - oldMean) * (latencyMs - newMean)
		
		if stats.MinLatency < 0 || latencyMs < stats.MinLatency {
			stats.MinLatency = latencyMs
		}
		if latencyMs > stats.MaxLatency {
			stats.MaxLatency = latencyMs
		}
		
		if latencyMs > float64(pm.getTargetThreshold(target)) {
			stats.HighLatencyCount++
		}
		if packetLoss >= pm.getPacketLossThreshold(target) {
			stats.PacketLossEvents++
		}
	} else {
		stats.FailedChecks++
	}

	stats.TotalPacketLoss += int64(packetLoss)
	
	if packetLoss > stats.MaxPacketLoss {
		stats.MaxPacketLoss = packetLoss
	}
}

// getLatencyVariance returns the variance of latency for a target
func (pm *PingMonitor) getLatencyVariance(addr string) float64 {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	
	stats, exists := pm.targetStats[addr]
	if !exists || stats.SuccessfulChecks < 2 {
		return 0
	}
	
	// Variance = M2 / (n - 1) for sample variance
	return stats.LatencyM2 / float64(stats.SuccessfulChecks-1)
}

// getLatencyStdDev returns the standard deviation (jitter) of latency for a target
func (pm *PingMonitor) getLatencyStdDev(addr string) float64 {
	variance := pm.getLatencyVariance(addr)
	if variance <= 0 {
		return 0
	}
	return math.Sqrt(variance)
}

func (pm *PingMonitor) recordEvent(target Target, eventType string, value float64, threshold float64, duration time.Duration) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.recordEventLocked(target, eventType, value, threshold, duration, time.Now())
}

// recordEventLocked keeps each state transition and its incident in the same snapshot.
func (pm *PingMonitor) recordEventLocked(target Target, eventType string, value float64, threshold float64, duration time.Duration, timestamp time.Time) {
	stats, exists := pm.targetStats[target.TargetAddr]
	if !exists {
		stats = &TargetStats{MinLatency: -1, RecentEvents: make([]EventRecord, 0)}
		pm.targetStats[target.TargetAddr] = stats
	}

	event := EventRecord{
		Timestamp: timestamp,
		EventType: eventType,
		Value:     value,
		Threshold: threshold,
		Duration:  duration,
	}

	stats.RecentEvents = append(stats.RecentEvents, event)
	
	// Keep last N events based on config (default: 500 for 24h+ of incidents)
	maxEvents := pm.config.RecentEventsBufferSize
	if len(stats.RecentEvents) > maxEvents {
		stats.RecentEvents = stats.RecentEvents[len(stats.RecentEvents)-maxEvents:]
	}

	// Mark state as dirty so it gets saved to disk
	// This triggers event-driven state persistence
	pm.markStateDirtyLocked()
}

// addLog adds a log entry to the pending buffer
func (pm *PingMonitor) addLog(message string) {
	pm.asyncLogger.Log(message)
}

// Removed logBufferFlusher and flushLogBuffer - now handled by AsyncLogger

// getRecentLogs returns the recent log entries
func (pm *PingMonitor) getRecentLogs() []LogEntry {
	return pm.asyncLogger.GetLogs()
}

// saveReportToFile saves a report to disk
func (pm *PingMonitor) saveReportToFile(reportText string) error {
	if pm.config.ReportsDirectory == "" {
		return nil
	}

	timestamp := pm.getReportTime().Format("2006-01-02_15-04-05")
	filename := fmt.Sprintf("report_%s.txt", timestamp)
	filepath := fmt.Sprintf("%s/%s", pm.config.ReportsDirectory, filename)

	if err := writeAtomic(filepath, []byte(reportText)); err != nil {
		return fmt.Errorf("failed to write report file: %v", err)
	}

	log.Printf("💾 Report saved to: %s", filepath)
	pm.addLog(fmt.Sprintf("Report saved to: %s", filename))

	pm.cleanupOldReportsIfNeeded()

	return nil
}

// cleanupOldReportsIfNeeded removes old report files
func (pm *PingMonitor) cleanupOldReportsIfNeeded() {
	if pm.config.ReportsDirectory == "" {
		return
	}

	entries, err := os.ReadDir(pm.config.ReportsDirectory)
	if err != nil {
		log.Printf("⚠️  Failed to read reports directory: %v", err)
		return
	}

	var reportFiles []os.DirEntry
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "report_") && strings.HasSuffix(entry.Name(), ".txt") {
			reportFiles = append(reportFiles, entry)
		}
	}

	if len(reportFiles) <= pm.config.ReportsKeepCount {
		return
	}

	type fileWithInfo struct {
		entry os.DirEntry
		info  os.FileInfo
	}
	
	filesWithInfo := make([]fileWithInfo, 0, len(reportFiles))
	for _, entry := range reportFiles {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		filesWithInfo = append(filesWithInfo, fileWithInfo{entry, info})
	}

	sort.Slice(filesWithInfo, func(i, j int) bool {
		return filesWithInfo[i].info.ModTime().After(filesWithInfo[j].info.ModTime())
	})

	for i := pm.config.ReportsKeepCount; i < len(filesWithInfo); i++ {
		filepath := fmt.Sprintf("%s/%s", pm.config.ReportsDirectory, filesWithInfo[i].entry.Name())
		if err := os.Remove(filepath); err != nil {
			log.Printf("⚠️  Failed to remove old report %s: %v", filesWithInfo[i].entry.Name(), err)
		} else {
			log.Printf("🗑️  Removed old report: %s", filesWithInfo[i].entry.Name())
		}
	}
}

// getAllReports returns a list of all available reports
func (pm *PingMonitor) getAllReports() []string {
	if pm.config.ReportsDirectory == "" {
		return nil
	}

	entries, err := os.ReadDir(pm.config.ReportsDirectory)
	if err != nil {
		return nil
	}

	var reports []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "report_") && strings.HasSuffix(entry.Name(), ".txt") {
			reports = append(reports, entry.Name())
		}
	}

	sort.Sort(sort.Reverse(sort.StringSlice(reports)))
	
	return reports
}

// loadLatestReport loads the most recent report from disk
func (pm *PingMonitor) loadLatestReport() {
	if pm.config.ReportsDirectory == "" {
		return
	}

	entries, err := os.ReadDir(pm.config.ReportsDirectory)
	if err != nil {
		log.Printf("⚠️  Failed to read reports directory: %v", err)
		return
	}

	var latestEntry os.DirEntry
	var latestModTime time.Time
	
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "report_") && strings.HasSuffix(entry.Name(), ".txt") {
			info, err := entry.Info()
			if err != nil {
				continue
			}
			if latestEntry == nil || info.ModTime().After(latestModTime) {
				latestEntry = entry
				latestModTime = info.ModTime()
			}
		}
	}

	if latestEntry == nil {
		log.Printf("ℹ️  No previous reports found")
		pm.addLog("ℹ️  No previous reports found")
		return
	}

	filepath := fmt.Sprintf("%s/%s", pm.config.ReportsDirectory, latestEntry.Name())
	data, err := os.ReadFile(filepath)
	if err != nil {
		log.Printf("⚠️  Failed to load report %s: %v", latestEntry.Name(), err)
		return
	}

	pm.lastEmailReportMu.Lock()
	pm.lastEmailReport = string(data)
	pm.lastReportDelivery = "Unknown after restart"
	pm.lastEmailReportMu.Unlock()

	msg := fmt.Sprintf("📂 Loaded previous report: %s", latestEntry.Name())
	log.Print(msg)
	pm.addLog(msg)
}

// reportSnapshot lets the dashboard and email reports use the same event
// window without holding a monitor lock while sorting, formatting, or sending.
type reportSnapshot struct {
	config         Config
	targetStats    map[string]*TargetStats
	active         map[string][]EventRecord
	disabled       map[string]bool
	statsStartTime time.Time
	now            time.Time
}

// reportSnapshotLocked requires pm.mu to be held for reading.
func (pm *PingMonitor) reportSnapshotLocked() reportSnapshot {
	snapshot := reportSnapshot{
		config:         pm.config,
		targetStats:    make(map[string]*TargetStats, len(pm.targetStats)),
		active:         make(map[string][]EventRecord),
		disabled:       maps.Clone(pm.disabledTargets),
		statsStartTime: pm.statsStartTime,
		now:            time.Now(),
	}
	for addr, stats := range pm.targetStats {
		if stats != nil {
			copy := *stats
			copy.RecentEvents = slices.Clone(stats.RecentEvents)
			snapshot.targetStats[addr] = &copy
		}
		// Confirmed incidents can outlive their start event after retention
		// cleanup or a restart. Snapshot them with the history under one lock.
		if pm.downTargets[addr] {
			snapshot.active[addr] = append(snapshot.active[addr], EventRecord{EventType: "down", Timestamp: pm.downSince[addr]})
		}
		if pm.slowTargets[addr] {
			snapshot.active[addr] = append(snapshot.active[addr], EventRecord{EventType: "high_latency", Timestamp: pm.slowSince[addr]})
		}
		if pm.packetLossTargets[addr] {
			snapshot.active[addr] = append(snapshot.active[addr], EventRecord{EventType: "packet_loss", Timestamp: pm.packetLossSince[addr]})
		}
	}
	return snapshot
}

func (s reportSnapshot) cutoff() time.Time {
	return s.now.Add(-time.Duration(s.config.RecentIncidentsHours) * time.Hour)
}

// sendSummaryReport sends a summary report email
func (pm *PingMonitor) sendSummaryReport() error {
	pm.mu.RLock()
	snapshot := pm.reportSnapshotLocked()
	pm.mu.RUnlock()

	schedule := pm.config.SummaryReportSchedule
	subject := fmt.Sprintf("📊 Ping Monitor %s Summary Report", strings.Title(schedule))
	
	var healthyTargets []TargetReport
	var issueTargets []TargetReport
	var criticalTargets []TargetReport
	var totalChecks, successfulChecks int64
	var totalUptime float64
	targetCount := 0

	for _, target := range pm.config.Targets {
		stats, exists := snapshot.targetStats[target.TargetAddr]
		if !exists || stats.TotalChecks == 0 {
			continue
		}

		uptime := 100.0
		if stats.TotalChecks > 0 {
			uptime = (float64(stats.SuccessfulChecks) / float64(stats.TotalChecks)) * 100
		}

		avgLatency := 0.0
		minLatency := 0.0
		if stats.SuccessfulChecks > 0 {
			avgLatency = stats.TotalLatency / float64(stats.SuccessfulChecks)
			minLatency = stats.MinLatency
			if minLatency < 0 {
				minLatency = 0
			}
		}

		avgPacketLoss := 0.0
		if stats.TotalChecks > 0 {
			avgPacketLoss = float64(stats.TotalPacketLoss) / float64(stats.TotalChecks)
		}

		totalIssues := stats.HighLatencyCount + stats.PacketLossEvents + stats.FailedChecks

		report := TargetReport{
			Target:        target,
			Uptime:        uptime,
			AvgLatency:    avgLatency,
			MinLatency:    minLatency,
			MaxLatency:    stats.MaxLatency,
			AvgPacketLoss: avgPacketLoss,
			TotalIssues:   totalIssues,
			Stats:         stats,
		}

		if uptime >= 99.0 {
			healthyTargets = append(healthyTargets, report)
		} else if uptime >= 95.0 {
			issueTargets = append(issueTargets, report)
		} else {
			criticalTargets = append(criticalTargets, report)
		}

		totalChecks += stats.TotalChecks
		successfulChecks += stats.SuccessfulChecks
		totalUptime += uptime
		targetCount++
	}

	sort.Slice(healthyTargets, func(i, j int) bool {
		return healthyTargets[i].TotalIssues > healthyTargets[j].TotalIssues
	})
	sort.Slice(issueTargets, func(i, j int) bool {
		return issueTargets[i].TotalIssues > issueTargets[j].TotalIssues
	})
	sort.Slice(criticalTargets, func(i, j int) bool {
		return criticalTargets[i].TotalIssues > criticalTargets[j].TotalIssues
	})

	avgUptime := 0.0
	if targetCount > 0 {
		avgUptime = totalUptime / float64(targetCount)
	}

	var body strings.Builder
	pm.buildReportBody(&body, snapshot, targetCount,
		healthyTargets, issueTargets, criticalTargets, avgUptime, totalChecks, successfulChecks)
	
	reportText := body.String()
	pm.lastEmailReportMu.Lock()
	if !snapshot.now.Before(pm.lastReportGenerated) {
		pm.lastEmailReport = reportText
		pm.lastReportGenerated = snapshot.now
		pm.lastReportDelivery = "Pending"
	}
	pm.lastEmailReportMu.Unlock()
	setDelivery := func(status string) {
		pm.lastEmailReportMu.Lock()
		if pm.lastReportGenerated == snapshot.now {
			pm.lastReportDelivery = status
		}
		pm.lastEmailReportMu.Unlock()
	}
	
	if err := pm.saveReportToFile(reportText); err != nil {
		log.Printf("⚠️  Failed to save report to file: %v", err)
	}
	
	// Generate the local report even if the global email budget is exhausted.
	pm.mu.Lock()
	defer pm.mu.Unlock()
	key := AlertKey{AlertType: "summary"}
	if !pm.reserveAlertLocked(key) {
		setDelivery("Skipped due to email rate limit")
		pm.addLog("Summary generated, email skipped by rate limit")
		return nil
	}
	_, err := pm.deliverEmailLocked(key, subject, reportText)
	if err != nil {
		setDelivery("Failed")
		log.Printf("❌ Failed to send summary report: %v", err)
		pm.addLog(fmt.Sprintf("Failed to send summary report: %v", err))
		return fmt.Errorf("failed to send summary report: %v", err)
	}

	setDelivery("Sent")
	log.Printf("📊 Summary report sent successfully")
	pm.addLog("Summary report sent successfully")
	
	return nil
}

// buildReportBody formats a point-in-time summary.
func (pm *PingMonitor) buildReportBody(body *strings.Builder, snapshot reportSnapshot, targetCount int,
	healthyTargets, issueTargets, criticalTargets []TargetReport, avgUptime float64, totalChecks, successfulChecks int64) {
	zone := pm.config.reportLocation()
	now := snapshot.now.In(zone)
	reportStart := snapshot.statsStartTime.In(zone)
	schedule := pm.config.SummaryReportSchedule
	body.WriteString(fmt.Sprintf("Report Generated: %s\n", now.Format("Jan 2, 2006 15:04")))
	body.WriteString(fmt.Sprintf("Targets with measurements: %d\n\n", targetCount))
	
	// Add Recent Incidents Summary FIRST (uses same time window as web interface)
	incidentsHours := pm.config.RecentIncidentsHours
	incidents := snapshot.getRecentIncidents()
	summary := snapshot.summarizeIncidents(incidents)
	incidentsCutoff := snapshot.cutoff()
	if summary["TotalIncidents"].(int) > 0 {
		body.WriteString(strings.Repeat("━", 60) + "\n\n")
		body.WriteString(fmt.Sprintf("🚨 INCIDENT EVENTS (Last %d hours: since %s)\n\n", incidentsHours, incidentsCutoff.In(zone).Format("Jan 2 15:04")))
		body.WriteString("Includes incidents that started earlier. Resolution times cover the full incident. Downtime counts only the portion of resolved outages in this period.\n\n")
		body.WriteString(fmt.Sprintf("Total Alert Events: %d | ", summary["TotalIncidents"].(int)))
		body.WriteString(fmt.Sprintf("Resolved: %d (%d%%) | ", 
			summary["ResolvedCount"].(int), summary["ResolvedPercent"].(int)))
		body.WriteString(fmt.Sprintf("Avg Resolution: %s\n", summary["AvgResolution"].(string)))
		body.WriteString(fmt.Sprintf("  • Down Events: %d (avg resolution: %s)\n", 
			summary["DowntimeCount"].(int), summary["AvgDowntimeResolution"].(string)))
		body.WriteString(fmt.Sprintf("  • High Latency Events: %d (avg resolution: %s)\n", 
			summary["HighLatencyCount"].(int), summary["AvgHighLatencyResolution"].(string)))
		body.WriteString(fmt.Sprintf("  • Packet Loss Events: %d (avg resolution: %s)\n", 
			summary["PacketLossCount"].(int), summary["AvgPacketLossResolution"].(string)))
		
		if summary["FirstIncident"].(string) != "" {
			body.WriteString(fmt.Sprintf("First Event: %s\n", summary["FirstIncident"].(string)))
			if summary["LastResolved"].(string) != "" {
				body.WriteString(fmt.Sprintf("Last Resolved: %s\n", summary["LastResolved"].(string)))
			}
			if downtime := summary["TotalDowntime"].(time.Duration); downtime > 0 {
				body.WriteString(fmt.Sprintf("Total Downtime: %s\n", formatDuration(downtime)))
			}
		}
		body.WriteString("\n")
		
		// Show top 5 most recent incidents
		body.WriteString("Recent Alert Events:\n")
		maxIncidents := 5
		if len(incidents) < maxIncidents {
			maxIncidents = len(incidents)
		}
		for i := 0; i < maxIncidents; i++ {
			incident := incidents[i]
			resolvedStr := ""
			if incident.IsResolved {
				if incident.Duration != "" {
					resolvedStr = fmt.Sprintf(" [Resolved in %s]", incident.Duration)
				} else {
					resolvedStr = " [Resolved]"
				}
			} else if incident.IsPaused {
				resolvedStr = " [MONITORING PAUSED]"
			} else {
				resolvedStr = " [ONGOING]"
			}
			body.WriteString(fmt.Sprintf("  • [%s] %s - %s%s\n", 
				incident.Timestamp, incident.TargetName, incident.Description, resolvedStr))
		}
		if len(incidents) > maxIncidents {
			body.WriteString(fmt.Sprintf("  ... and %d more events\n", len(incidents)-maxIncidents))
		}
		body.WriteString("\n")
	} else {
		body.WriteString(strings.Repeat("━", 60) + "\n\n")
		body.WriteString(fmt.Sprintf("🚨 INCIDENT EVENTS (Last %d hours: since %s)\n\n", incidentsHours, incidentsCutoff.In(zone).Format("Jan 2 15:04")))
		body.WriteString("No incidents recorded in the reporting period.\n\n")
	}
	
	// Overall Health SECOND
	body.WriteString(strings.Repeat("━", 60) + "\n\n")
	body.WriteString(fmt.Sprintf("📈 OVERALL HEALTH (since %s)\n\n", 
		reportStart.Format("Jan 2 15:04")))
	pm.writeTargetSummary(body, "Uptime ≥ 99%", healthyTargets, 3, true)
	pm.writeTargetSummary(body, "Uptime 95% to under 99%", issueTargets, 3, false)
	pm.writeTargetSummary(body, "Uptime below 95%", criticalTargets, 3, false)
	
	if totalChecks > 0 {
		body.WriteString(fmt.Sprintf("  • Average Uptime: %.2f%%\n", avgUptime))
		successRate := (float64(successfulChecks) / float64(totalChecks)) * 100
		body.WriteString(fmt.Sprintf("  • Total Checks: %s (%s successful)\n", 
			formatNumber(totalChecks), formatNumber(successfulChecks)))
		body.WriteString(fmt.Sprintf("  • Success Rate: %.2f%%\n", successRate))
	} else {
		body.WriteString("  • Awaiting the first scheduled check\n")
	}
	body.WriteString("\n")

	// Threshold violations from regularly sampled checks.
	body.WriteString(strings.Repeat("━", 60) + "\n\n")
	body.WriteString(fmt.Sprintf("📊 THRESHOLD VIOLATIONS (since %s)\n\n",
		reportStart.Format("Jan 2 15:04")))
	body.WriteString("These counts cover regularly scheduled checks.\n")
	body.WriteString("One check may exceed both the latency and packet loss thresholds.\n\n")
	
	// Collect all targets and filter to those with issues
	allTargets := append(append(healthyTargets, issueTargets...), criticalTargets...)
	targetsWithViolations := []TargetReport{}
	for _, report := range allTargets {
		if report.TotalIssues > 0 {
			targetsWithViolations = append(targetsWithViolations, report)
		}
	}
	
	if len(targetsWithViolations) > 0 {
		for _, report := range targetsWithViolations {
			body.WriteString(fmt.Sprintf("%s (%s)\n", report.Target.Name, report.Target.TargetAddr))
			body.WriteString(fmt.Sprintf("  ✓ Uptime: %.2f%% (%s/%s checks)\n", 
				report.Uptime, formatNumber(report.Stats.SuccessfulChecks), formatNumber(report.Stats.TotalChecks)))
			if report.Stats.SuccessfulChecks > 0 {
				body.WriteString(fmt.Sprintf("  ⚡ Latency: %.2fms avg (%.2f-%.2fms)\n", 
					report.AvgLatency, report.MinLatency, report.MaxLatency))
			}
			body.WriteString(fmt.Sprintf("  📶 Packet Loss: %.1f%% avg (max: %d%%)\n", report.AvgPacketLoss, report.Stats.MaxPacketLoss))
			body.WriteString(fmt.Sprintf("  ⚠️  Threshold violations: %d total (%d high latency, %d packet loss, %d down)\n\n",
				report.TotalIssues, report.Stats.HighLatencyCount, report.Stats.PacketLossEvents, report.Stats.FailedChecks))
		}
	} else {
		body.WriteString("No threshold violations recorded.\n\n")
	}
	
	// Detailed events per target (filtered to RecentIncidentsHours window)
	targetsWithRecentEvents := []TargetReport{}
	for _, report := range allTargets {
		// Count events within the time window
		eventsInWindow := 0
		for _, event := range report.Stats.RecentEvents {
			if event.Timestamp.After(incidentsCutoff) {
				eventsInWindow++
			}
		}
		if eventsInWindow > 0 {
			targetsWithRecentEvents = append(targetsWithRecentEvents, report)
		}
	}
	
	if len(targetsWithRecentEvents) > 0 {
		body.WriteString(strings.Repeat("━", 60) + "\n\n")
		body.WriteString(fmt.Sprintf("📋 RECENT EVENTS BY TARGET (Last %d hours)\n\n", incidentsHours))
		pm.writeDetailedTargetEvents(body, targetsWithRecentEvents, incidentsCutoff)
	}

	body.WriteString(strings.Repeat("━", 60) + "\n\n")
	if pm.config.SummaryReportEnabled {
		body.WriteString(fmt.Sprintf("Next %s report: %s\n", schedule, pm.getNextReportTime().Format("Jan 2, 2006 15:04")))
	}
}

func (pm *PingMonitor) writeTargetSummary(body *strings.Builder, label string, targets []TargetReport, maxShow int, allowPerfect bool) {
	body.WriteString(fmt.Sprintf("  • %s: %d targets", label, len(targets)))
	if len(targets) > 0 {
		shown := 0
		hasIncidents := false
		for _, report := range targets {
			if report.TotalIssues > 0 && shown < maxShow {
				if !hasIncidents {
					body.WriteString(":\n")
					hasIncidents = true
				}
				
				incidentParts := []string{}
				if report.Stats.FailedChecks > 0 {
					incidentParts = append(incidentParts, fmt.Sprintf("%d down", report.Stats.FailedChecks))
				}
				if report.Stats.HighLatencyCount > 0 {
					incidentParts = append(incidentParts, fmt.Sprintf("%d high latency", report.Stats.HighLatencyCount))
				}
				if report.Stats.PacketLossEvents > 0 {
					incidentParts = append(incidentParts, fmt.Sprintf("%d packet loss", report.Stats.PacketLossEvents))
				}
				
				incidentBreakdown := ""
				if len(incidentParts) > 0 {
					incidentBreakdown = " (" + strings.Join(incidentParts, ", ") + ")"
				}
				
				body.WriteString(fmt.Sprintf("      - %s: %d threshold violations%s\n", report.Target.Name, report.TotalIssues, incidentBreakdown))
				shown++
			}
			if shown == maxShow {
				break
			}
		}
		if !hasIncidents && allowPerfect {
			body.WriteString(" (no threshold violations)\n")
		} else if !hasIncidents {
			body.WriteString(":\n")
			for i, report := range targets {
				if i < maxShow {
					incidentParts := []string{}
					if report.Stats.FailedChecks > 0 {
						incidentParts = append(incidentParts, fmt.Sprintf("%d down", report.Stats.FailedChecks))
					}
					if report.Stats.HighLatencyCount > 0 {
						incidentParts = append(incidentParts, fmt.Sprintf("%d high latency", report.Stats.HighLatencyCount))
					}
					if report.Stats.PacketLossEvents > 0 {
						incidentParts = append(incidentParts, fmt.Sprintf("%d packet loss", report.Stats.PacketLossEvents))
					}
					
					incidentBreakdown := ""
					if len(incidentParts) > 0 {
						incidentBreakdown = " (" + strings.Join(incidentParts, ", ") + ")"
					}
					
					body.WriteString(fmt.Sprintf("      - %s: %d threshold violations%s\n", report.Target.Name, report.TotalIssues, incidentBreakdown))
				}
				if i == maxShow-1 && len(targets) > maxShow {
					body.WriteString(fmt.Sprintf("      - (+%d more targets)\n", len(targets)-maxShow))
					break
				}
			}
		}
	} else {
		body.WriteString("\n")
	}
}

func (pm *PingMonitor) writeTargetDetails(body *strings.Builder, title string, targets []TargetReport) {
	body.WriteString(strings.Repeat("━", 60) + "\n\n")
	body.WriteString(fmt.Sprintf("%s - %d\n", title, len(targets)))
	body.WriteString(strings.Repeat("━", 60) + "\n\n")
	for _, report := range targets {
		body.WriteString(fmt.Sprintf("%s (%s)\n", report.Target.Name, report.Target.TargetAddr))
		body.WriteString(fmt.Sprintf("  ✓ Uptime: %.2f%% (%s/%s checks)\n", 
			report.Uptime, formatNumber(report.Stats.SuccessfulChecks), formatNumber(report.Stats.TotalChecks)))
		if report.Stats.SuccessfulChecks > 0 {
			body.WriteString(fmt.Sprintf("  ⚡ Latency: %.2fms avg (%.2f-%.2fms)\n", 
				report.AvgLatency, report.MinLatency, report.MaxLatency))
		}
		body.WriteString(fmt.Sprintf("  📶 Packet Loss: %.1f%% avg (max: %d%%)\n", report.AvgPacketLoss, report.Stats.MaxPacketLoss))
		body.WriteString(fmt.Sprintf("  ⚠️  Threshold violations: %d total (%d high latency, %d packet loss, %d down)\n",
			report.TotalIssues, report.Stats.HighLatencyCount, report.Stats.PacketLossEvents, report.Stats.FailedChecks))
		
		if len(report.Stats.RecentEvents) > 0 {
			body.WriteString("  📋 Recent Events:\n")
			for _, event := range report.Stats.RecentEvents {
				// Apply time offset to event timestamps
				eventTime := event.Timestamp.In(pm.config.reportLocation())
				body.WriteString(fmt.Sprintf("    • [%s] %s\n", 
					eventTime.Format("Jan 2 15:04:05"), formatEvent(event)))
			}
		}
		body.WriteString("\n")
	}
}

// writeDetailedTargets writes detailed information for targets (improved formatting)
func (pm *PingMonitor) writeDetailedTargets(body *strings.Builder, targets []TargetReport) {
	for _, report := range targets {
		body.WriteString(fmt.Sprintf("%s (%s)\n", report.Target.Name, report.Target.TargetAddr))
		body.WriteString(fmt.Sprintf("  ✓ Uptime: %.2f%% (%s/%s checks)\n", 
			report.Uptime, formatNumber(report.Stats.SuccessfulChecks), formatNumber(report.Stats.TotalChecks)))
		if report.Stats.SuccessfulChecks > 0 {
			body.WriteString(fmt.Sprintf("  ⚡ Latency: %.2fms avg (%.2f-%.2fms)\n", 
				report.AvgLatency, report.MinLatency, report.MaxLatency))
		}
		body.WriteString(fmt.Sprintf("  📶 Packet Loss: %.1f%% avg (max: %d%%)\n", report.AvgPacketLoss, report.Stats.MaxPacketLoss))
		
		// Only show threshold violations if there are any
		if report.TotalIssues > 0 {
			body.WriteString(fmt.Sprintf("  ⚠️  Threshold violations: %d total (%d high latency, %d packet loss, %d down)\n",
				report.TotalIssues, report.Stats.HighLatencyCount, report.Stats.PacketLossEvents, report.Stats.FailedChecks))
		}
		
		// Show recent events (limited to last 20 to keep email size reasonable)
		if len(report.Stats.RecentEvents) > 0 {
			body.WriteString("  📋 Recent Events:\n")
			maxEvents := 20
			if len(report.Stats.RecentEvents) < maxEvents {
				maxEvents = len(report.Stats.RecentEvents)
			}
			for i := 0; i < maxEvents; i++ {
				event := report.Stats.RecentEvents[i]
				// Apply time offset to event timestamps
				eventTime := event.Timestamp.In(pm.config.reportLocation())
				body.WriteString(fmt.Sprintf("    • [%s] %s\n", 
					eventTime.Format("Jan 2 15:04:05"), formatEvent(event)))
			}
			if len(report.Stats.RecentEvents) > maxEvents {
				body.WriteString(fmt.Sprintf("    ... and %d more events\n", len(report.Stats.RecentEvents)-maxEvents))
			}
		}
		body.WriteString("\n")
	}
}

// writeDetailedTargetEvents writes events for targets filtered by time window
func (pm *PingMonitor) writeDetailedTargetEvents(body *strings.Builder, targets []TargetReport, cutoffTime time.Time) {
	for _, report := range targets {
		// Count events in window
		eventsInWindow := []EventRecord{}
		for _, event := range report.Stats.RecentEvents {
			if event.Timestamp.After(cutoffTime) {
				eventsInWindow = append(eventsInWindow, event)
			}
		}
		
		if len(eventsInWindow) == 0 {
			continue
		}
		
		body.WriteString(fmt.Sprintf("%s (%s)\n", report.Target.Name, report.Target.TargetAddr))
		body.WriteString("  📋 Events:\n")
		
		maxEvents := 20
		if len(eventsInWindow) < maxEvents {
			maxEvents = len(eventsInWindow)
		}
		for i := 0; i < maxEvents; i++ {
			event := eventsInWindow[i]
			eventTime := event.Timestamp.In(pm.config.reportLocation())
			body.WriteString(fmt.Sprintf("    • [%s] %s\n", 
				eventTime.Format("Jan 2 15:04:05"), formatEvent(event)))
		}
		if len(eventsInWindow) > maxEvents {
			body.WriteString(fmt.Sprintf("    ... and %d more events\n", len(eventsInWindow)-maxEvents))
		}
		body.WriteString("\n")
	}
}

// getNextReportTime selects the next calendar date in the report time zone.
func (pm *PingMonitor) getNextReportTime() time.Time {
	now := pm.getReportTime()
	clock, _ := time.Parse("15:04", pm.config.SummaryReportTime)
	next := time.Date(now.Year(), now.Month(), now.Day(), clock.Hour(), clock.Minute(), 0, 0, now.Location())
	days := 1
	if pm.config.SummaryReportSchedule == "weekly" {
		next = next.AddDate(0, 0, (int(time.Monday-now.Weekday())+7)%7)
		days = 7
	}
	if !next.After(now) {
		next = next.AddDate(0, 0, days)
	}
	return next
}

// startSummaryReportScheduler starts the summary report scheduler
func (pm *PingMonitor) startSummaryReportScheduler() {
	if !pm.config.SummaryReportEnabled {
		return
	}

	pm.runBackground(func() {
		for {
			nextReport := pm.getNextReportTime()
			duration := time.Until(nextReport)
			
			msg := fmt.Sprintf("📅 Next summary report scheduled for: %s (in %s)",
				nextReport.Format("2006-01-02 15:04:05 -07:00"), formatDuration(duration))
			log.Print(msg)
			pm.addLog(msg)
			
			// Wait for report time or stop signal
			select {
			case <-time.After(duration):
				log.Printf("📊 Generating %s summary report...", pm.config.SummaryReportSchedule)
				if err := pm.sendSummaryReport(); err != nil {
					log.Printf("❌ Failed to send summary report: %v", err)
				}
			case <-pm.stopChan:
				return // Graceful shutdown
			}
		}
	})
}

type reportIncident struct {
	TargetName    string
	TargetAddress string
	Timestamp     string
	EventType     string
	Description   string
	IsResolved    bool
	IsPaused      bool
	Duration      string
	Value         float64
	Threshold     float64
	at            time.Time
	recovered     time.Time
}

// getRecentIncidents pairs recoveries with their starts before applying the
// reporting window. Start events may have expired from the retained history.
func (s reportSnapshot) getRecentIncidents() []reportIncident {
	var incidents []reportIncident
	cutoff := s.cutoff()
	zone := s.config.reportLocation()
	for _, target := range s.config.Targets {
		addr := target.TargetAddr
		stats := s.targetStats[addr]
		if stats == nil {
			continue
		}

		add := func(start EventRecord, recovered time.Time) {
			incident := reportIncident{
				TargetName:    target.Name,
				TargetAddress: addr,
				Timestamp:     start.Timestamp.In(zone).Format("2006-01-02 15:04:05"),
				EventType:     start.EventType,
				Description:   formatEvent(start),
				Value:         start.Value,
				Threshold:     start.Threshold,
				at:            start.Timestamp,
				recovered:     recovered,
				IsResolved:    !recovered.IsZero(),
				IsPaused:      s.disabled[addr] && recovered.IsZero(),
			}
			// A reconstructed start has no retained latency or loss reading.
			if start.Value == 0 {
				switch start.EventType {
				case "high_latency":
					incident.Description = "High latency"
				case "packet_loss":
					incident.Description = "Packet loss"
				}
			}
			if start.Timestamp.IsZero() {
				incident.Timestamp = "Start time unknown"
			}
			if incident.IsResolved {
				incident.Duration = formatDuration(recovered.Sub(start.Timestamp))
			}
			incidents = append(incidents, incident)
		}

		open := make(map[string]EventRecord)
		for _, event := range stats.RecentEvents {
			var kind string
			switch event.EventType {
			case "down", "high_latency", "packet_loss":
				open[event.EventType] = event
				continue
			case "up":
				kind = "down"
			case "latency_normal":
				kind = "high_latency"
			case "packet_loss_normal":
				kind = "packet_loss"
			default:
				continue
			}

			start, found := open[kind]
			delete(open, kind)
			if event.Timestamp.Before(cutoff) || event.Timestamp.After(s.now) {
				continue
			}
			if !found {
				start = EventRecord{EventType: kind, Timestamp: event.Timestamp.Add(-max(0, event.Duration))}
			}
			add(start, event.Timestamp)
		}

		// Prefer a matching retained reading, and add each active state only
		// once, even when its original start predates the reporting period.
		for _, active := range s.active[addr] {
			if event, ok := open[active.EventType]; ok && (active.Timestamp.IsZero() || event.Timestamp.Equal(active.Timestamp)) {
				active = event
			}
			delete(open, active.EventType)
			add(active, time.Time{})
		}
		for _, start := range open {
			if !start.Timestamp.Before(cutoff) && !start.Timestamp.After(s.now) {
				add(start, time.Time{})
			}
		}
	}

	sort.Slice(incidents, func(i, j int) bool {
		return incidents[i].at.After(incidents[j].at)
	})
	return incidents
}

// Resolution averages describe complete incidents. Totals only include the
// part of each resolved incident within the report's time window.
type incidentTotals struct {
	count, resolved     int
	resolution, overlap time.Duration
	readings            int
	min, max, sum       float64
}

func (t *incidentTotals) add(incident reportIncident, cutoff time.Time) {
	t.count++
	if incident.IsResolved {
		t.resolved++
		start := incident.at
		t.resolution += max(0, incident.recovered.Sub(start))
		if start.Before(cutoff) {
			start = cutoff
		}
		t.overlap += max(0, incident.recovered.Sub(start))
	}
	if incident.Value > 0 {
		if t.readings == 0 || incident.Value < t.min {
			t.min = incident.Value
		}
		t.max = max(t.max, incident.Value)
		t.sum += incident.Value
		t.readings++
	}
}

func (t incidentTotals) averageResolution() string {
	if t.resolved == 0 {
		return "N/A"
	}
	return fmt.Sprintf("%.0fs", t.resolution.Seconds()/float64(t.resolved))
}

func (t incidentTotals) averageReading() float64 {
	if t.readings == 0 {
		return 0
	}
	return t.sum / float64(t.readings)
}

type incidentBreakdown struct {
	Name                     string
	TotalCount               int
	DownCount                int
	HighLatencyCount         int
	PacketLossCount          int
	FirstIncident            string
	LastResolved             string
	TotalDurationStr         string
	AvgResolution            string
	AvgDownResolution        string
	AvgHighLatencyResolution string
	AvgPacketLossResolution  string
	MinHighLatency           float64
	MaxHighLatency           float64
	AvgHighLatency           float64
	MaxPacketLoss            float64
	AvgPacketLoss            float64
}

type incidentGroup struct {
	all, down, latency, loss incidentTotals
	first, last              time.Time
}

func (g *incidentGroup) add(incident reportIncident, cutoff time.Time) {
	g.all.add(incident, cutoff)
	switch incident.EventType {
	case "down":
		g.down.add(incident, cutoff)
	case "high_latency":
		g.latency.add(incident, cutoff)
	case "packet_loss":
		g.loss.add(incident, cutoff)
	}
	if !incident.at.IsZero() && (g.first.IsZero() || incident.at.Before(g.first)) {
		g.first = incident.at
	}
	if incident.recovered.After(g.last) {
		g.last = incident.recovered
	}
}

func (g *incidentGroup) breakdown(name string, zone *time.Location) incidentBreakdown {
	b := incidentBreakdown{
		Name:                     name,
		TotalCount:               g.all.count,
		DownCount:                g.down.count,
		HighLatencyCount:         g.latency.count,
		PacketLossCount:          g.loss.count,
		AvgResolution:            g.all.averageResolution(),
		AvgDownResolution:        g.down.averageResolution(),
		AvgHighLatencyResolution: g.latency.averageResolution(),
		AvgPacketLossResolution:  g.loss.averageResolution(),
		MinHighLatency:           g.latency.min,
		MaxHighLatency:           g.latency.max,
		AvgHighLatency:           g.latency.averageReading(),
		MaxPacketLoss:            g.loss.max,
		AvgPacketLoss:            g.loss.averageReading(),
	}
	if !g.first.IsZero() {
		b.FirstIncident = g.first.In(zone).Format("2006-01-02 15:04:05")
	}
	if !g.last.IsZero() {
		b.LastResolved = g.last.In(zone).Format("2006-01-02 15:04:05")
	}
	if g.all.resolved > 0 {
		b.TotalDurationStr = formatDuration(g.all.overlap)
	}
	return b
}

func (s reportSnapshot) getIncidentsSummary() map[string]interface{} {
	return s.summarizeIncidents(s.getRecentIncidents())
}

func (s reportSnapshot) summarizeIncidents(incidents []reportIncident) map[string]interface{} {
	cutoff := s.cutoff()
	zone := s.config.reportLocation()
	var overall incidentGroup
	byTarget := make(map[string]*incidentGroup)
	for _, incident := range incidents {
		overall.add(incident, cutoff)
		name := incident.TargetName
		if byTarget[name] == nil {
			byTarget[name] = &incidentGroup{}
		}
		byTarget[name].add(incident, cutoff)
	}

	topTargets := make([]incidentBreakdown, 0, len(byTarget))
	for name, group := range byTarget {
		topTargets = append(topTargets, group.breakdown(name, zone))
	}
	sort.Slice(topTargets, func(i, j int) bool {
		if topTargets[i].TotalCount == topTargets[j].TotalCount {
			return topTargets[i].Name < topTargets[j].Name
		}
		return topTargets[i].TotalCount > topTargets[j].TotalCount
	})

	total := overall.breakdown("", zone)
	resolvedPercent := 0
	if total.TotalCount > 0 {
		resolvedPercent = overall.all.resolved * 100 / total.TotalCount
	}
	return map[string]interface{}{
		"TotalIncidents":           total.TotalCount,
		"ResolvedCount":            overall.all.resolved,
		"ResolvedPercent":          resolvedPercent,
		"DowntimeCount":            total.DownCount,
		"HighLatencyCount":         total.HighLatencyCount,
		"PacketLossCount":          total.PacketLossCount,
		"AvgResolution":            total.AvgResolution,
		"AvgDowntimeResolution":    total.AvgDownResolution,
		"AvgHighLatencyResolution": total.AvgHighLatencyResolution,
		"AvgPacketLossResolution":  total.AvgPacketLossResolution,
		"FirstIncident":            total.FirstIncident,
		"LastResolved":             total.LastResolved,
		"TotalDuration":            total.TotalDurationStr,
		"TotalDowntime":            overall.down.overlap,
		"TopTargets":               topTargets,
	}
}
