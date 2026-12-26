package main

import (
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// Decode the large graph arrays incrementally. Older snapshots can contain
// millions of points, including data for targets no longer configured.
func decodeState(r io.Reader, cfg Config) (StateFile, error) {
	var state StateFile
	decoder := json.NewDecoder(r)
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return state, fmt.Errorf("expected a state object")
	}
	fields := map[string]any{
		"last_saved":       &state.LastSaved,
		"events":           &state.Events,
		"target_stats":     &state.TargetStats,
		"stats_start_time": &state.StatsStartTime,
		"alert_states":     &state.AlertStates,
		"disabled_targets": &state.DisabledTargets,
		"deliveries":       &state.Deliveries,
	}
	recognized := false
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return state, err
		}
		switch key {
		case "targets", "email", "state_file_path":
			return state, fmt.Errorf("found configuration field %q in state file", key)
		case "latency_history":
			state.LatencyHistory, err = decodeHistory(decoder, cfg)
			recognized = true
		default:
			dest, known := fields[key.(string)]
			if known {
				recognized = true
			} else {
				// Ignore fields such as the legacy consecutive counters.
				dest = new(json.RawMessage)
			}
			err = decoder.Decode(dest)
		}
		if err != nil {
			return state, fmt.Errorf("invalid %s: %w", key, err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return state, err
	}
	if !recognized {
		return state, fmt.Errorf("unrecognized state file")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return state, fmt.Errorf("unexpected trailing data in state file")
	}
	return state, nil
}

func decodeHistory(d *json.Decoder, cfg Config) (map[string][]LatencyPoint, error) {
	open, err := d.Token()
	if err != nil || open == nil {
		return nil, err
	}
	if open != json.Delim('{') {
		return nil, fmt.Errorf("expected a map of target histories")
	}
	enabled := make(map[string]bool, len(cfg.Targets))
	for _, target := range cfg.Targets {
		enabled[target.TargetAddr] = true
	}
	history := make(map[string][]LatencyPoint)
	cutoff := time.Now().Add(-savedGraphWindow)
	limit := cfg.historyLimit()
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, err
		}
		addr := key.(string)
		open, err := d.Token()
		if err != nil {
			return nil, err
		}
		if open == nil {
			continue
		}
		if open != json.Delim('[') {
			return nil, fmt.Errorf("expected an array for %s", addr)
		}
		var points []LatencyPoint
		for d.More() {
			var p LatencyPoint
			if err := d.Decode(&p); err != nil {
				return nil, err
			}
			if enabled[addr] && !p.Timestamp.Before(cutoff) {
				points = appendHistory(points, p, limit)
			}
		}
		if _, err := d.Token(); err != nil {
			return nil, err
		}
		if len(points) > 0 {
			history[addr] = points
		}
	}
	_, err = d.Token()
	return history, err
}
