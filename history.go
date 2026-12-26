package main

import (
	"sort"
	"time"
)

const (
	graphWindow      = 49 * 24 * time.Hour
	savedGraphWindow = 7 * 24 * time.Hour

	// 12 MiB of point data on 64-bit systems, shared by all targets. Leave
	// room for Go slice growth, HTTP encoding, state saves and the monitor.
	graphPointBudget = 256 * 1024
)

func (c Config) historyLimit() int {
	return graphPointBudget / max(1, len(c.Targets))
}

func pointsSince(points []LatencyPoint, cutoff time.Time) []LatencyPoint {
	if len(points) == 0 || !points[0].Timestamp.Before(cutoff) {
		return points
	}
	start := sort.Search(len(points), func(i int) bool {
		return !points[i].Timestamp.Before(cutoff)
	})
	return points[start:]
}

// Published points remain immutable. HTTP and state writers may still be
// reading the old slice after releasing the monitor lock.
func appendHistory(points []LatencyPoint, point LatencyPoint, limit int) []LatencyPoint {
	points = pointsSince(points, point.Timestamp.Add(-graphWindow))
	if len(points) < limit {
		return append(points, point)
	}

	// Keep the newest half at full resolution. Use one real observation per
	// fixed time bucket for older history, leaving a quarter for new probes.
	// Fixed boundaries keep repeated compactions from erasing old samples.
	denseStart := len(points) - limit/2
	bucketWidth := int64(graphWindow) / int64(limit/4)
	kept := make([]LatencyPoint, 0, limit)
	var previous int64
	for _, p := range points[:denseStart] {
		bucket := p.Timestamp.UnixNano() / bucketWidth
		if len(kept) == 0 || bucket != previous {
			kept = append(kept, p)
			previous = bucket
		}
	}
	kept = append(kept, points[denseStart:]...)
	return append(kept, point)
}
