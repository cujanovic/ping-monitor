package main

import (
	"context"
	"fmt"
	"html/template"
	"log"
	"math/rand"
	"net/http"
	"os"
	"sync"
	"time"

	brevo "github.com/getbrevo/brevo-go/lib"
)

// PingMonitor handles the monitoring logic
type PingMonitor struct {
	config                    Config
	downTargets               map[string]bool
	downSince                 map[string]time.Time
	slowTargets               map[string]bool
	slowSince                 map[string]time.Time
	slowConsecutiveCount      map[string]int         // Track consecutive high latency occurrences
	packetLossTargets         map[string]bool
	packetLossSince           map[string]time.Time
	packetLossConsecutiveCount map[string]int        // Track consecutive packet loss occurrences
	recoveryConsecutiveCount   map[string]int        // Track consecutive normal pings for recovery confirmation
	recoveryStartedAt          map[string]time.Time  // When first successful ping during recovery was received
	lastAlertTime             map[AlertKey]time.Time
	alertsSent                []sentAlert
	alertsInFlight            map[AlertKey]bool
	pendingDownAlerts         map[string]*downAlertRetry
	targetStats        map[string]*TargetStats
	statsStartTime     time.Time // Start of cumulative statistics, preserved across restarts
	serviceStartTime   time.Time // Never reset - actual service start time
	lastLatency        map[string]float64          // Latest ping latency in ms
	latencyHistory     map[string][]LatencyPoint   // Historical latency data for graphs
	lastEmailReport    string
	lastReportDelivery string
	lastReportGenerated time.Time
	lastEmailReportMu  sync.RWMutex
	httpServer         *http.Server
	httpRateLimiter    *HTTPRateLimiter
	sessionManager     *SessionManager
	templates          *template.Template
	brevoClient        *brevo.APIClient
	dnsCache           *DNSCache        // DNS resolution cache
	asyncLogger        *AsyncLogger     // Async logging system
	workerPool         *WorkerPool      // Worker pool for concurrent operations
	statsCache         *StatsCache      // Cached statistics for HTTP
	incidentsBuffer    *CircularBuffer  // Circular buffer for recent incidents
	targetLocks        map[string]*TargetLock // Per-target locks
	stateSaveMu        sync.Mutex
	stateInitialized   bool             // Protected by stateSaveMu
	stateReadFailed    bool             // Protected by mu, reported by /status
	lastSaveAttempt    time.Time
	lastStateSave      time.Time        // Last time state was saved to disk
	stateDirtySince    time.Time        // Oldest change waiting for persistence
	confirmations      map[AlertKey]*LatencyPoint // Original sample for each pending rapid confirmation
	allDownSuppressionActive bool      // True when suppressing due to all targets down (log only once per suppression period)
	disabledTargets    map[string]bool // Dynamically disabled targets (key: target address)
	pauseGeneration    map[string]uint64 // Reject results from checks started before a pause.
	stopOnce           sync.Once
	stopCtx            context.Context
	cancel             context.CancelFunc
	stopChan           <-chan struct{} // stopCtx.Done(), shared with scheduled work
	mu                 sync.RWMutex
	lifecycleMu        sync.Mutex
	background         sync.WaitGroup
}

// NewPingMonitor creates a new PingMonitor instance
func NewPingMonitor(config Config) *PingMonitor {
	// Initialize Brevo client
	cfg := brevo.NewConfiguration()
	cfg.AddDefaultHeader("api-key", config.Email.APIKey)
	brevoClient := brevo.NewAPIClient(cfg)

	config.applyDefaults()

	// Initialize target stats
	targetStats := make(map[string]*TargetStats)
	for _, target := range config.Targets {
		targetStats[target.TargetAddr] = &TargetStats{
			MinLatency:   -1,
			RecentEvents: make([]EventRecord, 0),
		}
	}

	// Initialize DNS cache
	dnsCacheTTL := time.Duration(config.DNSCacheTTLMinutes) * time.Minute
	dnsCache := NewDNSCache(dnsCacheTTL)
	log.Printf("🗃️  DNS cache initialized with %d minute TTL", config.DNSCacheTTLMinutes)

	// Create reports directory if specified
	if config.ReportsDirectory != "" {
		if err := os.MkdirAll(config.ReportsDirectory, 0755); err != nil {
			log.Printf("⚠️  Failed to create reports directory: %v", err)
		}
	}

	// Initialize HTTP rate limiter
	var rateLimiter *HTTPRateLimiter
	if config.HTTPRateLimitPerMinute > 0 {
		rateLimiter = &HTTPRateLimiter{
			requests: make(map[string][]time.Time),
			limit:    config.HTTPRateLimitPerMinute,
			window:   time.Minute,
		}
	}

	// Initialize session manager
	sessionManager := NewSessionManager(&config)

	// Initialize HTML templates
	templates := initTemplates()

	// Initialize async logger
	flushInterval := time.Duration(config.LogBufferFlushSeconds) * time.Second
	asyncLogger := NewAsyncLogger(config.HTTPLogLines, flushInterval)

	// Initialize worker pool (use max_concurrent_pings as worker count)
	workerPool := NewWorkerPool(config.MaxConcurrentPings)

	// Initialize stats cache
	statsCache := NewStatsCache()

	// Initialize circular buffer for recent incidents (capacity = incidents per hour * hours)
	incidentsCapacity := 100 // Reasonable default
	incidentsBuffer := NewCircularBuffer(incidentsCapacity)

	// Initialize per-target locks
	targetLocks := make(map[string]*TargetLock)
	for _, target := range config.Targets {
		targetLocks[target.TargetAddr] = &TargetLock{}
	}

	stopCtx, cancel := context.WithCancel(context.Background())
	pm := &PingMonitor{
		config:             config,
		downTargets:               make(map[string]bool),
		downSince:                 make(map[string]time.Time),
		slowTargets:               make(map[string]bool),
		slowSince:                 make(map[string]time.Time),
		slowConsecutiveCount:      make(map[string]int),
		packetLossTargets:         make(map[string]bool),
		packetLossSince:           make(map[string]time.Time),
		packetLossConsecutiveCount: make(map[string]int),
		recoveryConsecutiveCount:   make(map[string]int),
		recoveryStartedAt:          make(map[string]time.Time),
		lastAlertTime:             make(map[AlertKey]time.Time),
		confirmations:             make(map[AlertKey]*LatencyPoint),
		alertsInFlight:            make(map[AlertKey]bool),
		pendingDownAlerts:         make(map[string]*downAlertRetry),
		targetStats:        targetStats,
		statsStartTime:     time.Now(),
		serviceStartTime:   time.Now(),
		lastLatency:        make(map[string]float64),
		latencyHistory:     make(map[string][]LatencyPoint),
		httpRateLimiter:    rateLimiter,
		sessionManager:     sessionManager,
		templates:          templates,
		brevoClient:        brevoClient,
		dnsCache:           dnsCache,
		asyncLogger:        asyncLogger,
		stopCtx:            stopCtx,
		cancel:             cancel,
		stopChan:           stopCtx.Done(),
		workerPool:         workerPool,
		statsCache:         statsCache,
		incidentsBuffer:    incidentsBuffer,
		targetLocks:        targetLocks,
		disabledTargets:    make(map[string]bool),
		pauseGeneration:    make(map[string]uint64),
	}

	if config.HTTPEnabled {
		pm.httpServer = pm.newHTTPServer()
	}
	return pm
}

// runBackground prevents new work from racing the final shutdown snapshot.
func (pm *PingMonitor) runBackground(task func()) {
	pm.lifecycleMu.Lock()
	defer pm.lifecycleMu.Unlock()
	select {
	case <-pm.stopChan:
		return
	default:
		pm.background.Go(task)
	}
}

// Stop gracefully stops all goroutines and saves state
func (pm *PingMonitor) Stop() {
	pm.stopOnce.Do(pm.stop)
}

func (pm *PingMonitor) stop() {
	log.Print("🛑 Stopping PingMonitor...")
	pm.lifecycleMu.Lock()
	pm.cancel()
	pm.lifecycleMu.Unlock()

	if pm.httpServer != nil {
		pm.stopHTTPServer()
	}
	if pm.workerPool != nil {
		pm.workerPool.Stop()
	}
	pm.background.Wait()
	if pm.sessionManager != nil {
		pm.sessionManager.Stop()
	}
	if pm.asyncLogger != nil {
		pm.asyncLogger.Stop()
	}

	// Save final state
	if pm.config.StateFilePath != "" {
		log.Printf("💾 Saving final state...")
		if err := pm.saveState(); err != nil {
			log.Printf("⚠️ Failed to save final state: %v", err)
		}
	}
	
	log.Printf("✅ PingMonitor stopped gracefully")
}

// Start begins the monitoring process
func (pm *PingMonitor) Start() {
	numTargets := len(pm.config.Targets)
	if numTargets == 0 {
		log.Fatal("No targets configured")
		return
	}

	log.Printf("🚀 Starting Ping Monitor with the following settings:")
	pm.addLog("🚀 Starting Ping Monitor")

	pm.logStartupInfo()

	// Load previous report if available
	if pm.config.ReportsDirectory != "" {
		msg := "   • Reports Directory: " + pm.config.ReportsDirectory
		log.Print(msg)
		pm.addLog(msg)
		pm.loadLatestReport()
	}

	// Load previous state (incidents) if available
	if pm.config.StateFilePath != "" {
		if err := pm.loadState(); err != nil {
			log.Printf("⚠️ Failed to load state: %v", err)
			pm.addLog(fmt.Sprintf("Failed to load state: %v", err))
		}
	}

	select {
	case <-pm.stopChan:
		pm.Stop() // Wait for the shutdown in progress before returning to main.
		return
	default:
	}

	// Start summary report scheduler if enabled
	if pm.config.SummaryReportEnabled {
		pm.startSummaryReportScheduler()
	}

	// Start stats cleanup scheduler (runs every hour to clean up old data)
	pm.startStatsCleanupScheduler()

	// Start HTTP server if enabled
	if pm.config.HTTPEnabled {
		msg := "   • HTTP Server: " + pm.config.HTTPListen
		log.Print(msg)
		pm.addLog(msg)
		pm.startHTTPServer()
	}

	// Start DNS cache cleanup goroutine
	pm.runBackground(func() {
		ticker := time.NewTicker(30 * time.Minute) // Cleanup every 30 minutes
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				pm.dnsCache.CleanupExpired()
			case <-pm.stopChan:
				return
			}
		}
	})

	// Start event-driven state saver goroutine with throttling
	// Only saves when incidents occur, but throttles to avoid excessive writes
	if pm.config.StateFilePath != "" {
		throttleSeconds := pm.config.StateSaveIntervalSeconds
		if throttleSeconds <= 0 {
			throttleSeconds = 5 // Default: max 1 save per 5 seconds
		}
		
		pm.runBackground(func() {
			ticker := time.NewTicker(1 * time.Second) // Check every second
			defer ticker.Stop()
			
			for {
				select {
				case <-ticker.C:
					if err := pm.savePendingState(time.Duration(throttleSeconds) * time.Second); err != nil {
						log.Printf("⚠️ Failed to save state, will retry: %v", err)
					}
				case <-pm.stopChan:
					return
				}
			}
		})
		
		log.Printf("💾 State persistence enabled: %s (event-driven, throttle: %ds)", 
			pm.config.StateFilePath, throttleSeconds)
		pm.addLog(fmt.Sprintf("State persistence enabled (event-driven): %s", pm.config.StateFilePath))
	}

	// Pre-resolve DNS targets in parallel for faster first cycle
	pm.preResolveDNSTargets()

	// Shuffle targets for randomized monitoring
	targets := make([]Target, len(pm.config.Targets))
	copy(targets, pm.config.Targets)
	rand.Seed(time.Now().UnixNano())
	rand.Shuffle(len(targets), func(i, j int) {
		targets[i], targets[j] = targets[j], targets[i]
	})
	log.Printf("🔀 Targets shuffled for randomized monitoring order")
	pm.addLog("🔀 Targets shuffled for randomized monitoring order")

	// Calculate delay between checks using configurable stagger window
	intervalSeconds := time.Duration(pm.config.PingIntervalSeconds) * time.Second
	
	// Use stagger window if configured, otherwise fall back to old behavior
	var delayBetweenTargets time.Duration
	if pm.config.StaggerWindowSeconds > 0 {
		staggerWindow := time.Duration(pm.config.StaggerWindowSeconds) * time.Second
		delayBetweenTargets = staggerWindow / time.Duration(numTargets)
		log.Printf("📊 Distributing pings over %v window (%v delay between targets)", 
			staggerWindow, delayBetweenTargets)
		pm.addLog(fmt.Sprintf("📊 Distributing pings over %ds window", pm.config.StaggerWindowSeconds))
	} else {
		// Fallback: spread evenly across entire interval
		delayBetweenTargets = intervalSeconds / time.Duration(numTargets)
		log.Printf("📊 Distributing pings across full interval (%v delay between targets)", delayBetweenTargets)
		pm.addLog("📊 Distributing pings across full interval")
	}

	// Start monitoring goroutines
	for i, target := range targets {
		initialDelay := time.Duration(i) * delayBetweenTargets

		pm.runBackground(func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("🆘 Monitoring goroutine for %s panicked: %v", formatTargetInfo(target), r)
					pm.startMonitoringLoop(target, initialDelay, intervalSeconds)
				}
			}()
			pm.startMonitoringLoop(target, initialDelay, intervalSeconds)
		})
	}

	log.Printf("✅ All monitoring goroutines started")
	pm.addLog("✅ All monitoring goroutines started")

	// Wait for shutdown, including the final state write.
	<-pm.stopChan
	pm.Stop()
}

// startMonitoringLoop runs the monitoring loop for a single target
func (pm *PingMonitor) startMonitoringLoop(t Target, delay time.Duration, interval time.Duration) {
	select {
	case <-time.After(delay):
	case <-pm.stopChan:
		return
	}

	alertInterval := time.Duration(pm.config.AlertStatePingIntervalSeconds) * time.Second
	wasRapid := false
	runProbeSchedule(pm.stopChan, interval, alertInterval, func(scheduled bool) bool {
		if !pm.monitoringEnabled(t) {
			wasRapid = false
			return false
		}
		pm.monitorTarget(t, scheduled)
		pm.mu.RLock()
		addr := t.TargetAddr
		rapid := alertInterval < interval && !pm.disabledTargets[addr] &&
			(pm.downTargets[addr] || pm.slowTargets[addr] || pm.packetLossTargets[addr])
		pm.mu.RUnlock()
		if rapid && !wasRapid {
			log.Printf("⚡ %s entering rapid polling mode (%ds interval)", t.Name, pm.config.AlertStatePingIntervalSeconds)
		} else if !rapid && wasRapid {
			log.Printf("⏱️  %s returning to normal polling mode (%ds interval)", t.Name, pm.config.PingIntervalSeconds)
		}
		wasRapid = rapid
		return rapid
	})
}

// runProbeSchedule keeps scheduled samples aligned to the first start. The
// callback returns whether the target needs extra probes between samples.
func runProbeSchedule(stop <-chan struct{}, interval, rapidInterval time.Duration, probe func(bool) bool) {
	next := time.Now()
	for {
		start := time.Now()
		scheduled := !start.Before(next)
		if scheduled {
			// Skip elapsed slots after a long stall instead of replaying them.
			next = start.Add(interval - start.Sub(next)%interval)
		}
		rapid := probe(scheduled)
		elapsed := time.Since(start)
		wait := time.Until(next)
		// Leave room for another check of the observed duration. A slow
		// rapid probe must not push every subsequent sample further back.
		if rapid && wait > rapidInterval && wait-rapidInterval > elapsed {
			wait = rapidInterval
		}
		select {
		case <-time.After(wait):
		case <-stop:
			return
		}
	}
}

// logStartupInfo logs startup configuration information
func (pm *PingMonitor) logStartupInfo() {
	log.Printf("   • Targets: %d", len(pm.config.Targets))
	pm.addLog(fmt.Sprintf("   • Targets: %d", len(pm.config.Targets)))

	log.Printf("   • Ping Interval: %d seconds", pm.config.PingIntervalSeconds)
	log.Printf("   • Ping Count: %d", pm.config.PingCount)
	log.Printf("   • Default Timeout: %d seconds", pm.config.DefaultTimeoutSeconds)
	log.Printf("   • Packet Loss Threshold: %d%%", pm.config.PacketLossThresholdPercent)
	log.Printf("   • Alert Cooldown: %d minutes", pm.config.AlertCooldownMinutes)
	log.Printf("   • Email Rate Limit: %d/hour (per-target: %d, critical reserve: %d%%)", 
		pm.config.EmailRateLimitPerHour, 
		pm.config.EmailRateLimitPerTargetPerHour,
		pm.config.EmailCriticalReservePercent)
	log.Printf("   • Max Concurrent Pings: %d", pm.config.MaxConcurrentPings)
	log.Printf("   • Alert State Ping Interval: %d seconds", pm.config.AlertStatePingIntervalSeconds)
	log.Printf("   • Recovery Confirmation: %d consecutive checks", pm.config.RecoveryConfirmationCount)
	
	if pm.config.UseRawSockets {
		log.Printf("   • Raw Sockets: enabled (requires CAP_NET_RAW)")
	} else {
		log.Printf("   • Raw Sockets: disabled (unprivileged mode)")
	}

	if pm.config.SummaryReportEnabled {
		msg := "   • Summary Reports: " + pm.config.SummaryReportSchedule + " at " + pm.config.SummaryReportTime
		log.Print(msg)
		pm.addLog(msg)
	}
}

// getTargetTimeout returns the effective timeout for a target
func (pm *PingMonitor) getTargetTimeout(target Target) time.Duration {
	if target.TimeoutSeconds > 0 {
		return time.Duration(target.TimeoutSeconds) * time.Second
	}
	return time.Duration(pm.config.DefaultTimeoutSeconds) * time.Second
}

// getTargetThreshold returns the effective ping threshold for a target
func (pm *PingMonitor) getTargetThreshold(target Target) int {
	if target.PingThresholdMs > 0 {
		return target.PingThresholdMs
	}
	if pm.config.PingTimeThresholdMs > 0 {
		return pm.config.PingTimeThresholdMs
	}
	return 200
}

// getPacketLossThreshold returns the effective packet loss threshold for a target
func (pm *PingMonitor) getPacketLossThreshold(target Target) int {
	if target.PacketLossThresholdPercent > 0 {
		return target.PacketLossThresholdPercent
	}
	if pm.config.PacketLossThresholdPercent > 0 {
		return pm.config.PacketLossThresholdPercent
	}
	return 50
}

// getReportTime uses the configured UTC offset regardless of the host time zone.
func (pm *PingMonitor) getReportTime() time.Time {
	return time.Now().In(pm.config.reportLocation())
}

// preResolveDNSTargets pre-resolves all DNS targets in parallel on startup
func (pm *PingMonitor) preResolveDNSTargets() {
	dnsTargets := make([]Target, 0)
	
	// Only warm targets that will actually use the cache.
	for _, target := range pm.config.Targets {
		if !target.BypassDNSCache && !isIPAddress(target.TargetAddr) && pm.monitoringEnabled(target) {
			dnsTargets = append(dnsTargets, target)
		}
	}
	
	if len(dnsTargets) == 0 {
		return // No DNS targets to resolve
	}
	
	log.Printf("🔍 Pre-resolving %d DNS targets in parallel...", len(dnsTargets))
	
	var wg sync.WaitGroup
	startTime := time.Now()
	
	for _, target := range dnsTargets {
		wg.Add(1)
		go func(t Target) {
			defer wg.Done()
			resolvedIP, _, err := pm.resolveTarget(t)
			if err != nil {
				log.Printf("⚠️  Pre-resolution failed for %s: %v", t.Name, err)
			} else {
				log.Printf("✓ Pre-resolved %s → %s", t.Name, resolvedIP)
			}
		}(target)
	}
	
	wg.Wait()
	duration := time.Since(startTime)
	log.Printf("✅ Pre-resolved %d DNS targets in %v", len(dnsTargets), duration)
	pm.addLog(fmt.Sprintf("Pre-resolved %d DNS targets in %v", len(dnsTargets), duration))
}

