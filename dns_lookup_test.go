package main

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

type pendingLookup struct {
	pm     *PingMonitor
	target Target
	result <-chan string
	reply  dnsmessage.Message
	send   func([]byte)
}

// Hold a real UDP lookup open so the test controls which replies arrive and when.
func pendingDNS(t *testing.T, run func(*PingMonitor, Target) string) pendingLookup {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	target := Target{Name: "DNS", TargetAddr: "service.test", DNSServer: conn.LocalAddr().String(), TimeoutSeconds: 3}
	pm := testMonitor(t, Config{Targets: []Target{target}}, nil)
	result := make(chan string, 1)
	go func() { result <- run(pm, target) }()

	buf := make([]byte, 1024)
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, peer, err := conn.ReadFrom(buf)
	if err != nil {
		t.Fatal(err)
	}
	var reply dnsmessage.Message
	if err := reply.Unpack(buf[:n]); err != nil || len(reply.Questions) != 1 {
		t.Fatalf("invalid query: %v", err)
	}
	reply.Response = true
	reply.Answers = []dnsmessage.Resource{{
		Header: dnsmessage.ResourceHeader{Name: reply.Questions[0].Name, Class: dnsmessage.ClassINET},
		Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 42}},
	}}
	send := func(wire []byte) {
		t.Helper()
		if _, err := conn.WriteTo(wire, peer); err != nil {
			t.Fatal(err)
		}
	}
	return pendingLookup{pm: pm, target: target, result: result, reply: reply, send: send}
}

func (p *pendingLookup) packet(t *testing.T) []byte {
	t.Helper()
	wire, err := p.reply.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func resolveIP(pm *PingMonitor, target Target) string {
	ip, _, _ := pm.resolveTarget(target)
	return ip
}

func TestIgnoreUnrelatedDNSDatagrams(t *testing.T) {
	p := pendingDNS(t, resolveIP)
	valid := p.packet(t)
	p.reply.ID++
	p.send(p.packet(t))
	p.reply.ID--
	p.reply.Questions[0].Name = dnsmessage.MustNewName("other.test.")
	p.reply.Truncated = true
	p.send(p.packet(t))
	p.send(valid)
	if got := <-p.result; got != "192.0.2.42" {
		t.Fatalf("valid reply lost after unrelated packet: %q", got)
	}
}

func TestMalformedDNSRecordLength(t *testing.T) {
	p := pendingDNS(t, resolveIP)
	wire := p.packet(t)
	// Declare a three-byte A record while leaving four bytes in the packet.
	binary.BigEndian.PutUint16(wire[len(wire)-6:], 3)
	p.send(wire)
	if got := <-p.result; got != "" || p.pm.dnsCache.GetCachedIP(p.target.TargetAddr) != "" {
		t.Fatalf("malformed A record accepted: %q", got)
	}
}

func TestPausedLookupCannotWarmCache(t *testing.T) {
	p := pendingDNS(t, resolveIP)
	p.pm.mu.Lock()
	p.pm.pauseTargetLocked(p.target.TargetAddr)
	delete(p.pm.disabledTargets, p.target.TargetAddr)
	p.pm.mu.Unlock()
	p.send(p.packet(t))
	if got := <-p.result; got != "" || p.pm.dnsCache.GetCachedIP(p.target.TargetAddr) != "" {
		t.Fatalf("paused lookup returned or cached an address: %q", got)
	}
}

func TestStopInterruptsDNS(t *testing.T) {
	p := pendingDNS(t, func(pm *PingMonitor, target Target) string {
		if _, ok := pm.pingTarget(target, true); ok {
			return "recorded"
		}
		return "cancelled"
	})
	start := time.Now()
	p.pm.Stop()
	if got := <-p.result; got != "cancelled" || time.Since(start) >= 2*time.Second {
		t.Fatalf("probe %s, stop took %v", got, time.Since(start))
	}
}
