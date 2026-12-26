package main

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestScheduledSamplesDuringSlowRapidProbes(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		interval, duration, horizon time.Duration
	}{
		{"slow", 5 * time.Second, 3 * time.Second, time.Minute},
		{"longTimeout", 30 * time.Second, 15 * time.Second, time.Hour},
		{"extraChecks", 30 * time.Second, 4 * time.Second, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stop := make(chan struct{})
				start := time.Now()
				var scheduled, extra int
				go func() {
					time.Sleep(tc.horizon - time.Millisecond)
					close(stop)
				}()
				runProbeSchedule(stop, tc.interval, time.Second, func(due bool) bool {
					if due {
						if at := time.Since(start); at != time.Duration(scheduled)*tc.interval {
							t.Fatalf("sample %d started at %v", scheduled, at)
						}
						scheduled++
					} else {
						extra++
					}
					time.Sleep(tc.duration)
					return true
				})
				if scheduled != int(tc.horizon/tc.interval) {
					t.Errorf("sample count %d", scheduled)
				}
				if tc.duration*2+time.Second < tc.interval && extra == 0 {
					t.Error("missing rapid checks")
				}
			})
		})
	}
}

func TestLateProbeDoesNotShiftSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		stop := make(chan struct{})
		var samples []time.Duration
		runProbeSchedule(stop, 10*time.Second, time.Second, func(due bool) bool {
			if due {
				samples = append(samples, time.Since(start))
				if len(samples) == 3 {
					close(stop)
				}
				time.Sleep(time.Second)
			} else {
				time.Sleep(10 * time.Second)
			}
			return len(samples) == 1
		})
		if len(samples) != 3 || samples[1] != 12*time.Second || samples[2] != 20*time.Second {
			t.Errorf("delayed check shifted schedule: %v", samples)
		}
	})
}
