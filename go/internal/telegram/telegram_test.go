package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

const (
	tok  = "123456789:AAH-test_token_value_0123456789abc"
	chat = "-1001234567890"
)

type fixture struct {
	t       *testing.T
	s       *Service
	dir     string
	now     int64
	sent    []map[string]any
	urls    []string
	outcome func() (int, map[string]any, error)
	sleeps  int
}

func newFixture(t *testing.T) *fixture {
	time.Local = time.UTC
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "n.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{t: t, dir: dir, now: 2_000_000_000}
	f.outcome = func() (int, map[string]any, error) { return 200, map[string]any{"ok": true}, nil }
	f.s = New(dir, st, func() time.Time { return time.Unix(f.now, 0) }, func() settings.Alert { return settings.DefaultAlert() }, func(string) (string, bool) { return "", false })
	f.s.Post = func(ctx context.Context, url string, p map[string]any, d time.Duration) (int, map[string]any, error) {
		f.urls = append(f.urls, url)
		f.sent = append(f.sent, p)
		return f.outcome()
	}
	f.s.Sleep = func(time.Duration) { f.sleeps++ }
	return f
}

func (f *fixture) configure() {
	if _, err := f.s.Update([]byte(fmt.Sprintf(`{"token":%q,"chat_id":%q,"enabled":true}`, tok, chat))); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) notify(text string, offset int64) {
	if _, err := f.s.Store.W.Exec("INSERT INTO np_notifications(ts,level,subject,message,description) VALUES (?,?,?,?,?)", f.now+offset, "warning", "s", text, "d"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) tgOf() []int {
	rows, _ := f.s.Store.R.Query("SELECT tg FROM np_notifications ORDER BY id")
	defer rows.Close()
	var out []int
	for rows.Next() {
		var v int
		rows.Scan(&v)
		out = append(out, v)
	}
	return out
}

func (f *fixture) tick() int {
	n, err := f.s.Tick(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestOnlyMessagesAfterSwitchOnAreSentWithRealNewLines(t *testing.T) {
	f := newFixture(t)
	f.notify(`old\nmessage`, -100)
	f.configure()
	f.now += 5
	f.notify(`🔴 Alert\nline two\nTime: now`, 0)
	if f.tick() != 1 {
		t.Fatal("not sent")
	}
	if f.urls[0] != "https://api.telegram.org/bot"+tok+"/sendMessage" || f.sent[0]["chat_id"] != chat || f.sent[0]["text"] != "🔴 Alert\nline two\nTime: now" {
		t.Fatalf("%v %v", f.urls, f.sent)
	}
	if got := fmt.Sprint(f.tgOf()); got != "[2 1]" {
		t.Fatal(got)
	}
	if f.tick() != 0 || len(f.sent) != 1 {
		t.Fatal("sent twice")
	}
}

func TestFailureBacksOffThenDelivers(t *testing.T) {
	f := newFixture(t)
	f.configure()
	f.now++
	f.notify("m", 0)
	f.outcome = func() (int, map[string]any, error) {
		return 401, map[string]any{"ok": false, "description": "Unauthorized"}, nil
	}
	if f.tick() != 0 || fmt.Sprint(f.tgOf()) != "[0]" {
		t.Fatal("failure handling")
	}
	v, _ := f.s.View()
	if !strings.Contains(v["last_error"].(string), "Telegram refused the message (401): Unauthorized") || fmt.Sprint(v["last_error_ts"]) != fmt.Sprint(f.now) {
		t.Fatalf("%v", v)
	}
	f.tick()
	if len(f.sent) != 1 {
		t.Fatal("second attempt inside the back-off")
	}
	f.now += 30
	f.tick()
	if len(f.sent) != 2 {
		t.Fatal("no retry after 30 s")
	}
	f.now += 59
	f.tick()
	if len(f.sent) != 2 {
		t.Fatal("the wait did not double")
	}
	f.outcome = func() (int, map[string]any, error) { return 200, map[string]any{"ok": true}, nil }
	f.now += 2
	if f.tick() != 1 || fmt.Sprint(f.tgOf()) != "[1]" {
		t.Fatal("not delivered")
	}
	v, _ = f.s.View()
	if fmt.Sprint(v["last_ok_ts"]) != fmt.Sprint(f.now) || v["last_error"] != nil {
		t.Fatalf("%v", v)
	}
}

func TestTelegramsOwnWaitIsHonoured(t *testing.T) {
	f := newFixture(t)
	f.configure()
	f.now++
	f.notify("m", 0)
	f.outcome = func() (int, map[string]any, error) {
		return 429, map[string]any{"ok": false, "parameters": map[string]any{"retry_after": json.Number("40")}}, nil
	}
	f.tick()
	f.now += 39
	f.tick()
	if len(f.sent) != 1 {
		t.Fatal("tried inside the wait")
	}
	f.now += 2
	f.tick()
	if len(f.sent) != 2 {
		t.Fatal("did not retry after the wait")
	}
}

func TestNetworkErrorsNeverContainTheToken(t *testing.T) {
	f := newFixture(t)
	f.configure()
	f.now++
	f.notify("m", 0)
	f.outcome = func() (int, map[string]any, error) {
		return 0, nil, errors.New("failed to reach https://api.telegram.org/bot" + tok + "/sendMessage")
	}
	f.tick()
	v, _ := f.s.View()
	msg := v["last_error"].(string)
	if !strings.Contains(msg, "not reachable") || strings.Contains(msg, tok) {
		t.Fatal(msg)
	}
	raw, _ := os.ReadFile(filepath.Join(f.dir, "telegram-state.json"))
	if strings.Contains(string(raw), tok) {
		t.Fatal("the token is in the state file")
	}
}

func TestOldMessageGivenUpAndBurstInBatches(t *testing.T) {
	f := newFixture(t)
	f.configure()
	f.now++
	f.notify("m", 0)
	f.now += MaxAge + 5
	if f.tick() != 0 || fmt.Sprint(f.tgOf()) != "[2]" || len(f.sent) != 0 {
		t.Fatal("old message was not given up")
	}
	f = newFixture(t)
	f.configure()
	f.now++
	for i := 0; i < 12; i++ {
		f.notify(fmt.Sprintf("message %d", i), int64(i))
	}
	if f.tick() != Batch || f.tick() != 2 {
		t.Fatal("batches")
	}
	for i, p := range f.sent {
		if p["text"] != fmt.Sprintf("message %d", i) {
			t.Fatalf("order: %v", p["text"])
		}
	}
}

func TestLateNote(t *testing.T) {
	time.Local = time.UTC
	ev := int64(2_000_000_000) // 2033-05-18 03:33:20 UTC
	if got := LateNote(ev, ev+3*3600+5*60); got != "⏱ Delivered 3 h 05 min late: the event happened at 03:33" {
		t.Fatal(got)
	}
	if got := LateNote(ev, ev+86400); got != "⏱ Delivered 24 h 00 min late: the event happened at 03:33, 18.05" {
		t.Fatal(got)
	}
	if LateNote(ev, ev+Late-1) != "" {
		t.Fatal("a prompt message got a note")
	}
}

func TestNoteSurvivesTheLengthLimit(t *testing.T) {
	f := newFixture(t)
	f.configure()
	f.notify(strings.Repeat("x", 5000), 0)
	f.now += 600
	f.tick()
	text := f.sent[0]["text"].(string)
	if len([]rune(text)) != 4096 || !strings.HasSuffix(text, "⏱ Delivered 10 min late: the event happened at 03:33") {
		t.Fatalf("%d %q", len([]rune(text)), text[len(text)-80:])
	}
}

func TestNothingSentWhileOffOrSilenced(t *testing.T) {
	f := newFixture(t)
	f.notify("m", 0)
	if f.tick() != 0 {
		t.Fatal("sent while unconfigured")
	}
	f.configure()
	f.s.Alert = func() settings.Alert { a := settings.DefaultAlert(); a.Enabled = false; return a }
	f.now++
	f.notify("m2", 0)
	if f.tick() != 0 || len(f.sent) != 0 {
		t.Fatal("the global switch did not silence Telegram")
	}
}

func TestQueueView(t *testing.T) {
	f := newFixture(t)
	f.configure()
	f.now++
	f.notify("one", 0)
	f.notify("two", 5)
	v, _ := f.s.View()
	if v["queued"] != int64(2) || v["oldest_ts"] != f.now || v["retry_ts"] != nil {
		t.Fatalf("%v", v)
	}
	f.outcome = func() (int, map[string]any, error) { return 401, map[string]any{"ok": false}, nil }
	f.tick()
	v, _ = f.s.View()
	if v["retry_ts"] != f.now+30 {
		t.Fatalf("%v", v)
	}
	f.now += 31
	f.outcome = func() (int, map[string]any, error) { return 200, map[string]any{"ok": true}, nil }
	f.tick()
	v, _ = f.s.View()
	if v["queued"] != int64(0) || v["retry_ts"] != nil {
		t.Fatalf("%v", v)
	}
}

func TestTokenIsPrivate(t *testing.T) {
	f := newFixture(t)
	f.configure()
	v, _ := f.s.View()
	for k, x := range v {
		if s, ok := x.(string); ok && strings.Contains(s, tok) {
			t.Fatalf("%s leaks the token", k)
		}
	}
	st, err := os.Stat(filepath.Join(f.dir, "telegram.json"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", err, st)
	}
}

func TestEnvironmentWinsAndRefusesEdits(t *testing.T) {
	f := newFixture(t)
	f.s.LookEnv = func(k string) (string, bool) {
		return map[string]string{"TELEGRAM_BOT_TOKEN": tok, "TELEGRAM_CHAT_ID": chat}[k], true
	}
	c := f.s.Config()
	if !c.Enabled || !c.Ready || c.Source != "env" {
		t.Fatalf("%+v", c)
	}
	if _, err := f.s.Update([]byte(`{"token":"` + tok + `"}`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("%v", err)
	}
}
