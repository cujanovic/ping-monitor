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
	ip, entry, err := dc.lookup(context.Background(), Target{TargetAddr: targetAddr}, 0)
	return ip, dc.publish(entry), err
}

// Resolve a startup lookup under the same pause rules as a scheduled probe.
func (pm *PingMonitor) resolveTarget(target Target) (string, bool, error) {
	pm.mu.RLock()
	generation := pm.pauseGeneration[target.TargetAddr]
	pm.mu.RUnlock()

	ip, entry, err := pm.lookupTarget(target, generation)
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if !pm.probeCurrentLocked(target, generation) {
		return "", false, context.Canceled
	}
	return ip, pm.dnsCache.publish(entry), err
}

func (pm *PingMonitor) lookupTarget(target Target, generation uint64) (string, *DNSCacheEntry, error) {
	pm.mu.RLock()
	active := pm.probeCurrentLocked(target, generation)
	pm.mu.RUnlock()
	if !active {
		return "", nil, context.Canceled
	}
	return pm.dnsCache.lookup(pm.stopCtx, target, pm.getTargetTimeout(target))
}

// A lookup returns a pending entry. The caller publishes it only after
// verifying that the probe did not straddle a pause or shutdown.
func (dc *DNSCache) lookup(ctx context.Context, target Target, timeout time.Duration) (string, *DNSCacheEntry, error) {
	targetAddr := target.TargetAddr
	if isIPAddress(targetAddr) {
		return targetAddr, nil, nil
	}
	if !target.BypassDNSCache {
		if ip, server := dc.cachedIP(targetAddr, 0); ip != "" && server == target.DNSServer {
			return ip, nil, nil
		}
	}

	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	resolvedIP, err := lookupTargetIP(ctx, target)
	if ctx.Err() == context.Canceled {
		return "", nil, ctx.Err()
	}
	if target.BypassDNSCache {
		// Never publish results or substitute a stale IP on lookup failure.
		return resolvedIP, nil, err
	}
	if err != nil {
		if fallbackIP, server := dc.cachedIP(targetAddr, dnsFallbackGrace); fallbackIP != "" && server == target.DNSServer {
			log.Printf("⚠️  DNS lookup failed for %s, using cached IP %s: %v", targetAddr, fallbackIP, err)
			return fallbackIP, nil, nil
		}
		return "", nil, err
	}

	now := time.Now()
	return resolvedIP, &DNSCacheEntry{
		ResolvedIP:  resolvedIP,
		OriginalDNS: targetAddr,
		DNSServer:   target.DNSServer,
		CachedAt:    now,
		ExpiresAt:   now.Add(dc.ttl),
	}, nil
}

// An overlapping rapid check may have finished while an earlier ping was in flight.
func (dc *DNSCache) publish(entry *DNSCacheEntry) bool {
	if entry == nil {
		return false
	}
	targetAddr, resolvedIP := entry.OriginalDNS, entry.ResolvedIP
	dc.mu.Lock()
	oldIP := ""
	if previous := dc.entries[targetAddr]; previous != nil && previous.DNSServer == entry.DNSServer {
		if previous.CachedAt.After(entry.CachedAt) {
			dc.mu.Unlock()
			return false
		}
		oldIP = previous.ResolvedIP
	}
	dc.entries[targetAddr] = entry
	dc.mu.Unlock()

	ipChanged := oldIP != "" && oldIP != resolvedIP
	if ipChanged {
		log.Printf("🔄 DDNS IP changed for %s: %s → %s", targetAddr, oldIP, resolvedIP)
	} else if oldIP == "" {
		log.Printf("📝 DNS cached: %s → %s (expires in %v)", targetAddr, resolvedIP, dc.ttl)
	}

	return ipChanged
}

func lookupTargetIP(ctx context.Context, target Target) (string, error) {
	if target.DNSServer != "" {
		return lookupDirectIP(ctx, target.TargetAddr, target.DNSServer)
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", target.TargetAddr)
	if err != nil {
		return "", err
	}
	var ipv6 net.IP
	for _, ip := range ips {
		if ip.IsUnspecified() {
			continue
		}
		if ip.To4() != nil {
			return ip.String(), nil
		}
		if ipv6 == nil {
			ipv6 = ip
		}
	}
	if ipv6 == nil {
		return "", &net.DNSError{Err: "no usable IP addresses found", Name: target.TargetAddr, IsNotFound: true}
	}
	return ipv6.String(), nil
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

