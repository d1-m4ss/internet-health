package speedtest

import (
	"fmt"
	"strings"

	"github.com/d1-m4ss/internet-health/internal/monitor"
	"github.com/d1-m4ss/internet-health/internal/settings"
)

// Constants of the messages.
const (
	Icon           = "📶"
	DropWindow     = 7 * 86400
	DropMinTests   = 3
	speedStateFile = "speedtest-state.json"
)

func (s *Service) stamp(ts int64, layout string) string {
	return time0(ts).In(s.Loc).Format(layout)
}

// Notify is notify_speedtest: the completion message when asked for and, for scheduled results, the drop check.
func (s *Service) Notify(result *Result, runErr error, backend string, manual bool) error {
	prefs := s.Prefs()
	if !s.Alert().Enabled {
		return nil
	}
	want := prefs.SpeedtestNotify
	if manual {
		want = prefs.SpeedtestNotifyManual
	}
	if want {
		if err := s.message(result, runErr, backend, manual); err != nil {
			return err
		}
	}
	if result != nil && !manual && prefs.SpeedtestDropPct != 0 {
		if err := s.drop(result, prefs.SpeedtestDropPct); err != nil {
			return fmt.Errorf("Speedtest drop check failed: %w", err)
		}
	}
	return nil
}

func mbps(v *float64) string {
	if v == nil {
		return "not measured"
	}
	return fmt.Sprintf("%.1f Mbps", *v)
}

func (s *Service) message(result *Result, runErr error, backend string, manual bool) error {
	ts := s.Now().Unix()
	b := backend
	if result != nil && result.Backend != "" {
		b = result.Backend
	}
	service, ok := Names[b]
	if !ok {
		service = "Speedtest"
	}
	kind := "Scheduled"
	if manual {
		kind = "Manual"
	}
	clock := s.stamp(ts, "15:04, 02.01.2006 MST")
	var lines []string
	var subject, level, description string
	if runErr != nil {
		reason := cutRunes(strings.Join(strings.Fields(controlRe.ReplaceAllString(runErr.Error(), " ")), " "), 300)
		if reason == "" {
			reason = "unknown error"
		}
		lines = []string{fmt.Sprintf("⚠️ %s Speedtest failed (%s)", kind, service), "", "• Reason: " + reason, "", "Time: " + clock}
		subject, level = fmt.Sprintf("⚠️ Internet Health: Speedtest failed (%s)", service), "warning"
		description = fmt.Sprintf("The %s Speedtest (%s) failed: %s", strings.ToLower(kind), service, reason)
	} else {
		down, up, ping := result.DownloadMbps, result.UploadMbps, result.PingMS
		var parts []string
		for _, x := range []*string{result.Server.Name, result.Server.Country} {
			if x != nil && *x != "" {
				parts = append(parts, *x)
			}
		}
		where := strings.Join(strings.Fields(controlRe.ReplaceAllString(strings.Join(parts, ", "), " ")), " ")
		pingText := "not measured"
		if ping != nil {
			pingText = fmt.Sprintf("%.1f ms", *ping)
		}
		lines = []string{fmt.Sprintf("%s %s Speedtest (%s)", Icon, kind, service), "", "• Download: " + mbps(down), "• Upload: " + mbps(up), "• Ping: " + pingText}
		if result.JitterMS != nil {
			lines = append(lines, fmt.Sprintf("• Jitter: %.1f ms", *result.JitterMS))
		}
		if result.LoadedPingMS != nil {
			lines = append(lines, fmt.Sprintf("• Ping under load: %.1f ms", *result.LoadedPingMS))
		}
		if where != "" {
			lines = append(lines, "• Server: "+where)
		}
		var bts int64
		var bdown, bup *float64
		row := s.Store.R.QueryRow("SELECT ts,download_mbps,upload_mbps FROM speedtests ORDER BY ts DESC LIMIT 1 OFFSET 1")
		if err := row.Scan(&bts, &bdown, &bup); err == nil && bdown != nil {
			upText := "—"
			if bup != nil {
				upText = fmt.Sprintf("%.0f", *bup)
			}
			lines = append(lines, fmt.Sprintf("• Previous: ↓ %.0f / ↑ %s Mbps (%s)", *bdown, upText, s.stamp(bts, "15:04, 02.01")))
		}
		lines = append(lines, "", "Time: "+clock)
		dtext, utext := "—", "—"
		if down != nil {
			dtext = fmt.Sprintf("%.0f", *down)
		}
		if up != nil {
			utext = fmt.Sprintf("%.0f", *up)
		}
		subject = fmt.Sprintf("%s Internet Health: Speedtest ↓ %s / ↑ %s", Icon, dtext, utext)
		level = "normal"
		description = fmt.Sprintf("%s Speedtest (%s): download %s, upload %s.", kind, service, mbps(down), mbps(up))
	}
	return monitor.QueueMessage(s.Store, ts, level, subject, description, strings.Join(lines, monitor.Newline))
}

type usualRow struct {
	name          string
	value, median float64
	count         int
}

func (s *Service) drop(result *Result, pct int) error {
	ts := result.Timestamp
	if ts == 0 {
		ts = s.Now().Unix()
	}
	rows, err := s.Store.R.Query("SELECT download_mbps,upload_mbps FROM speedtests WHERE ts>=? AND ts<? AND COALESCE(backend,'')=?", ts-DropWindow, ts, result.Backend)
	if err != nil {
		return err
	}
	var downs, ups []float64
	for rows.Next() {
		var d, u *float64
		if err := rows.Scan(&d, &u); err != nil {
			rows.Close()
			return err
		}
		if d != nil && *d > 0 {
			downs = append(downs, *d)
		}
		if u != nil && *u > 0 {
			ups = append(ups, *u)
		}
	}
	rows.Close()
	var usual, dropped []usualRow
	for _, c := range []struct {
		name    string
		history []float64
		value   *float64
	}{{"Download", downs, result.DownloadMbps}, {"Upload", ups, result.UploadMbps}} {
		if len(c.history) < DropMinTests || c.value == nil {
			continue
		}
		u := usualRow{c.name, *c.value, median(c.history), len(c.history)}
		usual = append(usual, u)
		if u.value < u.median*(1-float64(pct)/100) {
			dropped = append(dropped, u)
		}
	}
	if len(usual) == 0 {
		return nil
	}
	state := settings.ReadDoc(s.DataDir + "/" + speedStateFile)
	low := false
	if v, ok := state.Get("low"); ok {
		low = v == true
	}
	if (len(dropped) == 0 && !low) || (len(dropped) > 0 && low) {
		return nil
	}
	service, ok := Names[result.Backend]
	if !ok {
		service = "Speedtest"
	}
	now := s.Now().Unix()
	clock := s.stamp(now, "15:04, 02.01.2006 MST")
	show := dropped
	if len(show) == 0 {
		show = usual
	}
	var rowsText []string
	for _, u := range show {
		change := (u.value - u.median) / u.median * 100
		rowsText = append(rowsText, fmt.Sprintf("• %s: %.0f Mbps — usually %.0f Mbps (%+.0f %%)", u.name, u.value, u.median, change))
	}
	var subject, level, description string
	var lines []string
	if len(dropped) > 0 {
		maxCount := 0
		for _, u := range dropped {
			maxCount = max(maxCount, u.count)
		}
		subject = fmt.Sprintf("%s Internet Health: Speedtest slowed down (%s)", Icon, service)
		lines = append([]string{fmt.Sprintf("%s Speedtest is slower than usual (%s)", Icon, service), ""}, rowsText...)
		lines = append(lines, fmt.Sprintf("• Compared with the median of %d tests in the last 7 days", maxCount), "", "Time: "+clock)
		level, description = "warning", fmt.Sprintf("Speed is %d %% or more below the 7-day median (%s).", pct, service)
	} else {
		subject = fmt.Sprintf("%s Internet Health: Speedtest is back to normal (%s)", Icon, service)
		lines = append([]string{fmt.Sprintf("%s Speedtest is back to normal (%s)", Icon, service), ""}, rowsText...)
		lines = append(lines, "", "Time: "+clock)
		level, description = "normal", fmt.Sprintf("Speed is within the usual range again (%s).", service)
	}
	if err := monitor.QueueMessage(s.Store, now, level, subject, description, strings.Join(lines, monitor.Newline)); err != nil {
		return err
	}
	state.Set("low", len(dropped) > 0)
	return state.Write(s.DataDir + "/" + speedStateFile)
}
