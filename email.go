package main

import (
	"context"
	"fmt"
	"html"
	"log"
	"net/http"
	"time"

	brevo "github.com/getbrevo/brevo-go/lib"
)

type sentAlert struct {
	key AlertKey
	at  time.Time
}

// A probe can resolve an outage and change both thresholds at the same time.
// Finish those changes together before any email delivery releases pm.mu.
type probeAlert struct {
	kind     string
	duration time.Duration
}

// Retry only on a fresh failed probe. The first retry is eligible on the
// next check, then the delay doubles up to five minutes.
type downAlertRetry struct {
	next  time.Time
	delay time.Duration
}

const maxDownRetryDelay = 5 * time.Minute

// isCriticalAlert returns true if the alert is critical (down/up)
func isCriticalAlert(alertType string) bool {
	return alertType == "down" || alertType == "up"
}

// suppressAllDownLocked treats a simultaneous outage as a possible monitor
// failure only when there are multiple enabled targets.
func (pm *PingMonitor) suppressAllDownLocked() bool {
	enabled := 0
	for _, target := range pm.config.Targets {
		if pm.disabledTargets[target.TargetAddr] {
			continue
		}
		if !pm.downTargets[target.TargetAddr] {
			return false
		}
		enabled++
	}
	return enabled > 1
}

// reserveAlertLocked checks every limit and reserves capacity before delivery.
// The monitor lock protects both pending sends and the delivery history.
func (pm *PingMonitor) reserveAlertLocked(key AlertKey) bool {
	now := time.Now()
	if pm.alertsInFlight[key] {
		return false
	}
	if last, ok := pm.lastAlertTime[key]; ok && now.Sub(last) < time.Duration(pm.config.AlertCooldownMinutes)*time.Minute {
		log.Printf("⏱️  Alert cooldown active for %s (%s)", key.TargetAddr, key.AlertType)
		return false
	}

	// A single rolling history keeps the global, target, and type counts consistent.
	cutoff := now.Add(-time.Hour)
	recent := pm.alertsSent[:0]
	var targetCount, typeCount, nonCriticalCount int
	count := func(other AlertKey) {
		if other.TargetAddr == key.TargetAddr {
			targetCount++
		}
		if other.AlertType == key.AlertType {
			typeCount++
		}
		if !isCriticalAlert(other.AlertType) {
			nonCriticalCount++
		}
	}
	for _, alert := range pm.alertsSent {
		if alert.at.After(cutoff) {
			recent = append(recent, alert)
			count(alert.key)
		}
	}
	pm.alertsSent = recent
	for pending := range pm.alertsInFlight {
		count(pending)
	}

	limit := pm.config.EmailRateLimitPerHour
	reserve := limit * pm.config.EmailCriticalReservePercent / 100
	switch {
	case len(recent)+len(pm.alertsInFlight) >= limit:
		log.Printf("⚠️  Global email rate limit reached (%d/hour)", limit)
		return false
	case !isCriticalAlert(key.AlertType) && nonCriticalCount >= limit-reserve:
		log.Printf("⚠️  Non-critical email rate limit reached (%d/hour)", limit-reserve)
		return false
	case key.TargetAddr != "" && pm.config.EmailRateLimitPerTargetPerHour > 0 && targetCount >= pm.config.EmailRateLimitPerTargetPerHour:
		log.Printf("⚠️  Per-target email rate limit reached for %s", key.TargetAddr)
		return false
	case pm.config.EmailPerAlertTypeLimits[key.AlertType] > 0 && typeCount >= pm.config.EmailPerAlertTypeLimits[key.AlertType]:
		log.Printf("⚠️  Per-alert-type email rate limit reached for %s", key.AlertType)
		return false
	}

	pm.alertsInFlight[key] = true
	return true
}

func (pm *PingMonitor) sendAlertLocked(target Target, alertType string, rttMs float64, packetLoss int, duration time.Duration) {
	pm.sendProbeAlertsLocked(target, rttMs, packetLoss, probeAlert{kind: alertType, duration: duration})
}

// Reserve the whole probe's notifications before the first network call.
// A pause during delivery affects future probes, leaving this one consistent.
func (pm *PingMonitor) sendProbeAlertsLocked(target Target, rttMs float64, packetLoss int, alerts ...probeAlert) {
	reserved := alerts[:0]
	for _, alert := range alerts {
		if alert.kind == "" {
			continue
		}
		key := AlertKey{TargetAddr: target.TargetAddr, AlertType: alert.kind}
		if pm.reserveNotificationLocked(key) {
			reserved = append(reserved, alert)
		}
	}
	// Release unstarted sends even if the transport panics.
	defer func() {
		for _, alert := range reserved {
			delete(pm.alertsInFlight, AlertKey{target.TargetAddr, alert.kind})
		}
	}()
	for len(reserved) > 0 {
		alert := reserved[0]
		key := AlertKey{TargetAddr: target.TargetAddr, AlertType: alert.kind}
		subject, body := pm.alertMessage(target, alert.kind, rttMs, packetLoss, alert.duration)
		reserved = reserved[1:]
		retryable, err := pm.deliverEmailLocked(key, subject, body)
		if alert.kind == "down" {
			pm.finishDownAlertLocked(target.TargetAddr, retryable)
		}
		if err != nil {
			log.Printf("⚠️  Failed to send %s notification for %s: %v", alert.kind, target.Name, err)
			continue
		}
		log.Printf("📧 Email notification sent for %s (%s)", formatTargetInfo(target), alert.kind)
	}
}

func (pm *PingMonitor) reserveNotificationLocked(key AlertKey) bool {
	suppress := pm.suppressAllDownLocked()
	if suppress && !pm.allDownSuppressionActive {
		log.Print("🚫 All enabled targets are down - suppressing alerts (likely VPN/monitoring infrastructure issue)")
	}
	pm.allDownSuppressionActive = suppress
	if pm.disabledTargets[key.TargetAddr] || suppress || !pm.reserveAlertLocked(key) {
		return false
	}
	// A snapshot while the transport is running must retain the retry.
	// Deliberate suppression and quota failures never create pending work.
	if key.AlertType == "down" && pm.downTargets[key.TargetAddr] && pm.pendingDownAlerts[key.TargetAddr] == nil {
		pm.pendingDownAlerts[key.TargetAddr] = &downAlertRetry{}
		pm.markStateDirtyLocked()
	}
	return true
}

func (pm *PingMonitor) finishDownAlertLocked(addr string, retryable bool) {
	pending := pm.pendingDownAlerts[addr]
	if pending == nil {
		return
	}
	if retryable {
		pending.next = time.Now().Add(pending.delay)
		pending.delay = min(maxDownRetryDelay, max(5*time.Second, 2*pending.delay))
	} else {
		delete(pm.pendingDownAlerts, addr)
	}
	pm.markStateDirtyLocked()
}

// deliverEmailLocked releases the monitor lock during I/O and always releases
// the reservation. Summaries share global quota but have no target cooldown.
func (pm *PingMonitor) deliverEmailLocked(key AlertKey, subject, body string) (retryable bool, err error) {
	pm.mu.Unlock()
	delivered := false
	defer func() {
		pm.mu.Lock()
		delete(pm.alertsInFlight, key)
		if delivered {
			now := time.Now()
			if key.TargetAddr != "" {
				pm.lastAlertTime[key] = now
			}
			pm.alertsSent = append(pm.alertsSent, sentAlert{key: key, at: now})
			pm.markStateDirtyLocked()
		}
	}()

	email := brevo.SendSmtpEmail{
		Sender:      &brevo.SendSmtpEmailSender{Name: "Ping Monitor", Email: pm.config.Email.From},
		To:          []brevo.SendSmtpEmailTo{{Email: pm.config.Email.To}},
		Subject:     subject,
		HtmlContent: "<pre>" + html.EscapeString(body) + "</pre>",
		TextContent: body,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, resp, err := pm.brevoClient.TransactionalEmailsApi.SendTransacEmail(ctx, email)
	if err != nil {
		transient := resp == nil || resp.StatusCode == http.StatusRequestTimeout ||
			resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return transient, err
	}
	delivered = true
	return false, nil
}

func (pm *PingMonitor) alertMessage(target Target, alertType string, rttMs float64, packetLoss int, downtime time.Duration) (string, string) {
	var subject, body string
	targetLabel := getTargetLabel(target.TargetAddr)
	threshold := pm.getTargetThreshold(target)
	reportTime := pm.getReportTime()
	
	switch alertType {
	case "down":
		subject = fmt.Sprintf("🔴 Ping Monitor Alert: %s is DOWN", target.Name)
		body = fmt.Sprintf(`
Ping Monitor Alert

Target: %s
%s: %s
Status: DOWN
Time: %s

This target is not responding to ping requests.
`, target.Name, targetLabel, target.TargetAddr, reportTime.Format("2006-01-02 15:04:05"))
	
	case "up":
		subject = fmt.Sprintf("🟢 Ping Monitor Recovery: %s is UP", target.Name)
		downtimeStr := formatDuration(downtime)
		body = fmt.Sprintf(`
Ping Monitor Recovery

Target: %s
%s: %s
Status: UP
Time: %s
Average RTT: %.2f ms
Downtime Duration: %s

This target is now responding to ping requests.
`, target.Name, targetLabel, target.TargetAddr, reportTime.Format("2006-01-02 15:04:05"), rttMs, downtimeStr)
	
	case "slow":
		subject = fmt.Sprintf("🟡 Ping Monitor Alert: %s has HIGH LATENCY", target.Name)
		body = fmt.Sprintf(`
Ping Monitor Alert

Target: %s
%s: %s
Status: HIGH LATENCY
Time: %s
Average RTT: %.2f ms
Threshold: %d ms

This target is responding but with high latency.
`, target.Name, targetLabel, target.TargetAddr, reportTime.Format("2006-01-02 15:04:05"), rttMs, threshold)
	
	case "normal":
		subject = fmt.Sprintf("🟢 Ping Monitor Recovery: %s latency NORMAL", target.Name)
		durationStr := ""
		if downtime > 0 {
			durationStr = fmt.Sprintf("\nIncident Duration: %s", formatDuration(downtime))
		}
		body = fmt.Sprintf(`
Ping Monitor Recovery

Target: %s
%s: %s
Status: LATENCY NORMAL
Time: %s
Average RTT: %.2f ms
Threshold: %d ms%s

This target's latency has returned to normal.
`, target.Name, targetLabel, target.TargetAddr, reportTime.Format("2006-01-02 15:04:05"), rttMs, threshold, durationStr)
	
	case "packet_loss":
		packetLossThreshold := pm.getPacketLossThreshold(target)
		subject = fmt.Sprintf("🟠 Ping Monitor Alert: %s has PACKET LOSS", target.Name)
		body = fmt.Sprintf(`
Ping Monitor Alert

Target: %s
%s: %s
Status: PACKET LOSS
Time: %s
Packet Loss: %d%%
Threshold: %d%%

This target is experiencing significant packet loss.
`, target.Name, targetLabel, target.TargetAddr, reportTime.Format("2006-01-02 15:04:05"), packetLoss, packetLossThreshold)
	
	case "packet_loss_normal":
		subject = fmt.Sprintf("🟢 Ping Monitor Recovery: %s packet loss NORMAL", target.Name)
		durationStr := ""
		if downtime > 0 {
			durationStr = fmt.Sprintf("\nIncident Duration: %s", formatDuration(downtime))
		}
		body = fmt.Sprintf(`
Ping Monitor Recovery

Target: %s
%s: %s
Status: PACKET LOSS NORMAL
Time: %s
Packet Loss: %d%%%s

This target's packet loss has returned to normal levels.
`, target.Name, targetLabel, target.TargetAddr, reportTime.Format("2006-01-02 15:04:05"), packetLoss, durationStr)
	}

	return subject, body
}
