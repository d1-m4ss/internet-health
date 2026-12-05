// Package history answers the read-only history queries of the API (np_targets, np_events, measurements ...).
// Rows are generic maps so that integers stay integers and NULLs stay null, exactly as sqlite3.Row gives them in Python.
package history

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/d1-m4ss/internet-health/internal/pyfmt"
	"github.com/d1-m4ss/internet-health/internal/store"
)

// Limits copied from netprobe_extensions.py.
const (
	MaxRange     = 31 * 86400
	LossGap      = 180
	LossEpisodes = 100
	LossRows     = 400000
	TurboOutages = 100
	ExportRows   = 50000
	speedMaxMS   = 60000
	upperBound   = int64(1) << 53
)

// Row is one result row.
type Row = map[string]any

// WAN selects one WAN source; nil means no filter, an empty Address means samples recorded without a known WAN.
type WAN struct{ Address, Provider string }

// Reader is the query side.
type Reader struct {
	Store *store.Store
	Now   func() int64
	// CurrentWAN returns the cached public address and provider (ok=false when unknown); set by the WAN watcher.
	CurrentWAN func() (ip string, isp *string, ok bool)
}

// queryRows runs a query and returns generic rows.
func queryRows(db *sql.DB, q string, args ...any) ([]Row, error) {
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	out := []Row{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		r := Row{}
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				vals[i] = string(b)
			}
			r[c] = vals[i]
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (r *Reader) bounds(seconds int64, end *int64) (int64, int64) {
	if end != nil {
		return *end - seconds, *end
	}
	return r.Now() - seconds, upperBound
}

func wanFilter(w *WAN) (string, []any) {
	if w == nil {
		return "", nil
	}
	if w.Address == "" {
		return " AND wan_ip IS NULL", nil
	}
	return " AND wan_ip=? AND COALESCE(wan_isp,'')=?", []any{w.Address, w.Provider}
}

func argsOf(parts ...any) []any { return parts }

// StartedAt is the first stored sample time (null when there is none).
func (r *Reader) StartedAt() (any, error) {
	var v sql.NullInt64
	if err := r.Store.R.QueryRow("SELECT MIN(ts) FROM np_targets").Scan(&v); err != nil {
		return nil, err
	}
	if !v.Valid {
		return nil, nil
	}
	return v.Int64, nil
}

// RecentTargets is recent_targets.
func (r *Reader) RecentTargets(seconds int64, end *int64, wan *WAN) ([]Row, error) {
	start, upper := r.bounds(seconds, end)
	wsql, wargs := wanFilter(wan)
	db := r.Store.R
	rows, err := queryRows(db, `SELECT target,COUNT(*) samples,AVG(latency) avg_latency,
        MAX(latency) max_latency,AVG(loss) avg_loss,MAX(loss) max_loss
        FROM np_targets WHERE ts>=? AND ts<=?`+wsql+" GROUP BY target ORDER BY target", append(argsOf(start, upper), wargs...)...)
	if err != nil {
		return nil, err
	}
	out := []Row{}
	for _, agg := range rows {
		target := agg["target"]
		latestRows, err := queryRows(db, "SELECT * FROM np_targets WHERE target=? ORDER BY ts DESC,id DESC LIMIT 1", target)
		if err != nil || len(latestRows) == 0 {
			return nil, err
		}
		latest := latestRows[0]
		for k, v := range agg {
			latest[k] = v
		}
		st, err := queryRows(db, "SELECT active,candidate,streak FROM np_state WHERE target=?", target)
		if err != nil {
			return nil, err
		}
		if len(st) > 0 {
			latest["state"], latest["candidate"], latest["streak"] = st[0]["active"], st[0]["candidate"], st[0]["streak"]
		} else {
			latest["state"], latest["candidate"], latest["streak"] = "UNKNOWN", "UNKNOWN", int64(0)
		}
		latest["addresses"], err = queryRows(db, `SELECT address,COUNT(*) samples,
            AVG(latency) avg_latency,MAX(latency) max_latency,AVG(loss) avg_loss,MAX(loss) max_loss
            FROM np_targets WHERE target=? AND ts>=? AND ts<=?`+wsql+" GROUP BY address", append(argsOf(target, start, upper), wargs...)...)
		if err != nil {
			return nil, err
		}
		latest["wan_sources"], err = queryRows(db, `SELECT wan_ip,wan_isp,COUNT(*) samples,
            AVG(latency) avg_latency,MAX(latency) max_latency,AVG(loss) avg_loss,MAX(loss) max_loss
            FROM np_targets WHERE target=? AND ts>=? AND ts<=? GROUP BY wan_ip,wan_isp
            ORDER BY samples DESC,wan_ip,wan_isp`, target, start, upper)
		if err != nil {
			return nil, err
		}
		out = append(out, latest)
	}
	return out, nil
}

// WANSources is wan_sources.
func (r *Reader) WANSources(seconds int64, end *int64) (Row, error) {
	start, upper := r.bounds(seconds, end)
	rows, err := queryRows(r.Store.R, `SELECT wan_ip,wan_isp,COUNT(*) samples,MIN(ts) first_ts,MAX(ts) last_ts
        FROM np_targets WHERE ts>=? AND ts<=? GROUP BY wan_ip,wan_isp ORDER BY last_ts DESC,wan_ip`, start, upper)
	if err != nil {
		return nil, err
	}
	var current any
	if r.CurrentWAN != nil {
		if ip, isp, ok := r.CurrentWAN(); ok && ip != "" {
			var p any
			if isp != nil {
				p = *isp
			}
			current = Row{"wan_ip": ip, "wan_isp": p}
		}
	}
	return Row{"sources": rows, "current": current}, nil
}

func step(seconds int64) int64 {
	s := int64(math.Ceil(float64(seconds) / 599))
	if s < 1 {
		s = 1
	}
	return s
}

// TargetHistory is target_history.
func (r *Reader) TargetHistory(target string, seconds int64, address *string, end *int64, wan *WAN) ([]Row, error) {
	st := step(seconds)
	start, upper := r.bounds(seconds, end)
	wsql, wargs := wanFilter(wan)
	cond := "target=?"
	params := argsOf(st, start, upper, target)
	if address != nil {
		cond = "target=? AND address=?"
		params = append(params, *address)
	}
	return queryRows(r.Store.R, `SELECT CAST(ts/? AS INTEGER) bucket,MAX(ts) ts,
        AVG(latency) latency,AVG(jitter) jitter,AVG(loss) loss,MAX(loss) max_loss,
        CASE WHEN COUNT(DISTINCT address)=1 THEN MAX(address) ELSE NULL END address
        FROM np_targets WHERE ts>=? AND ts<=? AND `+cond+wsql+" GROUP BY bucket ORDER BY bucket", append(params, wargs...)...)
}

func attachDNS(rows []Row, dns map[int64]Row) {
	for _, row := range rows {
		b, _ := row["bucket"].(int64)
		delete(row, "bucket")
		d := dns[b]
		if d == nil {
			d = Row{}
		}
		row["dns_per_server"] = d
		row["iso"] = pyfmt.ISOAny(row["ts"])
	}
}

// History is history.
func (r *Reader) History(seconds int64, end *int64, wan *WAN) ([]Row, error) {
	st := step(seconds)
	start, upper := r.bounds(seconds, end)
	db := r.Store.R
	dns := map[int64]Row{}
	if wan != nil {
		wsql, wargs := wanFilter(wan)
		rows, err := queryRows(db, `SELECT CAST(ts/? AS INTEGER) bucket,MAX(ts) ts,
            AVG(CASE WHEN kind='ping' THEN latency END) avg_latency_ms,
            AVG(CASE WHEN kind='ping' THEN jitter END) avg_jitter_ms,
            AVG(CASE WHEN kind='ping' THEN loss END) avg_loss_pct,
            MAX(CASE WHEN kind='ping' THEN loss END) max_loss_pct,
            AVG(CASE WHEN kind='dns' THEN latency END) avg_dns_latency_ms
            FROM np_targets WHERE ts>=? AND ts<=?`+wsql+" GROUP BY bucket ORDER BY bucket", append(argsOf(st, start, upper), wargs...)...)
		if err != nil {
			return nil, err
		}
		d, err := queryRows(db, `SELECT CAST(ts/? AS INTEGER) bucket,target,AVG(latency) latency
            FROM np_targets WHERE ts>=? AND ts<=? AND kind='dns'`+wsql+" GROUP BY bucket,target", append(argsOf(st, start, upper), wargs...)...)
		if err != nil {
			return nil, err
		}
		for _, x := range d {
			b := x["bucket"].(int64)
			if dns[b] == nil {
				dns[b] = Row{}
			}
			dns[b][dropChars(x["target"].(string), 4)] = x["latency"] // r["target"][4:] drops "dns:"
		}
		attachDNS(rows, dns)
		for _, row := range rows {
			row["score"] = nil
		}
		return rows, nil
	}
	rows, err := queryRows(db, `SELECT CAST(ts/? AS INTEGER) bucket,MAX(ts) ts,
        AVG(avg_latency_ms) avg_latency_ms,AVG(avg_jitter_ms) avg_jitter_ms,
        AVG(avg_loss_pct) avg_loss_pct,MAX(avg_loss_pct) max_loss_pct,
        AVG(avg_dns_latency_ms) avg_dns_latency_ms,AVG(score) score
        FROM measurements WHERE ts>=? AND ts<=? GROUP BY bucket ORDER BY bucket`, st, start, upper)
	if err != nil {
		return nil, err
	}
	d, err := queryRows(db, `SELECT CAST(ts/? AS INTEGER) bucket,server_ip,AVG(latency_ms) latency
        FROM dns_measurements WHERE ts>=? AND ts<=? GROUP BY bucket,server_ip`, st, start, upper)
	if err != nil {
		return nil, err
	}
	for _, x := range d {
		b := x["bucket"].(int64)
		if dns[b] == nil {
			dns[b] = Row{}
		}
		dns[b][x["server_ip"].(string)] = x["latency"]
	}
	attachDNS(rows, dns)
	return rows, nil
}

// Events is events.
func (r *Reader) Events(seconds int64, end *int64) ([]Row, error) {
	start, upper := r.bounds(seconds, end)
	rows, err := queryRows(r.Store.R, "SELECT * FROM np_events WHERE ts>=? AND ts<=? ORDER BY ts DESC,id DESC LIMIT 200", start, upper)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		for _, k := range []string{"reasons", "metrics"} {
			var v any
			dec := json.NewDecoder(strings.NewReader(row[k].(string)))
			dec.UseNumber()
			if err := dec.Decode(&v); err != nil {
				return nil, fmt.Errorf("event %v: %s is not JSON", row["id"], k)
			}
			row[k] = v
		}
	}
	return rows, nil
}

// Outages is outages (the Turbo outage list).
func (r *Reader) Outages(start, upper int64) ([]Row, error) {
	rows, err := queryRows(r.Store.R, `SELECT id,start_ts,end_ts,kind,status FROM np_outages
        WHERE start_ts<=? AND COALESCE(end_ts,last_ts)>=? ORDER BY start_ts DESC,id DESC LIMIT ?`, upper, start, TurboOutages)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if end, ok := row["end_ts"].(int64); ok {
			row["duration"] = end - row["start_ts"].(int64)
		} else {
			row["duration"] = nil
		}
	}
	return rows, nil
}

type lossStat struct {
	target                   string
	samples, lossy, episodes int64
	lossSum, maxLoss         float64
	open                     *lossEpisode
}

type lossEpisode struct {
	target     string
	start, end int64
	peak, sum  float64
	samples    int64
}

// LossReport is loss_report; the bool is "truncated" (the episode list was cut).
func (r *Reader) LossReport(seconds int64, end *int64, target string, wan *WAN) (Row, bool, error) {
	start, upper := r.bounds(seconds, end)
	q := "SELECT target,ts,loss FROM np_targets WHERE kind='ping' AND loss IS NOT NULL AND ts>=? AND ts<=?"
	params := argsOf(start, upper)
	if target != "" {
		q += " AND target=?"
		params = append(params, target)
	}
	wsql, wargs := wanFilter(wan)
	db := r.Store.R
	rows, err := db.Query(q+wsql+fmt.Sprintf(" ORDER BY target,ts LIMIT %d", LossRows+1), append(params, wargs...)...)
	if err != nil {
		return nil, false, err
	}
	type sample struct {
		target string
		ts     int64
		loss   float64
	}
	var data []sample
	for rows.Next() {
		var s sample
		if err := rows.Scan(&s.target, &s.ts, &s.loss); err != nil {
			rows.Close()
			return nil, false, err
		}
		data = append(data, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	wq := `SELECT wan_ip, COALESCE(wan_isp,'') AS wan_isp, COUNT(*) AS samples, SUM(loss>0) AS lossy,
        AVG(loss) AS avg_loss, MAX(loss) AS max_loss, MIN(ts) AS first_ts, MAX(ts) AS last_ts
        FROM np_targets WHERE kind='ping' AND loss IS NOT NULL AND ts>=? AND ts<=?`
	wp := argsOf(start, upper)
	if target != "" {
		wq += " AND target=?"
		wp = append(wp, target)
	}
	byWAN, err := queryRows(db, wq+" GROUP BY wan_ip, COALESCE(wan_isp,'') ORDER BY samples DESC", wp...)
	if err != nil {
		return nil, false, err
	}
	rowsCapped := len(data) > LossRows
	if rowsCapped {
		data = data[:LossRows]
	}
	per := map[string]*lossStat{}
	var order []string
	var episodes []*lossEpisode
	for _, d := range data {
		st := per[d.target]
		if st == nil {
			st = &lossStat{target: d.target}
			per[d.target] = st
			order = append(order, d.target)
		}
		st.samples++
		st.lossSum += d.loss
		st.maxLoss = math.Max(st.maxLoss, d.loss)
		if d.loss > 0 {
			st.lossy++
			if st.open != nil && d.ts-st.open.end <= LossGap {
				st.open.end, st.open.peak, st.open.samples, st.open.sum = d.ts, math.Max(st.open.peak, d.loss), st.open.samples+1, st.open.sum+d.loss
			} else {
				ep := &lossEpisode{target: d.target, start: d.ts, end: d.ts, peak: d.loss, samples: 1, sum: d.loss}
				st.open = ep
				st.episodes++
				episodes = append(episodes, ep)
			}
		} else {
			st.open = nil
		}
	}
	sort.SliceStable(episodes, func(i, j int) bool {
		if episodes[i].start != episodes[j].start {
			return episodes[i].start > episodes[j].start
		}
		return episodes[i].target < episodes[j].target
	})
	epRows := make([]Row, 0, len(episodes))
	for _, e := range episodes {
		epRows = append(epRows, Row{"target": e.target, "start": e.start, "end": e.end, "peak": e.peak, "samples": e.samples,
			"duration": e.end - e.start, "avg": e.sum / float64(e.samples)})
	}
	stats := make([]*lossStat, 0, len(per))
	for _, k := range order {
		stats = append(stats, per[k])
	}
	sort.SliceStable(stats, func(i, j int) bool {
		if stats[i].lossy != stats[j].lossy {
			return stats[i].lossy > stats[j].lossy
		}
		return stats[i].target < stats[j].target
	})
	targets := make([]Row, 0, len(stats))
	var samples, lossy int64
	weighted, maxLoss := 0.0, 0.0
	for _, s := range stats {
		avg := s.lossSum / float64(s.samples)
		targets = append(targets, Row{"target": s.target, "samples": s.samples, "lossy": s.lossy, "max_loss": s.maxLoss,
			"episodes": s.episodes, "avg_loss": avg})
		samples += s.samples
		lossy += s.lossy
		weighted += avg * float64(s.samples)
		maxLoss = math.Max(maxLoss, s.maxLoss)
	}
	avgLoss := 0.0
	if samples > 0 {
		avgLoss = weighted / float64(samples)
	}
	endTS := r.Now()
	if end != nil {
		endTS = *end
	}
	outages, err := r.Outages(start, upper)
	if err != nil {
		return nil, false, err
	}
	truncated := len(epRows) > LossEpisodes
	if truncated {
		epRows = epRows[:LossEpisodes]
	}
	return Row{
		"window":  Row{"from": endTS - seconds, "to": endTS},
		"summary": Row{"samples": samples, "lossy": lossy, "episodes": int64(len(episodes)), "avg_loss": avgLoss, "max_loss": maxLoss},
		"targets": targets, "episodes": epRows, "rows_capped": rowsCapped, "wan_sources": byWAN, "outages": outages,
	}, truncated, nil
}

// ExportCSV is export: the CSV text and whether more than ExportRows rows matched.
func (r *Reader) ExportCSV(seconds int64, end *int64) (string, bool, error) {
	start, upper := r.bounds(seconds, end)
	rows, err := queryRows(r.Store.R, "SELECT * FROM np_targets WHERE ts>=? AND ts<=? ORDER BY ts,id LIMIT 50001", start, upper)
	if err != nil {
		return "", false, err
	}
	var b strings.Builder
	b.WriteString("timestamp,target,address,kind,loss_pct,rtt_ms,jitter_ms,wan_ip,wan_isp\r\n")
	n := len(rows)
	if n > ExportRows {
		rows = rows[:ExportRows]
	}
	for _, row := range rows {
		cells := []string{pyfmt.ISOAny(row["ts"])}
		for _, k := range []string{"target", "address", "kind", "loss", "latency", "jitter", "wan_ip", "wan_isp"} {
			cells = append(cells, csvCell(row[k]))
		}
		for i, c := range cells {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(quote(c))
		}
		b.WriteString("\r\n")
	}
	return b.String(), n > ExportRows, nil
}

func csvCell(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return pyfmt.CSVSafe(x)
	case float64:
		return pyfmt.Float(x)
	case int64:
		return fmt.Sprint(x)
	}
	return fmt.Sprint(v)
}

// quote is csv.writer's QUOTE_MINIMAL.
func quote(s string) string {
	if strings.ContainsAny(s, ",\"\r\n") {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

// SpeedtestSeries is speedtest_series.
func (r *Reader) SpeedtestSeries(seconds int64, end *int64, limit int) ([]Row, error) {
	e := r.Now()
	if end != nil {
		e = *end
	}
	rows, err := queryRows(r.Store.R, `SELECT s.ts, s.ping_ms, s.download_mbps, s.upload_mbps, s.backend, s.server_name, s.server_country,
        e.jitter_ms, e.packet_loss_pct, e.loaded_down_ms, e.loaded_up_ms
        FROM speedtests s LEFT JOIN np_speedtest_extra e ON e.ts = s.ts
        WHERE s.ts >= ? AND s.ts <= ? ORDER BY s.ts DESC LIMIT ?`, e-seconds, e, limit)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	for _, row := range rows {
		for _, k := range []string{"ping_ms", "jitter_ms", "loaded_down_ms", "loaded_up_ms"} {
			if v, ok := toFloat(row[k]); ok && !(v >= 0 && v <= speedMaxMS) {
				row[k] = nil
			}
		}
	}
	return rows, nil
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	}
	return 0, false
}

// dropChars is s[n:] of a Python str (characters, not bytes).
func dropChars(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return ""
	}
	return string(r[n:])
}
