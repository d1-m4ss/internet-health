package api

import (
	"fmt"
	"net/http"
	"net/netip"
	"strconv"

	"github.com/d1-m4ss/internet-health/internal/history"
	"github.com/d1-m4ss/internet-health/internal/pyfmt"
)

// badRequest answers like werkzeug's BadRequest(description): an HTML page, not JSON.
func badRequest(w http.ResponseWriter, description string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(400)
	fmt.Fprint(w, pyfmt.BadRequestHTML(description))
}

// period is period(): ?range= seconds between 1 and MaxRange.
func period(w http.ResponseWriter, r *http.Request, def int64) (int64, bool) {
	raw := r.URL.Query()
	v := def
	if raw.Has("range") {
		n, ok := pyfmt.Int(raw.Get("range"))
		if !ok || n < 1 || n > history.MaxRange {
			badRequest(w, fmt.Sprintf("range must be seconds between 1 and %d", history.MaxRange))
			return 0, false
		}
		v = n
	}
	return v, true
}

// window is window(): `range` seconds back from now, or the absolute window from..to (epoch seconds).
func (d Deps) window(w http.ResponseWriter, r *http.Request, def int64) (int64, *int64, bool) {
	q := r.URL.Query()
	if !q.Has("from") && !q.Has("to") {
		sec, ok := period(w, r, def)
		return sec, nil, ok
	}
	f, ok1 := pyfmt.Int(q.Get("from"))
	t, ok2 := pyfmt.Int(q.Get("to"))
	if !q.Has("from") || !q.Has("to") || !ok1 || !ok2 {
		badRequest(w, "from and to must both be epoch seconds")
		return 0, nil, false
	}
	if now := d.Now().Unix(); t > now {
		t = now
	}
	if !(0 < f && f < t) || t-f > history.MaxRange {
		badRequest(w, fmt.Sprintf("the window must be positive and at most %d seconds", history.MaxRange))
		return 0, nil, false
	}
	return t - f, &t, true
}

// wanArg is wan_arg(): ?wan_ip=<address>&wan_isp=<provider>.
func wanArg(w http.ResponseWriter, r *http.Request) (*history.WAN, bool) {
	q := r.URL.Query()
	if !q.Has("wan_ip") {
		return nil, true
	}
	addr, provider := q.Get("wan_ip"), q.Get("wan_isp")
	if addr != "" {
		ip, err := netip.ParseAddr(addr)
		if err != nil {
			badRequest(w, "wan_ip must be an IP address (or empty) and wan_isp at most 120 characters")
			return nil, false
		}
		addr = ip.String()
	}
	if len([]rune(provider)) > 120 {
		badRequest(w, "wan_ip must be an IP address (or empty) and wan_isp at most 120 characters")
		return nil, false
	}
	return &history.WAN{Address: addr, Provider: provider}, true
}

func serverError(w http.ResponseWriter, err error) {
	JSON(w, 500, map[string]string{"error": err.Error()})
}

func intArg(r *http.Request, name string, def int64) int64 {
	if n, ok := pyfmt.Int(r.URL.Query().Get(name)); ok && r.URL.Query().Has(name) {
		return n
	}
	return def
}

func fnull(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func snull(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func (d Deps) registerHistory(mux *http.ServeMux) {
	rd := d.History
	mux.HandleFunc("GET /api/score/recent", func(w http.ResponseWriter, r *http.Request) {
		limit := intArg(r, "limit", 2880)
		rows, err := d.Store.FetchRecent(int(limit))
		if err != nil {
			serverError(w, err)
			return
		}
		ts := make([]int64, len(rows))
		for i, m := range rows {
			ts[i] = m.TS
		}
		dns, err := d.Store.FetchDNSForTimestamps(ts)
		if err != nil {
			serverError(w, err)
			return
		}
		data := make([]map[string]any, 0, len(rows))
		for _, m := range rows {
			item := map[string]any{"ts": m.TS, "iso": pyfmt.ISO(m.TS), "avg_latency_ms": fnull(m.Latency), "avg_jitter_ms": fnull(m.Jitter),
				"avg_loss_pct": fnull(m.Loss), "avg_dns_latency_ms": fnull(m.DNSLatency), "score": fnull(m.Score)}
			if per, ok := dns[m.TS]; ok {
				item["dns_per_server"] = per
			}
			data = append(data, item)
		}
		JSON(w, 200, map[string]any{"data": data})
	})
	mux.HandleFunc("GET /api/score/latest", func(w http.ResponseWriter, r *http.Request) {
		m, err := d.Store.FetchLatest()
		if err != nil {
			serverError(w, err)
			return
		}
		if m == nil {
			JSON(w, 200, map[string]any{"data": nil})
			return
		}
		JSON(w, 200, map[string]any{"data": map[string]any{"ts": m.TS, "iso": pyfmt.ISO(m.TS), "avg_latency_ms": fnull(m.Latency),
			"avg_jitter_ms": fnull(m.Jitter), "avg_loss_pct": fnull(m.Loss), "avg_dns_latency_ms": fnull(m.DNSLatency), "score": fnull(m.Score)}})
	})
	mux.HandleFunc("GET /api/speedtest/history", func(w http.ResponseWriter, r *http.Request) {
		rows, err := d.Store.FetchSpeedtests(int(intArg(r, "limit", 100)))
		if err != nil {
			serverError(w, err)
			return
		}
		tests := make([]map[string]any, 0, len(rows))
		for _, t := range rows {
			tests = append(tests, map[string]any{"ts": t.TS, "iso": pyfmt.ISO(t.TS), "ping_ms": fnull(t.PingMS), "download_mbps": fnull(t.DownMbps),
				"upload_mbps": fnull(t.UpMbps), "server_id": snull(t.ServerID), "server_name": snull(t.ServerName), "server_host": snull(t.ServerHost),
				"server_country": snull(t.ServerCountry), "backend": backendOrPython(t.Backend)})
		}
		JSON(w, 200, map[string]any{"tests": tests})
	})
	mux.HandleFunc("GET /api/speedtest/latest", func(w http.ResponseWriter, r *http.Request) {
		t, err := d.Store.FetchLatestSpeedtest()
		if err != nil {
			serverError(w, err)
			return
		}
		if t == nil {
			JSON(w, 200, map[string]any{"result": nil})
			return
		}
		JSON(w, 200, map[string]any{"result": map[string]any{"ts": t.TS, "iso": pyfmt.ISO(t.TS), "ping_ms": fnull(t.PingMS),
			"download_mbps": fnull(t.DownMbps), "upload_mbps": fnull(t.UpMbps), "backend": backendOrPython(t.Backend),
			"server": map[string]any{"id": snull(t.ServerID), "name": snull(t.ServerName), "host": snull(t.ServerHost), "country": snull(t.ServerCountry)}}})
	})
	mux.HandleFunc("GET /api/speedtest/series", func(w http.ResponseWriter, r *http.Request) {
		var seconds int64
		var end *int64
		if r.URL.Query().Get("range") == "all" {
			seconds = 20 * 365 * 86400
		} else {
			var ok bool
			if seconds, end, ok = d.window(w, r, 7*86400); !ok {
				return
			}
		}
		rows, err := rd.SpeedtestSeries(seconds, end, 2000)
		if err != nil {
			serverError(w, err)
			return
		}
		JSON(w, 200, map[string]any{"tests": rows, "range": seconds})
	})
	mux.HandleFunc("GET /api/targets/recent", func(w http.ResponseWriter, r *http.Request) {
		sec, end, ok := d.window(w, r, 3600)
		if !ok {
			return
		}
		wan, ok := wanArg(w, r)
		if !ok {
			return
		}
		rows, err := rd.RecentTargets(sec, end, wan)
		if err != nil {
			serverError(w, err)
			return
		}
		started, _ := rd.StartedAt()
		JSON(w, 200, map[string]any{"data": rows, "started_at": started})
	})
	mux.HandleFunc("GET /api/wan/sources", func(w http.ResponseWriter, r *http.Request) {
		sec, end, ok := d.window(w, r, 3600)
		if !ok {
			return
		}
		out, err := rd.WANSources(sec, end)
		if err != nil {
			serverError(w, err)
			return
		}
		JSON(w, 200, out)
	})
	mux.HandleFunc("GET /api/targets/history", func(w http.ResponseWriter, r *http.Request) {
		sec, end, ok := d.window(w, r, 3600)
		if !ok {
			return
		}
		wan, ok := wanArg(w, r)
		if !ok {
			return
		}
		var addr *string
		if r.URL.Query().Has("address") {
			a := r.URL.Query().Get("address")
			addr = &a
		}
		rows, err := rd.TargetHistory(r.URL.Query().Get("target"), sec, addr, end, wan)
		if err != nil {
			serverError(w, err)
			return
		}
		JSON(w, 200, map[string]any{"data": rows})
	})
	mux.HandleFunc("GET /api/history", func(w http.ResponseWriter, r *http.Request) {
		sec, end, ok := d.window(w, r, 3600)
		if !ok {
			return
		}
		wan, ok := wanArg(w, r)
		if !ok {
			return
		}
		rows, err := rd.History(sec, end, wan)
		if err != nil {
			serverError(w, err)
			return
		}
		JSON(w, 200, map[string]any{"data": rows})
	})
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		sec, end, ok := d.window(w, r, 86400)
		if !ok {
			return
		}
		rows, err := rd.Events(sec, end)
		if err != nil {
			serverError(w, err)
			return
		}
		JSON(w, 200, map[string]any{"data": rows})
	})
	mux.HandleFunc("GET /api/loss", func(w http.ResponseWriter, r *http.Request) {
		sec, end, ok := d.window(w, r, 3600)
		if !ok {
			return
		}
		wan, ok := wanArg(w, r)
		if !ok {
			return
		}
		report, truncated, err := rd.LossReport(sec, end, r.URL.Query().Get("target"), wan)
		if err != nil {
			serverError(w, err)
			return
		}
		JSON(w, 200, map[string]any{"data": report, "truncated": truncated})
	})
	mux.HandleFunc("GET /api/export/targets.csv", func(w http.ResponseWriter, r *http.Request) {
		sec, end, ok := d.window(w, r, 86400)
		if !ok {
			return
		}
		content, truncated, err := rd.ExportCSV(sec, end)
		if err != nil {
			serverError(w, err)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/csv; charset=utf-8")
		h.Set("Content-Disposition", `attachment; filename="netprobe-targets.csv"`)
		h.Set("X-Export-Truncated", strconv.FormatBool(truncated))
		h.Set("X-Export-Row-Limit", "50000")
		w.Write([]byte(content))
	})
}

func backendOrPython(b *string) string {
	if b == nil || *b == "" {
		return "python"
	}
	return *b
}
