package main

import (
	"testing"
	"time"
)

func TestLatePingCannotOverwriteNewerDNSResult(t *testing.T) {
	cache := NewDNSCache(time.Minute)
	const host = "service.test"
	now := time.Now()
	cache.publish(&DNSCacheEntry{OriginalDNS: host, ResolvedIP: "192.0.2.2", CachedAt: now, ExpiresAt: now.Add(time.Minute)})
	old := &DNSCacheEntry{OriginalDNS: host, ResolvedIP: "192.0.2.1", CachedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Minute)}
	if cache.publish(old) || cache.GetCachedIP(host) != "192.0.2.2" {
		t.Fatal("late ping rolled the cache back or reported a spurious address change")
	}
}

func TestDNSFallbackDeadlineIndependentOfCleanup(t *testing.T) {
	const host, ip = "invalid\x00host", "192.0.2.1"
	cache := NewDNSCache(time.Minute)
	expired := time.Now().Add(-time.Minute)
	cache.entries[host] = &DNSCacheEntry{ResolvedIP: ip, ExpiresAt: expired}

	// Expired entries should survive cleanup while fallback is allowed.
	cache.CleanupExpired()
	if got, changed, err := cache.Resolve(host); got != ip || changed || err != nil {
		t.Fatalf("fallback after cleanup: ip=%q changed=%v err=%v", got, changed, err)
	}
	if !cache.entries[host].ExpiresAt.Equal(expired) {
		t.Fatal("failed refresh prolonged the grace period")
	}

	// Invalidation cannot bring a stale address back to life.
	cache.entries[host].ExpiresAt = expired.Add(-dnsFallbackGrace)
	cache.InvalidateCache(host)
	if got, _, err := cache.Resolve(host); got != "" || err == nil {
		t.Fatalf("stale fallback used beyond its deadline: ip=%q err=%v", got, err)
	}
	cache.CleanupExpired()
	if _, ok := cache.entries[host]; ok {
		t.Error("cleanup retained an unusable entry")
	}
}
