// Package config reads the same environment variables as src/app.py with the same defaults.
package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// DNSServer is one probed resolver.
type DNSServer struct {
	Name *string `json:"name"`
	IP   string  `json:"ip"`
}

// Config is the whole environment of the app.
type Config struct {
	WebPort            int
	DBPath             string
	ProbeInterval      int
	PingCount          int
	PingWait           int
	AppTimezone        string
	Sites              []string
	RouterIP           string
	RouterName         string
	DNSTestSites       []string
	DNSServers         []string
	DNSServersDetail   []DNSServer
	WeightLoss         float64
	WeightLatency      float64
	WeightJitter       float64
	WeightDNSLatency   float64
	ThresholdLoss      float64
	ThresholdLatency   float64
	ThresholdJitter    float64
	ThresholdDNS       float64
	SpeedtestEnabled   bool
	SpeedtestInterval  int
	SpeedtestBackend   string
	LiveLogPollSeconds int
	// Warnings are lines the caller logs once at start (deprecated variables).
	Warnings []string
}

// DNSTestSite is the first test site, kept for the older UI logic.
func (c Config) DNSTestSite() string { return c.DNSTestSites[0] }

// ParseBool mirrors parse_bool_env.
func ParseBool(value string, set bool, def bool) bool {
	if !set {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// NormalizeSpeedtestBackend mirrors normalize_speedtest_backend.
func NormalizeSpeedtestBackend(value, name string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(value))
	if v == "" {
		v = "fast"
	}
	switch v {
	case "fast", "fast.com", "python", "legacy", "speedtest-cli":
		return "fast", nil
	case "cloudflare", "cf":
		return "cloudflare", nil
	case "ookla", "official", "speedtest":
		return "ookla", nil
	}
	return "", fmt.Errorf("%s must be 'fast', 'cloudflare' or 'ookla'", name)
}

// CSV mirrors parse_csv_env: comma separated, trimmed, empty items dropped.
func CSV(raw string) []string {
	out := []string{}
	for _, item := range strings.Split(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

type env struct {
	look func(string) (string, bool)
	err  error
}

// lookup distinguishes unset from set-but-empty, like os.getenv(name, default) in Python.
func (e *env) lookup(name string) (string, bool) { return e.look(name) }

func (e *env) get(name string) string {
	v, _ := e.look(name)
	return v
}

func (e *env) str(name, def string) string {
	if v, ok := e.lookup(name); ok {
		return v
	}
	return def
}

func (e *env) integer(name string, def int) int {
	v, ok := e.lookup(name)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil && e.err == nil {
		e.err = fmt.Errorf("%s must be an integer, got %q", name, v)
	}
	return n
}

func (e *env) float(name string, def float64) float64 {
	v, ok := e.lookup(name)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err == nil && (math.IsInf(f, 0) || math.IsNaN(f)) {
		err = fmt.Errorf("not finite")
	}
	if err != nil && e.err == nil {
		e.err = fmt.Errorf("%s must be a number, got %q", name, v)
	}
	return f
}

var defaultDNS = map[int][2]string{
	1: {"Google_DNS", "8.8.8.8"},
	2: {"Quad9_DNS", "9.9.9.9"},
	3: {"CloudFlare_DNS", "1.1.1.1"},
}

// Load reads the configuration; look is os.LookupEnv in the app.
func Load(look func(string) (string, bool)) (Config, error) {
	e := &env{look: look}
	getenv := e.get
	isSet := func(n string) bool { _, ok := look(n); return ok }
	c := Config{}
	c.WebPort = e.integer("WEB_PORT", 8080)
	c.DBPath = e.str("DB_PATH", "/data/netprobe.sqlite")
	if strings.EqualFold(strings.TrimSpace(getenv("DB_ENGINE")), "postgres") || ParseBool(getenv("USE_POSTGRES"), isSet("USE_POSTGRES"), false) {
		c.Warnings = append(c.Warnings, fmt.Sprintf("Postgres is no longer supported; using the SQLite file %s", c.DBPath))
	}
	c.ProbeInterval = e.integer("PROBE_INTERVAL", 30)
	c.PingCount = e.integer("PING_COUNT", 4)
	c.PingWait = e.integer("PING_WAIT", 2)
	if c.PingWait < 1 {
		c.PingWait = 1
	}
	c.AppTimezone = e.str("APP_TIMEZONE", "UTC")
	c.Sites = CSV(e.str("SITES", "fast.com,google.com,youtube.com"))
	c.RouterIP = strings.TrimSpace(getenv("ROUTER_IP"))
	name := strings.TrimSpace(getenv("ROUTER_NAME"))
	if r := []rune(name); len(r) > 40 {
		name = string(r[:40])
	}
	if name == "" {
		name = "Router"
	}
	c.RouterName = name
	legacy := e.str("DNS_TEST_SITE", "google.com")
	c.DNSTestSites = CSV(e.str("DNS_TEST_SITES", legacy))
	if len(c.DNSTestSites) == 0 {
		c.DNSTestSites = []string{"google.com"}
	}
	c.DNSServers = []string{}
	c.DNSServersDetail = []DNSServer{}
	for i := 1; i <= 4; i++ {
		def := defaultDNS[i]
		n := strings.TrimSpace(e.str(fmt.Sprintf("DNS_NAMESERVER_%d", i), def[0]))
		ip := strings.TrimSpace(e.str(fmt.Sprintf("DNS_NAMESERVER_%d_IP", i), def[1]))
		if ip == "" {
			continue
		}
		d := DNSServer{IP: ip}
		if n != "" {
			nn := n
			d.Name = &nn
		}
		c.DNSServers = append(c.DNSServers, ip)
		c.DNSServersDetail = append(c.DNSServersDetail, d)
	}
	c.WeightLoss = e.float("WEIGHT_LOSS", 0.6)
	c.WeightLatency = e.float("WEIGHT_LATENCY", 0.15)
	c.WeightJitter = e.float("WEIGHT_JITTER", 0.2)
	c.WeightDNSLatency = e.float("WEIGHT_DNS_LATENCY", 0.05)
	c.ThresholdLoss = e.float("THRESHOLD_LOSS", 5)
	c.ThresholdLatency = e.float("THRESHOLD_LATENCY", 100)
	c.ThresholdJitter = e.float("THRESHOLD_JITTER", 30)
	c.ThresholdDNS = e.float("THRESHOLD_DNS_LATENCY", 100)
	c.SpeedtestEnabled = ParseBool(getenv("SPEEDTEST_ENABLED"), isSet("SPEEDTEST_ENABLED"), true)
	c.SpeedtestInterval = e.integer("SPEEDTEST_INTERVAL", 14400)
	rawBackend := getenv("SPEEDTEST_BACKEND")
	b, err := NormalizeSpeedtestBackend(rawBackend, "SPEEDTEST_BACKEND")
	if err != nil && e.err == nil {
		e.err = err
	}
	c.SpeedtestBackend = b
	switch strings.ToLower(strings.TrimSpace(rawBackend)) {
	case "python", "legacy", "speedtest-cli":
		c.Warnings = append(c.Warnings, fmt.Sprintf("SPEEDTEST_BACKEND=%s no longer exists; Fast.com is used", rawBackend))
	}
	c.LiveLogPollSeconds = 2
	if v, ok := e.lookup("LIVE_LOG_POLL_SECONDS"); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			c.LiveLogPollSeconds = n
			if n < 1 {
				c.LiveLogPollSeconds = 1
			}
		}
	}
	return c, e.err
}
