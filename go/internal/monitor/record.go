package monitor

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/d1-m4ss/internet-health/internal/probe"
	"github.com/d1-m4ss/internet-health/internal/pyfmt"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

// DNSEntry is one DNS server's latency of a cycle; the order of the entries is the order of the DNS_SERVERS.
type DNSEntry struct {
	Server  string
	Latency float64
}

// Monitor is the alert state machine (Extension.record_probe and the helpers around it).
type Monitor struct {
	Store    *store.Store
	Settings func() settings.Alert
	Clock    probe.Clock
	Roles    map[string]Role
	// CurrentWAN returns the address and provider that carried the samples (nil when unknown or the option is off).
	CurrentWAN func() (ip, isp *string)

	mu           sync.Mutex
	LastRecordAt float64 // wall time of the last recorded cycle in seconds (0: none yet)
}

// Row is one stored sample (np_targets); the JSON key order is the one Python writes into np_events.metrics.
type Row struct {
	Target  string   `json:"target"`
	Address *string  `json:"address"`
	Kind    string   `json:"kind"`
	TS      int64    `json:"ts"`
	Latency *float64 `json:"latency"`
	Jitter  *float64 `json:"jitter"`
	Loss    *float64 `json:"loss"`
}

// ErrInvalid marks bad input to RecordProbe (ValueError in Python).
var ErrInvalid = errors.New("invalid probe data")

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func fp(v float64) *float64 { return &v }

func strp(s string) *string { return &s }

// Classify is classify(): the observed state and the reasons.
func Classify(row Row, cfg settings.Alert, otherDNSAnswered bool) (string, []string) {
	if row.Kind == "dns" {
		if row.Latency == nil {
			if otherDNSAnswered {
				return "DEGRADED", []string{"No DNS answer"}
			}
			return "DOWN", []string{"No DNS answer"}
		}
		if *row.Latency >= cfg.DNSMS {
			return "DEGRADED", []string{fmt.Sprintf("DNS %.1f ms", *row.Latency)}
		}
		return "OK", []string{}
	}
	if row.Loss != nil && *row.Loss >= 100 {
		return "DOWN", []string{"No ICMP replies"}
	}
	reasons := []string{}
	type check struct {
		v      *float64
		limit  float64
		label  string
		suffix string
	}
	for _, c := range []check{{row.Loss, cfg.LossPct, "Packet loss", "%"}, {row.Latency, cfg.LatencyMS, "RTT", "ms"}, {row.Jitter, cfg.JitterMS, "Jitter", "ms"}} {
		if c.v != nil && *c.v >= c.limit {
			reasons = append(reasons, fmt.Sprintf("%s %.1f %s", c.label, *c.v, c.suffix))
		}
	}
	if len(reasons) > 0 {
		return "DEGRADED", reasons
	}
	return "OK", reasons
}

type stateRow struct {
	active, candidate string
	streak            int
	lastTS, sinceTS   int64
}

// RecordProbe is record_probe: stores the samples of one cycle, advances every target's state machine, records the
// confirmed changes as events and queues one notification for the whole cycle.
func (m *Monitor) RecordProbe(ts int64, pings []probe.PingResult, dns []DNSEntry, dnsFailed []string) error {
	if ts <= 0 {
		return fmt.Errorf("%w: Invalid probe timestamp", ErrInvalid)
	}
	var rows []Row
	for _, r := range pings {
		if !finite(r.Loss) || r.Loss < 0 || r.Loss > 100 {
			return fmt.Errorf("%w: Invalid probe metrics", ErrInvalid)
		}
		row := Row{Target: r.Host, Kind: "ping", TS: r.SampleTS, Loss: fp(r.Loss)}
		if r.SampleTS == 0 {
			row.TS = ts
		}
		if r.Address != "" {
			row.Address = strp(r.Address)
		}
		if r.Measured {
			if !finite(r.Latency) || r.Latency < 0 || !finite(r.Jitter) || r.Jitter < 0 {
				return fmt.Errorf("%w: Invalid probe metrics", ErrInvalid)
			}
			row.Latency, row.Jitter = fp(r.Latency), fp(r.Jitter)
		}
		rows = append(rows, row)
	}
	failed := map[string]bool{}
	for _, a := range dnsFailed {
		failed[a] = true
	}
	for _, e := range dns {
		if !failed[e.Server] && finite(e.Latency) && e.Latency >= 0 {
			rows = append(rows, Row{Target: "dns:" + e.Server, Address: strp(e.Server), Kind: "dns", TS: ts, Latency: fp(e.Latency)})
		}
	}
	for _, a := range dnsFailed {
		rows = append(rows, Row{Target: "dns:" + a, Address: strp(a), Kind: "dns", TS: ts})
	}
	anyDNS := false
	for _, r := range rows {
		if r.Kind == "dns" && r.Latency != nil {
			anyDNS = true
		}
	}
	var wanIP, wanISP *string
	if m.CurrentWAN != nil {
		wanIP, wanISP = m.CurrentWAN()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.Settings()
	tx, err := m.Store.W.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var changes []Change
	for _, row := range rows {
		prev, err := loadState(tx, row.Target)
		if err != nil {
			return err
		}
		if prev != nil && ts <= prev.lastTS {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO np_targets
            (cycle_ts,ts,target,address,kind,latency,jitter,loss,wan_ip,wan_isp) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			ts, row.TS, row.Target, nstr(row.Address), row.Kind, nflt(row.Latency), nflt(row.Jitter), nflt(row.Loss), nstr(wanIP), nstr(wanISP)); err != nil {
			return err
		}
		observed, reasons := Classify(row, cfg, anyDNS)
		active := "OK"
		if prev != nil {
			active = prev.active
		}
		same := prev != nil && (prev.candidate == observed || (active == "OK" && observed != "OK" && prev.candidate != "OK"))
		streak := 1
		if same {
			streak = prev.streak + 1
			if streak > 21 {
				streak = 21
			}
		}
		since := ts
		if prev != nil {
			since = prev.sinceTS
		}
		needed := cfg.ConfirmSamples
		if observed == "OK" {
			needed = cfg.RecoverySamples
		}
		if observed != active && streak >= needed {
			kind := "better"
			switch {
			case active == "OK":
				kind = "problem"
			case observed == "OK":
				kind = "recovered"
			case observed == "DOWN":
				kind = "worse"
			}
			ev := Change{Kind: kind, Target: row.Target, State: observed, Reasons: reasons, Duration: ts - since}
			res, err := tx.Exec("INSERT INTO np_events(ts,target,previous,state,reasons,metrics) VALUES (?,?,?,?,?,?)",
				ts, row.Target, active, observed, pyfmt.JSONStrings(reasons), row.pyJSON())
			if err != nil {
				return err
			}
			evID, _ := res.LastInsertId()
			if kind == "problem" || kind == "recovered" {
				since = ts
			}
			active = observed
			if cfg.Enabled {
				if err := routeEvent(tx, ev, ts, evID, &changes); err != nil {
					return err
				}
			}
		} else if cfg.Enabled && observed == active {
			var lastChange int64
			err := tx.QueryRow("SELECT last_change_ts FROM np_flap WHERE target=? AND muted=1", row.Target).Scan(&lastChange)
			if err == nil && ts-lastChange >= FlapQuiet {
				if _, err := tx.Exec("UPDATE np_flap SET muted=0,cleared_ts=? WHERE target=?", ts, row.Target); err != nil {
					return err
				}
				changes = append(changes, Change{Kind: "stable", Target: row.Target, State: active, Reasons: []string{}})
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if _, err := tx.Exec(`INSERT INTO np_state VALUES (?,?,?,?,?,?,?)
            ON CONFLICT(target) DO UPDATE SET active=excluded.active,candidate=excluded.candidate,
            streak=excluded.streak,last_ts=excluded.last_ts,since_ts=excluded.since_ts,reasons=excluded.reasons`,
			row.Target, active, observed, streak, ts, since, pyfmt.JSONStrings(reasons)); err != nil {
			return err
		}
	}
	if len(changes) > 0 && cfg.Enabled {
		qs, err := tx.Query("SELECT target,active,reasons FROM np_state WHERE last_ts=?", ts)
		if err != nil {
			return err
		}
		var states []TargetState
		for qs.Next() {
			var t, a, r string
			if err := qs.Scan(&t, &a, &r); err != nil {
				qs.Close()
				return err
			}
			var reasons []string
			if err := json.Unmarshal([]byte(r), &reasons); err != nil {
				qs.Close()
				return err
			}
			states = append(states, TargetState{Target: t, State: a, Reasons: reasons})
		}
		qs.Close()
		if err := qs.Err(); err != nil {
			return err
		}
		msg := m.compose(changes, states, ts)
		if err := queue(tx, ts, msg); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	m.LastRecordAt = float64(m.Clock.Now().UnixNano()) / 1e9
	return nil
}

func nstr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func nflt(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func loadState(tx *sql.Tx, target string) (*stateRow, error) {
	var s stateRow
	err := tx.QueryRow("SELECT active,candidate,streak,last_ts,since_ts FROM np_state WHERE target=?", target).
		Scan(&s.active, &s.candidate, &s.streak, &s.lastTS, &s.sinceTS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// routeEvent is route_event: flood control decides whether a confirmed change becomes a user message.
func routeEvent(tx *sql.Tx, ev Change, ts, evID int64, changes *[]Change) error {
	target := ev.Target
	var muted int
	var lastChange, cleared int64
	hasFlap := true
	err := tx.QueryRow("SELECT muted,last_change_ts,cleared_ts FROM np_flap WHERE target=?", target).Scan(&muted, &lastChange, &cleared)
	if errors.Is(err, sql.ErrNoRows) {
		hasFlap = false
	} else if err != nil {
		return err
	}
	if hasFlap && muted != 0 {
		_, err := tx.Exec("UPDATE np_flap SET last_change_ts=? WHERE target=?", ts, target)
		return err
	}
	if ev.Kind == "worse" || ev.Kind == "better" {
		var one int
		err := tx.QueryRow("SELECT 1 FROM np_events WHERE target=? AND notified=1 AND previous!='OK' AND state!='OK' AND ts>?",
			target, ts-FlapWindow).Scan(&one)
		if err == nil {
			return nil // a problem that merely shifts between DOWN and DEGRADED: one update per hour is enough
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	clearedTS := int64(0)
	if hasFlap {
		clearedTS = cleared
	}
	startTS := max(ts-FlapWindow, clearedTS)
	longTS := max(ts-FlapLongWin, clearedTS)
	var recent, recentLong int64
	if err := tx.QueryRow("SELECT COUNT(*) FROM np_events WHERE target=? AND ts>?", target, startTS).Scan(&recent); err != nil {
		return err
	}
	if err := tx.QueryRow("SELECT COUNT(*) FROM np_events WHERE target=? AND ts>?", target, longTS).Scan(&recentLong); err != nil {
		return err
	}
	if recent > FlapMax || recentLong > FlapLongMax {
		if _, err := tx.Exec(`INSERT INTO np_flap(target,muted,last_change_ts) VALUES (?,1,?)
            ON CONFLICT(target) DO UPDATE SET muted=1,last_change_ts=excluded.last_change_ts`, target, ts); err != nil {
			return err
		}
		count, window := recent, int64(FlapWindow)
		if recent <= FlapMax {
			count, window = recentLong, FlapLongWin
		}
		*changes = append(*changes, Change{Kind: "unstable", Target: target, State: ev.State, Reasons: []string{}, Count: count, Window: window})
		return nil
	}
	if _, err := tx.Exec("UPDATE np_events SET notified=1 WHERE id=?", evID); err != nil {
		return err
	}
	*changes = append(*changes, ev)
	return nil
}

// queue is Extension.queue: np_notifications.ts is unique, so a taken second moves to the next free one (up to 10).
func queue(tx *sql.Tx, ts int64, msg Message) error {
	for offset := int64(0); offset < 10; offset++ {
		res, err := tx.Exec("INSERT OR IGNORE INTO np_notifications(ts,level,subject,message,description) VALUES (?,?,?,?,?)",
			ts+offset, msg.Level, msg.Subject, msg.Text, msg.Description)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
	}
	slog.Error(fmt.Sprintf("Notification dropped: seconds %d..%d are all taken", ts, ts+9))
	return nil
}

var _ = time.Second

// pyJSON is json.dumps(row) of Python: key order target, address, kind, ts, latency, jitter, loss; floats as repr.
func (r Row) pyJSON() string {
	str := func(p *string) string {
		if p == nil {
			return "null"
		}
		return pyfmt.JSONString(*p)
	}
	num := func(p *float64) string {
		if p == nil {
			return "null"
		}
		return pyfmt.Float(*p)
	}
	return fmt.Sprintf(`{"target": %s, "address": %s, "kind": %s, "ts": %d, "latency": %s, "jitter": %s, "loss": %s}`,
		pyfmt.JSONString(r.Target), str(r.Address), pyfmt.JSONString(r.Kind), r.TS, num(r.Latency), num(r.Jitter), num(r.Loss))
}

// QueueMessage queues one notification of another subsystem (speedtests, WAN changes, turbo): the next free second at or
// after ts is used, like Extension.queue. The text is cut like Python does: subject 120, description 240, message MaxMessage.
func QueueMessage(st *store.Store, ts int64, level, subject, description, text string) error {
	tx, err := st.W.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := queue(tx, ts, Message{Level: level, Subject: cut(subject, 120), Description: cut(description, 240), Text: cut(text, MaxMessage)}); err != nil {
		return err
	}
	return tx.Commit()
}

// QueueMessageLocked is QueueMessage for a caller that already holds the monitor lock and may be inside no transaction
// of its own; it is the same function today, kept separate so call sites say what they rely on.
func QueueMessageLocked(st *store.Store, ts int64, level, subject, description, text string) error {
	return QueueMessage(st, ts, level, subject, description, text)
}
