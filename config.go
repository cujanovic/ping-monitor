package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config represents the configuration structure
type Config struct {
	defaultsApplied bool // File settings, including explicit zeros, override defaults.
	PingIntervalSeconds              int      `json:"ping_interval_seconds"`
	PingCount                        int      `json:"ping_count"`
	PingTimeThresholdMs                      int      `json:"ping_time_threshold_ms"`
	PacketLossThresholdPercent               int      `json:"packet_loss_threshold_percent"`
	HighLatencyConsecutiveCount              int      `json:"high_latency_consecutive_count"`
	PacketLossConsecutiveCount               int      `json:"packet_loss_consecutive_count"`
	HighLatencyRapidConfirmEnabled           bool     `json:"high_latency_rapid_confirm_enabled"`
	HighLatencyRapidConfirmDelaySeconds      int      `json:"high_latency_rapid_confirm_delay_seconds"`
	HighLatencyRapidConfirmCount             int      `json:"high_latency_rapid_confirm_count"`
	HighLatencyRapidConfirmIntervalSeconds   int      `json:"high_latency_rapid_confirm_interval_seconds"`
	PacketLossRapidConfirmEnabled            bool     `json:"packet_loss_rapid_confirm_enabled"`
	PacketLossRapidConfirmDelaySeconds       int      `json:"packet_loss_rapid_confirm_delay_seconds"`
	PacketLossRapidConfirmCount              int      `json:"packet_loss_rapid_confirm_count"`
	PacketLossRapidConfirmIntervalSeconds    int      `json:"packet_loss_rapid_confirm_interval_seconds"`
	AlertStatePingIntervalSeconds            int      `json:"alert_state_ping_interval_seconds"`
	RecoveryConfirmationCount                int      `json:"recovery_confirmation_count"`
	AlertCooldownMinutes                     int      `json:"alert_cooldown_minutes"`
	EmailRateLimitPerHour                     int      `json:"email_rate_limit_per_hour"`
	EmailRateLimitPerTargetPerHour            int      `json:"email_rate_limit_per_target_per_hour"` // Per-target limit (0 = disabled)
	EmailCriticalReservePercent               int      `json:"email_critical_reserve_percent"`         // Reserve % for critical alerts (down/up)
	EmailPerAlertTypeLimits                   map[string]int `json:"email_per_alert_type_limits"`    // Per-alert-type limits (e.g. {"down": 20, "slow": 30})
	MaxConcurrentPings         int      `json:"max_concurrent_pings"`
	DefaultTimeoutSeconds      int      `json:"default_timeout_seconds"`
	ReportTimeOffsetHours      int      `json:"report_time_offset_hours"`
	SummaryReportEnabled       bool     `json:"summary_report_enabled"`
	SummaryReportSchedule      string   `json:"summary_report_schedule"`
	SummaryReportTime          string   `json:"summary_report_time"`
	HTTPEnabled                bool     `json:"http_enabled"`
	HTTPListen                 string   `json:"http_listen"`
	HTTPLogLines               int      `json:"http_log_lines"`
	HTTPRateLimitPerMinute     int      `json:"http_rate_limit_per_minute"`
	ReportsDirectory           string   `json:"reports_directory"`
	ReportsKeepCount           int      `json:"reports_keep_count"`
	LogBufferFlushSeconds      int      `json:"log_buffer_flush_seconds"`
	RecentIncidentsHours       int      `json:"recent_incidents_hours"`
	RecentEventsBufferSize     int      `json:"recent_events_buffer_size"`
	StateFilePath              string   `json:"state_file_path"`
	StateSaveIntervalSeconds   int      `json:"state_save_throttle_seconds"` // Throttle between saves (event-driven)
	DNSCacheTTLMinutes         int      `json:"dns_cache_ttl_minutes"`
	StaggerWindowSeconds       int      `json:"stagger_window_seconds"`
	UseRawSockets              bool     `json:"use_raw_sockets"`
	AuthEnabled                bool     `json:"auth_enabled"`
	PasswordHash               string   `json:"password_hash"`
	Argon2Memory               uint32   `json:"argon2_memory"`
	Argon2Time                 uint32   `json:"argon2_time"`
	Argon2Threads              uint8    `json:"argon2_threads"`
	SessionTimeoutMinutes      int      `json:"session_timeout_minutes"`
	MaxLoginAttempts           int      `json:"max_login_attempts"`
	LockoutDurationMinutes     int      `json:"lockout_duration_minutes"`
	Email                      Email    `json:"email"`
	Targets                    []Target `json:"targets"`
}

type Email struct {
	APIKey string `json:"api_key"`
	From   string `json:"from"`
	To     string `json:"to"`
}

type Target struct {
	Name                       string `json:"name"`
	TargetAddr                 string `json:"target"`
	BypassDNSCache             bool   `json:"bypass_dns_cache,omitempty"`
	DNSServer                  string `json:"dns_server,omitempty"`
	PingThresholdMs            int    `json:"ping_time_threshold_ms,omitempty"`
	PacketLossThresholdPercent int    `json:"packet_loss_threshold_percent,omitempty"`
	TimeoutSeconds             int    `json:"timeout_seconds,omitempty"`
}

// applyDefaults is shared by file loading and programmatic construction.
func (c *Config) applyDefaults() {
	if c.defaultsApplied {
		return
	}
	c.defaultsApplied = true
	c.PingCount = cmp.Or(c.PingCount, 3)
	c.HighLatencyRapidConfirmCount = cmp.Or(c.HighLatencyRapidConfirmCount, 2)
	c.PacketLossRapidConfirmCount = cmp.Or(c.PacketLossRapidConfirmCount, 2)
	c.AlertStatePingIntervalSeconds = cmp.Or(c.AlertStatePingIntervalSeconds, 5)
	c.RecoveryConfirmationCount = cmp.Or(c.RecoveryConfirmationCount, 2)
	c.AlertCooldownMinutes = cmp.Or(c.AlertCooldownMinutes, 15)
	c.EmailRateLimitPerHour = cmp.Or(c.EmailRateLimitPerHour, 60)
	c.EmailCriticalReservePercent = cmp.Or(c.EmailCriticalReservePercent, 30)
	c.MaxConcurrentPings = cmp.Or(c.MaxConcurrentPings, 10)
	c.DefaultTimeoutSeconds = cmp.Or(c.DefaultTimeoutSeconds, 10)
	c.SummaryReportSchedule = cmp.Or(c.SummaryReportSchedule, "daily")
	c.HTTPRateLimitPerMinute = cmp.Or(c.HTTPRateLimitPerMinute, 60)
	c.Argon2Memory = cmp.Or(c.Argon2Memory, 65536)
	c.Argon2Time = cmp.Or(c.Argon2Time, 3)
	c.Argon2Threads = cmp.Or(c.Argon2Threads, 4)
	c.SessionTimeoutMinutes = cmp.Or(c.SessionTimeoutMinutes, 60)
	c.MaxLoginAttempts = cmp.Or(c.MaxLoginAttempts, 5)
	c.LockoutDurationMinutes = cmp.Or(c.LockoutDurationMinutes, 15)
	c.normalizeOptionalSettings()
}

// For these settings a zero or empty string explicitly selects the default.
func (c *Config) normalizeOptionalSettings() {
	c.PacketLossThresholdPercent = cmp.Or(c.PacketLossThresholdPercent, 50)
	c.HighLatencyConsecutiveCount = cmp.Or(c.HighLatencyConsecutiveCount, 1)
	c.PacketLossConsecutiveCount = cmp.Or(c.PacketLossConsecutiveCount, 1)
	c.HighLatencyRapidConfirmDelaySeconds = cmp.Or(c.HighLatencyRapidConfirmDelaySeconds, 2)
	c.HighLatencyRapidConfirmIntervalSeconds = cmp.Or(c.HighLatencyRapidConfirmIntervalSeconds, 3)
	c.PacketLossRapidConfirmDelaySeconds = cmp.Or(c.PacketLossRapidConfirmDelaySeconds, 2)
	c.PacketLossRapidConfirmIntervalSeconds = cmp.Or(c.PacketLossRapidConfirmIntervalSeconds, 3)
	c.SummaryReportTime = cmp.Or(c.SummaryReportTime, "09:00")
	c.HTTPListen = cmp.Or(c.HTTPListen, "127.0.0.1:8080")
	c.HTTPLogLines = cmp.Or(c.HTTPLogLines, 20)
	c.ReportsKeepCount = cmp.Or(c.ReportsKeepCount, 10)
	c.LogBufferFlushSeconds = cmp.Or(c.LogBufferFlushSeconds, 5)
	c.RecentIncidentsHours = cmp.Or(c.RecentIncidentsHours, 24)
	c.DNSCacheTTLMinutes = cmp.Or(c.DNSCacheTTLMinutes, 5)
	c.RecentEventsBufferSize = cmp.Or(c.RecentEventsBufferSize, 500)
	c.StateSaveIntervalSeconds = cmp.Or(c.StateSaveIntervalSeconds, 5)
}

// loadConfig loads configuration from a JSON file
func loadConfig(filename string) (Config, error) {
	// Decode over the defaults so validation sees omitted settings and an
	// explicit empty state_file_path still disables persistence.
	config := Config{StateFilePath: "./state.json"}
	config.applyDefaults()

	data, err := os.ReadFile(filename)
	if err != nil {
		return config, fmt.Errorf("failed to read config file: %v", err)
	}

	if err := json.Unmarshal(data, &config); err != nil {
		return config, fmt.Errorf("failed to parse config file: %v", err)
	}
	if config.StateFilePath != "" {
		// Compare actual files as well as paths, including symlinks, hard
		// links, and case aliases on case-insensitive filesystems.
		cfgInfo, err := os.Stat(filename)
		if err != nil {
			return config, fmt.Errorf("checking config path: %w", err)
		}
		stateInfo, err := os.Stat(config.StateFilePath)
		if filepath.Clean(filename) == filepath.Clean(config.StateFilePath) ||
			(err == nil && os.SameFile(cfgInfo, stateInfo)) {
			return config, fmt.Errorf("state_file_path must be different from the configuration file %q", filename)
		}
	}

	config.normalizeOptionalSettings()
	if config.StaggerWindowSeconds == 0 {
		config.StaggerWindowSeconds = min(20, config.PingIntervalSeconds)
	}
	return config, nil
}

// ValidateConfig validates the configuration
func ValidateConfig(config Config) error {
	errors := make([]string, 0)

	// Validate basic settings
	if config.PingIntervalSeconds <= 0 {
		errors = append(errors, "ping_interval_seconds must be greater than 0")
	}
	if config.PingIntervalSeconds < 5 {
		errors = append(errors, "ping_interval_seconds should be at least 5 seconds for reliability")
	}
	if int64(config.PingIntervalSeconds) > math.MaxInt64/int64(time.Second) {
		errors = append(errors, "ping_interval_seconds exceeds the supported duration")
	}
	if config.PingCount < 1 {
		errors = append(errors, "ping_count must be at least 1")
	}
	if config.PingCount > 10 {
		errors = append(errors, "ping_count should not exceed 10 for performance reasons")
	}

	// Validate thresholds
	if config.PingTimeThresholdMs < 0 {
		errors = append(errors, "ping_time_threshold_ms cannot be negative")
	}
	if config.PacketLossThresholdPercent < 0 || config.PacketLossThresholdPercent > 100 {
		errors = append(errors, "packet_loss_threshold_percent must be between 0 and 100")
	}
	if config.HighLatencyRapidConfirmEnabled && config.HighLatencyRapidConfirmCount < 1 {
		errors = append(errors, "high_latency_rapid_confirm_count must be at least 1")
	}
	if config.PacketLossRapidConfirmEnabled && config.PacketLossRapidConfirmCount < 1 {
		errors = append(errors, "packet_loss_rapid_confirm_count must be at least 1")
	}
	if config.HighLatencyConsecutiveCount < 0 || config.PacketLossConsecutiveCount < 0 {
		errors = append(errors, "consecutive check counts cannot be negative")
	}
	if config.HighLatencyRapidConfirmDelaySeconds < 0 || config.HighLatencyRapidConfirmIntervalSeconds < 0 ||
		config.PacketLossRapidConfirmDelaySeconds < 0 || config.PacketLossRapidConfirmIntervalSeconds < 0 {
		errors = append(errors, "rapid confirmation delays and intervals cannot be negative")
	}
	if config.AlertCooldownMinutes < 0 {
		errors = append(errors, "alert_cooldown_minutes cannot be negative")
	}
	if config.EmailRateLimitPerHour < 1 {
		errors = append(errors, "email_rate_limit_per_hour must be at least 1")
	}
	if config.EmailRateLimitPerHour > 300 {
		errors = append(errors, "email_rate_limit_per_hour exceeds Brevo free tier limit (300/day)")
	}
	if config.EmailRateLimitPerTargetPerHour < 0 {
		errors = append(errors, "email_rate_limit_per_target_per_hour must be >= 0 (0 = disabled)")
	}
	if config.EmailCriticalReservePercent < 0 || config.EmailCriticalReservePercent > 50 {
		errors = append(errors, "email_critical_reserve_percent must be between 0 and 50")
	}
	if config.MaxConcurrentPings < 1 {
		errors = append(errors, "max_concurrent_pings must be at least 1")
	}
	if config.MaxConcurrentPings > 50 {
		errors = append(errors, "max_concurrent_pings should not exceed 50 for stability")
	}
	if config.DefaultTimeoutSeconds < 1 || config.DefaultTimeoutSeconds > 60 {
		errors = append(errors, "default_timeout_seconds must be between 1 and 60")
	}
	if config.StaggerWindowSeconds < 0 {
		errors = append(errors, "stagger_window_seconds cannot be negative")
	}
	if config.StaggerWindowSeconds > config.PingIntervalSeconds {
		errors = append(errors, "stagger_window_seconds should not exceed ping_interval_seconds")
	}
	if config.AlertStatePingIntervalSeconds < 1 {
		errors = append(errors, "alert_state_ping_interval_seconds must be at least 1")
	}
	if config.AlertStatePingIntervalSeconds > config.PingIntervalSeconds {
		errors = append(errors, "alert_state_ping_interval_seconds should not exceed ping_interval_seconds")
	}
	if config.RecoveryConfirmationCount < 1 {
		errors = append(errors, "recovery_confirmation_count must be at least 1")
	}
	if config.RecoveryConfirmationCount > 10 {
		errors = append(errors, "recovery_confirmation_count should not exceed 10")
	}

	// Reject values that would panic during buffer allocation, ticker
	// creation, or report retention. Zero uses the service defaults.
	if config.HTTPRateLimitPerMinute < 0 {
		errors = append(errors, "http_rate_limit_per_minute cannot be negative")
	}
	if config.HTTPLogLines < 0 {
		errors = append(errors, "http_log_lines cannot be negative")
	}
	if config.LogBufferFlushSeconds < 0 {
		errors = append(errors, "log_buffer_flush_seconds cannot be negative")
	}
	if config.ReportsKeepCount < 0 {
		errors = append(errors, "reports_keep_count cannot be negative")
	}
	if config.RecentEventsBufferSize < 0 {
		errors = append(errors, "recent_events_buffer_size cannot be negative")
	}
	if config.RecentIncidentsHours < 0 {
		errors = append(errors, "recent_incidents_hours cannot be negative")
	}
	if config.DNSCacheTTLMinutes < 0 {
		errors = append(errors, "dns_cache_ttl_minutes cannot be negative")
	} else if int64(config.DNSCacheTTLMinutes) > math.MaxInt64/int64(time.Minute) {
		errors = append(errors, "dns_cache_ttl_minutes exceeds the supported duration")
	}

	// Validate email config
	if config.Email.APIKey == "" || config.Email.APIKey == "your-brevo-api-key-here" {
		errors = append(errors, "email.api_key must be configured with a valid Brevo API key")
	}
	if config.Email.From == "" {
		errors = append(errors, "email.from cannot be empty")
	}
	if !strings.Contains(config.Email.From, "@") {
		errors = append(errors, "email.from must be a valid email address")
	}
	if config.Email.To == "" {
		errors = append(errors, "email.to cannot be empty")
	}
	if !strings.Contains(config.Email.To, "@") {
		errors = append(errors, "email.to must be a valid email address")
	}

	// Validate summary report settings
	if config.ReportTimeOffsetHours < -12 || config.ReportTimeOffsetHours > 14 {
		errors = append(errors, "report_time_offset_hours must be between -12 and 14")
	}
	if config.SummaryReportEnabled {
		if config.SummaryReportSchedule != "daily" && config.SummaryReportSchedule != "weekly" {
			errors = append(errors, "summary_report_schedule must be 'daily' or 'weekly'")
		}
		if config.SummaryReportTime != "" {
			if _, err := time.Parse("15:04", config.SummaryReportTime); err != nil {
				errors = append(errors, "summary_report_time must be in HH:MM format")
			}
		}
	}

	// Validate authentication settings
	if config.AuthEnabled {
		if config.PasswordHash == "" {
			errors = append(errors, "password_hash cannot be empty when auth_enabled is true")
		} else if !strings.HasPrefix(config.PasswordHash, "$argon2id$") {
			errors = append(errors, "password_hash must be a valid Argon2id hash")
		}
		if config.Argon2Memory < 8192 {
			errors = append(errors, "argon2_memory must be at least 8192 KB (8 MB)")
		}
		if config.Argon2Memory > 1048576 {
			errors = append(errors, "argon2_memory should not exceed 1048576 KB (1 GB)")
		}
		if config.Argon2Time < 1 || config.Argon2Time > 10 {
			errors = append(errors, "argon2_time must be between 1 and 10")
		}
		if config.Argon2Threads < 1 || config.Argon2Threads > 16 {
			errors = append(errors, "argon2_threads must be between 1 and 16")
		}
		if config.SessionTimeoutMinutes < 5 {
			errors = append(errors, "session_timeout_minutes must be at least 5")
		}
		if config.SessionTimeoutMinutes > 10080 {
			errors = append(errors, "session_timeout_minutes should not exceed 10080 (1 week)")
		}
		if config.MaxLoginAttempts < 3 {
			errors = append(errors, "max_login_attempts must be at least 3")
		}
		if config.LockoutDurationMinutes < 1 {
			errors = append(errors, "lockout_duration_minutes must be at least 1")
		}
	}

	// Validate targets
	if len(config.Targets) == 0 {
		errors = append(errors, "at least one target must be configured")
	}
	if len(config.Targets) > 1000 {
		errors = append(errors, "maximum 1000 targets supported")
	}

	targetNames := make(map[string]bool)
	targetAddrs := make(map[string]bool)

	for i, target := range config.Targets {
		// Validate target name
		if target.Name == "" {
			errors = append(errors, fmt.Sprintf("target[%d].name cannot be empty", i))
		}
		if targetNames[target.Name] {
			errors = append(errors, fmt.Sprintf("duplicate target name: %s", target.Name))
		}
		targetNames[target.Name] = true

		// Validate target address
		if target.TargetAddr == "" {
			errors = append(errors, fmt.Sprintf("target[%d].target cannot be empty", i))
		}
		if targetAddrs[target.TargetAddr] {
			errors = append(errors, fmt.Sprintf("duplicate target address: %s", target.TargetAddr))
		}
		targetAddrs[target.TargetAddr] = true

		if target.DNSServer != "" {
			server, err := netip.ParseAddrPort(target.DNSServer)
			if err != nil || server.Port() == 0 || server.Addr().Unmap().IsUnspecified() {
				errors = append(errors, fmt.Sprintf("target[%d].dns_server must specify a non-wildcard IP address with a port from 1 to 65535 (e.g. 192.0.2.53:53 or [::1]:53)", i))
			}
		}
		if (target.BypassDNSCache || target.DNSServer != "") && isIPAddress(target.TargetAddr) {
			errors = append(errors, fmt.Sprintf("target[%d] requires a domain name to use bypass_dns_cache or dns_server", i))
		}

		// Validate per-target thresholds
		if target.PingThresholdMs < 0 {
			errors = append(errors, fmt.Sprintf("target[%d].ping_time_threshold_ms cannot be negative", i))
		}
		if target.PacketLossThresholdPercent < 0 || target.PacketLossThresholdPercent > 100 {
			errors = append(errors, fmt.Sprintf("target[%d].packet_loss_threshold_percent must be between 0 and 100", i))
		}
		if target.TimeoutSeconds < 0 || target.TimeoutSeconds > 60 {
			errors = append(errors, fmt.Sprintf("target[%d].timeout_seconds must be between 0 and 60", i))
		}
	}

	if len(errors) > 0 {
		return fmt.Errorf("configuration validation failed:\n  - %s", strings.Join(errors, "\n  - "))
	}

	return nil
}

