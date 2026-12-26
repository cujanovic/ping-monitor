package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentAlertLimit(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	pm := testMonitor(t, Config{EmailRateLimitPerHour: 1}, func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return mailResponse(), nil
	})
	down := func(target Target) {
		pm.mu.Lock()
		defer pm.mu.Unlock()
		pm.handleTargetDown(target, 100, time.Now())
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		down(pm.config.Targets[0])
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("first email never started")
	}
	down(pm.config.Targets[1])
	close(release)
	<-done
	if n := calls.Load(); n != 1 {
		t.Fatalf("sent %d emails with one available slot", n)
	}
}

func TestNoncriticalAlertRespectsGlobalLimit(t *testing.T) {
	var calls int
	pm := testMonitor(t, Config{EmailRateLimitPerHour: 1}, func(*http.Request) (*http.Response, error) {
		calls++
		return mailResponse(), nil
	})
	pm.mu.Lock()
	pm.handleTargetDown(pm.config.Targets[0], 100, time.Now())
	pm.applyProbeLocked(pm.config.Targets[1], LatencyPoint{Timestamp: time.Now(), Success: true, LatencyMs: 300})
	pm.mu.Unlock()
	if calls != 1 {
		t.Fatalf("sent %d emails with one available slot", calls)
	}
}

func TestAlertFailureReleasesQuota(t *testing.T) {
	var calls int
	pm := testMonitor(t, Config{EmailRateLimitPerHour: 1}, func(r *http.Request) (*http.Response, error) {
		calls++
		if _, ok := r.Context().Deadline(); !ok {
			t.Error("alert has no deadline")
		}
		if calls == 1 {
			return nil, fmt.Errorf("delivery failed")
		}
		return mailResponse(), nil
	})
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for range 3 {
		pm.sendAlertLocked(pm.config.Targets[0], "slow", 400, 0, 0)
	}
	if calls != 2 {
		t.Errorf("got %d attempts, want a failed send and a successful retry", calls)
	}
}

func TestAlertLimitsAndExpiry(t *testing.T) {
	var calls int
	cfg := Config{EmailRateLimitPerHour: 4, EmailCriticalReservePercent: 50, EmailRateLimitPerTargetPerHour: 2, EmailPerAlertTypeLimits: map[string]int{"slow": 1}}
	pm := testMonitor(t, cfg, func(*http.Request) (*http.Response, error) { calls++; return mailResponse(), nil })
	a, b, c := pm.config.Targets[0], pm.config.Targets[1], pm.config.Targets[2]
	pm.mu.Lock()
	defer pm.mu.Unlock()
	check := func(target Target, kind string, want int) {
		t.Helper()
		pm.sendAlertLocked(target, kind, 0, 0, 0)
		if calls != want {
			t.Fatalf("after %s/%s got %d calls want %d", target.Name, kind, calls, want)
		}
	}
	check(a, "slow", 1)
	check(b, "slow", 1)
	check(a, "normal", 2)
	check(b, "packet_loss", 2)
	check(a, "down", 2)
	check(b, "down", 3)
	check(c, "down", 4)
	for i := range pm.alertsSent {
		pm.alertsSent[i].at = time.Now().Add(-2 * time.Hour)
	}
	check(a, "slow", 4) // cooldown still applies
	check(c, "slow", 5)
}

func TestSingleTargetDownAlert(t *testing.T) {
	target := Target{Name: "only", TargetAddr: "192.0.2.1"}
	var calls int
	pm := testMonitor(t, Config{Targets: []Target{target}}, func(*http.Request) (*http.Response, error) { calls++; return mailResponse(), nil })
	pm.mu.Lock()
	pm.handleTargetDown(target, 100, time.Now())
	pm.mu.Unlock()
	if calls != 1 {
		t.Errorf("single target outage sent %d alerts, want one", calls)
	}
}

func TestOutageRetriesTransientFailuresOncePerIncident(t *testing.T) {
	target := Target{Name: "unresolvable", TargetAddr: "invalid\x00host"}
	calls := 0
	pm := testMonitor(t, Config{Targets: []Target{target}, EmailRateLimitPerHour: 1}, func(*http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return nil, fmt.Errorf("temporary network failure")
		case 2:
			resp := mailResponse()
			resp.StatusCode = http.StatusServiceUnavailable
			return resp, nil
		default:
			return mailResponse(), nil
		}
	})
	pm.monitorTarget(target, true)
	pm.monitorTarget(target, false)
	pending := pm.pendingDownAlerts[target.TargetAddr]
	if calls != 2 || pending == nil || pending.next.IsZero() || len(pm.alertsSent) != 0 {
		t.Fatal("expected retry backoff without consuming quota")
	}
	pm.monitorTarget(target, false)
	if calls != 2 {
		t.Fatal("retried before the next deadline")
	}
	pending.next = time.Now().Add(-time.Second)
	pm.monitorTarget(target, false)
	pm.monitorTarget(target, false)
	if calls != 3 || len(pm.pendingDownAlerts) != 0 || len(pm.alertsSent) != 1 ||
		len(pm.targetStats[target.TargetAddr].RecentEvents) != 1 {
		t.Errorf("delivery retried incorrectly: attempts=%d pending=%d sent=%d events=%d",
			calls, len(pm.pendingDownAlerts), len(pm.alertsSent), len(pm.targetStats[target.TargetAddr].RecentEvents))
	}
}

func TestPermanentFailureAndRecoveryStopRetries(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			target := Target{Name: "unresolvable", TargetAddr: "invalid\x00host"}
			calls := 0
			pm := testMonitor(t, Config{Targets: []Target{target}}, func(*http.Request) (*http.Response, error) {
				calls++
				resp := mailResponse()
				resp.StatusCode = status
				return resp, nil
			})
			pm.monitorTarget(target, true)
			if status == http.StatusBadRequest {
				pm.monitorTarget(target, false)
				if calls != 1 {
					t.Fatal("retried a permanent client error")
				}
			} else {
				if len(pm.pendingDownAlerts) != 1 {
					t.Fatal("expected a pending retry")
				}
				pm.mu.Lock()
				for range pm.config.RecoveryConfirmationCount {
					pm.applyProbeLocked(target, LatencyPoint{Timestamp: time.Now(), Success: true, LatencyMs: 10})
				}
				pm.mu.Unlock()
			}
			if len(pm.pendingDownAlerts) != 0 {
				t.Fatal("obsolete retry still pending")
			}
		})
	}
}

func TestProbeCommitsBothThresholdsBeforeDelivery(t *testing.T) {
	for _, rapid := range []bool{false, true} {
		t.Run(fmt.Sprintf("rapid=%t", rapid), func(t *testing.T) {
			cfg := Config{HighLatencyRapidConfirmEnabled: rapid, HighLatencyRapidConfirmDelaySeconds: 60}
			var pm *PingMonitor
			calls := 0
			pm = testMonitor(t, cfg, func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					// Pause during packet-loss delivery. The same probe's slow
					// reading must already be confirmed or queued for confirmation.
					pm.mu.Lock()
					defer pm.mu.Unlock()
					addr := pm.config.Targets[0].TargetAddr
					key := AlertKey{addr, "slow"}
					if rapid && pm.confirmations[key] == nil {
						t.Error("rapid confirmation was not registered before sending")
					}
					if !rapid && (!pm.slowTargets[addr] || !pm.alertsInFlight[key]) {
						t.Error("latency transition was incomplete when delivery began")
					}
					pm.pauseTargetLocked(addr)
				}
				return mailResponse(), nil
			})
			pm.mu.Lock()
			defer pm.mu.Unlock()
			pm.applyProbeLocked(pm.config.Targets[0], LatencyPoint{Timestamp: time.Now(), Success: true, PacketLoss: 75, LatencyMs: 410})
			want := 2
			if rapid {
				want = 1
			}
			if calls != want || len(pm.confirmations) != 0 || len(pm.alertsInFlight) != 0 {
				t.Fatalf("deliveries=%d want=%d, confirmations=%d reservations=%d", calls, want, len(pm.confirmations), len(pm.alertsInFlight))
			}
		})
	}
}

func TestNormalLatencyCancelsConfirmationBeforeLossEmail(t *testing.T) {
	var pm *PingMonitor
	var calls int
	stale := &LatencyPoint{Timestamp: time.Now(), Success: true, LatencyMs: 410}
	pm = testMonitor(t, Config{}, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			pm.mu.Lock()
			defer pm.mu.Unlock()
			target := pm.config.Targets[0]
			pm.finishConfirmationLocked(target, AlertKey{target.TargetAddr, "slow"}, stale, true)
		}
		return mailResponse(), nil
	})
	pm.mu.Lock()
	defer pm.mu.Unlock()
	target := pm.config.Targets[0]
	pm.confirmations[AlertKey{target.TargetAddr, "slow"}] = stale
	pm.applyProbeLocked(target, LatencyPoint{Timestamp: time.Now(), Success: true, PacketLoss: 75, LatencyMs: 10})
	if calls != 1 || len(pm.targetStats[target.TargetAddr].RecentEvents) != 1 {
		t.Errorf("obsolete latency confirmation created alerts during delivery, calls=%d", calls)
	}
}

func TestPauseBreaksIncompleteStreaks(t *testing.T) {
	for _, suffix := range []string{"", "-all"} {
		t.Run("pause"+suffix, func(t *testing.T) {
			cfg := Config{HTTPEnabled: true, HighLatencyConsecutiveCount: 3, PacketLossConsecutiveCount: 3, RecoveryConfirmationCount: 2}
			pm := testMonitor(t, cfg, nil)
			a, b := pm.config.Targets[0], pm.config.Targets[1]
			bad := LatencyPoint{Timestamp: time.Now(), Success: true, PacketLoss: 75, LatencyMs: 410}
			good := LatencyPoint{Timestamp: time.Now(), Success: true, LatencyMs: 10}
			pm.mu.Lock()
			pm.applyProbeLocked(a, bad)
			pm.applyProbeLocked(a, bad)
			pm.downTargets[b.TargetAddr] = true
			pm.downSince[b.TargetAddr] = time.Now().Add(-time.Hour)
			pm.applyProbeLocked(b, good)
			pm.mu.Unlock()
			for _, action := range []string{"disable", "enable"} {
				for _, target := range []Target{a, b} {
					path := "/api/target/" + action + suffix + "?target=" + target.TargetAddr
					w := httptest.NewRecorder()
					pm.httpServer.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
					if w.Code != http.StatusOK {
						t.Fatalf("%s returned %d", action, w.Code)
					}
					if suffix != "" {
						break
					}
				}
			}
			pm.mu.Lock()
			defer pm.mu.Unlock()
			good.Timestamp = good.Timestamp.Add(time.Minute)
			pm.applyProbeLocked(a, bad)
			pm.applyProbeLocked(b, good)
			if pm.slowConsecutiveCount[a.TargetAddr] != 1 || pm.packetLossConsecutiveCount[a.TargetAddr] != 1 ||
				!pm.downTargets[b.TargetAddr] || pm.recoveryConsecutiveCount[b.TargetAddr] != 1 ||
				!pm.recoveryStartedAt[b.TargetAddr].Equal(good.Timestamp) {
				t.Error("a pre-pause observation contributed to a new streak")
			}
		})
	}
}

func TestSnapshotDuringFailedDeliveryRetainsRetry(t *testing.T) {
	cfg := Config{StateFilePath: filepath.Join(t.TempDir(), "state.json")}
	var first *PingMonitor
	first = testMonitor(t, cfg, func(*http.Request) (*http.Response, error) {
		// Freeze the image that a restart would see after a crash in flight.
		if err := first.savePendingState(0); err != nil {
			t.Error(err)
		}
		return nil, fmt.Errorf("temporary outage")
	})
	target := first.config.Targets[0]
	failure := LatencyPoint{Timestamp: time.Now(), PacketLoss: 100}
	first.mu.Lock()
	first.applyProbeLocked(target, failure)
	first.mu.Unlock()
	calls := 0
	restored := testMonitor(t, cfg, func(*http.Request) (*http.Response, error) {
		calls++
		return mailResponse(), nil
	})
	if err := restored.loadState(); err != nil {
		t.Fatal(err)
	}
	restored.mu.Lock()
	defer restored.mu.Unlock()
	restored.applyProbeLocked(target, failure)
	restored.applyProbeLocked(target, failure)
	if calls != 1 || len(restored.pendingDownAlerts) != 0 || len(restored.targetStats[target.TargetAddr].RecentEvents) != 1 {
		t.Errorf("expected exactly one retry without another incident, calls=%d", calls)
	}
}

func TestRestartPreservesQuotaAndLongCooldown(t *testing.T) {
	cfg := Config{StateFilePath: filepath.Join(t.TempDir(), "state.json"), EmailRateLimitPerHour: 2, AlertCooldownMinutes: 120}
	calls := 0
	send := func(*http.Request) (*http.Response, error) {
		calls++
		return mailResponse(), nil
	}
	first := testMonitor(t, cfg, send)
	a, b, c := first.config.Targets[0], first.config.Targets[1], first.config.Targets[2]
	first.mu.Lock()
	first.sendAlertLocked(a, "slow", 410, 0, 0)
	// This delivery has left the rolling hour but is still cooling down.
	earlier := time.Now().Add(-90 * time.Minute)
	first.alertsSent[0].at = earlier
	first.lastAlertTime[AlertKey{a.TargetAddr, "slow"}] = earlier
	first.mu.Unlock()
	if err := first.sendSummaryReport(); err != nil {
		t.Fatal(err)
	}
	first.Stop()
	restored := testMonitor(t, cfg, send)
	if err := restored.loadState(); err != nil {
		t.Fatal(err)
	}
	restored.mu.Lock()
	defer restored.mu.Unlock()
	restored.sendAlertLocked(a, "slow", 410, 0, 0)
	if calls != 2 {
		t.Fatal("restart dropped a cooldown longer than the rolling hour")
	}
	restored.sendAlertLocked(b, "down", 0, 100, 0)
	restored.sendAlertLocked(c, "down", 0, 100, 0)
	if calls != 3 || len(restored.alertsSent) != 2 {
		t.Errorf("expected one slot left after restoring summary delivery, calls=%d", calls)
	}
}

func TestRestartPreservesRetryDeadlineAndClearsAfterSuccess(t *testing.T) {
	cfg := Config{StateFilePath: filepath.Join(t.TempDir(), "state.json")}
	first := testMonitor(t, cfg, nil)
	target := first.config.Targets[0]
	deadline := time.Now().Add(time.Minute)
	first.downTargets[target.TargetAddr] = true
	first.downSince[target.TargetAddr] = time.Now().Add(-time.Hour)
	first.pendingDownAlerts[target.TargetAddr] = &downAlertRetry{next: deadline, delay: 2 * time.Minute}
	first.Stop()

	calls := 0
	restored := testMonitor(t, cfg, func(*http.Request) (*http.Response, error) {
		calls++
		return mailResponse(), nil
	})
	if err := restored.loadState(); err != nil {
		t.Fatal(err)
	}
	retry := restored.pendingDownAlerts[target.TargetAddr]
	if retry == nil || !retry.next.Equal(deadline) || retry.delay != 2*time.Minute {
		t.Fatal("restart lost the delivery backoff")
	}
	restored.mu.Lock()
	restored.applyProbeLocked(target, LatencyPoint{Timestamp: deadline.Add(-time.Second), PacketLoss: 100})
	if calls != 0 {
		t.Error("attempted delivery before the restored deadline")
	}
	restored.applyProbeLocked(target, LatencyPoint{Timestamp: deadline, PacketLoss: 100})
	restored.mu.Unlock()
	if err := restored.savePendingState(0); err != nil {
		t.Fatal(err)
	}
	after := testMonitor(t, cfg, nil)
	if err := after.loadState(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(after.pendingDownAlerts) != 0 || len(after.alertsSent) != 1 {
		t.Fatal("successful delivery left a pending retry or failed to consume quota")
	}
}

func TestSummarySharesGlobalEmailBudget(t *testing.T) {
	for _, first := range []string{"summary", "alert"} {
		t.Run(first, func(t *testing.T) {
			calls := 0
			pm := testMonitor(t, Config{EmailRateLimitPerHour: 1, ReportsDirectory: t.TempDir()}, func(*http.Request) (*http.Response, error) {
				calls++
				return mailResponse(), nil
			})
			sendSummary := func() {
				if err := pm.sendSummaryReport(); err != nil {
					t.Fatal(err)
				}
			}
			if first == "summary" {
				sendSummary()
			}
			pm.mu.Lock()
			pm.handleTargetDown(pm.config.Targets[0], 100, time.Now())
			pm.mu.Unlock()
			if first == "alert" {
				sendSummary()
			}
			if calls != 1 || len(pm.alertsSent) != 1 || len(pm.getAllReports()) != 1 || pm.lastEmailReport == "" {
				t.Fatal("global limit or local report persistence failed")
			}
		})
	}
}
