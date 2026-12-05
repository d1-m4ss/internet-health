package probe

import (
	"context"
	"log/slog"
	"net"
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

func (p ICMP) run(ctx context.Context, host string, count int, wait time.Duration, privileged bool) (*probing.Statistics, error) {
	pg, err := probing.NewPinger(host)
	if err != nil {
		return nil, err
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
		return nil, err
	}
	return pg.Statistics(), nil
}

// Ping mirrors run_ping: loss, average latency and jitter (max-min). A target that cannot be measured gets the
// failure values (loss 100, latency and jitter at twice their thresholds).
func (p ICMP) Ping(ctx context.Context, host string, count int, wait time.Duration) PingResult {
	st, err := p.run(ctx, host, count, wait, false)
	if err != nil {
		st2, err2 := p.run(ctx, host, count, wait, true)
		if err2 != nil {
			slog.Error("ping to " + host + " failed: " + err.Error() + "; privileged: " + err2.Error())
			return failure(p, host, literal(host))
		}
		st = st2
	}
	addr := literal(host)
	if st.IPAddr != nil {
		addr = st.IPAddr.IP.String()
	}
	if st.PacketsSent == 0 || st.PacketsRecv == 0 {
		slog.Info("ping " + host + " -> no reply")
		r := failure(p, host, addr)
		return r
	}
	loss := float64(st.PacketsSent-st.PacketsRecv) / float64(st.PacketsSent) * 100
	if loss < 0 {
		loss = 0
	}
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	return PingResult{Host: host, Address: addr, Latency: ms(st.AvgRtt), Jitter: ms(st.MaxRtt - st.MinRtt), Loss: loss,
		Measured: true, SampleTS: p.clock().Now().Unix()}
}
