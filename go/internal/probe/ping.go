package probe

import (
	"context"
	"log/slog"
	"math"
	"net"
	"strconv"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

// Thresholds are the values the failure fallback is built from (THRESHOLD_* in the config).
type Thresholds struct{ Loss, Latency, Jitter, DNS float64 }

// ICMP pings with the unprivileged datagram socket first (works under the container's uid 99 whenever the host's
// net.ipv4.ping_group_range covers the group, as on the Unraid host) and with a raw socket when that is refused.
type ICMP struct {
	T     Thresholds
	Clock Clock
}

func (p ICMP) clock() Clock {
	if p.Clock != nil {
		return p.Clock
	}
	return SystemClock{}
}

func failure(p ICMP, host, addr string) PingResult {
	return PingResult{Host: host, Address: addr, Latency: p.T.Latency * 2, Jitter: p.T.Jitter * 2, Loss: 100,
		Measured: false, SampleTS: p.clock().Now().Unix()}
}

// literal is the address when host is an IP, else "".
func literal(host string) string {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return ""
}

// run pings once; addr is the resolved address even when the run itself failed.
func (p ICMP) run(ctx context.Context, host string, count int, wait time.Duration, privileged bool) (st *probing.Statistics, addr string, err error) {
	pg, err := probing.NewPinger(host)
	if err != nil {
		return nil, "", err
	}
	pg.SetLogger(probing.NoopLogger{})
	if pg.IPAddr() != nil {
		addr = pg.IPAddr().IP.String()
	}
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		pg.SetNetwork("ip6")
	} else {
		pg.SetNetwork("ip4")
	}
	pg.SetPrivileged(privileged)
	pg.Count = count
	pg.Interval = time.Second
	pg.Timeout = time.Duration(count-1)*pg.Interval + wait
	if err := pg.RunWithContext(ctx); err != nil {
		return nil, addr, err
	}
	return pg.Statistics(), addr, nil
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// Ping mirrors run_ping: loss, average latency and jitter (max-min). A target that cannot be measured gets the
// failure values (loss 100, latency and jitter at twice their thresholds). Like iputils' ping, which Python parses:
// times are rounded to 0.001 ms, loss counts every packet that was meant to be sent, and the loss is printed with 6
// significant digits.
func (p ICMP) Ping(ctx context.Context, host string, count int, wait time.Duration) PingResult {
	if count < 1 {
		return failure(p, host, literal(host))
	}
	st, addr, err := p.run(ctx, host, count, wait, false)
	if err != nil {
		st2, addr2, err2 := p.run(ctx, host, count, wait, true)
		if addr == "" {
			addr = addr2
		}
		if err2 != nil {
			slog.Error("ping to " + host + " failed: " + err.Error() + "; privileged: " + err2.Error())
			if addr == "" {
				addr = literal(host)
			}
			return failure(p, host, addr)
		}
		st = st2
	}
	if addr == "" {
		addr = literal(host)
	}
	if st.IPAddr != nil {
		addr = st.IPAddr.IP.String()
	}
	if st.PacketsRecv == 0 {
		return failure(p, host, addr)
	}
	loss := float64(count-st.PacketsRecv) / float64(count) * 100
	if loss < 0 {
		loss = 0
	}
	loss, _ = strconv.ParseFloat(strconv.FormatFloat(loss, 'g', 6, 64), 64)
	ms := func(d time.Duration) float64 { return round3(float64(d) / float64(time.Millisecond)) }
	return PingResult{Host: host, Address: addr, Latency: ms(st.AvgRtt), Jitter: round3(ms(st.MaxRtt) - ms(st.MinRtt)), Loss: loss,
		Measured: true, SampleTS: p.clock().Now().Unix()}
}
