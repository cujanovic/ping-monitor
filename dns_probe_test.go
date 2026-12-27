package main

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Each A lookup for service.test returns a new address so the tests can
// distinguish fresh queries from cache hits without waiting for TTL expiry.
func startProbeDNS(t *testing.T) string {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveProbeDNS(t, conn)
	return conn.LocalAddr().String()
}

func serveProbeDNS(t *testing.T, conn net.PacketConn) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() {
		conn.Close()
		<-done
	})
	go func() {
		defer close(done)
		var buf [2048]byte
		var count byte
		for {
			n, peer, err := conn.ReadFrom(buf[:])
			if err != nil {
				return
			}
			var msg dnsmessage.Message
			if err := msg.Unpack(buf[:n]); err != nil || len(msg.Questions) != 1 {
				t.Errorf("invalid DNS query: %v", err)
				return
			}
			q := msg.Questions[0]
			msg.Response, msg.Authoritative = true, true
			header := dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, Type: q.Type, TTL: 3600}
			switch q.Name.String() {
			case "service.test.":
				if q.Type == dnsmessage.TypeA {
					count++
					body := &dnsmessage.AResource{A: [4]byte{192, 0, 2, count}}
					msg.Answers = []dnsmessage.Resource{{Header: header, Body: body}}
				}
			case "ipv6.test.":
				if q.Type == dnsmessage.TypeAAAA {
					body := &dnsmessage.AAAAResource{AAAA: [16]byte(net.ParseIP("2001:db8::1"))}
					msg.Answers = []dnsmessage.Resource{{Header: header, Body: body}}
				}
			case "silent.test.":
				continue
			case "zero.test.", "mixed.test.":
				if q.Type == dnsmessage.TypeAAAA {
					msg.Answers = []dnsmessage.Resource{{Header: header, Body: &dnsmessage.AAAAResource{}}}
				} else {
					msg.Answers = []dnsmessage.Resource{{Header: header, Body: &dnsmessage.AResource{}}}
					if q.Name.String() == "mixed.test." {
						body := &dnsmessage.AResource{A: [4]byte{192, 0, 2, 99}}
						msg.Answers = append(msg.Answers, dnsmessage.Resource{Header: header, Body: body})
					}
				}
			case "tcp.test.":
				msg.Truncated = true
			default:
				msg.RCode = dnsmessage.RCodeNameError
			}
			reply, err := msg.Pack()
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := conn.WriteTo(reply, peer); err != nil {
				t.Error(err)
				return
			}
		}
	}()
}

func TestDNSUnspecifiedAddresses(t *testing.T) {
	server := startProbeDNS(t)
	target := Target{Name: "zero", TargetAddr: "zero.test", DNSServer: server}
	pm := testMonitor(t, Config{Targets: []Target{target}}, nil)
	if ip, _, err := pm.resolveTarget(target); err == nil || ip != "" {
		t.Errorf("unspecified DNS response accepted: %q, %v", ip, err)
	}
	target.TargetAddr = "mixed.test"
	if ip, _, err := pm.resolveTarget(target); err != nil || ip != "192.0.2.99" {
		t.Errorf("missed usable address in mixed response: %q, %v", ip, err)
	}
}

// An ephemeral port free for TCP may already be occupied by UDP.
func startProbeDNSWithTCP(t *testing.T) *net.TCPListener {
	t.Helper()
	for range 10 {
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.ListenPacket("udp4", listener.Addr().String())
		if err == nil {
			t.Cleanup(func() { listener.Close() })
			serveProbeDNS(t, conn)
			return listener
		}
		listener.Close()
		if !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatal(err)
		}
	}
	t.Fatal("no free port for both UDP and TCP")
	return nil
}

func TestCustomDNSTruncatedReply(t *testing.T) {
	listener := startProbeDNSWithTCP(t)
	target := Target{Name: "tcp", TargetAddr: "tcp.test.", DNSServer: listener.Addr().String(), TimeoutSeconds: 3}
	pm := testMonitor(t, Config{Targets: []Target{target}}, nil)
	deadline := time.Now().Add(3 * time.Second)
	listener.SetDeadline(deadline)
	result := make(chan string, 1)
	go func() {
		ip, _, err := pm.resolveTarget(target)
		if err != nil {
			result <- err.Error()
			return
		}
		result <- ip
	}()

	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(deadline)
	var length uint16
	if err := binary.Read(conn, binary.BigEndian, &length); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	var reply dnsmessage.Message
	if err := reply.Unpack(buf); err != nil || len(reply.Questions) != 1 {
		t.Fatalf("invalid TCP query: %v", err)
	}
	reply.Response = true
	alias := dnsmessage.MustNewName("server.test.")
	reply.Answers = []dnsmessage.Resource{
		{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("unrelated.test."), Class: dnsmessage.ClassINET},
			Body: &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}}},
		{Header: dnsmessage.ResourceHeader{Name: alias, Class: dnsmessage.ClassINET},
			Body: &dnsmessage.AResource{A: [4]byte{192, 0, 2, 2}}},
		{Header: dnsmessage.ResourceHeader{Name: reply.Questions[0].Name, Class: dnsmessage.ClassINET},
			Body: &dnsmessage.CNAMEResource{CNAME: alias}},
	}
	wire, err := reply.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(wire))), wire...)); err != nil {
		t.Fatal(err)
	}
	if got := <-result; got != "192.0.2.2" {
		t.Fatalf("TCP retry should resolve the alias, got %q", got)
	}
}

func TestCustomDNSCache(t *testing.T) {
	target := Target{Name: "service", TargetAddr: "service.test", DNSServer: startProbeDNS(t)}
	pm := testMonitor(t, Config{Targets: []Target{target}}, nil)
	pm.preResolveDNSTargets()
	if got := pm.dnsCache.GetCachedIP(target.TargetAddr); got != "192.0.2.1" {
		t.Fatalf("startup DNS lookup returned %q", got)
	}
	if ip, changed, err := pm.resolveTarget(target); err != nil || changed || ip != "192.0.2.1" {
		t.Fatalf("cache hit: ip=%q changed=%v err=%v", ip, changed, err)
	}
	pm.dnsCache.InvalidateCache(target.TargetAddr)
	if ip, changed, err := pm.resolveTarget(target); err != nil || !changed || ip != "192.0.2.2" {
		t.Fatalf("refresh: ip=%q changed=%v err=%v", ip, changed, err)
	}
	target.DNSServer = startProbeDNS(t)
	if ip, changed, err := pm.resolveTarget(target); err != nil || changed || ip != "192.0.2.1" {
		t.Fatalf("different server reused the previous cache: ip=%q changed=%v err=%v", ip, changed, err)
	}
}

func TestPausedTargetSkipsStartupDNS(t *testing.T) {
	target := Target{Name: "paused", TargetAddr: "service.test", DNSServer: startProbeDNS(t)}
	pm := testMonitor(t, Config{Targets: []Target{target}}, nil)
	pm.disabledTargets[target.TargetAddr] = true
	pm.preResolveDNSTargets()
	if ip := pm.dnsCache.GetCachedIP(target.TargetAddr); ip != "" {
		t.Fatalf("paused target populated the cache with %q", ip)
	}
	delete(pm.disabledTargets, target.TargetAddr)
	if ip, _, err := pm.resolveTarget(target); err != nil || ip != "192.0.2.1" {
		t.Fatalf("first query should occur after resume, got %q, %v", ip, err)
	}
}

func TestCustomDNSBypass(t *testing.T) {
	target := Target{Name: "service", TargetAddr: "service.test", DNSServer: startProbeDNS(t), BypassDNSCache: true}
	pm := testMonitor(t, Config{Targets: []Target{target}}, nil)
	pm.preResolveDNSTargets()
	for _, want := range []string{"192.0.2.1", "192.0.2.2"} {
		if ip, _, err := pm.resolveTarget(target); err != nil || ip != want {
			t.Fatalf("lookup got %q, %v, want %q", ip, err, want)
		}
	}
	if ip := pm.dnsCache.GetCachedIP(target.TargetAddr); ip != "" {
		t.Errorf("bypass populated the cache with %q", ip)
	}
	target.TargetAddr = "ipv6.test"
	if ip, _, err := pm.resolveTarget(target); err != nil || ip != "2001:db8::1" {
		t.Errorf("IPv6-only lookup got %q, %v", ip, err)
	}
}

func TestCustomDNSFallbackRequiresSameServer(t *testing.T) {
	target := Target{Name: "custom", TargetAddr: "localhost", DNSServer: startProbeDNS(t)}
	pm := testMonitor(t, Config{Targets: []Target{target}}, nil)
	pm.dnsCache.entries[target.TargetAddr] = &DNSCacheEntry{
		ResolvedIP: "192.0.2.1", DNSServer: target.DNSServer, ExpiresAt: time.Now().Add(-time.Minute),
	}
	if ip, _, err := pm.resolveTarget(target); err != nil || ip != "192.0.2.1" {
		t.Fatalf("same-server fallback got %q, %v", ip, err)
	}
	target.DNSServer = startProbeDNS(t)
	if ip, _, err := pm.resolveTarget(target); err == nil || ip != "" {
		t.Fatalf("unexpected address from another resolver: %q", ip)
	}
}

func TestDNSBypassRejectsCachedAddresses(t *testing.T) {
	// The custom server returns NXDOMAIN even though localhost resolves locally.
	for _, target := range []Target{
		{Name: "system", TargetAddr: "invalid\x00host", BypassDNSCache: true},
		{Name: "custom", TargetAddr: "localhost", DNSServer: startProbeDNS(t), BypassDNSCache: true},
	} {
		t.Run(target.Name, func(t *testing.T) {
			pm := testMonitor(t, Config{Targets: []Target{target}}, nil)
			pm.dnsCache.entries[target.TargetAddr] = &DNSCacheEntry{
				ResolvedIP: "127.0.0.1", DNSServer: target.DNSServer, ExpiresAt: time.Now().Add(time.Minute),
			}
			if ip, _, err := pm.resolveTarget(target); err == nil || ip != "" {
				t.Fatalf("used a cached or system address %q", ip)
			}
			pm.dnsCache.InvalidateCache(target.TargetAddr)
			if ip, _, err := pm.resolveTarget(target); err == nil || ip != "" {
				t.Fatalf("used a stale address %q", ip)
			}
			point, ok := pm.pingTarget(target, true)
			if !ok || point.Success || point.PacketLoss != 100 || pm.targetStats[target.TargetAddr].FailedChecks != 1 {
				t.Errorf("failed refresh must count as a failed probe: %+v", point)
			}
		})
	}
}

func TestCustomDNSTargetTimeout(t *testing.T) {
	target := Target{Name: "silent", TargetAddr: "silent.test", DNSServer: startProbeDNS(t), TimeoutSeconds: 1}
	pm := testMonitor(t, Config{Targets: []Target{target}, DefaultTimeoutSeconds: 10}, nil)
	start := time.Now()
	ip, _, err := pm.resolveTarget(target)
	if elapsed := time.Since(start); err == nil || ip != "" || elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("want target timeout after 1s, got %q, %v after %v", ip, err, elapsed)
	}
}
