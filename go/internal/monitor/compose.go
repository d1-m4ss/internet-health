package monitor

import (
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	_ "time/tzdata"
)

// Message limits and texts copied from netprobe_extensions.py.
const (
	MaxMessage  = 3500
	FlapWindow  = 3600
	FlapMax     = 4
	FlapLongWin = 6 * 3600
	FlapLongMax = 8
	FlapQuiet   = 1800
	Newline     = `\n` // the two characters backslash + n: Unraid agents split messages on them
	timeFormat  = "15:04, 02.01.2006 MST"
)

var controlChars = regexp.MustCompile(`[\x00-\x1f\x7f\\]+`)

func clean(s string) string { return controlChars.ReplaceAllString(s, " ") }

var stateIcon = map[string]string{"DOWN": "🔴", "DEGRADED": "🟠", "OK": "🟢"}
var stateText = map[string]string{"DOWN": "not responding", "DEGRADED": "working with interruptions", "OK": "working"}

// Role names a target for messages (Name "" means none).
type Role struct{ Role, Name string }

// Change is one confirmed state change, or an "unstable" / "stable" flood-control note.
type Change struct {
	Kind     string // problem worse better recovered unstable stable
	Target   string
	State    string
	Reasons  []string
	Duration int64
	Count    int64
	Window   int64
}

// TargetState is the current state of one target (np_state).
type TargetState struct {
	Target  string
	State   string
	Reasons []string
}

func (m *Monitor) role(target string) string {
	if r, ok := m.Roles[target]; ok {
		return r.Role
	}
	if strings.HasPrefix(target, "dns:") {
		return "dns"
	}
	return "site"
}

func (m *Monitor) shortName(target string) string {
	name := m.Roles[target].Name
	base := target
	dnsT := strings.HasPrefix(target, "dns:")
	if dnsT {
		base = target[4:]
	}
	if name == "" {
		if dnsT {
			name = "DNS server " + base
		} else {
			name = base
		}
	}
	return clean(name)
}

func (m *Monitor) label(target string) string {
	base := target
	if strings.HasPrefix(target, "dns:") {
		base = target[4:]
	}
	base = clean(base)
	name := m.shortName(target)
	if name == base {
		return base
	}
	return fmt.Sprintf("%s (%s)", name, base)
}

var reasonRe = regexp.MustCompile(`^(Packet loss|RTT|Jitter|DNS) ([\d.]+)`)

func reasonText(reason string) string {
	switch reason {
	case "No ICMP replies":
		return "no ping reply"
	case "No DNS answer":
		return "not answering DNS queries"
	}
	if g := reasonRe.FindStringSubmatch(reason); g != nil {
		var v float64
		fmt.Sscanf(g[2], "%g", &v)
		switch g[1] {
		case "Packet loss":
			return fmt.Sprintf("packet loss %.0f%%", v)
		case "RTT":
			return fmt.Sprintf("latency %.0f ms", v)
		case "Jitter":
			return fmt.Sprintf("unstable latency (jitter %.0f ms)", v)
		default:
			return fmt.Sprintf("slow DNS reply, %.0f ms", v)
		}
	}
	return clean(reason)
}

// DurationText is duration_text.
func DurationText(seconds int64) string {
	minutes := seconds / 60
	if seconds < 0 && seconds%60 != 0 {
		minutes-- // Python floor division
	}
	if minutes < 1 {
		return "less than a minute"
	}
	if minutes < 60 {
		return fmt.Sprintf("%d min", minutes)
	}
	hours, mins := minutes/60, minutes%60
	if hours < 24 {
		if mins != 0 {
			return fmt.Sprintf("%d h %d min", hours, mins)
		}
		return fmt.Sprintf("%d h", hours)
	}
	days, hrs := hours/24, hours%24
	if hrs != 0 {
		return fmt.Sprintf("%d d %d h", days, hrs)
	}
	return fmt.Sprintf("%d d", days)
}

func isIP(target string) bool {
	a, err := netip.ParseAddr(target)
	if err != nil {
		return false
	}
	if a.Zone() != "" && (strings.ContainsAny(a.Zone(), "%/") || !a.Is6()) {
		return false // ipaddress.ip_address: a scope id cannot contain % or /
	}
	return true
}

type diag struct{ icon, title, hint, level string }

func (m *Monitor) diagnose(states []TargetState) diag {
	bad := map[string]string{}
	byRole := map[string][]string{}
	stateOf := map[string]string{}
	for _, s := range states {
		stateOf[s.Target] = s.State
		if s.State != "OK" {
			bad[s.Target] = s.State
		}
		r := m.role(s.Target)
		byRole[r] = append(byRole[r], s.Target)
	}
	names := func(ts []string) string {
		out := make([]string, len(ts))
		for i, t := range ts {
			out[i] = m.shortName(t)
		}
		return strings.Join(out, ", ")
	}
	down := func(role string) []string {
		var o []string
		for _, t := range byRole[role] {
			if bad[t] == "DOWN" {
				o = append(o, t)
			}
		}
		return o
	}
	weak := func(role string) []string {
		var o []string
		for _, t := range byRole[role] {
			if _, ok := bad[t]; ok {
				o = append(o, t)
			}
		}
		return o
	}
	sites, router, dns := byRole["site"], byRole["router"], byRole["dns"]
	if len(down("gateway")) > 0 {
		return diag{"🔴", "Docker gateway on the server is not responding",
			"The problem is inside the server or its Docker network, not at the ISP.", "alert"}
	}
	if len(down("router")) > 0 {
		for t := range bad {
			if r := m.role(t); r == "site" || r == "dns" {
				return diag{"🔴", "Router is not responding",
					"Check the router's power and cable. While it is down, the internet and DNS are down too.", "alert"}
			}
		}
		return diag{"🟠", "Router does not answer ping",
			"The internet and DNS work, so the router is probably ignoring or rate-limiting ping, or ROUTER_IP is wrong. " +
				"If devices on the LAN lose connectivity, check the router itself.", "warning"}
	}
	downSites := down("site")
	if len(sites) > 0 && len(downSites) == len(sites) {
		for _, t := range dns {
			if stateOf[t] == "OK" {
				return diag{"🟠", "External hosts do not answer ping",
					"DNS servers still respond, so the internet may be partly working (for example ICMP is filtered). " +
						"Check whether pages open.", "warning"}
			}
		}
		which := "External hosts are unreachable. "
		if len(router) > 0 {
			which = "The router responds but external hosts do not. "
		}
		return diag{"🔴", "No internet", which + "Likely an ISP or line problem (cable, ONU).", "alert"}
	}
	var ipSites, nameSites []string
	for _, t := range sites {
		if isIP(t) {
			ipSites = append(ipSites, t)
		} else {
			nameSites = append(nameSites, t)
		}
	}
	inDown := func(t string) bool { return bad[t] == "DOWN" && m.role(t) == "site" }
	if len(ipSites) > 0 && len(nameSites) > 0 && len(downSites) >= len(nameSites) {
		allNames := true
		for _, t := range nameSites {
			if !inDown(t) {
				allNames = false
			}
		}
		anyIPBad := false
		for _, t := range ipSites {
			if _, ok := bad[t]; ok {
				anyIPBad = true
			}
		}
		if allNames && !anyIPBad {
			return diag{"🔴", "Names do not resolve (DNS)",
				"Pings by IP address work but host names do not resolve. Check DNS on the router/AdGuard and at the ISP.", "alert"}
		}
	}
	if len(downSites) > 0 {
		return diag{"🟠", "Unreachable: " + names(downSites),
			"Other external hosts work - likely a problem with this service or the route to it.", "warning"}
	}
	if w := weak("site"); len(w) > 0 {
		return diag{"🟠", "Unstable connection: " + names(w),
			"Packet loss or high latency to external hosts. The internet works, but with interruptions.", "warning"}
	}
	if len(weak("router")) > 0 {
		return diag{"🟠", "Router responds with interruptions",
			"Packet loss or latency on the path to the router: check the cable or Wi-Fi link and network load.", "warning"}
	}
	if len(weak("gateway")) > 0 {
		return diag{"🟠", "Docker gateway on the server has interruptions", "Check the server's load and its network interface.", "warning"}
	}
	if w := weak("dns"); len(w) > 0 {
		if len(w) == len(dns) {
			return diag{"🟠", "DNS servers are not working",
				"Sites may open by IP but not by name. Check DNS on the router and at the ISP.", "warning"}
		}
		return diag{"🟠", "DNS server not responding: " + names(w),
			"The other DNS servers work and sites open. Only noticeable if pages load slowly.", "warning"}
	}
	return diag{"🟠", "Network problems detected", "", "warning"}
}

func (m *Monitor) changeLine(c Change) string {
	label, state := m.label(c.Target), c.State
	parts := make([]string, len(c.Reasons))
	for i, r := range c.Reasons {
		parts[i] = reasonText(r)
	}
	reasons := strings.Join(parts, ", ")
	if reasons == "" {
		reasons = stateText[state]
	}
	switch c.Kind {
	case "problem":
		return fmt.Sprintf("%s %s - %s", stateIcon[state], label, reasons)
	case "worse":
		return fmt.Sprintf("🔴⬇️ %s - got worse: %s", label, reasons)
	case "better":
		return fmt.Sprintf("🟠⬆️ %s - improving, not fully recovered: %s", label, reasons)
	case "recovered":
		return fmt.Sprintf("🟢 %s - back to normal (problem lasted %s)", label, DurationText(c.Duration))
	}
	return fmt.Sprintf("%s %s - connection has stabilized, now: %s", stateIcon[state], label, stateText[state])
}

// Message is a queued notification.
type Message struct{ Level, Subject, Description, Text string }

func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// compose is compose(): the message for a set of changes and the current states (in np_state scan order).
func (m *Monitor) compose(changes []Change, states []TargetState, ts int64) Message {
	stillBad := map[string]TargetState{}
	var stillBadKeys []string
	for _, s := range states {
		if s.State != "OK" {
			stillBad[s.Target] = s
			stillBadKeys = append(stillBadKeys, s.Target)
		}
	}
	kinds := map[string]bool{}
	for _, c := range changes {
		kinds[c.Kind] = true
	}
	var icon, title, hint, level string
	onlyUnstableStable := true
	for k := range kinds {
		if k != "unstable" && k != "stable" {
			onlyUnstableStable = false
		}
	}
	switch {
	case kinds["unstable"] && onlyUnstableStable:
		icon, level = "🟡", "warning"
		var names []string
		for _, c := range changes {
			if c.Kind == "unstable" {
				names = append(names, m.shortName(c.Target))
			}
		}
		title = "Unstable connection: " + strings.Join(names, ", ")
		hint = "The state keeps changing, so repeated notifications for these targets are muted. Details are in the Internet Health event log."
	case len(stillBad) > 0:
		d := m.diagnose(states)
		icon, title, hint, level = d.icon, d.title, d.hint, d.level
		if !kinds["problem"] && !kinds["worse"] {
			if kinds["recovered"] {
				icon, title, level = "🟠", "Partially recovered. "+title, "warning"
			} else if kinds["better"] {
				icon, title, level = "🟠", "Improving, not fully recovered. "+title, "warning"
			}
		}
	default:
		icon, level, hint = "✅", "normal", ""
		title = "Connection has stabilized"
		if kinds["recovered"] {
			title = "Everything is back to normal"
		}
	}
	shown := map[string]bool{}
	for _, c := range changes {
		shown[c.Target] = true
	}
	lines := []string{fmt.Sprintf("%s %s", icon, title), "", "What changed:"}
	for _, c := range changes {
		if c.Kind != "unstable" {
			lines = append(lines, "• "+m.changeLine(c))
		}
	}
	var groupOrder []string
	groups := map[string][]Change{}
	for _, c := range changes {
		if c.Kind == "unstable" {
			if _, ok := groups[c.State]; !ok {
				groupOrder = append(groupOrder, c.State)
			}
			groups[c.State] = append(groups[c.State], c)
		}
	}
	for _, state := range groupOrder {
		group := groups[state]
		top := group[0]
		for _, c := range group {
			if c.Count > top.Count {
				top = c
			}
		}
		names := make([]string, len(group))
		for i, c := range group {
			names[i] = m.shortName(c.Target)
		}
		stay := "they stay"
		if len(group) == 1 {
			stay = "it stays"
		}
		lines = append(lines, fmt.Sprintf("• 🟡 %s - state keeps changing (%d times in %s), now: %s. Further notifications are muted until %s stable for %d min",
			strings.Join(names, ", "), top.Count, DurationText(top.Window), stateText[state], stay, FlapQuiet/60))
	}
	sort.Strings(stillBadKeys)
	var others []string
	for _, t := range stillBadKeys {
		if !shown[t] {
			others = append(others, t)
		}
	}
	if len(others) > 0 {
		lines = append(lines, "", "Still not OK:")
		for _, t := range others {
			s := stillBad[t]
			parts := make([]string, len(s.Reasons))
			for i, r := range s.Reasons {
				parts[i] = reasonText(r)
			}
			why := strings.Join(parts, ", ")
			if why == "" {
				why = stateText[s.State]
			}
			lines = append(lines, fmt.Sprintf("• %s %s - %s", stateIcon[s.State], m.label(t), why))
		}
	}
	if hint != "" {
		lines = append(lines, "", hint)
	}
	lines = append(lines, "", "Time: "+time.Unix(ts, 0).In(time.Local).Format(timeFormat))
	var kept []string
	for i, line := range lines {
		joined := strings.Join(append(append([]string{}, kept...), line), Newline)
		if utf8.RuneCountInString(joined) > MaxMessage-60 {
			kept = append(kept, fmt.Sprintf("... and %d more lines (see the Internet Health event log)", len(lines)-i))
			break
		}
		kept = append(kept, line)
	}
	desc := title
	if hint != "" {
		desc += ". " + hint
	}
	return Message{Level: level, Subject: cut(fmt.Sprintf("%s Internet Health: %s", icon, title), 120),
		Description: cut(desc, 240), Text: strings.Join(kept, Newline)}
}

// Label is label(): the display text of a target in messages.
func (m *Monitor) Label(target string) string { return m.label(target) }
