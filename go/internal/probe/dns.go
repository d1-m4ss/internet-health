package probe

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/miekg/dns"
)

// DNSClient queries the servers directly (no system resolver).
type DNSClient struct {
	Lifetime time.Duration // total time for one lookup (3 s in the Python app)
	Attempt  time.Duration // one try (dnspython's default timeout is 2 s)
	Port     string        // "53"; tests point it at a local server
}

func (c DNSClient) defaults() (time.Duration, time.Duration, string) {
	l, a, p := c.Lifetime, c.Attempt, c.Port
	if l == 0 {
		l = 3 * time.Second
	}
	if a == 0 {
		a = 2 * time.Second
	}
	if p == "" {
		p = "53"
	}
	return l, a, p
}

// lookup asks one server for the A record. It reports whether the server ANSWERED: NOERROR (also without records)
// and NXDOMAIN count, as in measure_dns_latency; SERVFAIL, REFUSED and silence do not.
func (c DNSClient) lookup(ctx context.Context, domain, server string) (bool, string) {
	lifetime, attempt, port := c.defaults()
	deadline := time.Now().Add(lifetime)
	addr := net.JoinHostPort(server, port)
	msg := new(dns.Msg)
	msg.SetQuestion(dns.Fqdn(domain), dns.TypeA)
	last := "Timeout"
	for time.Now().Before(deadline) {
		remaining := time.Until(deadline)
		if remaining > attempt {
			remaining = attempt
		}
		cl := &dns.Client{Timeout: remaining}
		resp, _, err := cl.ExchangeContext(ctx, msg, addr)
		if err == nil && resp.Truncated {
			tcp := &dns.Client{Net: "tcp", Timeout: remaining}
			resp, _, err = tcp.ExchangeContext(ctx, msg, addr)
		}
		if err != nil {
			var ne net.Error
			if ctx.Err() != nil || !errors.As(err, &ne) || !ne.Timeout() {
				// dnspython gives up on a server that refuses or is unreachable at once instead of retrying
				return false, "NoNameservers: " + err.Error()
			}
			last = "Timeout: " + err.Error()
			continue
		}
		switch resp.Rcode {
		case dns.RcodeSuccess, dns.RcodeNameError:
			return true, ""
		default:
			return false, "NoNameservers: " + dns.RcodeToString[resp.Rcode]
		}
	}
	return false, last
}

// Measure is measure_dns_latency_multi: per domain the mean of the answered queries, then the mean over the domains
// that answered.
func (c DNSClient) Measure(ctx context.Context, domains []string, server string, count int) DNSResult {
	res := DNSResult{}
	var perDomain []float64
	for _, d := range domains {
		var times []float64
		for i := 0; i < count; i++ {
			start := time.Now()
			ok, errText := c.lookup(ctx, d, server)
			if !ok {
				res.LastError = trim(errText, 160)
				continue
			}
			times = append(times, float64(time.Since(start))/float64(time.Millisecond))
			res.Answers++
		}
		if len(times) > 0 {
			perDomain = append(perDomain, mean(times))
		}
	}
	if len(perDomain) > 0 {
		m := mean(perDomain)
		res.Latency = &m
	}
	return res
}

func trim(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func mean(v []float64) float64 {
	s := 0.0
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}
