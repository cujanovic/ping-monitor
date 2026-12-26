package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRestoreCumulativeStatistics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	pm := testMonitor(t, Config{StateFilePath: path}, nil)
	addr := pm.config.Targets[0].TargetAddr
	start := time.Now().Add(-72 * time.Hour)
	data, err := json.Marshal(StateFile{StatsStartTime: start, TargetStats: map[string]*TargetStats{addr: {TotalChecks: 10}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := pm.loadState(); err != nil {
		t.Fatal(err)
	}
	if pm.targetStats[addr].TotalChecks != 10 || !pm.statsStartTime.Equal(start) {
		t.Errorf("cumulative stats lost their original start time %v, got %v", start, pm.statsStartTime)
	}
}

func TestStateIgnoresNullRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	pm := testMonitor(t, Config{StateFilePath: path}, nil)
	data := `{"alert_states":{"192.0.2.1":null},"consecutive_counters":{"192.0.2.1":null},"disabled_targets":{"192.0.2.2":true}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := pm.loadState(); err != nil {
		t.Fatal(err)
	}
	if !pm.disabledTargets["192.0.2.2"] {
		t.Error("lost valid data alongside null records")
	}
}

func TestStateRetriesAfterWriteFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(dir, "state.json")
	pm := testMonitor(t, Config{StateFilePath: path}, nil)
	pm.markStateDirtyLocked()
	if err := pm.savePendingState(time.Minute); err == nil || !pm.lastStateSave.IsZero() {
		t.Fatal("failed write reported as success")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := pm.savePendingState(time.Minute); err != nil || !pm.lastStateSave.IsZero() {
		t.Fatal("retry wasn't throttled")
	}
	if err := pm.savePendingState(0); err != nil || pm.lastStateSave.IsZero() || !pm.stateDirtySince.IsZero() {
		t.Fatalf("save did not retry: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Errorf("unexpected state file mode: %v", info.Mode())
	}
}

func TestShutdownWaitsForFinalState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	pm := testMonitor(t, Config{StateFilePath: path}, nil)
	target := pm.config.Targets[0]
	pm.runBackground(func() {
		<-pm.stopChan
		pm.recordEvent(target, "down", 0, 0, 0)
	})
	done := make(chan struct{})
	go func() {
		pm.Stop()
		close(done)
	}()
	pm.Stop()
	<-done
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state StateFile
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Events[target.TargetAddr]) != 1 {
		t.Error("shutdown snapshot missed a pending incident")
	}
	pm.runBackground(func() { t.Error("accepted a task after shutdown") })
}

func TestStopBeforeStateRestorePreservesSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	const saved = `{"target_stats":{"192.0.2.1":{"TotalChecks":72}},"disabled_targets":{"192.0.2.2":true}}`
	if err := os.WriteFile(path, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report_previous.txt"), []byte("prior report"), 0600); err != nil {
		t.Fatal(err)
	}
	pm := testMonitor(t, Config{StateFilePath: path, ReportsDirectory: dir}, nil)
	// Startup must acquire this lock before it can restore state.
	pm.lastEmailReportMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pm.Start()
	}()
	pm.Stop()
	pm.lastEmailReportMu.Unlock()
	<-done
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != saved {
		t.Error("shutdown overwrote the previous snapshot before startup restored it")
	}
}

func TestPendingWriteWaitsForInitialRestore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"disabled_targets":{"192.0.2.1":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	pm := testMonitor(t, Config{StateFilePath: path}, nil)
	pm.markStateDirtyLocked()
	if err := pm.savePendingState(0); err == nil || pm.stateDirtySince.IsZero() {
		t.Fatal("allowed an early pending write to displace an unread snapshot")
	}
	if err := pm.loadState(); err != nil {
		t.Fatal(err)
	}
	if !pm.disabledTargets["192.0.2.1"] {
		t.Fatal("lost the original disabled target before state restoration")
	}
	if err := pm.savePendingState(0); err != nil || !pm.stateDirtySince.IsZero() {
		t.Fatalf("write still blocked after successful restoration: %v", err)
	}
}

func TestRestartPreservesConfirmedOutageAndPendingDelivery(t *testing.T) {
	cfg := Config{StateFilePath: filepath.Join(t.TempDir(), "state.json")}
	pm := testMonitor(t, cfg, nil)
	addr := pm.config.Targets[0].TargetAddr
	start := time.Now().Add(-time.Hour)
	pm.downTargets[addr] = true
	pm.downSince[addr] = start
	pm.pendingDownAlerts[addr] = &downAlertRetry{}
	pm.recoveryConsecutiveCount[addr] = 1
	pm.recoveryStartedAt[addr] = time.Now()
	pm.markStateDirtyLocked()
	if err := pm.savePendingState(0); err != nil {
		t.Fatal(err)
	}

	// A later failed ping may have reset this streak before a crash.
	restored := testMonitor(t, cfg, nil)
	if err := restored.loadState(); err != nil {
		t.Fatal(err)
	}
	if !restored.downTargets[addr] || !restored.downSince[addr].Equal(start) || restored.pendingDownAlerts[addr] == nil {
		t.Error("lost the confirmed outage, original start time or pending notification")
	}
	if restored.recoveryConsecutiveCount[addr] != 0 || !restored.recoveryStartedAt[addr].IsZero() {
		t.Error("reused a partial recovery from the previous process")
	}
}

func TestLegacyStateSkipsUnconfirmedStreaks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := `{
		"alert_states":{"192.0.2.1":{"is_down":true}},
		"consecutive_counters":{
			"192.0.2.1":{"recovery_count":1,"recovery_started_at":"2026-01-01T10:30:00Z"},
			"192.0.2.2":{"slow_count":2,"packet_loss_count":2}
		}
	}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	pm := testMonitor(t, Config{StateFilePath: path}, nil)
	if err := pm.loadState(); err != nil {
		t.Fatal(err)
	}
	if !pm.downTargets["192.0.2.1"] || len(pm.pendingDownAlerts) != 0 {
		t.Error("legacy outage lost or incorrectly marked for another notification")
	}
	if len(pm.recoveryConsecutiveCount)+len(pm.recoveryStartedAt)+len(pm.slowConsecutiveCount)+len(pm.packetLossConsecutiveCount) != 0 {
		t.Error("restored a stale confirmation streak from the previous process")
	}
}
