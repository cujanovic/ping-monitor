package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTargetDNSSettings(t *testing.T) {
	cfg := readTestConfig(t, "")
	if cfg.Targets[0].BypassDNSCache || cfg.Targets[0].DNSServer != "" {
		t.Fatal("omitting DNS options must preserve the system resolver and cache")
	}
	var target Target
	if err := json.Unmarshal([]byte(`{
		"name":"DNS service", "target":"service.test",
		"dns_server":"192.0.2.53:53", "bypass_dns_cache":true
	}`), &target); err != nil {
		t.Fatal(err)
	}
	if !target.BypassDNSCache || target.DNSServer != "192.0.2.53:53" {
		t.Fatalf("DNS options not decoded: %+v", target)
	}
	for _, server := range []string{"", target.DNSServer, "[2001:db8::1]:5353"} {
		for _, bypass := range []bool{false, true} {
			target.DNSServer, target.BypassDNSCache = server, bypass
			cfg.Targets[0] = target
			if err := ValidateConfig(cfg); err != nil {
				t.Errorf("valid DNS settings %+v: %v", target, err)
			}
		}
	}
	for _, server := range []string{
		"192.0.2.1", "dns.example:53", ":53", "127.0.0.1:0", "[::1]:65536", "127.0.0.1:dns",
		"0.0.0.0:53", "[::]:53", "[::ffff:0.0.0.0]:53",
	} {
		cfg.Targets[0].DNSServer = server
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "dns_server") {
			t.Errorf("invalid dns_server %q: %v", server, err)
		}
	}
	cfg.Targets[0] = Target{Name: "IP", TargetAddr: "192.0.2.1", BypassDNSCache: true}
	if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "domain name") {
		t.Errorf("DNS options on a literal IP: %v", err)
	}
}

func TestDNSCacheTTLOverflow(t *testing.T) {
	cfg := readTestConfig(t, `"dns_cache_ttl_minutes":153722868,`)
	if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "dns_cache_ttl_minutes") {
		t.Fatalf("overflowing DNS TTL accepted: %v", err)
	}
}

func readTestConfig(t *testing.T, settings string) Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	raw := `{` + settings + `
		"ping_interval_seconds":30, "http_enabled":true, "state_file_path":"",
		"email":{"api_key":"test","from":"a@example.org","to":"b@example.org"},
		"targets":[{"name":"A","target":"192.0.2.1"}]
	}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestExplicitZerosAndOmittedDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, settings           string
		cooldown, reserve, limit int
	}{
		{"omitted", "", 15, 30, 60},
		{"disabled", `"alert_cooldown_minutes":0, "email_critical_reserve_percent":0, "http_rate_limit_per_minute":0,`, 0, 0, 0},
		{"custom", `"alert_cooldown_minutes":1, "email_critical_reserve_percent":10, "http_rate_limit_per_minute":15,`, 1, 10, 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := readTestConfig(t, tc.settings+`"log_buffer_flush_seconds":0,`)
			if err := ValidateConfig(cfg); err != nil {
				t.Fatal(err)
			}
			pm := testMonitor(t, cfg, nil)
			if pm.config.AlertCooldownMinutes != tc.cooldown || pm.config.EmailCriticalReservePercent != tc.reserve ||
				pm.config.HTTPRateLimitPerMinute != tc.limit || pm.config.LogBufferFlushSeconds != 5 {
				t.Fatalf("unexpected settings after construction: cooldown=%d reserve=%d limit=%d flush=%d",
					pm.config.AlertCooldownMinutes, pm.config.EmailCriticalReservePercent, pm.config.HTTPRateLimitPerMinute, pm.config.LogBufferFlushSeconds)
			}
			if (pm.httpRateLimiter == nil) != (tc.limit == 0) {
				t.Error("HTTP limiter does not match configured limit")
			}
		})
	}
}

func TestValidateRapidConfirmationCounts(t *testing.T) {
	for _, prefix := range []string{"high_latency", "packet_loss"} {
		for _, count := range []int{-1, 0, 1} {
			settings := fmt.Sprintf(`"%s_rapid_confirm_enabled":true, "%s_rapid_confirm_count":%d,`, prefix, prefix, count)
			err := ValidateConfig(readTestConfig(t, settings))
			if count < 1 && (err == nil || !strings.Contains(err.Error(), prefix+"_rapid_confirm_count")) {
				t.Errorf("missing validation error for %s count %d: %v", prefix, count, err)
			}
			if count > 0 && err != nil {
				t.Error(err)
			}
		}
	}
}

func TestStateFileCannotAliasConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(dir, "link")
	hardlink := filepath.Join(dir, "hardlink")
	if err := os.Symlink(path, symlink); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, hardlink); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{path, symlink, hardlink, dir + "/./config.json"} {
		raw := fmt.Sprintf(`{"state_file_path":%q}`, other)
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "state_file_path") {
			t.Errorf("config collision %q not rejected, error %v", other, err)
		}
	}
}
