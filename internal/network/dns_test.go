package network

import (
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

type fakeWriter struct {
	dns.ResponseWriter
	msg *dns.Msg
}

func (f *fakeWriter) WriteMsg(m *dns.Msg) error { f.msg = m; return nil }
func (f *fakeWriter) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 5000}
}

func TestInternalLookup(t *testing.T) {
	s := NewDNSServer()
	s.SetRecords(map[string][]string{"api.shop.internal": {"10.200.3.5", "10.200.3.6"}})

	req := new(dns.Msg)
	req.SetQuestion("API.shop.internal.", dns.TypeA)
	w := &fakeWriter{}
	s.ServeDNS(w, req)
	if w.msg == nil || len(w.msg.Answer) != 2 {
		t.Fatalf("expected 2 answers, got %+v", w.msg)
	}

	req.SetQuestion("missing.shop.internal.", dns.TypeA)
	s.ServeDNS(w, req)
	if w.msg.Rcode != dns.RcodeNameError {
		t.Fatalf("expected NXDOMAIN, got %d", w.msg.Rcode)
	}
}

func TestAddressPlan(t *testing.T) {
	base := [2]int{10, 100}
	if s, g := subnetFor(base, 1, 3); s != "10.101.0.192/26" || g != "10.101.0.193" {
		t.Fatal(s, g)
	}
	if s, _ := subnetFor(base, 2, 300); s != "10.102.75.0/26" {
		t.Fatal(s)
	}
	if NodeMeshIP(base, 7) != "10.107.255.254" || NodeCIDR(base, 7) != "10.107.0.0/16" {
		t.Fatal("mesh address plan")
	}
	// The infrastructure slot never collides with a project subnet.
	if s, _ := subnetFor(base, 1, BuildNetIndex); !strings.HasPrefix(s, "10.101.255.128") {
		t.Fatal(s)
	}
	if s, _ := subnetFor(base, 1, MaxProjects-1); !strings.HasPrefix(s, "10.101.255.64") {
		t.Fatal(s)
	}
	if _, err := ParseBase("10.10"); err != nil {
		t.Fatal(err)
	}
	if MaxNodes([2]int{10, 100}) != 155 || MaxNodes([2]int{10, 0}) != 250 {
		t.Fatal("max nodes")
	}
}

func TestDNSLimits(t *testing.T) {
	s := &DNSServer{records: map[string][]string{"web.p.internal.": {"10.0.0.5"}}, listening: map[string]*dns.Server{}, client: &dns.Client{}}
	const ip = "127.0.0.77"
	if err := s.ListenOn(ip); err != nil {
		t.Skipf("port 53: %v", err)
	}
	defer s.Shutdown()
	q := new(dns.Msg)
	q.SetQuestion("web.p.internal.", dns.TypeA)
	for _, netw := range []string{"udp", "tcp"} {
		r, _, err := (&dns.Client{Net: netw}).Exchange(q, ip+":53")
		if err != nil || len(r.Answer) != 1 {
			t.Fatalf("%s: %v %v", netw, r, err)
		}
	}
	bad := q.Copy()
	bad.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "x.", Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(1, 2, 3, 4)}}
	if r, _, err := (&dns.Client{Net: "tcp"}).Exchange(bad, ip+":53"); err == nil && len(r.Answer) > 0 {
		t.Error("a query with an answer section was served")
	}
	c, err := net.Dial("tcp", ip+":53")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write(append([]byte{0xff, 0xff}, make([]byte, 65535)...))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := c.Read(make([]byte, 10)); err == nil {
		t.Errorf("a 64 KB query was answered (%d bytes)", n)
	}
	var open int
	for range maxDNSConnsPerIP + 20 {
		c, err := net.Dial("tcp", ip+":53")
		if err != nil {
			continue
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		if _, err := c.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
			open++
		}
	}
	if open == 0 || open > maxDNSConnsPerIP {
		t.Errorf("%d connections of one address stay open", open)
	}
}
