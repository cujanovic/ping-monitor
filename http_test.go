package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDashboardAveragesOnlyMeasuredTargets(t *testing.T) {
	pm := testMonitor(t, Config{}, nil)
	pm.recordPingResult(pm.config.Targets[0], true, 0, 12, true)
	for path, handler := range map[string]http.HandlerFunc{"/": pm.handleRoot, "/report_now": pm.handleReportNow, "/report_all": pm.handleReportAll} {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "Template error") || !strings.Contains(w.Body.String(), ">100.00%</span>") || strings.Contains(w.Body.String(), ">33.33%</span>") {
			t.Errorf("%s failed to show 100%% average uptime for one measured target", path)
		}
	}
}

func TestDisabledTargetStatus(t *testing.T) {
	pm := testMonitor(t, Config{}, nil)
	addr := pm.config.Targets[0].TargetAddr
	for _, target := range pm.config.Targets[1:] {
		pm.recordPingResult(target, true, 0, 10, true)
	}
	pm.downTargets[addr] = true
	pm.disabledTargets[addr] = true
	w := httptest.NewRecorder()
	pm.handleStatus(w, httptest.NewRequest(http.MethodGet, "/status?details=true", nil))
	var response StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || response.Targets.Healthy != 2 || response.Targets.Down != 0 || len(response.Targets.Details) != 3 || response.Targets.Details[0].Status != "disabled" {
		t.Errorf("disabled target affected monitor health: %+v", response)
	}
}

func TestDashboardAndReportsMatchLiveTargetStatus(t *testing.T) {
	pm := testMonitor(t, Config{HTTPEnabled: true}, nil)
	for _, other := range pm.config.Targets[1:] {
		pm.recordPingResult(other, true, 0, 10, true)
	}
	target := pm.config.Targets[0]
	pm.recordPingResult(target, true, 66, 300, true)
	pm.recordEvent(target, "high_latency", 300, 200, 0)
	pm.downTargets[target.TargetAddr] = true
	pm.slowTargets[target.TargetAddr] = true
	pm.packetLossTargets[target.TargetAddr] = true
	pm.disabledTargets[target.TargetAddr] = true
	for _, path := range []string{"/", "/report_now", "/report_all"} {
		w := httptest.NewRecorder()
		pm.httpServer.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		body := w.Body.String()
		if w.Code != http.StatusOK || strings.Contains(body, "Template error") {
			t.Fatalf("%s failed to render", path)
		}
		if path != "/" {
			for _, text := range []string{
				`Targets Down:</strong> <span class="status-good">0</span>`,
				`Targets with High Latency:</strong> <span class="status-good">0</span>`,
				`Targets with Packet Loss:</strong> <span class="status-good">0</span>`,
				"Total Targets Monitored:</strong> 2", "Disabled Targets:</strong> 1",
			} {
				if !strings.Contains(body, text) {
					t.Errorf("%s missing %q", path, text)
				}
			}
		}
		if path != "/report_all" {
			if !strings.Contains(body, ">DISABLED</span>") || strings.Contains(body, ">DOWN</span>") ||
				strings.Contains(body, ">HIGH LATENCY</span>") || strings.Contains(body, ">PACKET LOSS</span>") ||
				strings.Count(body, ">OK</span>") != 2 {
				t.Errorf("%s showed an incorrect live badge", path)
			}
		}
		if !strings.Contains(body, "2 threshold violations") || strings.Contains(body, "2 failed checks") {
			t.Errorf("%s lost or mislabeled past violations", path)
		}
		if !strings.Contains(body, "Monitoring paused") || strings.Contains(body, "⚠ Ongoing") {
			t.Errorf("%s presented a paused target as a live incident", path)
		}
	}
	delete(pm.disabledTargets, target.TargetAddr)
	if live := pm.dashboard().Current; live.Down != 1 || live.Slow != 0 || live.PacketLoss != 0 {
		t.Errorf("down should take precedence over older degraded states: %+v", live)
	}
	delete(pm.downTargets, target.TargetAddr)
	if live := pm.dashboard().Current; live.Slow != 1 || live.PacketLoss != 1 || live.Issues != 1 {
		t.Errorf("two active conditions should affect one target: %+v", live)
	}
}

func TestPublicHealthOmitsProtectedDetails(t *testing.T) {
	pm := testMonitor(t, Config{AuthEnabled: true}, nil)
	pm.recordPingResult(pm.config.Targets[0], true, 0, 10, true)
	r := httptest.NewRequest(http.MethodGet, "/status?details=true", nil)
	w := httptest.NewRecorder()
	pm.handleStatus(w, r)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "192.0.2.1") {
		t.Error("public health check exposed the target list or failed")
	}
	token, err := pm.sessionManager.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	r.AddCookie(&http.Cookie{Name: "ping_monitor_session", Value: token})
	w = httptest.NewRecorder()
	pm.handleStatus(w, r)
	if !strings.Contains(w.Body.String(), "192.0.2.1") {
		t.Error("authenticated status missing target details")
	}
}

func TestLoginAttemptsExpireAndIncludePending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sm := NewSessionManager(&Config{MaxLoginAttempts: 3, LockoutDurationMinutes: 1})
		defer sm.Stop()
		const ip = "192.0.2.1"
		for range 3 {
			if !sm.beginLogin(ip) {
				t.Fatal("request denied early")
			}
		}
		if sm.beginLogin(ip) {
			t.Fatal("allowed more pending checks than the limit")
		}
		for range 3 {
			sm.finishLogin(ip, false)
		}
		if sm.beginLogin(ip) {
			t.Fatal("lockout missing")
		}
		time.Sleep(time.Minute)
		if !sm.beginLogin(ip) {
			t.Fatal("lockout did not expire")
		}
		sm.finishLogin(ip, false)
		if !sm.beginLogin(ip) {
			t.Fatal("old failures immediately caused another lockout")
		}
		sm.finishLogin(ip, false)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		sm.mu.RLock()
		defer sm.mu.RUnlock()
		if len(sm.loginAttempts) != 0 {
			t.Error("expired failure history retained")
		}
	})
}

func TestRequestBodyLimits(t *testing.T) {
	pm := testMonitor(t, Config{HTTPEnabled: true}, nil)
	for _, path := range []string{"/api/target/disable", "/api/target/enable", "/login"} {
		for _, kind := range []string{"application/x-www-form-urlencoded", "multipart/form-data; boundary=example", "application/json"} {
			if path == "/login" && kind == "application/json" {
				continue
			}
			payload := strings.Repeat("x", maxFormBytes+1)
			switch kind {
			case "application/json":
				payload = `{"target":"192.0.2.1","padding":"` + payload + `"}`
			case "application/x-www-form-urlencoded":
				payload = "target=192.0.2.1&padding=" + payload
			default:
				payload = "--example\r\nContent-Disposition: form-data; name=\"target\"\r\n\r\n" + payload + "\r\n--example--\r\n"
			}
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
			r.ContentLength = -1
			r.Header.Set("Content-Type", kind)
			w := httptest.NewRecorder()
			pm.httpServer.Handler.ServeHTTP(w, r)
			if w.Code != http.StatusRequestEntityTooLarge {
				t.Errorf("%s %s returned %d for oversized body", path, kind, w.Code)
			}
		}
	}
	if len(pm.disabledTargets) != 0 || len(pm.sessionManager.loginAttempts) != 0 {
		t.Error("oversized request changed state")
	}
}

func TestTargetControls(t *testing.T) {
	pm := testMonitor(t, Config{HTTPEnabled: true}, nil)
	for _, tc := range []struct {
		action, kind, body string
		disabled           bool
	}{
		{"disable", "application/json", `{"target":"192.0.2.1"}`, true},
		{"enable", "application/x-www-form-urlencoded", "target=192.0.2.1", false},
		{"disable", "multipart/form-data; boundary=example", "--example\r\nContent-Disposition: form-data; name=\"target\"\r\n\r\n192.0.2.1\r\n--example--\r\n", true},
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/target/"+tc.action, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", tc.kind)
		w := httptest.NewRecorder()
		pm.httpServer.Handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK || pm.disabledTargets["192.0.2.1"] != tc.disabled || pm.stateDirtySince.IsZero() {
			t.Errorf("%s %s failed: %s", tc.action, tc.kind, w.Body.String())
		}
	}
}

func TestIdleStateFileHealth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	pm := testMonitor(t, Config{StateFilePath: path}, nil)
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	pm.handleStatus(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	var health StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health.StateFileHealth != "ok" {
		t.Errorf("clean event-driven snapshot reported as %s", health.StateFileHealth)
	}
}

func TestPendingHealthAndMeasuredZeroUptime(t *testing.T) {
	pm := testMonitor(t, Config{HTTPEnabled: true}, nil)
	request := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		pm.httpServer.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	health := func(wantCode int, wantStatus string) StatusTargets {
		t.Helper()
		w := request("/status?details=true")
		var result StatusResponse
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if w.Code != wantCode || result.Status != wantStatus || len(result.Targets.Details) != 3 {
			t.Fatalf("HTTP %d, response %+v", w.Code, result)
		}
		return result.Targets
	}
	counts := health(http.StatusServiceUnavailable, "pending")
	if counts.Pending != 3 || counts.Healthy != 0 || counts.Details[0].Status != "pending" || counts.Details[0].UptimePercent != nil {
		t.Fatalf("unprobed targets should be pending with no uptime: %+v", counts)
	}
	for _, path := range []string{"/", "/report_now", "/report_all"} {
		body := request(path).Body.String()
		if strings.Contains(body, ">OK</span>") || strings.Contains(body, "All Clear") || !strings.Contains(body, "Awaiting checks") {
			t.Errorf("%s unexpectedly reports measurements", path)
		}
		if path != "/report_all" && strings.Count(body, ">PENDING</span>") != 3 {
			t.Errorf("%s missing pending target badges", path)
		}
		if path != "/" && !strings.Contains(body, "Awaiting Initial Checks</strong> 3") {
			t.Errorf("%s missing pending target count", path)
		}
	}

	pm.recordPingResult(pm.config.Targets[0], true, 0, 0, true)
	counts = health(http.StatusOK, "pending")
	if counts.Healthy != 1 || counts.Pending != 2 || counts.Details[0].UptimePercent == nil || *counts.Details[0].UptimePercent != 100 {
		t.Errorf("unexpected partial readiness: %+v", counts)
	}
	for _, action := range []string{"disable", "enable"} {
		r := httptest.NewRequest(http.MethodPost, "/api/target/"+action+"?target=192.0.2.1", nil)
		w := httptest.NewRecorder()
		pm.httpServer.Handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %s", action, w.Body)
		}
	}
	counts = health(http.StatusServiceUnavailable, "pending")
	if counts.Pending != 3 || counts.Details[0].UptimePercent == nil || *counts.Details[0].UptimePercent != 100 {
		t.Errorf("resume should preserve totals but wait for a fresh check: %+v", counts)
	}
	pm.recordPingResult(pm.config.Targets[0], true, 0, 0, true)
	target := pm.config.Targets[1]
	pm.recordPingResult(target, false, 100, 0, true)
	pm.downTargets[target.TargetAddr] = true
	counts = health(http.StatusServiceUnavailable, "unhealthy")
	if counts.Pending != 1 || counts.Down != 1 || counts.Details[1].UptimePercent == nil || *counts.Details[1].UptimePercent != 0 {
		t.Errorf("first failed probe should report measured 0%%: %+v", counts)
	}
	for _, target := range pm.config.Targets {
		pm.disabledTargets[target.TargetAddr] = true
	}
	counts = health(http.StatusOK, "healthy")
	if counts.Pending != 0 || counts.Healthy != 0 || counts.Disabled != 3 {
		t.Errorf("disabled targets affect health: %+v", counts)
	}
}

func TestSummaryScheduleAndDeliveryStatus(t *testing.T) {
	render := func(pm *PingMonitor, path string) string {
		t.Helper()
		w := httptest.NewRecorder()
		pm.httpServer.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "Template error") {
			t.Fatalf("%s failed to render", path)
		}
		return w.Body.String()
	}
	pm := testMonitor(t, Config{HTTPEnabled: true}, nil)
	for _, path := range []string{"/", "/report_all"} {
		body := render(pm, path)
		if strings.Contains(body, "Daily at") || !strings.Contains(body, "Disabled") {
			t.Errorf("%s should show a disabled schedule", path)
		}
	}
	cfg := Config{HTTPEnabled: true, SummaryReportEnabled: true, ReportsDirectory: t.TempDir(), EmailRateLimitPerHour: 1, ReportTimeOffsetHours: -4}
	sends := 0
	pm = testMonitor(t, cfg, func(*http.Request) (*http.Response, error) {
		sends++
		return mailResponse(), nil
	})
	if !strings.Contains(render(pm, "/"), "Daily at 09:00 (UTC-4)") {
		t.Error("active schedule missing its configured UTC offset")
	}
	for _, status := range []string{"Sent", "Skipped due to email rate limit"} {
		if err := pm.sendSummaryReport(); err != nil {
			t.Fatal(err)
		}
		body := render(pm, "/report_all")
		if !strings.Contains(body, "Latest Generated Summary") || !strings.Contains(body, "Email Delivery</strong> "+status) {
			t.Errorf("generated summary missing %q status", status)
		}
	}
	if sends != 1 {
		t.Errorf("got %d summary sends, want 1", sends)
	}
	resumed := testMonitor(t, cfg, func(*http.Request) (*http.Response, error) {
		r := mailResponse()
		r.StatusCode = http.StatusBadRequest
		return r, nil
	})
	resumed.loadLatestReport()
	if !strings.Contains(render(resumed, "/report_all"), "Unknown after restart") {
		t.Error("loaded report should have unknown delivery status")
	}
	if err := resumed.sendSummaryReport(); err == nil || !strings.Contains(render(resumed, "/report_all"), "Email Delivery</strong> Failed") {
		t.Error("failed delivery was not shown")
	}
}
