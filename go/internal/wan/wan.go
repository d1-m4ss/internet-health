// Package wan looks up the internet-facing address and provider (opt-in), remembers the last one, tags probe samples
// with it and announces a confirmed change.
package wan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/d1-m4ss/internet-health/internal/monitor"
	"github.com/d1-m4ss/internet-health/internal/pyfmt"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

// Constants copied from netprobe_extensions.py.
const (
	Grace         = 120
	CheckEvery    = 60
	FullEvery     = 86400
	Icon          = "🌐"
	NotifyMaxHour = 6
	MaxAge        = 900
	Retry         = 60
	FetchTimeout  = 5 * time.Second
)

// Sources are PUBLIC_IP_SOURCES and OnlySources PUBLIC_IP_ONLY.
var (
	Sources     = []string{"https://ipwho.is/", "https://api.ipify.org", "https://icanhazip.com"}
	OnlySources = []string{"https://api.ipify.org", "https://icanhazip.com"}
)

var controlRe = regexp.MustCompile(`[\x00-\x1f\x7f\\]+`)

// Cache is one answer of the lookup.
type Cache struct {
	IP        *string
	ISP       *string
	Source    *string
	CheckedAt int64
	Error     *string
}

// Fetcher asks one service: (address, provider).
type Fetcher func(ctx context.Context, url string) (string, *string, error)

// Service is the WAN part of one data folder.
type Service struct {
	Store                *store.Store
	DataDir              string
	Now                  func() time.Time
	Prefs                func() settings.Prefs
	Alert                func() settings.Alert
	Fetch                Fetcher
	Sources, OnlySources []string
	// NoThreads keeps lookups from starting in the background (the contract harness: no network).
	NoThreads bool
	// Lock is the monitor's lock (Extension.lock): queueing a message and forgetting addresses take it.
	Lock sync.Locker

	mu        sync.Mutex // ip_lock
	cache     *Cache
	looking   atomic.Bool
	pending   *pendingChange
	checkedAt *int64
}

type pendingChange struct {
	ip  string
	isp *string
}

// New builds the service with the real fetcher.
func New(st *store.Store, dir string, now func() time.Time, prefs func() settings.Prefs, alert func() settings.Alert) *Service {
	return &Service{Store: st, DataDir: dir, Now: now, Prefs: prefs, Alert: alert, Fetch: HTTPFetch, Sources: Sources, OnlySources: OnlySources}
}

func (s *Service) lock() func() {
	if s.Lock == nil {
		return func() {}
	}
	s.Lock.Lock()
	return s.Lock.Unlock
}

// IsGlobal is ipaddress.ip_address(x).is_global.
func IsGlobal(a netip.Addr) bool {
	a = a.WithZone("")
	if a.Is4In6() {
		a = a.Unmap()
	}
	for _, p := range specialNets {
		if p.Contains(a) {
			for _, e := range globalExceptions {
				if e.Contains(a) {
					return true
				}
			}
			return false
		}
	}
	return true
}

var specialNets, globalExceptions = func() ([]netip.Prefix, []netip.Prefix) {
	var out, exc []netip.Prefix
	for _, p := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24",
		"192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32",
		"::1/128", "::/128", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "fc00::/7", "fe80::/10", "fec0::/10"} {
		out = append(out, netip.MustParsePrefix(p))
	}
	for _, p := range []string{"192.0.0.9/32", "192.0.0.10/32", "2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28", "2001:30::/28"} {
		exc = append(exc, netip.MustParsePrefix(p))
	}
	return out, exc
}()

// HTTPFetch is fetch_public_ip: (address, ISP name) the internet sees, from one service.
func HTTPFetch(ctx context.Context, rawURL string) (string, *string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", nil, err
	}
	host := u.Hostname()
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", "Internet-Health")
	req.Header.Set("Accept", "application/json, text/plain")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", nil, fmt.Errorf("HTTP Error %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	text := pyfmt.Strip(strings.ToValidUTF8(string(raw), "�"))
	var isp *string
	if strings.HasPrefix(text, "{") {
		var payload map[string]any
		if json.Unmarshal([]byte(text), &payload) != nil {
			return "", nil, fmt.Errorf("%s did not answer with valid JSON", host)
		}
		if payload == nil || payload["success"] != true {
			return "", nil, fmt.Errorf("%s reported a failed lookup", host)
		}
		text = ""
		if ip, ok := payload["ip"]; ok {
			text = truthyStr(ip)
		}
		conn, _ := payload["connection"].(map[string]any)
		name := conn["isp"]
		if t := truthyStr(name); t == "" {
			name = conn["org"]
		}
		if n, ok := name.(string); ok {
			c := cutRunes(strings.Join(strings.Fields(controlRe.ReplaceAllString(n, " ")), " "), 120)
			if c != "" {
				isp = &c
			}
		}
	}
	addr, err := netip.ParseAddr(text)
	if err != nil {
		return "", nil, fmt.Errorf("%s did not answer with an IP address", host)
	}
	if !IsGlobal(addr) {
		return "", nil, fmt.Errorf("%s answered with a non-public address", host)
	}
	return addr.String(), isp, nil
}

func truthyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return ""
	case float64:
		if x == 0 {
			return ""
		}
		return fmt.Sprint(x)
	}
	return fmt.Sprint(v)
}

func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func sp(s string) *string { return &s }

func hostOf(raw string) string { u, _ := url.Parse(raw); return u.Hostname() }

// Public is public_ip(): the cached answer or {enabled: false}; a lookup is started in the background when it is stale.
func (s *Service) Public() map[string]any {
	prefs := s.Prefs()
	if !prefs.ShowPublicIP {
		s.mu.Lock()
		s.cache = nil
		s.mu.Unlock()
		return map[string]any{"enabled": false}
	}
	every := int64(prefs.WANCheckMin) * 60
	s.mu.Lock()
	now := s.Now().Unix()
	cached := s.cache
	var fresh bool
	if cached != nil {
		limit := int64(Retry)
		if cached.IP != nil {
			limit = every + Grace
		}
		fresh = every == 0 || now-cached.CheckedAt < limit
	} else {
		fresh = every == 0
	}
	if !fresh {
		s.startLookupLocked()
	}
	info := map[string]any{"enabled": true, "every_min": prefs.WANCheckMin, "refreshing": s.looking.Load()}
	s.mu.Unlock()
	if cached != nil {
		info["ip"], info["isp"], info["source"], info["checked_at"], info["error"] = ptr(cached.IP), ptr(cached.ISP), ptr(cached.Source), cached.CheckedAt, ptr(cached.Error)
		return info
	}
	info["pending"], info["ip"], info["isp"], info["source"], info["checked_at"], info["error"] = every != 0, nil, nil, nil, nil, nil
	return info
}

func ptr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func (s *Service) startLookupLocked() {
	if s.NoThreads || !s.looking.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.looking.Store(false)
		defer func() {
			if r := recover(); r != nil {
				slog.Error(fmt.Sprintf("Public IP lookup failed: %v", r))
			}
		}()
		s.Refresh(context.Background())
	}()
}

// Request is request_public_ip: the Refresh button.
func (s *Service) Request() map[string]any {
	if !s.Prefs().ShowPublicIP {
		return map[string]any{"enabled": false}
	}
	s.mu.Lock()
	s.startLookupLocked()
	s.mu.Unlock()
	return s.Public()
}

// Refresh is refresh_public_ip: tries the services in turn.
func (s *Service) Refresh(ctx context.Context) {
	var failures []string
	var result *Cache
	for _, u := range s.Sources {
		addr, isp, err := s.Fetch(ctx, u)
		if err != nil {
			m := err.Error()
			if m == "" {
				m = fmt.Sprintf("%T", err)
			}
			failures = append(failures, hostOf(u)+": "+m)
			continue
		}
		result = &Cache{IP: &addr, ISP: isp, Source: sp(hostOf(u)), CheckedAt: s.Now().Unix()}
		break
	}
	if result == nil {
		msg := strings.Join(failures, "; ")
		slog.Warn("Public IP lookup failed: " + msg)
		result = &Cache{CheckedAt: s.Now().Unix(), Error: sp(cutRunes(msg, 300))}
	}
	s.mu.Lock()
	if s.Prefs().ShowPublicIP { // switched off meanwhile: keep nothing
		s.cache = result
	}
	s.mu.Unlock()
	if result.IP != nil {
		s.Observe(*result.IP, result.ISP)
	}
}

// Cached is the address of the last lookup as /api/wan/sources shows it (ok when the cache holds one).
func (s *Service) Cached() (string, *string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil || s.cache.IP == nil {
		return "", nil, false
	}
	return *s.cache.IP, s.cache.ISP, true
}

// Current is current_wan: the last confirmed address and provider, only while the option is on; never touches the network.
func (s *Service) Current() (ip, isp *string) {
	s.mu.Lock()
	cached := s.cache
	s.mu.Unlock()
	prefs := s.Prefs()
	if cached == nil || cached.IP == nil || !prefs.ShowPublicIP || prefs.WANCheckMin == 0 ||
		s.Now().Unix()-cached.CheckedAt > max(MaxAge, 2*int64(prefs.WANCheckMin)*60) {
		return nil, nil
	}
	return cached.IP, cached.ISP
}

// Tick is wan_tick: one check of the WAN address.
func (s *Service) Tick(ctx context.Context) {
	prefs := s.Prefs()
	if !prefs.ShowPublicIP || prefs.WANCheckMin == 0 {
		return
	}
	now := s.Now().Unix()
	s.mu.Lock()
	s.checkedAt = &now
	cached := s.cache
	s.mu.Unlock()
	if cached != nil && cached.IP != nil && now-cached.CheckedAt < FullEvery {
		answered := false
		for _, u := range s.OnlySources {
			addr, _, err := s.Fetch(ctx, u)
			if err != nil {
				continue
			}
			answered = true
			if addr == *cached.IP {
				s.mu.Lock()
				if s.cache == cached {
					c := *cached
					c.CheckedAt = now
					s.cache = &c
				}
				s.mu.Unlock()
				s.Observe(addr, cached.ISP)
				return
			}
			break // the address changed: look up the provider too
		}
		if !answered {
			return // no answer from any service (offline): keep what is known
		}
	}
	s.Refresh(ctx)
}

// Due is wan_due.
func (s *Service) Due() bool {
	every := int64(s.Prefs().WANCheckMin) * 60
	if every == 0 || !s.Prefs().ShowPublicIP {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending != nil || s.checkedAt == nil || s.Now().Unix()-*s.checkedAt >= every-CheckEvery/2
}

// Run is start_wan_watcher: idle (no requests) while the option is off.
func (s *Service) Run(stop <-chan struct{}) {
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error(fmt.Sprintf("WAN address check failed: %v", r))
				}
			}()
			if s.Due() {
				s.Tick(context.Background())
			}
		}()
		select {
		case <-stop:
			return
		case <-time.After(CheckEvery * time.Second):
		}
	}
}

func (s *Service) statePath() string { return s.DataDir + "/wan-state.json" }

// State is wan_state(): the last known address (nil when there is none).
func (s *Service) State() *settings.Doc {
	d := settings.ReadDoc(s.statePath())
	if v, ok := d.Get("ip"); !ok || !truthy(v) {
		return nil
	}
	return d
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// Observe is wan_observe: a change of address confirmed by two checks in a row is remembered and, when asked for, announced.
func (s *Service) Observe(address string, provider *string) {
	if !s.Prefs().ShowPublicIP {
		return
	}
	now := s.Now().Unix()
	known := s.State()
	if known == nil {
		d := settings.NewDoc()
		d.Set("ip", address)
		d.Set("isp", ptr(provider))
		d.Set("since", now)
		s.writeState(d)
		s.mu.Lock()
		s.pending = nil
		s.mu.Unlock()
		return
	}
	if kip, _ := known.Get("ip"); kip == address {
		s.mu.Lock()
		s.pending = nil
		s.mu.Unlock()
		if provider != nil && *provider != "" {
			if kisp, _ := known.Get("isp"); kisp != *provider {
				known.Set("isp", *provider)
				s.writeState(known)
			}
		}
		return
	}
	s.mu.Lock()
	if s.pending == nil || s.pending.ip != address {
		s.pending = &pendingChange{address, provider} // first sighting
		s.mu.Unlock()
		return
	}
	if provider == nil || *provider == "" {
		provider = s.pending.isp
	}
	s.pending = nil
	s.mu.Unlock()
	d := settings.NewDoc()
	d.Set("ip", address)
	d.Set("isp", ptr(provider))
	d.Set("since", now)
	s.writeState(d)
	if err := s.notifyChange(known, address, provider, now); err != nil {
		slog.Error("WAN change notification failed: " + err.Error())
	}
}

func (s *Service) writeState(d *settings.Doc) {
	if err := d.Write(s.statePath()); err != nil {
		slog.Error("wan-state.json could not be written: " + err.Error())
	}
}

func isString(v any) (string, bool) { s, ok := v.(string); return s, ok && s != "" }

func (s *Service) notifyChange(before *settings.Doc, ip string, isp *string, now int64) error {
	prefs := s.Prefs()
	if !prefs.WANNotify || prefs.WANCheckMin == 0 || !s.Alert().Enabled {
		return nil
	}
	name := func(isp string) string {
		n := cutRunes(strings.Join(strings.Fields(controlRe.ReplaceAllString(isp, " ")), " "), 120)
		if n == "" {
			return "provider not reported"
		}
		return n
	}
	bispV, _ := before.Get("isp")
	bisp, bok := isString(bispV)
	aisp := ""
	if isp != nil {
		aisp = *isp
	}
	changed := bok && aisp != "" && bisp != aisp
	clock := func(t int64) string { return time.Unix(t, 0).In(time.Local).Format("15:04, 02.01") }
	var title string
	if changed {
		title = "WAN changed: " + name(aisp)
	} else {
		title = "External IP changed"
		if aisp != "" {
			title += " (" + name(aisp) + ")"
		}
	}
	bip, _ := before.Get("ip")
	since := ""
	if v, ok := before.Get("since"); ok && truthy(v) {
		if n, isNum := v.(json.Number); isNum {
			if t, err := n.Int64(); err == nil {
				since = " (since " + clock(t) + ")"
			}
		}
	}
	tail := "The provider assigned a new address, or the router switched links."
	if changed {
		tail = "The router may have switched to another link, or the provider assigned a new address."
	}
	lines := []string{fmt.Sprintf("%s %s", Icon, title), "",
		fmt.Sprintf("• Before: %s · %v%s", name(bisp), bip, since), fmt.Sprintf("• Now: %s · %s", name(aisp), ip), "", tail,
		"", "Time: " + time.Unix(now, 0).In(time.Local).Format("15:04, 02.01.2006 MST")}
	defer s.lock()()
	var recent int
	if err := s.Store.R.QueryRow("SELECT COUNT(*) FROM np_notifications WHERE subject LIKE ? AND ts>?", Icon+"%", now-3600).Scan(&recent); err != nil {
		return err
	}
	if recent >= NotifyMaxHour {
		slog.Warn("WAN changed again; the hourly notification limit is used up")
		return nil
	}
	level := "normal"
	if changed {
		level = "warning"
	}
	return monitor.QueueMessage(s.Store, now, level, fmt.Sprintf("%s Internet Health: %s", Icon, title),
		fmt.Sprintf("%s: %v → %s", title, bip, ip), strings.Join(lines, monitor.Newline))
}

// Forget is forget_wan: erases every recorded address and provider from the history; the number of rows changed.
func (s *Service) Forget() (int64, error) {
	defer s.lock()()
	res, err := s.Store.W.Exec("UPDATE np_targets SET wan_ip=NULL,wan_isp=NULL WHERE wan_ip IS NOT NULL OR wan_isp IS NOT NULL")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
