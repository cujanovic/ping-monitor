package main

import (
	"context"
	"log"
	"net"
	"time"
)

// Refresh after the TTL, but keep the last address available for temporary
// lookup failures. Never extend this deadline when a refresh fails.
const dnsFallbackGrace = 30 * time.Minute

// NewDNSCache creates a new DNS cache with specified TTL
func NewDNSCache(ttl time.Duration) *DNSCache {
	if ttl == 0 {
		ttl = 5 * time.Minute // Default: 5 minutes
	}
	return &DNSCache{
		entries: make(map[string]*DNSCacheEntry),
		ttl:     ttl,
	}
}

// Resolve uses the system resolver with the normal cache policy.
func (dc *DNSCache) Resolve(targetAddr string) (string, bool, error) {
	return dc.resolve(Target{TargetAddr: targetAddr}, 0)
}

// Startup and scheduled probes use the same resolver and timeout.
func (pm *PingMonitor) resolveTarget(target Target) (string, bool, error) {
	return pm.dnsCache.resolve(target, pm.getTargetTimeout(target))
}

func (dc *DNSCache) resolve(target Target, timeout time.Duration) (string, bool, error) {
	targetAddr := target.TargetAddr
	if isIPAddress(targetAddr) {
		return targetAddr, false, nil
	}
	if !target.BypassDNSCache {
		if ip, server := dc.cachedIP(targetAddr, 0); ip != "" && server == target.DNSServer {
			return ip, false, nil
		}
	}

	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	resolvedIP, err := lookupTargetIP(ctx, target)
	if target.BypassDNSCache {
		// Never publish results or substitute a stale IP on lookup failure.
		return resolvedIP, false, err
	}
	if err != nil {
		if fallbackIP, server := dc.cachedIP(targetAddr, dnsFallbackGrace); fallbackIP != "" && server == target.DNSServer {
			log.Printf("⚠️  DNS lookup failed for %s, using cached IP %s: %v", targetAddr, fallbackIP, err)
			return fallbackIP, false, nil
		}
		return "", false, err
	}

	// Publish the result even if the previous entry was evicted during lookup.
	dc.mu.Lock()
	oldIP := ""
	if previous := dc.entries[targetAddr]; previous != nil && previous.DNSServer == target.DNSServer {
		oldIP = previous.ResolvedIP
	}
	now := time.Now()
	dc.entries[targetAddr] = &DNSCacheEntry{
		ResolvedIP:  resolvedIP,
		OriginalDNS: targetAddr,
		DNSServer:   target.DNSServer,
		CachedAt:    now,
		ExpiresAt:   now.Add(dc.ttl),
	}
	dc.mu.Unlock()

	ipChanged := oldIP != "" && oldIP != resolvedIP
	if ipChanged {
		log.Printf("🔄 DDNS IP changed for %s: %s → %s", targetAddr, oldIP, resolvedIP)
	} else if oldIP == "" {
		log.Printf("📝 DNS cached: %s → %s (expires in %v)", targetAddr, resolvedIP, dc.ttl)
	}

	return resolvedIP, ipChanged, nil
}

func lookupTargetIP(ctx context.Context, target Target) (string, error) {
	if target.DNSServer != "" {
		return lookupDirectIP(ctx, target.TargetAddr, target.DNSServer)
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", target.TargetAddr)
	if err != nil {
		return "", err
	}
	for _, ip := range ips {
		if ip.To4() != nil {
			return ip.String(), nil
		}
	}
	if len(ips) == 0 {
		return "", &net.DNSError{Err: "no IP addresses found", Name: target.TargetAddr, IsNotFound: true}
	}
	return ips[0].String(), nil
}

// GetCachedIP includes stale addresses only during the fallback grace period.
func (dc *DNSCache) GetCachedIP(targetAddr string) string {
	ip, _ := dc.cachedIP(targetAddr, dnsFallbackGrace)
	return ip
}

func (dc *DNSCache) cachedIP(targetAddr string, grace time.Duration) (ip, server string) {
	dc.mu.RLock()
	entry := dc.entries[targetAddr]
	dc.mu.RUnlock()

	if entry == nil {
		return "", ""
	}

	entry.mu.RLock()
	defer entry.mu.RUnlock()
	if !time.Now().Before(entry.ExpiresAt.Add(grace)) {
		return "", ""
	}
	return entry.ResolvedIP, entry.DNSServer
}

// InvalidateCache forces a cache entry to be re-resolved on next ping
func (dc *DNSCache) InvalidateCache(targetAddr string) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	
	if entry, exists := dc.entries[targetAddr]; exists {
		entry.mu.Lock()
		if now := time.Now(); now.Before(entry.ExpiresAt) {
			entry.ExpiresAt = now
		}
		entry.mu.Unlock()
		log.Printf("🗑️  DNS cache invalidated for %s", targetAddr)
	}
}

// CleanupExpired removes expired cache entries (called periodically)
func (dc *DNSCache) CleanupExpired() {
	dc.mu.Lock()
	defer dc.mu.Unlock()

	now := time.Now()
	removed := 0
	
	for addr, entry := range dc.entries {
		entry.mu.RLock()
		expired := !now.Before(entry.ExpiresAt.Add(dnsFallbackGrace))
		entry.mu.RUnlock()
		
		if expired {
			delete(dc.entries, addr)
			removed++
		}
	}
	
	if removed > 0 {
		log.Printf("🧹 Cleaned up %d expired DNS cache entries", removed)
	}
}

// GetCacheInfo returns cache statistics for monitoring
func (dc *DNSCache) GetCacheInfo() map[string]interface{} {
	dc.mu.RLock()
	defer dc.mu.RUnlock()

	info := make(map[string]interface{})
	info["total_entries"] = len(dc.entries)
	info["ttl_minutes"] = dc.ttl.Minutes()
	
	entries := make([]map[string]interface{}, 0)
	now := time.Now()
	
	for _, entry := range dc.entries {
		entry.mu.RLock()
		entryInfo := map[string]interface{}{
			"dns":            entry.OriginalDNS,
			"dns_server":     entry.DNSServer,
			"ip":             entry.ResolvedIP,
			"cached_at":      entry.CachedAt.Format("2006-01-02 15:04:05"),
			"expires_in_sec": int(entry.ExpiresAt.Sub(now).Seconds()),
		}
		entry.mu.RUnlock()
		entries = append(entries, entryInfo)
	}
	
	info["entries"] = entries
	return info
}

