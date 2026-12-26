package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	brevo "github.com/getbrevo/brevo-go/lib"
)

type mailTransport func(*http.Request) (*http.Response, error)

func (f mailTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func mailResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusCreated,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"messageId":"test"}`)),
	}
}

func testMonitor(t *testing.T, cfg Config, transport mailTransport) *PingMonitor {
	t.Helper()
	if cfg.Targets == nil {
		cfg.Targets = []Target{{Name: "A", TargetAddr: "192.0.2.1"}, {Name: "B", TargetAddr: "192.0.2.2"}, {Name: "C", TargetAddr: "192.0.2.3"}}
	}
	cfg.PingIntervalSeconds = 30
	pm := NewPingMonitor(cfg)
	if transport == nil {
		transport = func(*http.Request) (*http.Response, error) {
			t.Error("unexpected email")
			return nil, fmt.Errorf("unexpected email")
		}
	}
	client := brevo.NewConfiguration()
	client.HTTPClient = &http.Client{Transport: transport}
	pm.brevoClient = brevo.NewAPIClient(client)
	t.Cleanup(pm.Stop)
	return pm
}

func TestDNSFallback(t *testing.T) {
	cache := NewDNSCache(time.Minute)
	const badHost = "invalid\x00host"
	cache.entries[badHost] = &DNSCacheEntry{ResolvedIP: "192.0.2.1", ExpiresAt: time.Now().Add(-time.Second)}
	ip, changed, err := cache.Resolve(badHost)
	if err != nil || changed || ip != "192.0.2.1" {
		t.Fatalf("cached address unusable after lookup failure: %q, changed=%t, err=%v", ip, changed, err)
	}
}

func TestFailedLookupRecorded(t *testing.T) {
	target := Target{Name: "Bad DNS", TargetAddr: "invalid\x00host"}
	pm := testMonitor(t, Config{Targets: []Target{target}}, nil)
	pm.pingTarget(target, true)
	stats := pm.targetStats[target.TargetAddr]
	points := pm.latencyHistory[target.TargetAddr]
	if stats.TotalChecks != 1 || stats.FailedChecks != 1 || stats.TotalPacketLoss != 100 ||
		len(points) != 1 || points[0].Success || points[0].PacketLoss != 100 {
		t.Fatalf("failed lookup missing from statistics or graphs: %+v, %+v", stats, points)
	}
}

func TestConfigDefaultsBeforeValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	for _, tc := range []struct{ extra, wantPath string }{{"", "./state.json"}, {`"state_file_path":"",`, ""}} {
		data := `{` + tc.extra + `
		  "ping_interval_seconds": 10,
		  "email": {"api_key":"test", "from":"a@example.org","to":"b@example.org"},
		  "targets":[{"name":"A","target":"192.0.2.1"}]
		}`
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateConfig(cfg); err != nil {
			t.Error(err)
		}
		if cfg.StateFilePath != tc.wantPath {
			t.Errorf("state_file_path %q, want %q", cfg.StateFilePath, tc.wantPath)
		}
		cfg.SummaryReportEnabled = true
		cfg.SummaryReportSchedule = "daily"
		cfg.SummaryReportTime = "25:61"
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "summary_report_time") {
			t.Error("invalid report time accepted")
		}
	}
}

func TestWorkerPoolBoundsAndDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := NewWorkerPool(2)
		var starts atomic.Int32
		gate := make(chan struct{})
		for range 8 {
			go pool.Run(func() {
				starts.Add(1)
				<-gate
			})
		}
		synctest.Wait()
		if starts.Load() != 2 {
			t.Errorf("%d concurrent workers, want 2", starts.Load())
		}
		close(gate)
		synctest.Wait()
		pool.WaitForCompletion()
		if starts.Load() != 8 || !pool.Submit(func() { starts.Add(1) }) {
			t.Error("lost work or could not reuse pool")
		}
		pool.Stop()
		if starts.Load() != 9 || pool.Submit(func() {}) || pool.Run(func() {}) {
			t.Error("incorrect behavior on shutdown")
		}
	})
}

func TestRapidConfirmationUsesOriginalMeasurement(t *testing.T) {
	cfg := Config{HighLatencyRapidConfirmEnabled: true, PacketLossRapidConfirmEnabled: true, HighLatencyRapidConfirmDelaySeconds: 60, PacketLossRapidConfirmDelaySeconds: 60}
	pm := testMonitor(t, cfg, func(*http.Request) (*http.Response, error) { return mailResponse(), nil })
	target := pm.config.Targets[0]
	stamp := time.Now()
	pm.mu.Lock()
	defer pm.mu.Unlock()
	latency := AlertKey{target.TargetAddr, "slow"}
	loss := AlertKey{target.TargetAddr, "packet_loss"}
	pm.checkLatencyThreshold(target, 412, 0, stamp)
	obsolete := pm.confirmations[latency]
	pm.checkLatencyThreshold(target, 30, 0, stamp)
	pm.checkLatencyThreshold(target, 350, 0, stamp)
	current := pm.confirmations[latency]
	pm.checkLatencyThreshold(target, 370, 0, stamp)
	if obsolete == nil || current == nil || current == obsolete || pm.confirmations[latency] != current {
		t.Fatal("rapid confirmation not coalesced or invalidated")
	}
	pm.finishConfirmationLocked(target, latency, obsolete, true)
	if pm.slowTargets[target.TargetAddr] {
		t.Fatal("obsolete confirmation marked target slow")
	}
	pm.finishConfirmationLocked(target, latency, current, true)
	pm.checkPacketLossThreshold(target, 75, 10, stamp)
	pm.finishConfirmationLocked(target, loss, pm.confirmations[loss], true)
	events := pm.targetStats[target.TargetAddr].RecentEvents
	if len(events) != 2 || events[0].Value != 350 || events[0].Threshold != 200 || events[1].Value != 75 || events[1].Threshold != 50 {
		t.Errorf("incorrect incident measurements: %+v", events)
	}
}

func TestOutageBreaksThresholdStreaks(t *testing.T) {
	pm := testMonitor(t, Config{HighLatencyConsecutiveCount: 3, PacketLossConsecutiveCount: 3}, func(*http.Request) (*http.Response, error) {
		return mailResponse(), nil
	})
	target := pm.config.Targets[0]
	pm.mu.Lock()
	defer pm.mu.Unlock()
	exceed := func() {
		pm.checkLatencyThreshold(target, 300, 66, time.Now())
		pm.checkPacketLossThreshold(target, 66, 300, time.Now())
	}
	exceed()
	exceed()
	pm.handleTargetDown(target, 100, time.Now())
	pm.handleTargetRecovered(target, 300, 66, time.Now())
	exceed()
	addr := target.TargetAddr
	if pm.slowTargets[addr] || pm.packetLossTargets[addr] || pm.slowConsecutiveCount[addr] != 1 || pm.packetLossConsecutiveCount[addr] != 1 {
		t.Fatal("violations before the outage contributed to a new alert")
	}
	exceed()
	exceed()
	if !pm.slowTargets[addr] || !pm.packetLossTargets[addr] {
		t.Fatal("three fresh violations did not trigger alerts")
	}
}

func TestProlongedOutageStillSamplesAtNormalInterval(t *testing.T) {
	target := Target{Name: "unresolvable", TargetAddr: "invalid\x00host"}
	pm := testMonitor(t, Config{Targets: []Target{target}, AlertStatePingIntervalSeconds: 1}, func(*http.Request) (*http.Response, error) {
		return mailResponse(), nil
	})
	pm.runBackground(func() { pm.startMonitoringLoop(target, 0, 2*time.Second) })
	deadline := time.After(5 * time.Second)
	for {
		pm.mu.RLock()
		stats := *pm.targetStats[target.TargetAddr]
		probes := len(pm.latencyHistory[target.TargetAddr])
		pm.mu.RUnlock()
		if stats.TotalChecks >= 2 {
			if stats.TotalChecks != stats.FailedChecks || int64(probes) <= stats.TotalChecks {
				t.Errorf("got %d probes, %d scheduled, %d failures", probes, stats.TotalChecks, stats.FailedChecks)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatal("statistics stopped during the outage")
		case <-time.After(20 * time.Millisecond):
		}
	}
}
