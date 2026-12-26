package main

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestReportScheduleCrossesMidnight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Move to Sunday at 23:00 UTC, Monday 01:00 for the report.
		now := time.Now().UTC()
		sunday := time.Date(now.Year(), now.Month(), now.Day()+7-int(now.Weekday()), 23, 0, 0, 0, now.Location())
		time.Sleep(sunday.Sub(now))
		for _, schedule := range []string{"daily", "weekly"} {
			pm := &PingMonitor{config: Config{SummaryReportSchedule: schedule, SummaryReportTime: "00:30", ReportTimeOffsetHours: 2}}
			want := sunday.Add(23*time.Hour + 30*time.Minute)
			if schedule == "weekly" {
				want = want.AddDate(0, 0, 6)
			}
			if got := pm.getNextReportTime(); !got.Equal(want) || got.Format("15:04 -07:00") != "00:30 +02:00" {
				t.Errorf("%s next report at %v, want %v", schedule, got, want)
			}
		}
	})
}

func TestReportTimesUseConfiguredUTCOffset(t *testing.T) {
	// A persisted timestamp may carry a different offset than the current host.
	stamp := time.Date(2026, 5, 1, 2, 15, 0, 0, time.FixedZone("source", 3*3600))
	pm := testMonitor(t, Config{ReportTimeOffsetHours: -4}, nil)
	target := pm.config.Targets[0]
	pm.mu.Lock()
	pm.recordEventLocked(target, "down", 0, 0, 0, stamp)
	pm.recordEventLocked(target, "up", 0, 0, time.Minute, stamp.Add(time.Minute))
	snapshot := pm.reportSnapshotLocked()
	pm.mu.Unlock()
	snapshot.now = stamp.Add(time.Hour)
	summary := snapshot.getIncidentsSummary()
	events := snapshot.getRecentIncidents()
	const start = "2026-04-30 19:15:00"
	if len(events) != 1 || events[0].Timestamp != start || summary["FirstIncident"] != start || summary["LastResolved"] != "2026-04-30 19:16:00" {
		t.Errorf("incorrect incident timestamps: %+v, %+v", events, summary)
	}
}

func TestRapidChecksOnlyUpdateLiveMeasurements(t *testing.T) {
	pm := testMonitor(t, Config{}, nil)
	target := pm.config.Targets[0]
	stats := pm.targetStats[target.TargetAddr]
	pm.recordPingResult(target, false, 100, 0, true)
	pm.recordPingResult(target, false, 100, 0, false)
	pm.recordPingResult(target, true, 66, 350, false)
	if stats.LastSeen.IsZero() || pm.lastLatency[target.TargetAddr] != 350 || len(pm.latencyHistory[target.TargetAddr]) != 3 {
		t.Fatal("rapid probe did not update live data")
	}
	pm.recordPingResult(target, true, 0, 15, true)
	if stats.TotalChecks != 2 || stats.SuccessfulChecks != 1 || stats.FailedChecks != 1 ||
		stats.TotalLatency != 15 || stats.MaxLatency != 15 || stats.TotalPacketLoss != 100 ||
		stats.HighLatencyCount != 0 || stats.PacketLossEvents != 0 || stats.LatencyM2 != 0 {
		t.Errorf("rapid probes affected cumulative statistics: %+v", stats)
	}
}

func TestSummarySeparatesDowntimeAndThresholdViolations(t *testing.T) {
	pm := testMonitor(t, Config{}, func(*http.Request) (*http.Response, error) { return mailResponse(), nil })
	target := pm.config.Targets[0]
	pm.recordPingResult(target, true, 66, 300, true)
	start := time.Now().Add(-5 * time.Minute)
	pm.mu.Lock()
	pm.recordEventLocked(target, "high_latency", 300, 200, 0, start)
	pm.recordEventLocked(target, "packet_loss", 66, 50, 0, start)
	pm.recordEventLocked(target, "latency_normal", 10, 200, time.Minute, start.Add(time.Minute))
	pm.recordEventLocked(target, "packet_loss_normal", 0, 50, time.Minute, start.Add(time.Minute))
	pm.mu.Unlock()
	if err := pm.sendSummaryReport(); err != nil {
		t.Fatal(err)
	}
	report := pm.lastEmailReport
	if !strings.Contains(report, "Threshold violations: 2 total (1 high latency, 1 packet loss, 0 down)") ||
		strings.Contains(report, "2 failed checks") || strings.Contains(report, "Total Downtime:") {
		t.Errorf("unexpected summary for a single degraded check:\n%s", report)
	}
	pm.mu.Lock()
	pm.recordEventLocked(target, "down", 0, 0, 0, start.Add(2*time.Minute))
	pm.recordEventLocked(target, "up", 10, 0, 30*time.Second, start.Add(150*time.Second))
	pm.mu.Unlock()
	if err := pm.sendSummaryReport(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pm.lastEmailReport, "Total Downtime: 30.0 seconds") {
		t.Errorf("total downtime should include only outages:\n%s", pm.lastEmailReport)
	}
}

func TestReportIncludesRecentEventsWithOffset(t *testing.T) {
	pm := testMonitor(t, Config{ReportTimeOffsetHours: 3, RecentIncidentsHours: 1}, func(*http.Request) (*http.Response, error) { return mailResponse(), nil })
	target := pm.config.Targets[0]
	pm.recordPingResult(target, false, 100, 0, true)
	pm.recordEvent(target, "down", 0, 0, 0)
	if err := pm.sendSummaryReport(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pm.lastEmailReport, "RECENT EVENTS BY TARGET") {
		t.Error("report offset excluded recent events")
	}
}

func TestReportSnapshotWhileMonitoring(t *testing.T) {
	pm := testMonitor(t, Config{}, func(*http.Request) (*http.Response, error) { return mailResponse(), nil })
	target := pm.config.Targets[0]
	pm.recordPingResult(target, true, 0, 10, true)
	pm.recordEvent(target, "down", 0, 0, 0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 500 {
			pm.recordPingResult(target, true, 0, float64(i), true)
			if i%10 == 0 {
				pm.recordEvent(target, "ddns_ip_changed", 0, 0, 0)
			}
		}
	}()
	for range 5 {
		if err := pm.sendSummaryReport(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pm.lastEmailReport, "Total Alert Events: 1") {
			t.Error("missing reported incident")
		}
	}
	<-done
}

func TestReportIncludesOutageAcrossCleanupAndRestart(t *testing.T) {
	cfg := Config{RecentIncidentsHours: 1, StateFilePath: filepath.Join(t.TempDir(), "state.json")}
	send := func(*http.Request) (*http.Response, error) { return mailResponse(), nil }
	pm := testMonitor(t, cfg, send)
	target := pm.config.Targets[0]
	addr := target.TargetAddr
	now := time.Now()
	start := now.Add(-75 * time.Minute)
	pm.recordPingResult(target, false, 100, 0, true)
	pm.mu.Lock()
	pm.recordEventLocked(target, "down", 0, 0, 0, start)
	pm.downTargets[addr] = true
	pm.downSince[addr] = start
	pm.mu.Unlock()
	checkOngoing := func(pm *PingMonitor) {
		t.Helper()
		if err := pm.sendSummaryReport(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pm.lastEmailReport, "Target went DOWN [ONGOING]") || strings.Contains(pm.lastEmailReport, "All Clear") {
			t.Fatalf("long outage missing from email:\n%s", pm.lastEmailReport)
		}
		data := pm.dashboard()
		if data.Current.Down != 1 || len(data.RecentIncidents) != 1 || data.RecentIncidents[0].IsResolved ||
			!data.RecentIncidents[0].at.Equal(start) || data.IncidentsSummary["TotalDowntime"] != time.Duration(0) {
			t.Fatalf("unexpected ongoing outage: %+v", data)
		}
	}
	checkOngoing(pm)
	pm.cleanupOldStats()
	if len(pm.targetStats[addr].RecentEvents) != 0 {
		t.Fatal("expected expired start event to be gone")
	}
	checkOngoing(pm)
	pm.Stop()
	resumed := testMonitor(t, cfg, send)
	if err := resumed.loadState(); err != nil {
		t.Fatal(err)
	}
	checkOngoing(resumed)

	end := now.Add(-10 * time.Minute)
	resumed.mu.Lock()
	delete(resumed.downTargets, addr)
	delete(resumed.downSince, addr)
	resumed.recordEventLocked(target, "up", 10, 0, end.Sub(start), end)
	snapshot := resumed.reportSnapshotLocked()
	resumed.mu.Unlock()
	snapshot.now = now
	summary := snapshot.getIncidentsSummary()
	if summary["DowntimeCount"] != 1 || summary["ResolvedCount"] != 1 ||
		summary["TotalDowntime"] != 50*time.Minute || summary["AvgDowntimeResolution"] != "3900s" {
		t.Fatalf("expected 50 minutes in window, 65 minutes to recovery: %+v", summary)
	}
	if err := resumed.sendSummaryReport(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resumed.lastEmailReport, "All Clear") || !strings.Contains(resumed.lastEmailReport, "Total Downtime:") ||
		!strings.Contains(resumed.lastEmailReport, "Target went DOWN [Resolved in") {
		t.Fatalf("missing reconstructed recovery:\n%s", resumed.lastEmailReport)
	}
}

func TestIncidentWindowReconstructsMissingStarts(t *testing.T) {
	pm := testMonitor(t, Config{RecentIncidentsHours: 1}, nil)
	target := pm.config.Targets[0]
	now := time.Now()
	start := now.Add(-2 * time.Hour)
	pm.mu.Lock()
	pm.recordEventLocked(target, "down", 0, 0, 0, start)
	pm.recordEventLocked(target, "up", 10, 0, 10*time.Minute, start.Add(10*time.Minute))
	pm.recordEventLocked(target, "latency_normal", 10, 200, 80*time.Minute, now.Add(-20*time.Minute))
	pm.recordEventLocked(target, "packet_loss_normal", 0, 50, 70*time.Minute, now.Add(-30*time.Minute))
	pm.recordEventLocked(target, "high_latency", 450, 200, 0, now.Add(-5*time.Minute))
	pm.slowTargets[target.TargetAddr] = true
	pm.slowSince[target.TargetAddr] = now.Add(-5 * time.Minute)
	snapshot := pm.reportSnapshotLocked()
	pm.mu.Unlock()
	snapshot.now = now
	incidents := snapshot.getRecentIncidents()
	if len(incidents) != 3 || incidents[0].IsResolved || incidents[0].Value != 450 {
		t.Fatalf("unexpected incidents: %+v", incidents)
	}
	summary := snapshot.summarizeIncidents(incidents)
	if summary["DowntimeCount"] != 0 || summary["TotalDowntime"] != time.Duration(0) ||
		summary["HighLatencyCount"] != 2 || summary["PacketLossCount"] != 1 ||
		summary["ResolvedCount"] != 2 || summary["TotalDuration"] != formatDuration(70*time.Minute) {
		t.Fatalf("wrong overlapping incident accounting: %+v", summary)
	}
	targets := summary["TopTargets"].([]incidentBreakdown)
	if len(targets) != 1 || targets[0].AvgHighLatency != 450 {
		t.Errorf("missing starts should not count as zero readings: %+v", targets)
	}
}
