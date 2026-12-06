// Package turbo watches the link every few seconds (when switched on) and records short outages the regular cycle misses.
package turbo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/d1-m4ss/internet-health/internal/monitor"
	"github.com/d1-m4ss/internet-health/internal/probe"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
	"github.com/d1-m4ss/internet-health/internal/wan"
)

// Constants copied from netprobe_extensions.py.
const (
	Interval   = 5 * time.Second
	Confirm    = 2
	Recover    = 2
	Hosts      = 2
	MaxPerHour = 3
	WaitMax    = 300
	Lookback   = 120
	Expire     = 3600
	Outages    = 100
	Icon       = "⚡"
)

var controlRe = regexp.MustCompile(`[\x00-\x1f\x7f\\]+`)

// Targets is turbo_targets: the router (or "") and up to two public internet IPs (IP-literal SITES first, else the DNS servers).
func Targets(routerIP string, sites, dnsServers []string) (string, []string) {
	public := func(v string) bool {
		a, err := netip.ParseAddr(v)
		return err == nil && wan.IsGlobal(a)
	}
	router := strings.TrimSpace(routerIP)
	pick := func(list []string) []string {
		var out []string
		for _, s := range list {
			if public(s) && s != router {
				out = append(out, s)
			}
		}
		return out
	}
	internet := pick(sites)
	if len(internet) == 0 {
		internet = pick(dnsServers)
	}
	var uniq []string
	seen := map[string]bool{}
	for _, h := range internet {
		if !seen[h] {
			seen[h] = true
			uniq = append(uniq, h)
		}
	}
	if len(uniq) > Hosts {
		uniq = uniq[:Hosts]
	}
	return router, uniq
}

// Service is the turbo watcher.
type Service struct {
	Store  *store.Store
	Mon    *monitor.Monitor
	Now    func() time.Time
	Alert  func() settings.Alert
	Pinger probe.Pinger
	Router string
	Hosts  []string
	Sleep  func(time.Duration)

	st struct {
		fails, oks         int
		firstFail, firstOK *int64
		kind               string
		openID             *int64
	}
	Pending bool // an outage was left pending by the previous run
	pending bool
}

func fp(v int64) *int64 { return &v }

// Available is turbo_available: true once the watcher runs (there is a public host to ping).
func (s *Service) Available() bool { return len(s.Hosts) > 0 }

// Run is turbo_run.
func (s *Service) Run(stop <-chan struct{}) {
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error(fmt.Sprintf("Turbo round failed: %v", r))
				}
			}()
			if err := s.Tick(context.Background()); err != nil {
				slog.Error("Turbo round failed: " + err.Error())
			}
		}()
		select {
		case <-stop:
			return
		case <-time.After(Interval):
		}
	}
}

func (s *Service) ping(ctx context.Context, address string) bool {
	return s.Pinger.Ping(ctx, address, 1, time.Second).Measured
}

// Tick is turbo_tick: one round.
func (s *Service) Tick(ctx context.Context) error {
	if s.Pending {
		s.pending, s.Pending = true, false
	}
	now := s.Now().Unix()
	if !s.Alert().Turbo {
		if s.st.openID != nil || s.st.fails != 0 || s.pending {
			return s.stop(now) // also decides outages that recovered just before turbo was switched off
		}
		return nil
	}
	if len(s.Hosts) == 0 {
		return nil
	}
	addresses := s.Hosts
	if s.Router != "" {
		addresses = append([]string{s.Router}, s.Hosts...)
	}
	answers := make([]bool, len(addresses))
	var wg sync.WaitGroup
	for i, a := range addresses {
		wg.Add(1)
		go func(i int, a string) {
			defer wg.Done()
			defer func() { recover() }()
			answers[i] = s.ping(ctx, a)
		}(i, a)
	}
	wg.Wait()
	var routerOK *bool
	internet := answers
	if s.Router != "" {
		routerOK, internet = &answers[0], answers[1:]
	}
	return s.step(now, routerOK, internet)
}

func (s *Service) stop(now int64) error {
	unlock := s.lock()
	defer unlock()
	tx, err := s.Store.W.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.st.openID != nil {
		if _, err := tx.Exec("UPDATE np_outages SET status='stopped',end_ts=? WHERE id=?", now, *s.st.openID); err != nil {
			return err
		}
	}
	s.st.fails, s.st.oks, s.st.firstFail, s.st.firstOK, s.st.kind, s.st.openID = 0, 0, nil, nil, "", nil
	if err := s.flush(tx, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) lock() func() {
	l := s.Mon.Locker()
	l.Lock()
	return l.Unlock
}

func anyTrue(v []bool) bool {
	for _, x := range v {
		if x {
			return true
		}
	}
	return false
}

// Step is turbo_step: advances the outage state machine with one round.
func (s *Service) step(now int64, routerOK *bool, internet []bool) error {
	if len(internet) == 0 {
		return nil
	}
	unlock := s.lock()
	defer unlock()
	tx, err := s.Store.W.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	saved, savedPending := s.st, s.pending
	defer func() { // a failed transaction leaves the in-memory state as it was
		if tx != nil {
			s.st, s.pending = saved, savedPending
		}
	}()
	st := &s.st
	if anyTrue(internet) {
		st.fails, st.firstFail = 0, nil
		if st.openID == nil {
			st.kind = "" // a lone failed round must not colour a later outage
		} else {
			st.oks++
			if st.firstOK == nil {
				st.firstOK = fp(now)
			}
			if st.oks >= Recover {
				if _, err := tx.Exec("UPDATE np_outages SET status='pending',end_ts=? WHERE id=?", *st.firstOK, *st.openID); err != nil {
					return err
				}
				s.pending = true
				st.oks, st.firstOK, st.kind, st.openID = 0, nil, "", nil
			}
		}
	} else {
		kind := "internet"
		if routerOK != nil && !*routerOK {
			kind = "router"
		}
		st.oks, st.firstOK = 0, nil
		worst := func() string {
			if st.kind == "router" || kind == "router" {
				return "router"
			}
			return kind
		}
		if st.openID != nil {
			st.kind = worst()
			if _, err := tx.Exec("UPDATE np_outages SET last_ts=?,kind=? WHERE id=?", now, st.kind, *st.openID); err != nil {
				return err
			}
		} else {
			st.fails++
			if st.firstFail == nil {
				st.firstFail = fp(now)
			}
			st.kind = worst()
			if st.fails >= Confirm {
				res, err := tx.Exec("INSERT INTO np_outages(start_ts,last_ts,kind,status) VALUES (?,?,?,'open')", *st.firstFail, now, st.kind)
				if err != nil {
					return err
				}
				id, _ := res.LastInsertId()
				st.openID = &id
				st.fails, st.firstFail = 0, nil
			}
		}
	}
	if err := s.flush(tx, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	tx = nil
	return nil
}

type outage struct {
	id, start    int64
	end, last    sql.NullInt64
	kind, status string
}

// flush is turbo_flush: decides closed outages once the regular cycle that was running at recovery has been recorded.
func (s *Service) flush(tx *sql.Tx, now int64) error {
	rows, err := tx.Query("SELECT id,start_ts,end_ts,last_ts,kind,status FROM np_outages WHERE status='pending' ORDER BY id")
	if err != nil {
		return err
	}
	var list []outage
	for rows.Next() {
		var o outage
		var sent sql.NullInt64
		_ = sent
		if err := rows.Scan(&o.id, &o.start, &o.end, &o.last, &o.kind, &o.status); err != nil {
			rows.Close()
			return err
		}
		list = append(list, o)
	}
	rows.Close()
	s.pending = false
	cfgEnabled := s.Alert().Enabled
	for _, o := range list {
		end := o.end.Int64
		waited := now-end >= WaitMax
		if !waited && (s.Mon.LastRecordAt == 0 || s.Mon.LastRecordAt <= float64(end)) {
			s.pending = true
			continue
		}
		var status string
		switch {
		case now-end > Expire:
			status = "stopped"
		case !cfgEnabled:
			status = "off"
		default:
			covered, err := s.covered(tx, o)
			if err != nil {
				return err
			}
			if covered {
				status = "covered"
				break
			}
			var sent int
			if err := tx.QueryRow("SELECT COUNT(*) FROM np_outages WHERE status='sent' AND sent_ts>?", now-3600).Scan(&sent); err != nil {
				return err
			}
			if sent >= MaxPerHour {
				status = "capped"
				break
			}
			status = "sent"
			var more int64
			var moreSince sql.NullInt64
			if err := tx.QueryRow("SELECT COUNT(*),MIN(start_ts) FROM np_outages WHERE status='capped'").Scan(&more, &moreSince); err != nil {
				return err
			}
			level, subject, description, text := s.compose(o, more, moreSince.Int64, now)
			if err := s.queueInTx(tx, now, level, subject, description, text); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE np_outages SET status='counted' WHERE status='capped'"); err != nil {
				return err
			}
		}
		var sentTS any
		if status == "sent" {
			sentTS = now
		}
		if _, err := tx.Exec("UPDATE np_outages SET status=?,sent_ts=? WHERE id=?", status, sentTS, o.id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) queueInTx(tx *sql.Tx, now int64, level, subject, description, text string) error {
	return monitor.QueueMessageTx(tx, now, level, subject, description, text)
}

// covered is turbo_covered: the regular monitor alerted for this outage, or already considered a turbo address DOWN.
func (s *Service) covered(tx *sql.Tx, o outage) (bool, error) {
	var one int
	err := tx.QueryRow(`SELECT 1 FROM np_notifications WHERE level IN ('alert','warning') AND subject NOT LIKE ?
        AND subject NOT LIKE ? AND subject NOT LIKE ? AND subject NOT LIKE ? AND ts>=? AND ts<=?`,
		Icon+"%", "%Speedtest%", "📶%", wan.Icon+"%", o.start-Lookback, o.end.Int64).Scan(&one)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	for _, h := range s.Hosts {
		for _, target := range []string{h, "dns:" + h} {
			var state string
			err := tx.QueryRow("SELECT state FROM np_events WHERE target=? AND ts<=? ORDER BY ts DESC,id DESC LIMIT 1", target, o.start).Scan(&state)
			if err == nil && state == "DOWN" {
				return true, nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
		}
	}
	return false, nil
}

// ShortDuration is short_duration_text.
func ShortDuration(seconds int64) string {
	switch {
	case seconds < 60:
		return fmt.Sprintf("%d s", seconds)
	case seconds < 3600:
		if seconds%60 != 0 {
			return fmt.Sprintf("%d min %d s", seconds/60, seconds%60)
		}
		return fmt.Sprintf("%d min", seconds/60)
	}
	return monitor.DurationText(seconds)
}

func (s *Service) compose(o outage, more, moreSince, ts int64) (level, subject, description, text string) {
	duration := ShortDuration(o.end.Int64 - o.start)
	clock := func(t int64) string { return time.Unix(t, 0).In(time.Local).Format("15:04:05") }
	hosts := controlRe.ReplaceAllString(strings.Join(s.Hosts, ", "), " ")
	var title, failed string
	if o.kind == "router" {
		title = "Short router outage: " + duration
		failed = fmt.Sprintf("the router (%s) and the internet hosts (%s) did not answer", controlRe.ReplaceAllString(s.Mon.Label(s.Router), " "), hosts)
	} else {
		title = "Short internet outage: " + duration
		if s.Router != "" {
			failed = fmt.Sprintf("the router answered, but no internet host did (%s)", hosts)
		} else {
			failed = fmt.Sprintf("no internet host answered (%s)", hosts)
		}
	}
	hint := "Too short for the regular checks; caught by Turbo mode."
	lines := []string{fmt.Sprintf("%s %s", Icon, title), "", fmt.Sprintf("• From %s to %s (%s)", clock(o.start), clock(o.end.Int64), duration), "• What failed: " + failed, "", hint}
	if more > 0 {
		plural := ""
		if more > 1 {
			plural = "s"
		}
		layout := "15:04, 02.01"
		if ts-moreSince < 12*3600 {
			layout = "15:04"
		}
		lines = append(lines, fmt.Sprintf("+%d more short outage%s since %s (Turbo sends at most %d messages per hour).", more, plural,
			time.Unix(moreSince, 0).In(time.Local).Format(layout), MaxPerHour))
	}
	lines = append(lines, "", "Time: "+time.Unix(ts, 0).In(time.Local).Format("15:04, 02.01.2006 MST"))
	return "warning", fmt.Sprintf("%s Internet Health: %s", Icon, title), title + ". " + hint, strings.Join(lines, monitor.Newline)
}
