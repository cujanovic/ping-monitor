package main

import (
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

// Resolve resolves a target address, using cache if available and valid
// Returns the IP to ping and whether IP changed from last resolution
func (dc *DNSCache) Resolve(targetAddr string) (string, bool, error) {
	// Check if it's already an IP address
	if net.ParseIP(targetAddr) != nil {
		// It's an IP, no DNS needed
		return targetAddr, false, nil
	}

	dc.mu.RLock()
	entry, exists := dc.entries[targetAddr]
	dc.mu.RUnlock()

	now := time.Now()
	
	if exists {
		entry.mu.RLock()
		cachedIP, expires := entry.ResolvedIP, entry.ExpiresAt
		entry.mu.RUnlock()
		if now.Before(expires) {
			return cachedIP, false, nil
		}
	}

	// Lookups can finish after a cleanup pass or another refresh.
	ips, err := net.LookupIP(targetAddr)
	if err == nil && len(ips) == 0 {
		err = &net.DNSError{Err: "no IP addresses found", Name: targetAddr, IsNotFound: true}
	}
	if err != nil {
		if fallbackIP := dc.GetCachedIP(targetAddr); fallbackIP != "" {
			log.Printf("⚠️  DNS lookup failed for %s, using cached IP %s: %v", targetAddr, fallbackIP, err)
			return fallbackIP, false, nil
		}
		return "", false, err
	}

	// Use first IPv4 address (prefer IPv4 for ICMP ping)
	var resolvedIP string
	for _, ip := range ips {
		if ip.To4() != nil {
			resolvedIP = ip.String()
			break
		}
	}
	
	// If no IPv4, use first IPv6
	if resolvedIP == "" {
		resolvedIP = ips[0].String()
	}

	// Publish the result even if the previous entry was evicted during lookup.
	dc.mu.Lock()
	oldIP := ""
	if previous := dc.entries[targetAddr]; previous != nil {
		oldIP = previous.ResolvedIP
	}
	now = time.Now()
	dc.entries[targetAddr] = &DNSCacheEntry{
		ResolvedIP:  resolvedIP,
		OriginalDNS: targetAddr,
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

// GetCachedIP includes stale addresses only during the fallback grace period.
func (dc *DNSCache) GetCachedIP(targetAddr string) string {
	dc.mu.RLock()
	entry, exists := dc.entries[targetAddr]
	dc.mu.RUnlock()

	if !exists {
		return ""
	}

	entry.mu.RLock()
	defer entry.mu.RUnlock()
	if !time.Now().Before(entry.ExpiresAt.Add(dnsFallbackGrace)) {
		return ""
	}
	return entry.ResolvedIP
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

