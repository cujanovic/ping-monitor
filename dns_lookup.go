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
				if q.Type == dnsmessage.TypeA {
					return netip.AddrFrom4(data.A).String()
				}
			case *dnsmessage.AAAAResource:
				if q.Type == dnsmessage.TypeAAAA {
					return netip.AddrFrom16(data.AAAA).String()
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
	wire, err := query.Pack()
	if err != nil {
		return nil, err
	}
	for _, network := range []string{"udp", "tcp"} {
		reply, err := exchangeDNS(ctx, network, server, wire)
		if err != nil {
			return nil, err
		}
		var parser dnsmessage.Parser
		h, err := parser.Start(reply)
		if err != nil || h.ID != query.ID || !h.Response || h.OpCode != 0 {
			return nil, fmt.Errorf("invalid DNS response header")
		}
		if h.Truncated {
			continue // Retry a truncated datagram over TCP on the same server.
		}
		qs, err := parser.AllQuestions()
		if err != nil || len(qs) != 1 || qs[0].Type != q.Type || qs[0].Class != q.Class ||
			!strings.EqualFold(qs[0].Name.String(), q.Name.String()) {
			return nil, fmt.Errorf("mismatched DNS question")
		}
		if h.RCode != dnsmessage.RCodeSuccess {
			return nil, fmt.Errorf("DNS server returned %s", h.RCode)
		}
		return parser.AllAnswers()
	}
	return nil, fmt.Errorf("truncated DNS response over TCP")
}

func exchangeDNS(ctx context.Context, network, server string, wire []byte) ([]byte, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
	}

	if network == "udp" {
		if _, err := conn.Write(wire); err != nil {
			return nil, err
		}
		buf := make([]byte, 4096)
		n, err := conn.Read(buf)
		return buf[:n], err
	}

	// DNS over TCP prefixes each message with its two-byte length.
	frame := binary.BigEndian.AppendUint16(nil, uint16(len(wire)))
	if _, err := conn.Write(append(frame, wire...)); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(conn, frame); err != nil {
		return nil, err
	}
	buf := make([]byte, binary.BigEndian.Uint16(frame))
	_, err = io.ReadFull(conn, buf)
	return buf, err
}
