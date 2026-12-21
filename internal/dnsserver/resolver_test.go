package dnsserver

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestOnlyBenchAPGetsLocalControllerAddress(t *testing.T) {
	r, err := NewResolver(mustAllow(t, "192.0.2.101"), "ep-terminator.mistsys.net", "198.51.100.19", "1.1.1.1:53")
	if err != nil {
		t.Fatal(err)
	}
	q := new(dns.Msg)
	q.SetQuestion("Ep-Terminator.MistSys.Net.", dns.TypeA)
	answer := r.Resolve(q, net.ParseIP("192.0.2.101"))
	if answer.Rcode != dns.RcodeSuccess || len(answer.Answer) != 1 {
		t.Fatalf("unexpected answer: %+v", answer)
	}
	a, ok := answer.Answer[0].(*dns.A)
	if !ok || !a.A.Equal(net.ParseIP("198.51.100.19")) {
		t.Fatalf("short controller address: %+v", answer.Answer)
	}
	unknown := r.Resolve(q, net.ParseIP("192.0.2.102"))
	if unknown.Rcode != dns.RcodeRefused || len(unknown.Answer) != 0 {
		t.Fatalf("non-bench client received answer: %+v", unknown)
	}
}

func TestIPv6QuestionGetsNoLocalAddress(t *testing.T) {
	r, _ := NewResolver(mustAllow(t, "192.0.2.101"), "ep-terminator.mistsys.net", "198.51.100.19", "1.1.1.1:53")
	q := new(dns.Msg)
	q.SetQuestion("ep-terminator.mistsys.net.", dns.TypeAAAA)
	answer := r.Resolve(q, net.ParseIP("192.0.2.101"))
	if answer.Rcode != dns.RcodeSuccess || len(answer.Answer) != 0 {
		t.Fatalf("expected empty AAAA answer: %+v", answer)
	}
}

func TestOtherNamesAreForwardedForBenchAP(t *testing.T) {
	r, _ := NewResolver(mustAllow(t, "192.0.2.101"), "ep-terminator.mistsys.net", "198.51.100.19", "1.1.1.1:53")
	called := false
	r.exchange = func(q *dns.Msg, upstream string) (*dns.Msg, time.Duration, error) {
		called = true
		if upstream != "1.1.1.1:53" || q.Question[0].Name != "pool.ntp.org." {
			t.Fatalf("short forwarded query: %+v %s", q, upstream)
		}
		resp := new(dns.Msg)
		resp.SetReply(q)
		resp.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "pool.ntp.org.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30}, A: net.ParseIP("203.0.113.7")}}
		return resp, 0, nil
	}
	q := new(dns.Msg)
	q.SetQuestion("pool.ntp.org.", dns.TypeA)
	answer := r.Resolve(q, net.ParseIP("192.0.2.101"))
	if !called || answer.Rcode != dns.RcodeSuccess || len(answer.Answer) != 1 {
		t.Fatalf("forwarded answer missing: %+v", answer)
	}
}

func TestEmptyAllowListRefusesEveryone(t *testing.T) {
	r, err := NewResolver(nil, "ep-terminator.mistsys.net", "192.0.2.10", "1.1.1.1:53")
	if err != nil {
		t.Fatal(err)
	}
	query := new(dns.Msg)
	query.SetQuestion("ep-terminator.mistsys.net.", dns.TypeA)
	for _, source := range []string{"192.168.1.20", "127.0.0.1", "203.0.113.9"} {
		if got := r.Resolve(query, net.ParseIP(source)); got.Rcode != dns.RcodeRefused {
			t.Fatalf("%s answered with an empty allow list: %+v", source, got)
		}
	}
	if got := r.Resolve(query, nil); got.Rcode != dns.RcodeRefused {
		t.Fatalf("unknown source answered: %+v", got)
	}
}

func TestParseAllow(t *testing.T) {
	allow, err := ParseAllow(" 192.0.2.0/24, 2001:db8::5 ,::ffff:198.51.100.7,")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.0.2.0/24", "2001:db8::5/128", "198.51.100.7/32"}
	if len(allow) != len(want) {
		t.Fatalf("allow = %v", allow)
	}
	for index, prefix := range allow {
		if prefix.String() != want[index] {
			t.Fatalf("allow[%d] = %s, want %s", index, prefix, want[index])
		}
	}
	private, err := ParseAllow("private")
	if err != nil || len(private) != len(PrivateNetworks) {
		t.Fatalf("private = %v, %v", private, err)
	}
	for _, bad := range []string{"192.0.2.0/33", "not-an-address", "10.0.0.1/8/8"} {
		if _, err := ParseAllow(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func mustAllow(t *testing.T, spec string) []netip.Prefix {
	t.Helper()
	allow, err := ParseAllow(spec)
	if err != nil {
		t.Fatal(err)
	}
	return allow
}

// AP-scoped DNS has no per-AP source pin any more: an AP on a private
// network gets the controller address without being registered by address,
// and public sources are still refused so the resolver is never open.
func TestPrivateSourcesGetControllerAddressWithoutAnyPin(t *testing.T) {
	r, err := NewResolver(PrivateNetworks, "ep-terminator.mistsys.net", "198.51.100.19", "1.1.1.1:53")
	if err != nil {
		t.Fatal(err)
	}
	q := new(dns.Msg)
	q.SetQuestion("ep-terminator.mistsys.net.", dns.TypeA)
	for _, source := range []string{"192.168.15.101", "10.20.30.40", "172.30.66.101", "100.64.1.2", "127.0.0.1", "fd00::5", "fe80::1"} {
		answer := r.Resolve(q, net.ParseIP(source))
		if answer.Rcode != dns.RcodeSuccess || len(answer.Answer) != 1 {
			t.Fatalf("private source %s refused: %+v", source, answer)
		}
	}
	for _, source := range []string{"203.0.113.9", "8.8.8.8", "157.20.112.2", "2001:db8::1"} {
		if answer := r.Resolve(q, net.ParseIP(source)); answer.Rcode != dns.RcodeRefused || len(answer.Answer) != 0 {
			t.Fatalf("public source %s answered: %+v", source, answer)
		}
	}
}
