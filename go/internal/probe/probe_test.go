package probe

import (
	"context"
	"encoding/json"
	"math"
	"net"
	"os"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestComputeScoreGolden(t *testing.T) {
	raw, err := os.ReadFile("../../../tests/golden/compute_score.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		In  [4]float64 `json:"in"`
		Out float64    `json:"out"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) != 320 {
		t.Fatalf("%v %d", err, len(cases))
	}
	w := Weights{0.6, 0.15, 0.2, 0.05}
	th := Thresholds{Loss: 5, Latency: 100, Jitter: 30, DNS: 100}
	for _, c := range cases {
		got := ComputeScore(c.In[0], c.In[1], c.In[2], c.In[3], w, th)
		if math.Abs(got-c.Out) > 1e-9 {
			t.Fatalf("%v: got %v want %v", c.In, got, c.Out)
		}
	}
}

func TestPingUnreachableFallback(t *testing.T) {
	p := ICMP{T: Thresholds{Latency: 100, Jitter: 30}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := p.Ping(ctx, "192.0.2.1", 1, time.Second) // TEST-NET-1: never answers
	if r.Loss != 100 || r.Measured || r.Latency != 200 || r.Jitter != 60 || r.Address != "192.0.2.1" {
		t.Fatalf("%+v", r)
	}
}

func TestPingUnknownHostFallback(t *testing.T) {
	p := ICMP{T: Thresholds{Latency: 100, Jitter: 30}}
	r := p.Ping(context.Background(), "no-such-host.invalid", 1, time.Second)
	if r.Loss != 100 || r.Measured || r.Address != "" {
		t.Fatalf("%+v", r)
	}
}

func TestPingLoopback(t *testing.T) {
	p := ICMP{T: Thresholds{Latency: 100, Jitter: 30}}
	r := p.Ping(context.Background(), "127.0.0.1", 2, time.Second)
	if !r.Measured {
		t.Skip("ICMP sockets are not permitted here (net.ipv4.ping_group_range)")
	}
	if r.Loss != 0 || r.Address != "127.0.0.1" || r.Latency <= 0 || r.Jitter < 0 {
		t.Fatalf("%+v", r)
	}
}

// fakeDNS answers with rcode for every query (or stays silent) and returns its port.
func fakeDNS(t *testing.T, rcode int, silent bool) string {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		if silent {
			return
		}
		m := new(dns.Msg)
		m.SetRcode(r, rcode)
		w.WriteMsg(m)
	})}
	go srv.ActivateAndServe()
	t.Cleanup(func() { srv.Shutdown() })
	_, port, _ := net.SplitHostPort(pc.LocalAddr().String())
	return port
}

func TestDNSAnswersAndRcodes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rcode  int
		silent bool
		ok     bool
	}{{"noerror", dns.RcodeSuccess, false, true}, {"nxdomain counts", dns.RcodeNameError, false, true},
		{"servfail does not", dns.RcodeServerFailure, false, false}, {"refused does not", dns.RcodeRefused, false, false}} {
		port := fakeDNS(t, tc.rcode, tc.silent)
		c := DNSClient{Port: port, Lifetime: time.Second, Attempt: 500 * time.Millisecond}
		r := c.Measure(context.Background(), []string{"example.com"}, "127.0.0.1", 3)
		if (r.Latency != nil) != tc.ok || (r.Answers == 3) != tc.ok || (!tc.ok && r.LastError == "") {
			t.Fatalf("%s: %+v", tc.name, r)
		}
	}
}

func TestDNSSilentServer(t *testing.T) {
	port := fakeDNS(t, 0, true)
	c := DNSClient{Port: port, Lifetime: 600 * time.Millisecond, Attempt: 300 * time.Millisecond}
	r := c.Measure(context.Background(), []string{"example.com"}, "127.0.0.1", 1)
	if r.Latency != nil || r.Answers != 0 || r.LastError == "" {
		t.Fatalf("%+v", r)
	}
}

func TestPingCountBelowOneIsAFailureNotACrash(t *testing.T) {
	p := ICMP{T: Thresholds{Latency: 100, Jitter: 30}}
	for _, n := range []int{0, -1} {
		r := p.Ping(context.Background(), "127.0.0.1", n, time.Second)
		if r.Loss != 100 || r.Measured || r.Address != "127.0.0.1" {
			t.Fatalf("count %d: %+v", n, r)
		}
	}
}

func TestDNSRefusingServerDoesNotHammer(t *testing.T) {
	// a closed UDP port answers with ICMP port-unreachable: the lookup must give up at once, not retry for 3 s
	pc, _ := net.ListenPacket("udp", "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(pc.LocalAddr().String())
	pc.Close()
	c := DNSClient{Port: port, Lifetime: 3 * time.Second, Attempt: time.Second}
	start := time.Now()
	r := c.Measure(context.Background(), []string{"example.com"}, "127.0.0.1", 1)
	if r.Latency != nil || r.Answers != 0 || time.Since(start) > time.Second {
		t.Fatalf("%+v after %v", r, time.Since(start))
	}
}
