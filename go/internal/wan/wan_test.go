package wan

import (
	"context"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

func TestIsGlobal(t *testing.T) {
	for ip, want := range map[string]bool{"8.8.8.8": true, "1.1.1.1": true, "10.0.0.1": false, "192.168.1.1": false, "100.64.0.1": false,
		"127.0.0.1": false, "169.254.1.1": false, "2606:4700::1111": true, "fe80::1": false, "fd00::1": false, "::ffff:8.8.8.8": true} {
		if got := IsGlobal(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: %v", ip, got)
		}
	}
}

func TestWanFlapRateLimit(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "n.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := int64(1_800_000_000)
	ip := "8.8.8.8"
	s := New(st, dir, func() time.Time { return time.Unix(now, 0) },
		func() settings.Prefs { return settings.Prefs{ShowPublicIP: true, WANCheckMin: 1, WANNotify: true} },
		func() settings.Alert { return settings.Alert{Enabled: true} })
	s.NoThreads = true
	isp := "ISP"
	s.Observe(ip, &isp) // first sighting is just remembered
	for i := 0; i < 12; i++ {
		ip = []string{"1.1.1.1", "9.9.9.9"}[i%2]
		now += 5
		s.Observe(ip, &isp) // pending
		s.Observe(ip, &isp) // confirmed -> notification
	}
	var n int
	st.R.QueryRow("SELECT COUNT(*) FROM np_notifications WHERE subject LIKE ?", Icon+"%").Scan(&n)
	if n != NotifyMaxHour {
		t.Fatalf("%d notifications", n)
	}
	// a single odd answer is not a change
	s.Observe("4.4.4.4", &isp)
	s.Observe(ip, &isp)
	if s.State() == nil {
		t.Fatal("state lost")
	}
	if n, err := s.Forget(); err != nil {
		t.Fatal(err, n)
	}
	_ = context.Background
}
