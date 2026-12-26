package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// HTTPRateLimiter methods

// Allow checks if a request from the given IP is allowed
func (rl *HTTPRateLimiter) Allow(ip string) bool {
	if rl == nil {
		return true
	}

	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-rl.window)

	requests := rl.requests[ip]
	validRequests := make([]time.Time, 0, len(requests))
	for _, t := range requests {
		if t.After(cutoff) {
			validRequests = append(validRequests, t)
		}
	}

	if len(validRequests) >= rl.limit {
		rl.requests[ip] = validRequests
		return false
	}

	validRequests = append(validRequests, now)
	rl.requests[ip] = validRequests
	return true
}

// Cleanup removes old IP entries
func (rl *HTTPRateLimiter) Cleanup() {
	if rl == nil {
		return
	}

	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-rl.window * 2)

	for ip, requests := range rl.requests {
		allOld := true
		for _, t := range requests {
			if t.After(cutoff) {
				allOld = false
				break
			}
		}
		if allOld {
			delete(rl.requests, ip)
		}
	}
}

// initTemplates initializes HTML templates from disk
func initTemplates() *template.Template {
	tmpl, err := template.ParseGlob("templates/*.html")
	if err != nil {
		log.Fatalf("❌ Failed to load templates: %v", err)
	}
	return tmpl
}

// getClientIP extracts the client IP address from the request
func getClientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// securityHeadersMiddleware adds security headers to responses
func securityHeadersMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Content Security Policy - allow scripts from same origin
		w.Header().Set("Content-Security-Policy", 
			"default-src 'self'; "+
			"script-src 'self'; "+
			"script-src-elem 'self'; "+
			"style-src 'self' 'unsafe-inline'; "+
			"img-src 'self' data:; "+
			"font-src 'self'; "+
			"connect-src 'self'; "+
			"frame-ancestors 'none'; "+
			"base-uri 'self'; "+
			"form-action 'self'")
		
		// Additional security headers
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		
		next(w, r)
	}
}

// rateLimitMiddleware wraps a handler with rate limiting
func (pm *PingMonitor) rateLimitMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if pm.httpRateLimiter != nil {
			ip := getClientIP(r)
			if !pm.httpRateLimiter.Allow(ip) {
				http.Error(w, "Rate limit exceeded. Please try again later.", http.StatusTooManyRequests)
				log.Printf("⚠️  Rate limit exceeded for IP: %s", ip)
				return
			}
		}
		next(w, r)
	}
}

// handle404 renders a styled 404 page
func (pm *PingMonitor) handle404(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	
	data := struct {
		Path string
	}{
		Path: r.URL.Path,
	}
	
	if err := pm.templates.ExecuteTemplate(w, "404.html", data); err != nil {
		// Fallback to plain text if template fails
		http.Error(w, "404 page not found", http.StatusNotFound)
		log.Printf("⚠️  Template error for 404: %v", err)
	}
}

// A paused target retains its previous state internally. The health endpoint
// and HTML pages should show exactly the same live status.
type targetStatus struct {
	IsDisabled    bool
	IsPending     bool
	IsDown        bool
	IsSlow        bool
	HasPacketLoss bool
}

func (pm *PingMonitor) targetStatusLocked(addr string) targetStatus {
	if pm.disabledTargets[addr] {
		return targetStatus{IsDisabled: true}
	}
	if pm.downTargets[addr] {
		return targetStatus{IsDown: true}
	}
	status := targetStatus{IsSlow: pm.slowTargets[addr], HasPacketLoss: pm.packetLossTargets[addr]}
	// A restored incident remains confirmed. Otherwise require a successful
	// probe in this process before presenting the target as healthy.
	_, measured := pm.lastLatency[addr]
	status.IsPending = !measured && !status.IsSlow && !status.HasPacketLoss
	return status
}

func (counts *StatusTargets) add(status targetStatus) {
	counts.Total++
	switch {
	case status.IsDisabled:
		counts.Disabled++
	case status.IsPending:
		counts.Pending++
	case status.IsDown:
		counts.Down++
		counts.Critical++
	case status.IsSlow || status.HasPacketLoss:
		counts.Issues++
		if status.IsSlow {
			counts.Slow++
		}
		if status.HasPacketLoss {
			counts.PacketLoss++
		}
	default:
		counts.Healthy++
	}
}

type dashboardTarget struct {
	targetStatus
	Name              string
	Address           string
	Label             string
	LatencyMs         float64
	FailedChecks      int64
	HighLatencyChecks int64
	PacketLossChecks  int64
	TotalViolations   int64
}

type dashboardData struct {
	Current          StatusTargets
	EnabledCount     int
	Targets          []dashboardTarget
	HealthyTargets   []dashboardTarget
	IssueTargets     []dashboardTarget
	CriticalTargets  []dashboardTarget
	AvgUptime        float64
	TotalChecks      int64
	SuccessfulChecks int64
	SuccessRate      float64
	RecentIncidents  []reportIncident
	IncidentsHours   int
	IncidentsSummary map[string]interface{}
	Timestamp        string
	StatsStartTime   string
	ServiceStartTime string
}

func (pm *PingMonitor) dashboard() dashboardData {
	var data dashboardData
	data.Targets = make([]dashboardTarget, len(pm.config.Targets))
	pm.mu.RLock()
	snapshot := pm.reportSnapshotLocked()
	for i, t := range pm.config.Targets {
		data.Targets[i] = dashboardTarget{
			targetStatus: pm.targetStatusLocked(t.TargetAddr),
			Name:         t.Name,
			Address:      t.TargetAddr,
			LatencyMs:    pm.lastLatency[t.TargetAddr],
		}
	}
	pm.mu.RUnlock()

	// Keep past measurements and incidents when a target is paused. Only
	// current status and the number being monitored depend on the pause.
	var totalUptime float64
	for i := range data.Targets {
		target := &data.Targets[i]
		target.Label = getTargetLabel(target.Address)
		data.Current.add(target.targetStatus)
		stats := snapshot.targetStats[target.Address]
		if stats == nil {
			continue
		}
		target.FailedChecks = stats.FailedChecks
		target.HighLatencyChecks = stats.HighLatencyCount
		target.PacketLossChecks = stats.PacketLossEvents
		target.TotalViolations = stats.FailedChecks + stats.HighLatencyCount + stats.PacketLossEvents
		if stats.TotalChecks == 0 {
			continue
		}
		uptime := float64(stats.SuccessfulChecks) / float64(stats.TotalChecks) * 100
		data.TotalChecks += stats.TotalChecks
		data.SuccessfulChecks += stats.SuccessfulChecks
		totalUptime += uptime
		switch {
		case uptime >= 99:
			data.HealthyTargets = append(data.HealthyTargets, *target)
		case uptime >= 95:
			data.IssueTargets = append(data.IssueTargets, *target)
		default:
			data.CriticalTargets = append(data.CriticalTargets, *target)
		}
	}
	data.EnabledCount = data.Current.Total - data.Current.Disabled
	if measured := len(data.HealthyTargets) + len(data.IssueTargets) + len(data.CriticalTargets); measured > 0 {
		data.AvgUptime = totalUptime / float64(measured)
		data.SuccessRate = float64(data.SuccessfulChecks) / float64(data.TotalChecks) * 100
	}
	data.RecentIncidents = snapshot.getRecentIncidents()
	data.IncidentsHours = snapshot.config.RecentIncidentsHours
	data.IncidentsSummary = snapshot.summarizeIncidents(data.RecentIncidents)
	zone := snapshot.config.reportLocation()
	data.Timestamp = snapshot.now.In(zone).Format("2006-01-02 15:04:05")
	data.StatsStartTime = snapshot.statsStartTime.In(zone).Format("Jan 2 15:04")
	data.ServiceStartTime = pm.serviceStartTime.In(zone).Format("Jan 2 15:04")
	return data
}

func (c Config) reportScheduleLabel() string {
	if !c.SummaryReportEnabled {
		return "Disabled"
	}
	return fmt.Sprintf("%s at %s (UTC%+d)", strings.Title(c.SummaryReportSchedule), c.SummaryReportTime, c.ReportTimeOffsetHours)
}

// handleRoot handles the root endpoint
func (pm *PingMonitor) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		pm.handle404(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	data := struct {
		dashboardData
		Uptime      string
		Interval    int
		Schedule    string
		AuthEnabled bool
	}{
		dashboardData: pm.dashboard(),
		Uptime:        formatDuration(time.Since(pm.serviceStartTime)),
		Interval:      pm.config.PingIntervalSeconds,
		Schedule:      pm.config.reportScheduleLabel(),
		AuthEnabled:   pm.config.AuthEnabled,
	}

	if err := pm.templates.ExecuteTemplate(w, "root.html", data); err != nil {
		LogError("Template error", "template", "root.html", "error", err)
		http.Error(w, "Template error", http.StatusInternalServerError)
		log.Printf("⚠️  Template error: %v", err)
	}
}

// StatusResponse represents the health status response
type StatusResponse struct {
	Status               string        `json:"status"`         // "pending", "healthy", "degraded", "unhealthy"
	ServiceUptime        string        `json:"service_uptime"` // Human-readable uptime
	ServiceUptimeSeconds float64       `json:"service_uptime_seconds"`
	Targets              StatusTargets `json:"targets"`
	LastStateSave        *string       `json:"last_state_save,omitempty"` // ISO 8601 timestamp
	StateFileHealth      string        `json:"state_file_health"`         // "ok", "missing", "stale", "error"
	Timestamp            string        `json:"timestamp"`                 // ISO 8601 timestamp
}

// StatusTargets contains target-related health information
type StatusTargets struct {
	Total      int                  `json:"total"`
	Healthy    int                  `json:"healthy"`
	Pending    int                  `json:"pending"`
	Disabled   int                  `json:"disabled"`
	Issues     int                  `json:"issues"`
	Critical   int                  `json:"critical"`
	Down       int                  `json:"down"`
	Slow       int                  `json:"slow"`
	PacketLoss int                  `json:"packet_loss"`
	Details    []StatusTargetDetail `json:"details,omitempty"` // Only included if ?details=true
}

// StatusTargetDetail contains detailed information about a target
type StatusTargetDetail struct {
	Name          string   `json:"name"`
	Address       string   `json:"address"`
	Status        string   `json:"status"` // "pending", "healthy", "disabled", "down", "slow", "packet_loss", "multiple"
	LastLatencyMs float64  `json:"last_latency_ms,omitempty"`
	LastSeen      *string  `json:"last_seen,omitempty"` // ISO 8601 timestamp
	UptimePercent *float64 `json:"uptime_percent,omitempty"`
}

// handleStatus handles the status endpoint
func (pm *PingMonitor) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	
	includeDetails := r.URL.Query().Get("details") == "true"
	if includeDetails && pm.config.AuthEnabled {
		w.Header().Set("Cache-Control", "private, no-store")
		cookie, err := r.Cookie("ping_monitor_session")
		includeDetails = err == nil && pm.sessionManager.ValidateSession(cookie.Value)
	}
	
	// Calculate service uptime
	uptime := time.Since(pm.serviceStartTime)
	uptimeSeconds := uptime.Seconds()
	
	// Get target statistics
	pm.mu.RLock()
	var counts StatusTargets
	if includeDetails {
		counts.Details = make([]StatusTargetDetail, 0, len(pm.config.Targets))
	}
	for _, target := range pm.config.Targets {
		live := pm.targetStatusLocked(target.TargetAddr)
		counts.add(live)
		if includeDetails {
			status := "healthy"
			switch {
			case live.IsDisabled:
				status = "disabled"
			case live.IsPending:
				status = "pending"
			case live.IsDown:
				status = "down"
			case live.IsSlow && live.HasPacketLoss:
				status = "multiple"
			case live.IsSlow:
				status = "slow"
			case live.HasPacketLoss:
				status = "packet_loss"
			}

			detail := StatusTargetDetail{
				Name:          target.Name,
				Address:       target.TargetAddr,
				Status:        status,
				LastLatencyMs: pm.lastLatency[target.TargetAddr],
			}
			
			// Add stats if available
			if stats, exists := pm.targetStats[target.TargetAddr]; exists && stats != nil {
				if !stats.LastSeen.IsZero() {
					lastSeenStr := stats.LastSeen.Format(time.RFC3339)
					detail.LastSeen = &lastSeenStr
				}
				if stats.TotalChecks > 0 {
					uptime := float64(stats.SuccessfulChecks) / float64(stats.TotalChecks) * 100
					detail.UptimePercent = &uptime
				}
			}
			
			counts.Details = append(counts.Details, detail)
		}
	}
	
	lastStateSave := pm.lastStateSave
	dirtySince := pm.stateDirtySince
	stateReadFailed := pm.stateReadFailed
	pm.mu.RUnlock()
	
	// Check state file health
	stateFileHealth := "ok"
	var lastStateSaveStr *string
	if pm.config.StateFilePath != "" {
		if info, err := os.Stat(pm.config.StateFilePath); err != nil {
			if os.IsNotExist(err) {
				stateFileHealth = "missing"
			} else {
				stateFileHealth = "error"
			}
		} else {
			// Saves are event-driven. An old file is normal when nothing changed.
			if lastStateSave.IsZero() {
				lastStateSave = info.ModTime()
			}
			staleAfter := max(5*time.Minute, time.Duration(pm.config.StateSaveIntervalSeconds)*time.Second+time.Second)
			if stateReadFailed {
				stateFileHealth = "error"
			} else if !dirtySince.IsZero() && time.Since(dirtySince) > staleAfter {
				stateFileHealth = "stale"
			}
			formatted := lastStateSave.Format(time.RFC3339)
			lastStateSaveStr = &formatted
		}
	} else {
		stateFileHealth = "disabled"
	}
	
	// Determine overall status
	overallStatus := "healthy"
	if counts.Critical > 0 {
		overallStatus = "unhealthy"
	} else if counts.Issues > 0 {
		overallStatus = "degraded"
	} else if counts.Pending > 0 {
		overallStatus = "pending"
	}
	
	response := StatusResponse{
		Status:            overallStatus,
		ServiceUptime:     formatDuration(uptime),
		ServiceUptimeSeconds: uptimeSeconds,
		Targets:              counts,
		LastStateSave:   lastStateSaveStr,
		StateFileHealth: stateFileHealth,
		Timestamp:       time.Now().Format(time.RFC3339),
	}
	
	// Set HTTP status code based on health
	statusCode := http.StatusOK
	if overallStatus == "unhealthy" || (overallStatus == "pending" && counts.Healthy == 0) {
		statusCode = http.StatusServiceUnavailable
	}
	w.WriteHeader(statusCode)
	
	// Encode JSON response
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(response); err != nil {
		LogError("Failed to encode status response", "error", err)
		log.Printf("⚠️  Failed to encode status response: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// handleStaticJS serves the JavaScript file
func (pm *PingMonitor) handleStaticJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	
	// Read the JavaScript file from templates directory
	jsContent, err := os.ReadFile("templates/app.js")
	if err != nil {
		http.Error(w, "JavaScript file not found", http.StatusNotFound)
		log.Printf("⚠️  Failed to read app.js: %v", err)
		return
	}
	
	w.Write(jsContent)
}

// handleStaticFavicon serves the favicon SVG file
func (pm *PingMonitor) handleStaticFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400") // Cache for 24 hours
	
	// Read the favicon SVG file from templates directory
	faviconContent, err := os.ReadFile("templates/favicon.svg")
	if err != nil {
		http.Error(w, "Favicon not found", http.StatusNotFound)
		log.Printf("⚠️  Failed to read favicon.svg: %v", err)
		return
	}
	
	w.Write(faviconContent)
}

// handleStaticChartJS serves the Chart.js library
func (pm *PingMonitor) handleStaticChartJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400") // Cache for 24 hours
	
	content, err := os.ReadFile("templates/chart.min.js")
	if err != nil {
		http.Error(w, "Chart.js not found", http.StatusNotFound)
		log.Printf("⚠️  Failed to read chart.min.js: %v", err)
		return
	}
	
	w.Write(content)
}

// handleStaticChartAdapter serves the Chart.js date adapter
func (pm *PingMonitor) handleStaticChartAdapter(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400") // Cache for 24 hours
	
	content, err := os.ReadFile("templates/chartjs-adapter-date-fns.min.js")
	if err != nil {
		http.Error(w, "Chart adapter not found", http.StatusNotFound)
		log.Printf("⚠️  Failed to read chartjs-adapter-date-fns.min.js: %v", err)
		return
	}
	
	w.Write(content)
}

// handleStaticGraphsJS serves the graphs page JavaScript
func (pm *PingMonitor) handleStaticGraphsJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache") // Don't cache during development
	
	content, err := os.ReadFile("templates/graphs.js")
	if err != nil {
		http.Error(w, "Graphs JS not found", http.StatusNotFound)
		log.Printf("⚠️  Failed to read graphs.js: %v", err)
		return
	}
	
	w.Write(content)
}

// handleStaticHammerJS serves the Hammer.js library for touch gestures
func (pm *PingMonitor) handleStaticHammerJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	
	content, err := os.ReadFile("templates/hammer.min.js")
	if err != nil {
		http.Error(w, "Hammer.js not found", http.StatusNotFound)
		log.Printf("⚠️  Failed to read hammer.min.js: %v", err)
		return
	}
	
	w.Write(content)
}

// handleStaticZoomPlugin serves the Chart.js zoom plugin
func (pm *PingMonitor) handleStaticZoomPlugin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	
	content, err := os.ReadFile("templates/chartjs-plugin-zoom.min.js")
	if err != nil {
		http.Error(w, "Zoom plugin not found", http.StatusNotFound)
		log.Printf("⚠️  Failed to read chartjs-plugin-zoom.min.js: %v", err)
		return
	}
	
	w.Write(content)
}

// handleReports handles the reports page
func (pm *PingMonitor) handleReports(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	
	data := struct {
		Timestamp string
	}{
		Timestamp: pm.getReportTime().Format("2006-01-02 15:04:05"),
	}
	
	if err := pm.templates.ExecuteTemplate(w, "reports.html", data); err != nil {
		http.Error(w, "Template error", http.StatusInternalServerError)
		log.Printf("⚠️  Template error: %v", err)
	}
}

type reportLog struct {
	Timestamp string
	Message   string
}

type currentReport struct {
	dashboardData
	LogCount int
	Logs     []reportLog
}

func (pm *PingMonitor) currentReport() currentReport {
	logs := pm.getRecentLogs()
	data := currentReport{
		dashboardData: pm.dashboard(),
		LogCount:      pm.config.HTTPLogLines,
		Logs:          make([]reportLog, len(logs)),
	}
	zone := pm.config.reportLocation()
	for i, entry := range logs {
		data.Logs[i] = reportLog{
			Timestamp: entry.Timestamp.In(zone).Format("2006-01-02 15:04:05"),
			Message:   entry.Message,
		}
	}
	return data
}

// handleReportNow handles the current state report
func (pm *PingMonitor) handleReportNow(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := pm.templates.ExecuteTemplate(w, "report_now.html", pm.currentReport()); err != nil {
		http.Error(w, "Template error", http.StatusInternalServerError)
		log.Printf("⚠️  Template error: %v", err)
	}
}

// handleReportAll handles the full report page
func (pm *PingMonitor) handleReportAll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	data := struct {
		currentReport
		LatestReport string
		Delivery     string
		Schedule     string
		AllReports   []ReportWithContent
		ReportsDir   string
	}{
		currentReport: pm.currentReport(),
		Schedule:      pm.config.reportScheduleLabel(),
		ReportsDir:    pm.config.ReportsDirectory,
	}
	pm.lastEmailReportMu.RLock()
	data.LatestReport = pm.lastEmailReport
	data.Delivery = pm.lastReportDelivery
	pm.lastEmailReportMu.RUnlock()

	for _, filename := range pm.getAllReports() {
		content, err := os.ReadFile(fmt.Sprintf("%s/%s", data.ReportsDir, filename))
		if err == nil {
			data.AllReports = append(data.AllReports, ReportWithContent{
				Filename: filename,
				Content:  string(content),
			})
		}
	}

	if err := pm.templates.ExecuteTemplate(w, "report_all.html", data); err != nil {
		http.Error(w, "Template error", http.StatusInternalServerError)
		log.Printf("⚠️  Template error: %v", err)
	}
}

// handleReportsGraphs handles the graphs page
func (pm *PingMonitor) handleReportsGraphs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	
	uptime := time.Since(pm.serviceStartTime)
	schedule := fmt.Sprintf("%s at %s", strings.Title(pm.config.SummaryReportSchedule), pm.config.SummaryReportTime)
	
	zone := pm.config.reportLocation()
	// Build targets list for dropdown
	type TargetInfo struct {
		Name       string
		Address    string
		Label      string
		IsDisabled bool
	}
	
	pm.mu.RLock()
	targets := make([]TargetInfo, len(pm.config.Targets))
	for i, target := range pm.config.Targets {
		targets[i] = TargetInfo{
			Name:       target.Name,
			Address:    target.TargetAddr,
			Label:      getTargetLabel(target.TargetAddr),
			IsDisabled: pm.disabledTargets[target.TargetAddr],
		}
	}
	pm.mu.RUnlock()
	
	data := struct {
		TargetCount      int
		Uptime           string
		Interval         int
		Schedule         string
		Timestamp        string
		Targets          []TargetInfo
		ServiceStartTime string
	}{
		TargetCount:      len(pm.config.Targets),
		Uptime:           formatDuration(uptime),
		Interval:         pm.config.PingIntervalSeconds,
		Schedule:         schedule,
		Timestamp:        pm.getReportTime().Format("2006-01-02 15:04:05"),
		Targets:          targets,
		ServiceStartTime: pm.serviceStartTime.In(zone).Format("Jan 2 15:04"),
	}
	
	if err := pm.templates.ExecuteTemplate(w, "report_graphs.html", data); err != nil {
		http.Error(w, "Template error", http.StatusInternalServerError)
		log.Printf("⚠️  Template error: %v", err)
	}
}

// handleAPILatencyHistory returns latency history data as JSON
func (pm *PingMonitor) handleAPILatencyHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	
	// Get hours parameter (default 12, max 1176 = 7 weeks)
	hours := 12
	if hoursParam := r.URL.Query().Get("hours"); hoursParam != "" {
		fmt.Sscanf(hoursParam, "%d", &hours)
		if hours < 1 {
			hours = 1
		}
		if hours > 1176 { // Max 7 weeks (49 days * 24 hours)
			hours = 1176
		}
	}
	
	cutoff := time.Now().Add(-time.Duration(hours) * time.Hour)
	
	// Build response
	type TargetData struct {
		Name       string         `json:"name"`
		Address    string         `json:"address"`
		Label      string         `json:"label"`
		IsDisabled bool           `json:"is_disabled"`
		Points     []LatencyPoint `json:"points"`
	}
	
	pm.mu.RLock()
	targets := make([]TargetData, 0, len(pm.config.Targets))
	
	for _, target := range pm.config.Targets {
		points := pointsSince(pm.latencyHistory[target.TargetAddr], cutoff)
		if points == nil {
			points = []LatencyPoint{} // The graph client expects an array.
		}
		
		targets = append(targets, TargetData{
			Name:       target.Name,
			Address:    target.TargetAddr,
			Label:      getTargetLabel(target.TargetAddr),
			IsDisabled: pm.disabledTargets[target.TargetAddr],
			Points:     points,
		})
	}
	pm.mu.RUnlock()
	
	response := struct {
		Hours   int          `json:"hours"`
		Targets []TargetData `json:"targets"`
	}{
		Hours:   hours,
		Targets: targets,
	}
	
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("⚠️  JSON encode error: %v", err)
	}
}

// Login and target controls accept only a few small text fields. Apply the
// same total limit to JSON, URL-encoded and multipart bodies, even if chunked.
const maxFormBytes = 64 << 10

func parseForm(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		return r.ParseMultipartForm(maxFormBytes)
	}
	return r.ParseForm()
}

func bodyErrorStatus(err error) int {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func parseTarget(w http.ResponseWriter, r *http.Request) (string, error) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var req struct {
			Target string `json:"target"`
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFormBytes))
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(data, &req); err != nil {
			return "", err
		}
		return req.Target, nil
	}
	if err := parseForm(w, r); err != nil {
		return "", err
	}
	return r.Form.Get("target"), nil
}

func (pm *PingMonitor) handleAPITargetDisable(w http.ResponseWriter, r *http.Request) {
	pm.setTargetDisabled(w, r, true)
}

func (pm *PingMonitor) handleAPITargetEnable(w http.ResponseWriter, r *http.Request) {
	pm.setTargetDisabled(w, r, false)
}

func (pm *PingMonitor) setTargetDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		w.Write([]byte(`{"error": "method not allowed"}`))
		return
	}
	addr, err := parseTarget(w, r)
	if err != nil {
		w.WriteHeader(bodyErrorStatus(err))
		w.Write([]byte(`{"error": "invalid request body"}`))
		return
	}
	if addr == "" {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error": "target parameter required"}`))
		return
	}

	for _, target := range pm.config.Targets {
		if target.TargetAddr != addr {
			continue
		}
		action := "enabled"
		pm.mu.Lock()
		if disabled {
			pm.pauseTargetLocked(addr)
			action = "disabled"
		} else {
			delete(pm.disabledTargets, addr)
		}
		pm.markStateDirtyLocked()
		pm.mu.Unlock()

		msg := fmt.Sprintf("Target %s: %s (%s)", action, target.Name, addr)
		log.Print(msg)
		pm.addLog(msg)
		if err := json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"message": fmt.Sprintf("Target %s %s", target.Name, action),
			"target":  addr,
		}); err != nil {
			log.Printf("⚠️  Failed to encode target response: %v", err)
		}
		return
	}
	w.WriteHeader(http.StatusNotFound)
	w.Write([]byte(`{"error": "target not found"}`))
}

// handleAPITargetDisableAll handles disabling all targets
func (pm *PingMonitor) handleAPITargetDisableAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		w.Write([]byte(`{"error": "method not allowed"}`))
		return
	}

	pm.mu.Lock()
	disabledCount := 0
	for _, target := range pm.config.Targets {
		if !pm.disabledTargets[target.TargetAddr] {
			pm.pauseTargetLocked(target.TargetAddr)
			disabledCount++
		}
	}
	pm.markStateDirtyLocked() // Trigger state save
	pm.mu.Unlock()

	log.Printf("⏸️  All targets disabled (%d targets)", disabledCount)
	pm.addLog(fmt.Sprintf("All targets disabled (%d targets)", disabledCount))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	response := struct {
		Success       bool   `json:"success"`
		Message       string `json:"message"`
		DisabledCount int    `json:"disabled_count"`
	}{
		Success:       true,
		Message:       fmt.Sprintf("All targets disabled (%d targets)", disabledCount),
		DisabledCount: disabledCount,
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("⚠️  JSON encode error: %v", err)
	}
}

// handleAPITargetEnableAll handles enabling all targets
func (pm *PingMonitor) handleAPITargetEnableAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		w.Write([]byte(`{"error": "method not allowed"}`))
		return
	}

	pm.mu.Lock()
	enabledCount := 0
	for _, target := range pm.config.Targets {
		if pm.disabledTargets[target.TargetAddr] {
			delete(pm.disabledTargets, target.TargetAddr)
			enabledCount++
		}
	}
	pm.markStateDirtyLocked() // Trigger state save
	pm.mu.Unlock()

	log.Printf("▶️  All targets enabled (%d targets)", enabledCount)
	pm.addLog(fmt.Sprintf("All targets enabled (%d targets)", enabledCount))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	response := struct {
		Success      bool   `json:"success"`
		Message      string `json:"message"`
		EnabledCount int    `json:"enabled_count"`
	}{
		Success:      true,
		Message:      fmt.Sprintf("All targets enabled (%d targets)", enabledCount),
		EnabledCount: enabledCount,
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("⚠️  JSON encode error: %v", err)
	}
}

func (pm *PingMonitor) newHTTPServer() *http.Server {
	mux := http.NewServeMux()
	// Public routes (no auth required, with security headers)
	mux.HandleFunc("/status", securityHeadersMiddleware(pm.handleStatus))
	mux.HandleFunc("/login", securityHeadersMiddleware(pm.handleLogin))
	mux.HandleFunc("/logout", securityHeadersMiddleware(pm.handleLogout))
	mux.HandleFunc("/static/app.js", securityHeadersMiddleware(pm.handleStaticJS))
	mux.HandleFunc("/static/favicon.svg", securityHeadersMiddleware(pm.handleStaticFavicon))
	mux.HandleFunc("/static/chart.min.js", securityHeadersMiddleware(pm.handleStaticChartJS))
	mux.HandleFunc("/static/chartjs-adapter-date-fns.min.js", securityHeadersMiddleware(pm.handleStaticChartAdapter))
	mux.HandleFunc("/static/graphs.js", securityHeadersMiddleware(pm.handleStaticGraphsJS))
	mux.HandleFunc("/static/hammer.min.js", securityHeadersMiddleware(pm.handleStaticHammerJS))
	mux.HandleFunc("/static/chartjs-plugin-zoom.min.js", securityHeadersMiddleware(pm.handleStaticZoomPlugin))
	
	// Protected routes (require auth if enabled, with security headers)
	mux.HandleFunc("/", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleRoot))))
	mux.HandleFunc("/reports", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleReports))))
	mux.HandleFunc("/report_now", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleReportNow))))
	mux.HandleFunc("/report_all", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleReportAll))))
	mux.HandleFunc("/reports/graphs", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleReportsGraphs))))
	mux.HandleFunc("/api/latency-history", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleAPILatencyHistory))))
	mux.HandleFunc("/api/target/disable", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleAPITargetDisable))))
	mux.HandleFunc("/api/target/enable", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleAPITargetEnable))))
	mux.HandleFunc("/api/target/disable-all", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleAPITargetDisableAll))))
	mux.HandleFunc("/api/target/enable-all", securityHeadersMiddleware(pm.rateLimitMiddleware(pm.AuthMiddleware(pm.handleAPITargetEnableAll))))

	return &http.Server{
		Addr:              pm.config.HTTPListen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

func (pm *PingMonitor) stopHTTPServer() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pm.httpServer.Shutdown(ctx); err != nil {
		log.Printf("HTTP shutdown: %v", err)
		pm.httpServer.Close()
	}
}

func (pm *PingMonitor) startHTTPServer() {
	if pm.httpRateLimiter != nil {
		pm.runBackground(func() {
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					pm.httpRateLimiter.Cleanup()
				case <-pm.stopChan:
					return // Graceful shutdown
				}
			}
		})
	}

	pm.runBackground(func() {
		log.Printf("🌐 Starting HTTP server on %s", pm.config.HTTPListen)
		pm.addLog(fmt.Sprintf("Starting HTTP server on %s", pm.config.HTTPListen))
		
		if err := pm.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			// Fatal error - exit so systemd can restart the service (network may not be ready)
			log.Fatalf("❌ Failed to start HTTP server on %s: %v", pm.config.HTTPListen, err)
		}
	})
}
