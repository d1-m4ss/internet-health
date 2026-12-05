package config

import (
	"reflect"
	"testing"
)

func mkenv(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(mkenv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.WebPort != 8080 || c.DBPath != "/data/netprobe.sqlite" || c.ProbeInterval != 30 || c.PingCount != 4 || c.PingWait != 2 {
		t.Fatalf("basic defaults wrong: %+v", c)
	}
	if !reflect.DeepEqual(c.Sites, []string{"fast.com", "google.com", "youtube.com"}) {
		t.Fatalf("sites %v", c.Sites)
	}
	if !reflect.DeepEqual(c.DNSServers, []string{"8.8.8.8", "9.9.9.9", "1.1.1.1"}) {
		t.Fatalf("dns servers %v", c.DNSServers)
	}
	if c.DNSServersDetail[2].Name == nil || *c.DNSServersDetail[2].Name != "CloudFlare_DNS" {
		t.Fatalf("detail %+v", c.DNSServersDetail)
	}
	if c.WeightLoss != 0.6 || c.WeightLatency != 0.15 || c.WeightJitter != 0.2 || c.WeightDNSLatency != 0.05 {
		t.Fatalf("weights %+v", c)
	}
	if c.ThresholdLoss != 5 || c.ThresholdLatency != 100 || c.ThresholdJitter != 30 || c.ThresholdDNS != 100 {
		t.Fatalf("thresholds %+v", c)
	}
	if !c.SpeedtestEnabled || c.SpeedtestInterval != 14400 || c.SpeedtestBackend != "fast" || c.LiveLogPollSeconds != 2 {
		t.Fatalf("speedtest %+v", c)
	}
	if c.RouterName != "Router" || c.AppTimezone != "UTC" || c.DNSTestSite() != "google.com" {
		t.Fatalf("misc %+v", c)
	}
}

func TestLoadInvalidSpeedtestBackend(t *testing.T) {
	_, err := Load(mkenv(map[string]string{"SPEEDTEST_BACKEND": "nope"}))
	if err == nil || err.Error() != "SPEEDTEST_BACKEND must be 'fast', 'cloudflare' or 'ookla'" {
		t.Fatalf("got %v", err)
	}
}

func TestLoadLegacyBackendWarns(t *testing.T) {
	c, err := Load(mkenv(map[string]string{"SPEEDTEST_BACKEND": "python"}))
	if err != nil || c.SpeedtestBackend != "fast" || len(c.Warnings) != 1 {
		t.Fatalf("%v %+v", err, c)
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := Load(mkenv(map[string]string{
		"SITES": "a.com, b.com, , c.com", "DNS_TEST_SITE": "x.org", "DNS_NAMESERVER_1_IP": "", "DNS_NAMESERVER_4": "Mine",
		"DNS_NAMESERVER_4_IP": "10.0.0.1", "PING_WAIT": "0", "ROUTER_NAME": "  Home  ", "SPEEDTEST_ENABLED": "off",
		"LIVE_LOG_POLL_SECONDS": "x", "USE_POSTGRES": "yes",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Sites, []string{"a.com", "b.com", "c.com"}) || c.DNSTestSite() != "x.org" ||
		!reflect.DeepEqual(c.DNSServers, []string{"9.9.9.9", "1.1.1.1", "10.0.0.1"}) || c.PingWait != 1 ||
		c.RouterName != "Home" || c.SpeedtestEnabled || c.LiveLogPollSeconds != 2 || len(c.Warnings) != 1 {
		t.Fatalf("%+v", c)
	}
}

func TestLoadBadInteger(t *testing.T) {
	if _, err := Load(mkenv(map[string]string{"PROBE_INTERVAL": "abc"})); err == nil {
		t.Fatal("expected an error")
	}
}

func TestLoadRejectsNonFiniteNumbers(t *testing.T) {
	if _, err := Load(mkenv(map[string]string{"THRESHOLD_LOSS": "inf"})); err == nil {
		t.Fatal("expected an error")
	}
}
