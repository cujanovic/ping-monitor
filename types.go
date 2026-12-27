package main

import (
	"sync"
	"time"
)

// LatencyPoint records a single ping result for graphing
type LatencyPoint struct {
	Timestamp  time.Time `json:"timestamp"`
	LatencyMs  float64   `json:"latency_ms"`
	Success    bool      `json:"success"`
	PacketLoss int       `json:"packet_loss"`
}

// EventRecord tracks a single event occurrence
type EventRecord struct {
	Timestamp time.Time
	EventType string  // "down", "up", "high_latency", "latency_normal", "packet_loss", "packet_loss_normal"
	Value     float64 // latency in ms or packet loss percentage
	Threshold float64 // threshold value
	Duration  time.Duration // for recovery events - how long the issue lasted
}

// TargetStats tracks statistics for a target
type TargetStats struct {
	TotalChecks       int64
	SuccessfulChecks  int64
	FailedChecks      int64
	TotalDowntime     time.Duration
	LastDowntime      time.Time
	TotalPacketLoss   int64
	TotalLatency      float64
	MinLatency        float64
	MaxLatency        float64
	MaxPacketLoss     int
	HighLatencyCount  int64
	PacketLossEvents  int64
	RecentEvents      []EventRecord // Store recent events for reporting
	// Jitter tracking (Welford's online algorithm for variance)
	LatencyM2         float64 // Sum of squared differences from mean (for variance calculation)
	LastSeen          time.Time // Last successful ping timestamp
}

// AlertKey uniquely identifies an alert type for a target
type AlertKey struct {
	TargetAddr string
	AlertType  string
}

// LogEntry represents a single log entry
type LogEntry struct {
	Timestamp time.Time
	Message   string
}

// AsyncLogger handles async logging with channels
type AsyncLogger struct {
	logChan      chan LogEntry
	buffer       []LogEntry
	maxLines     int
	mu           sync.RWMutex
	flushTicker  *time.Ticker
	stopChan     chan struct{}
}

// TargetLock provides per-target synchronization
type TargetLock struct {
	downMu        sync.RWMutex
	slowMu        sync.RWMutex
	packetLossMu  sync.RWMutex
	statsMu       sync.RWMutex
}

// CachedStats holds pre-calculated statistics for HTTP serving
type CachedStats struct {
	data      interface{}
	timestamp time.Time
	mu        sync.RWMutex
}

// WorkerPool manages concurrent ping operations
type WorkerPool struct {
	taskChan chan func()
	wg       sync.WaitGroup
	pending  sync.WaitGroup
	stopped  bool
	mu       sync.RWMutex
}

// CircularBuffer for recent incidents
type CircularBuffer struct {
	items    []interface{}
	head     int
	tail     int
	count    int
	capacity int
	mu       sync.RWMutex
}

// HTTPRateLimiter tracks HTTP requests per IP
type HTTPRateLimiter struct {
	requests map[string][]time.Time
	mu       sync.Mutex
	limit    int
	window   time.Duration
}

// TargetReport holds computed statistics for a target
type TargetReport struct {
	Target        Target
	Uptime        float64
	AvgLatency    float64
	MinLatency    float64
	MaxLatency    float64
	AvgPacketLoss float64
	TotalIssues   int64
	Stats         *TargetStats
}

// ReportWithContent holds a report filename and its content
type ReportWithContent struct {
	Filename string
	Content  string
}

// DNSCacheEntry holds cached DNS resolution with expiry
type DNSCacheEntry struct {
	ResolvedIP  string    // The resolved IP address
	OriginalDNS string    // The original DNS name
	DNSServer   string    // Empty for the system resolver
	CachedAt    time.Time // When this was cached
	ExpiresAt   time.Time // When this cache expires
	mu          sync.RWMutex
}

// DNSCache manages DNS resolution caching
type DNSCache struct {
	entries map[string]*DNSCacheEntry // key: target address (DNS name)
	mu      sync.RWMutex
	ttl     time.Duration // How long to cache DNS entries
}

