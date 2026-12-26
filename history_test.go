package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHistoryCompactionKeepsTimeRangeAndRecentDetails(t *testing.T) {
	const limit = 512
	now := time.Now().UTC()
	start := now.Add(-graphWindow)
	var points []LatencyPoint
	// Simulate seven weeks of normal samples followed by many rapid checks.
	for at := start; at.Before(now.Add(-time.Hour)); at = at.Add(30 * time.Second) {
		points = appendHistory(points, LatencyPoint{Timestamp: at, Success: true}, limit)
	}
	for i := 3600; i >= 0; i-- {
		points = appendHistory(points, LatencyPoint{Timestamp: now.Add(-time.Duration(i) * time.Second), PacketLoss: 100}, limit)
	}
	if len(points) > limit || !points[0].Timestamp.Equal(start) {
		t.Fatalf("retention lost old history or exceeded budget: %d points since %v", len(points), points[0].Timestamp)
	}
	for i := 0; i < limit/2; i++ {
		p := points[len(points)-1-i]
		if !p.Timestamp.Equal(now.Add(-time.Duration(i)*time.Second)) || p.PacketLoss != 100 {
			t.Fatalf("recent measurement %d missing: %+v", i, p)
		}
	}
	for i := 1; i < len(points); i++ {
		if !points[i].Timestamp.After(points[i-1].Timestamp) {
			t.Fatal("compaction broke chronological order")
		}
	}
	old := append([]LatencyPoint(nil), points...)
	snapshot := points
	for i := 1; i <= limit; i++ {
		points = appendHistory(points, LatencyPoint{Timestamp: now.Add(time.Duration(i) * time.Second)}, limit)
	}
	if !points[0].Timestamp.After(start) {
		t.Fatal("expired history retained")
	}
	for i, p := range snapshot {
		if p != old[i] {
			t.Fatal("history changed under a snapshot reader")
		}
	}
}

func TestLargeLegacyHistoryIsBoundedOnRestore(t *testing.T) {
	cfg := Config{Targets: make([]Target, 1000)}
	cfg.Targets[0] = Target{Name: "first", TargetAddr: "a"}
	now := time.Now().UTC()
	points := []LatencyPoint{{Timestamp: now.Add(-8 * 24 * time.Hour)}}
	for i := 20000; i > 0; i-- {
		points = append(points, LatencyPoint{Timestamp: now.Add(-time.Duration(i) * time.Second), LatencyMs: float64(i), Success: true})
	}
	data, err := json.Marshal(StateFile{LatencyHistory: map[string][]LatencyPoint{"a": points, "removed": points[:5], "null": nil}})
	if err != nil {
		t.Fatal(err)
	}
	state, err := decodeState(bytes.NewReader(data), cfg)
	if err != nil {
		t.Fatal(err)
	}
	kept := state.LatencyHistory["a"]
	if len(state.LatencyHistory) != 1 || len(kept) == 0 || len(kept)*len(cfg.Targets) > graphPointBudget ||
		!kept[0].Timestamp.Equal(points[1].Timestamp) || kept[len(kept)-1].LatencyMs != 1 {
		t.Fatalf("wrong retained history: %d targets, %d points", len(state.LatencyHistory), len(kept))
	}
}

func TestHistoryStateAndAPIWindows(t *testing.T) {
	cfg := Config{StateFilePath: filepath.Join(t.TempDir(), "state.json")}
	pm := testMonitor(t, cfg, nil)
	now := time.Now()
	addr := pm.config.Targets[0].TargetAddr
	pm.latencyHistory[addr] = []LatencyPoint{
		{Timestamp: now.Add(-8 * 24 * time.Hour), LatencyMs: 11},
		{Timestamp: now.Add(-2 * time.Hour), LatencyMs: 12},
		{Timestamp: now, LatencyMs: 13},
	}
	w := httptest.NewRecorder()
	pm.handleAPILatencyHistory(w, httptest.NewRequest("GET", "/api/latency-history?hours=1", nil))
	var resp struct {
		Targets []struct{ Points []LatencyPoint }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Targets) != 3 || len(resp.Targets[0].Points) != 1 || resp.Targets[0].Points[0].LatencyMs != 13 ||
		resp.Targets[1].Points == nil {
		t.Fatalf("incorrect API history: %s", w.Body)
	}
	pm.Stop()
	b := testMonitor(t, cfg, nil)
	if err := b.loadState(); err != nil {
		t.Fatal(err)
	}
	if got := b.latencyHistory[addr]; len(got) != 2 || got[0].LatencyMs != 12 {
		t.Fatalf("incorrect persisted history: %+v", got)
	}
}

func TestStateDoesNotReplaceOtherData(t *testing.T) {
	for _, raw := range []string{`{"targets":[],"events":{}}`, `{"arbitrary":"content"}`, `null`, `{"events":{}`, `{"target_stats":{}} {}`, `{"latency_history":{"a":"bad"}}`} {
		path := filepath.Join(t.TempDir(), "other.json")
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		pm := testMonitor(t, Config{StateFilePath: path}, nil)
		if err := pm.loadState(); err == nil {
			t.Errorf("accepted unrelated or malformed file %s", raw)
		}
		w := httptest.NewRecorder()
		pm.handleStatus(w, httptest.NewRequest("GET", "/status", nil))
		if !strings.Contains(w.Body.String(), `"state_file_health": "error"`) {
			t.Errorf("read failure not reported: %s", w.Body)
		}
		pm.Stop()
		after, err := os.ReadFile(path)
		if err != nil || string(after) != raw {
			t.Errorf("overwrote %s: %v", raw, err)
		}
	}
}
