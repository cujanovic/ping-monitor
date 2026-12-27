package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"

	"golang.org/x/net/dns/dnsmessage"
)

// A custom net.Resolver.Dial can still return entries from the hosts file.
// Query the configured server directly, using the exact name and one deadline.
func lookupDirectIP(ctx context.Context, host, server string) (string, error) {
	name, err := dnsmessage.NewName(strings.TrimSuffix(host, ".") + ".")
	if err != nil {
		return "", err
	}
	for _, typ := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
		q := dnsmessage.Question{Name: name, Type: typ, Class: dnsmessage.ClassINET}
		answers, err := queryDNS(ctx, server, q)
		if err != nil {
			return "", fmt.Errorf("lookup %s on %s: %w", host, server, err)
		}
		if ip := answerIP(q, answers); ip != "" {
			return ip, nil
		}
	}
	return "", &net.DNSError{Err: "no IP addresses found", Name: host, Server: server, IsNotFound: true}
}

// Only accept addresses for the question or its CNAME chain, regardless of
// the order of records in the answer. Bound the work on cyclic aliases.
func answerIP(q dnsmessage.Question, answers []dnsmessage.Resource) string {
	name := q.Name.String()
	for range 16 {
		alias := ""
		for _, answer := range answers {
			if answer.Header.Class != q.Class || !strings.EqualFold(answer.Header.Name.String(), name) {
				continue
			}
			switch data := answer.Body.(type) {
			case *dnsmessage.CNAMEResource:
				alias = data.CNAME.String()
			case *dnsmessage.AResource:
				if ip := netip.AddrFrom4(data.A); q.Type == dnsmessage.TypeA && !ip.IsUnspecified() {
					return ip.String()
				}
			case *dnsmessage.AAAAResource:
				if ip := netip.AddrFrom16(data.AAAA).Unmap(); q.Type == dnsmessage.TypeAAAA && !ip.IsUnspecified() {
					return ip.String()
				}
			}
		}
		if alias == "" {
			break
		}
		name = alias
	}
	return ""
}

func queryDNS(ctx context.Context, server string, q dnsmessage.Question) ([]dnsmessage.Resource, error) {
	var id [2]byte
	rand.Read(id[:])
	query := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: binary.BigEndian.Uint16(id[:]), RecursionDesired: true},
		Questions: []dnsmessage.Question{q},
	}
	for _, network := range []string{"udp", "tcp"} {
		parser, header, err := exchangeDNS(ctx, network, server, &query)
		if err != nil {
			return nil, err
		}
		if header.Truncated {
			continue // Retry a matching truncated datagram on the same server.
		}
		if header.RCode != dnsmessage.RCodeSuccess {
			return nil, fmt.Errorf("DNS server returned %s", header.RCode)
		}
		answers, err := parser.AllAnswers()
		if err != nil {
			return nil, err
		}
		// dnsmessage decodes fixed-size addresses from the packet even
		// when the record's declared length differs from its address size.
		for _, answer := range answers {
			h := answer.Header
			if (h.Type == dnsmessage.TypeA && h.Length != 4) ||
				(h.Type == dnsmessage.TypeAAAA && h.Length != 16) {
				return nil, fmt.Errorf("invalid %s record length %d", h.Type, h.Length)
			}
		}
		return answers, nil
	}
	return nil, fmt.Errorf("truncated DNS response over TCP")
}

// Match the complete question before accepting any response flags, including TC.
func matchingReply(packet []byte, query *dnsmessage.Message) (dnsmessage.Parser, dnsmessage.Header, bool) {
	var parser dnsmessage.Parser
	h, err := parser.Start(packet)
	if err != nil || h.ID != query.ID || !h.Response || h.OpCode != query.OpCode {
		return parser, h, false
	}
	got, err := parser.Question()
	want := query.Questions[0]
	match := err == nil && got.Type == want.Type && got.Class == want.Class &&
		strings.EqualFold(got.Name.String(), want.Name.String()) && parser.SkipQuestion() == dnsmessage.ErrSectionDone
	return parser, h, match
}

func exchangeDNS(ctx context.Context, network, server string, query *dnsmessage.Message) (dnsmessage.Parser, dnsmessage.Header, error) {
	var parser dnsmessage.Parser
	var header dnsmessage.Header
	wire, err := query.Pack()
	if err != nil {
		return parser, header, err
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, server)
	if err != nil {
		return parser, header, err
	}
	defer conn.Close()
	// DialContext stops tracking cancellation once a connection is open.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return parser, header, err
		}
	}

	if network == "udp" {
		if _, err := conn.Write(wire); err != nil {
			return parser, header, err
		}
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return parser, header, err
			}
			// A stray reply must not fail the probe or extend its deadline.
			if p, h, ok := matchingReply(buf[:n], query); ok {
				return p, h, nil
			}
		}
	}

	// DNS over TCP prefixes each message with its two-byte length.
	frame := binary.BigEndian.AppendUint16(nil, uint16(len(wire)))
	if _, err := conn.Write(append(frame, wire...)); err != nil {
		return parser, header, err
	}
	if _, err := io.ReadFull(conn, frame); err != nil {
		return parser, header, err
	}
	buf := make([]byte, binary.BigEndian.Uint16(frame))
	if _, err := io.ReadFull(conn, buf); err != nil {
		return parser, header, err
	}
	parser, header, ok := matchingReply(buf, query)
	if !ok {
		return parser, header, fmt.Errorf("mismatched TCP DNS reply")
	}
	return parser, header, nil
}
