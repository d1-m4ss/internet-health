package turbo

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/monitor"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

func TestTargets(t *testing.T) {
	r, h := Targets(" 192.168.1.1 ", []string{"fast.com", "8.8.8.8", "192.168.1.1", "1.1.1.1", "9.9.9.9", "8.8.8.8"}, []string{"4.4.4.4"})
	if r != "192.168.1.1" || !reflect.DeepEqual(h, []string{"8.8.8.8", "1.1.1.1"}) {
		t.Fatal(r, h)
	}
	_, h = Targets("", []string{"fast.com"}, []string{"192.168.1.1", "8.8.4.4", "8.8.4.4"})
	if !reflect.DeepEqual(h, []string{"8.8.4.4"}) {
		t.Fatal(h)
	}
}

func TestShortDuration(t *testing.T) {
	for in, want := range map[int64]string{5: "5 s", 60: "1 min", 75: "1 min 15 s", 3599: "59 min 59 s"} {
		if got := ShortDuration(in); got != want {
			t.Errorf("%d: %q", in, got)
		}
	}
}

func TestOutageIsDecidedAndQueuedInOneTransaction(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "n.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := int64(1_800_000_000)
	alert := func() settings.Alert { return settings.Alert{Enabled: true, Turbo: true} }
	mon, err := monitor.New(&monitor.Monitor{Store: st, Settings: alert, Clock: fixedClock{&now}})
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Store: st, Mon: mon, Now: func() time.Time { return time.Unix(now, 0) }, Alert: alert, Router: "", Hosts: []string{"8.8.8.8", "1.1.1.1"}}
	down, up := []bool{false, false}, []bool{true, false}
	for i, round := range [][]bool{down, down, down, up, up} {
		now += 5
		if err := s.step(now, nil, round); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
	}
	var status string
	st.R.QueryRow("SELECT status FROM np_outages").Scan(&status)
	if status != "pending" {
		t.Fatalf("status %q, the regular cycle has not been recorded yet", status)
	}
	mon.LastRecordAt = float64(now + 1) // the regular cycle that was running at recovery has been recorded
	now += 5
	if err := s.step(now, nil, up); err != nil {
		t.Fatal(err)
	}
	var n int
	st.R.QueryRow("SELECT status FROM np_outages").Scan(&status)
	st.R.QueryRow("SELECT COUNT(*) FROM np_notifications WHERE subject LIKE ?", Icon+"%").Scan(&n)
	if status != "sent" || n != 1 {
		t.Fatalf("status %q, %d messages", status, n)
	}
	// nothing is sent twice
	now += 5
	s.step(now, nil, up)
	st.R.QueryRow("SELECT COUNT(*) FROM np_notifications WHERE subject LIKE ?", Icon+"%").Scan(&n)
	if n != 1 {
		t.Fatalf("%d messages after another round", n)
	}
}

type fixedClock struct{ now *int64 }

func (c fixedClock) Now() time.Time { return time.Unix(*c.now, 0) }
