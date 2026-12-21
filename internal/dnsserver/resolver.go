package dnsserver

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/miekg/dns"
)

type Resolver struct {
	allow    []netip.Prefix
	hostname string
	targetIP net.IP
	upstream string
	exchange func(*dns.Msg, string) (*dns.Msg, time.Duration, error)
}

// PrivateNetworks are the sources AP-scoped DNS answers by default:
// loopback, RFC 1918, shared address space (RFC 6598), link-local and IPv6
// unique local addresses. APs query it from the network they sit on, and
// refusing public sources keeps it from being an open resolver. An AP is
// never allowed by its own address: that changes with DHCP and NAT.
var PrivateNetworks = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

// ParseAllow reads a comma-separated list of prefixes or addresses (the
// -dns-allow flag). The word "private" stands for PrivateNetworks.
func ParseAllow(spec string) ([]netip.Prefix, error) {
	var allow []netip.Prefix
	for _, field := range strings.Split(spec, ",") {
		field = strings.TrimSpace(field)
		switch {
		case field == "":
		case strings.EqualFold(field, "private"):
			allow = append(allow, PrivateNetworks...)
		case strings.Contains(field, "/"):
			prefix, err := netip.ParsePrefix(field)
			if err != nil {
				return nil, fmt.Errorf("AP DNS allow %q: %w", field, err)
			}
			allow = append(allow, netip.PrefixFrom(prefix.Addr().Unmap(), unmappedBits(prefix)).Masked())
		default:
			address, err := netip.ParseAddr(field)
			if err != nil {
				return nil, fmt.Errorf("AP DNS allow %q: %w", field, err)
			}
			address = address.Unmap().WithZone("")
			allow = append(allow, netip.PrefixFrom(address, address.BitLen()))
		}
	}
	return allow, nil
}

// unmappedBits is a prefix's length once an IPv4-mapped address is unmapped.
func unmappedBits(prefix netip.Prefix) int {
	if prefix.Addr().Is4In6() {
		return max(prefix.Bits()-96, 0)
	}
	return prefix.Bits()
}

// NewResolver answers hostname with targetIP, and forwards every other
// question to upstream, for sources inside allow; everyone else is refused.
func NewResolver(allow []netip.Prefix, hostname, targetIP, upstream string) (*Resolver, error) {
	target := net.ParseIP(targetIP).To4()
	if target == nil || hostname == "" {
		return nil, errors.New("invalid AP DNS configuration")
	}
	if _, _, err := net.SplitHostPort(upstream); err != nil {
		return nil, err
	}
	client := &dns.Client{Net: "udp", Timeout: 3 * time.Second}
	return &Resolver{
		allow: append([]netip.Prefix(nil), allow...), hostname: strings.ToLower(dns.Fqdn(hostname)),
		targetIP: target, upstream: upstream, exchange: client.Exchange,
	}, nil
}

// allows reports whether source may use AP DNS.
func (r *Resolver) allows(source net.IP) bool {
	address, ok := netip.AddrFromSlice(source)
	if !ok {
		return false
	}
	address = address.Unmap()
	for _, prefix := range r.allow {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func (r *Resolver) Resolve(query *dns.Msg, source net.IP) *dns.Msg {
	answer := new(dns.Msg)
	answer.SetReply(query)
	answer.RecursionAvailable = true
	if !r.allows(source) {
		answer.Rcode = dns.RcodeRefused
		return answer
	}
	if query.Opcode != dns.OpcodeQuery || len(query.Question) != 1 {
		answer.Rcode = dns.RcodeFormatError
		return answer
	}
	question := query.Question[0]
	if strings.ToLower(question.Name) == r.hostname {
		answer.Authoritative = true
		if question.Qtype == dns.TypeA && question.Qclass == dns.ClassINET {
			answer.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: question.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30},
				A:   r.targetIP,
			}}
		}
		return answer
	}
	forwarded, _, err := r.exchange(query, r.upstream)
	if err != nil || forwarded == nil {
		answer.Rcode = dns.RcodeServerFailure
		return answer
	}
	forwarded.Id = query.Id
	return forwarded
}

func (r *Resolver) ServeDNS(writer dns.ResponseWriter, query *dns.Msg) {
	var source net.IP
	switch addr := writer.RemoteAddr().(type) {
	case *net.UDPAddr:
		source = addr.IP
	case *net.TCPAddr:
		source = addr.IP
	}
	_ = writer.WriteMsg(r.Resolve(query, source))
}
