// Package telegram sends the queued notifications to a Telegram chat with the Bot API (same behaviour as Python).
package telegram

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/d1-m4ss/internet-health/internal/monitor"
	"github.com/d1-m4ss/internet-health/internal/pyfmt"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

// Constants copied from netprobe_extensions.py.
const (
	API        = "https://api.telegram.org"
	Poll       = 5 * time.Second
	Timeout    = 10 * time.Second
	MaxAge     = 86400
	Batch      = 10
	Late       = 120
	maxText    = 4096
	maxBodyLen = 65536
)

var (
	tokenRe = regexp.MustCompile(`^\d{4,}:[A-Za-z0-9_-]{20,}$`)
	chatRe  = regexp.MustCompile(`^(-?\d{3,20}|@[A-Za-z][A-Za-z0-9_]{4,31})$`)
	control = regexp.MustCompile(`[\x00-\x1f\x7f\\]+`)
)

// Error carries a readable reason (never containing the token) and an optional Retry-After.
type Error struct {
	Msg        string
	RetryAfter int
}

func (e *Error) Error() string { return e.Msg }

// ErrInvalid is a rejected settings patch (a 400 for the API).
var ErrInvalid = errors.New("invalid telegram settings")

// Poster does one POST to the Bot API: the HTTP status and the answer as an object; a network failure is an error.
type Poster func(ctx context.Context, url string, payload map[string]any, timeout time.Duration) (int, map[string]any, error)

// Config is telegram_config().
type Config struct {
	Enabled bool
	Token   string
	ChatID  string
	Source  string // "env", "ui" or ""
	ArmedAt int64
	Ready   bool
}

// Service is the Telegram part of one data folder.
type Service struct {
	Dir     string
	Store   *store.Store
	Now     func() time.Time
	Alert   func() settings.Alert
	LookEnv func(string) (string, bool)
	Post    Poster
	APIBase string
	Sleep   func(time.Duration)
	// Background lets a saved configuration start the sender goroutine (off in tests and in the contract harness).
	Background bool

	mu      sync.Mutex // Extension.lock for the settings file
	tickMu  sync.Mutex
	fails   int
	retryAt int64
	started bool
	stop    chan struct{}
}

// New creates the service with the real HTTP client.
func New(dir string, st *store.Store, now func() time.Time, alert func() settings.Alert, look func(string) (string, bool)) *Service {
	return &Service{Dir: dir, Store: st, Now: now, Alert: alert, LookEnv: look, Post: HTTPPost, APIBase: API, Sleep: time.Sleep}
}

func (s *Service) path(name string) string { return filepath.Join(s.Dir, name) }

// HTTPPost is telegram_post.
func HTTPPost(ctx context.Context, u string, payload map[string]any, timeout time.Duration) (int, map[string]any, error) {
	body, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New(scrubURL(err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Internet-Health")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			return 0, nil, ue.Err
		}
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyLen))
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var extra json.RawMessage
	if dec.Decode(&out) != nil || out == nil || !errors.Is(dec.Decode(&extra), io.EOF) {
		out = map[string]any{}
	}
	return resp.StatusCode, out, nil
}

func scrubURL(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

func isStr(v any) (string, bool) { s, ok := v.(string); return s, ok }

func intOf(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok || strings.ContainsAny(string(n), ".eE") {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

// Config is telegram_config: TELEGRAM_BOT_TOKEN + TELEGRAM_CHAT_ID in the environment win over the file.
func (s *Service) Config() Config {
	saved := settings.ReadDoc(s.path("telegram.json"))
	envToken, envChat := pyfmt.Strip(s.env("TELEGRAM_BOT_TOKEN")), pyfmt.Strip(s.env("TELEGRAM_CHAT_ID"))
	fromEnv := envToken != "" && envChat != ""
	token, chat := text(saved, "token"), text(saved, "chat_id")
	if fromEnv {
		token, chat = envToken, envChat
	}
	enabled := fromEnv
	if v, ok := saved.Get("enabled"); ok {
		if b, isBool := v.(bool); isBool {
			enabled = b
		}
	}
	var armed int64
	if v, ok := saved.Get("armed_at"); ok {
		if i, isInt := intOf(v); isInt {
			armed = i
		}
	}
	source := ""
	switch {
	case fromEnv:
		source = "env"
	case token != "" || chat != "":
		source = "ui"
	}
	return Config{Enabled: enabled, Token: token, ChatID: chat, Source: source, ArmedAt: armed, Ready: tokenRe.MatchString(token) && chatRe.MatchString(chat)}
}

// text is str(saved.get(key) or ""): falsy values become "".
func text(d *settings.Doc, key string) string {
	v, ok := d.Get(key)
	if !ok || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if !x {
			return ""
		}
		return "True"
	case json.Number:
		if f, err := x.Float64(); err == nil && f == 0 {
			return ""
		}
		return string(x)
	case []any:
		if len(x) == 0 {
			return ""
		}
	case map[string]any:
		if len(x) == 0 {
			return ""
		}
	}
	return fmt.Sprint(v)
}

func (s *Service) env(name string) string {
	if s.LookEnv == nil {
		return ""
	}
	v, _ := s.LookEnv(name)
	return v
}

// View is telegram_view: what the browser may see, never the token itself.
func (s *Service) View() (map[string]any, error) {
	cfg := s.Config()
	state := settings.ReadDoc(s.path("telegram-state.json"))
	var queued int64
	var oldest *int64
	var retry any
	if cfg.Enabled && cfg.Ready {
		now := s.Now().Unix()
		floor := max(cfg.ArmedAt, now-MaxAge)
		if err := s.Store.R.QueryRow("SELECT COUNT(*),MIN(ts) FROM np_notifications WHERE tg=0 AND ts>=?", floor).Scan(&queued, &oldest); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if queued > 0 && s.retryAt > now {
			retry = s.retryAt
		}
		s.mu.Unlock()
	}
	get := func(k string) any { v, _ := state.Get(k); return v }
	var oldestV any
	if oldest != nil {
		oldestV = *oldest
	}
	var source any
	if cfg.Source != "" {
		source = cfg.Source
	}
	return map[string]any{"enabled": cfg.Enabled, "configured": cfg.Ready, "token_set": cfg.Token != "", "chat_set": cfg.ChatID != "", "source": source,
		"last_ok_ts": get("last_ok_ts"), "last_error": get("last_error"), "last_error_ts": get("last_error_ts"),
		"queued": queued, "oldest_ts": oldestV, "retry_ts": retry}, nil
}

// Update is update_telegram; the raw body is nil when Python's get_json(silent=True) gave None.
func (s *Service) Update(raw []byte) (map[string]any, error) {
	bad := func(msg string) (map[string]any, error) { return nil, fmt.Errorf("%w: %s", ErrInvalid, msg) }
	var patch map[string]any
	if raw != nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&patch) != nil {
			patch = nil
		}
	}
	if patch == nil {
		return bad("Unknown or invalid Telegram settings")
	}
	for k := range patch {
		if k != "enabled" && k != "token" && k != "chat_id" && k != "clear" {
			return bad("Unknown or invalid Telegram settings")
		}
	}
	if v, ok := patch["enabled"]; ok {
		if _, isBool := v.(bool); !isBool {
			return bad("enabled must be a boolean")
		}
	}
	if v, ok := patch["clear"]; ok && v != true {
		return bad("clear must be true")
	}
	for _, k := range []string{"token", "chat_id"} {
		if v, ok := patch[k]; ok {
			if _, isString := v.(string); !isString {
				return bad(k + " must be a string")
			}
		}
	}
	token, _ := patch["token"].(string)
	chat, _ := patch["chat_id"].(string)
	token, chat = pyfmt.Strip(token), pyfmt.Strip(chat)
	if token != "" && !tokenRe.MatchString(token) {
		return bad("The bot token looks like 123456789:AAH… (from @BotFather)")
	}
	if chat != "" && !chatRe.MatchString(chat) {
		return bad("The chat ID is a number such as -1001234567890 (or @channelname)")
	}
	s.mu.Lock()
	before := s.Config()
	_, clear := patch["clear"]
	if before.Source == "env" && (token != "" || chat != "" || clear) {
		s.mu.Unlock()
		return bad("The token and chat are set by the container environment; change them there")
	}
	saved := settings.ReadDoc(s.path("telegram.json"))
	if clear {
		saved.Delete("token")
		saved.Delete("chat_id")
	}
	if token != "" {
		saved.Set("token", token)
	}
	if chat != "" {
		saved.Set("chat_id", chat)
	}
	if v, ok := patch["enabled"]; ok {
		saved.Set("enabled", v)
	}
	afterEnabled := before.Enabled
	if v, ok := saved.Get("enabled"); ok {
		if b, isBool := v.(bool); isBool {
			afterEnabled = b
		}
	}
	if afterEnabled && !before.Enabled {
		saved.Set("armed_at", s.Now().Unix()) // switching it on never replays old messages
	}
	if err := saved.Write(s.path("telegram.json")); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Unlock()
	view, err := s.View()
	if err != nil {
		return nil, err
	}
	if s.Background && view["enabled"] == true && view["configured"] == true {
		s.Start()
	}
	return view, nil
}

func (s *Service) note(errText string, now int64) {
	state := settings.ReadDoc(s.path("telegram-state.json"))
	if errText == "" {
		state.Set("last_ok_ts", now)
		state.Delete("last_error")
		state.Delete("last_error_ts")
	} else {
		r := []rune(errText)
		if len(r) > 300 {
			r = r[:300]
		}
		state.Set("last_error", string(r))
		state.Set("last_error_ts", now)
	}
	if err := state.Write(s.path("telegram-state.json")); err != nil {
		slog.Warn("Telegram state could not be saved")
	}
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// Send is telegram_send: one text through the Bot API.
func (s *Service) Send(ctx context.Context, msg, token, chatID string) error {
	cfg := s.Config()
	if token == "" {
		token = cfg.Token
	}
	if chatID == "" {
		chatID = cfg.ChatID
	}
	if !tokenRe.MatchString(token) || !chatRe.MatchString(chatID) {
		return &Error{Msg: "Telegram is not configured: a bot token and a chat ID are needed"}
	}
	scrub := func(m string) string { return strings.ReplaceAll(m, token, "***") }
	status, body, err := s.Post(ctx, s.APIBase+"/bot"+token+"/sendMessage",
		map[string]any{"chat_id": chatID, "text": cut(msg, maxText), "disable_web_page_preview": true}, Timeout)
	if err != nil {
		m := err.Error()
		if m == "" {
			m = fmt.Sprintf("%T", err)
		}
		return &Error{Msg: "api.telegram.org is not reachable: " + scrub(m)}
	}
	if ok, _ := body["ok"].(bool); status == 200 && ok {
		return nil
	}
	desc := pyTruthyStr(body["description"])
	reason := cut(strings.Join(strings.Fields(control.ReplaceAllString(desc, " ")), " "), 200)
	if reason = scrub(reason); reason == "" {
		reason = "no details"
	}
	e := &Error{Msg: fmt.Sprintf("Telegram refused the message (%d): %s", status, reason)}
	if params, ok := body["parameters"].(map[string]any); ok {
		if n, isInt := intOf(params["retry_after"]); isInt && n > 0 && n <= 3600 {
			e.RetryAfter = int(n)
		}
	}
	return e
}

// Test is telegram_test: the values from the form when given, else the saved ones.
func (s *Service) Test(ctx context.Context, token, chatID string) error {
	if err := s.Send(ctx, "✅ Internet Health: test message\nTelegram is connected; alerts will arrive in this chat.", token, chatID); err != nil {
		return err
	}
	s.note("", s.Now().Unix())
	return nil
}

// LateNote is late_note: the line added to a message that reaches Telegram well after the event.
func LateNote(eventTS, now int64) string {
	wait := now - eventTS
	if wait < Late {
		return ""
	}
	minutes := wait / 60
	var late string
	if minutes < 60 {
		late = fmt.Sprintf("%d min", minutes)
	} else {
		late = fmt.Sprintf("%d h %02d min", minutes/60, minutes%60)
	}
	ev, cur := time.Unix(eventTS, 0).In(time.Local), time.Unix(now, 0).In(time.Local)
	layout := "15:04, 02.01"
	if ev.Format("20060102") == cur.Format("20060102") {
		layout = "15:04"
	}
	return fmt.Sprintf("⏱ Delivered %s late: the event happened at %s", late, ev.Format(layout))
}

// Tick is telegram_tick: delivers queued notifications Telegram has not seen yet; the number sent.
func (s *Service) Tick(ctx context.Context) (int, error) {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	cfg := s.Config()
	if !(cfg.Enabled && cfg.Ready) || !s.Alert().Enabled {
		return 0, nil
	}
	now := s.Now().Unix()
	s.mu.Lock()
	wait := now < s.retryAt
	s.mu.Unlock()
	if wait {
		return 0, nil
	}
	if _, err := s.Store.W.Exec("UPDATE np_notifications SET tg=2 WHERE tg=0 AND ts<?", max(cfg.ArmedAt, now-MaxAge)); err != nil {
		return 0, err
	}
	rows, err := s.Store.R.Query("SELECT id,ts,subject,message FROM np_notifications WHERE tg=0 ORDER BY id LIMIT ?", Batch)
	if err != nil {
		return 0, err
	}
	type item struct {
		id, ts           int64
		subject, message string
	}
	var queue []item
	for rows.Next() {
		var it item
		var msg sql.NullString
		if err := rows.Scan(&it.id, &it.ts, &it.subject, &msg); err != nil {
			rows.Close()
			return 0, err
		}
		it.message = msg.String
		queue = append(queue, it)
	}
	rows.Close()
	sent := 0
	for _, it := range queue {
		msg := pyfmt.Strip(strings.ReplaceAll(it.message, monitor.Newline, "\n"))
		if msg == "" {
			msg = it.subject
		}
		if note := LateNote(it.ts, s.Now().Unix()); note != "" {
			msg = cut(msg, maxText-len([]rune(note))-2) + "\n\n" + note
		}
		if err := s.Send(ctx, msg, "", ""); err != nil {
			var te *Error
			errors.As(err, &te)
			s.mu.Lock()
			s.fails++
			delay := int64(min(900, 30<<min(s.fails-1, 30)))
			if te != nil && te.RetryAfter > 0 {
				delay = int64(te.RetryAfter)
			}
			s.retryAt = now + delay
			first := s.fails == 1
			s.mu.Unlock()
			if first {
				slog.Warn("Telegram delivery failed: " + err.Error())
			}
			s.note(err.Error(), now)
			return sent, nil
		}
		if _, err := s.Store.W.Exec("UPDATE np_notifications SET tg=1 WHERE id=?", it.id); err != nil {
			return sent, err
		}
		s.mu.Lock()
		s.fails, s.retryAt = 0, 0
		s.mu.Unlock()
		sent++
		s.note("", now)
		if len(queue) > 1 {
			s.Sleep(time.Second) // the Bot API allows about one message a second per chat
		}
	}
	return sent, nil
}

// Start runs the background sender (one per process); it is a no-op when already running.
func (s *Service) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.stop = make(chan struct{})
	stop := s.stop
	s.mu.Unlock()
	go func() {
		for {
			func() {
				defer func() {
					if r := recover(); r != nil {
						slog.Error(fmt.Sprintf("Telegram delivery round failed: %v", r))
					}
				}()
				if _, err := s.Tick(context.Background()); err != nil {
					slog.Error("Telegram delivery round failed: " + err.Error())
				}
			}()
			select { // always a full pause after a round, like tg_stop.wait
			case <-stop:
				return
			case <-time.After(Poll):
			}
		}
	}()
}

// Stop ends the background sender.
func (s *Service) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		close(s.stop)
		s.started = false
	}
}

// pyTruthyStr is str(value or "") for a decoded JSON value.
func pyTruthyStr(v any) string {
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
	case json.Number:
		if f, err := x.Float64(); err == nil && f == 0 {
			return ""
		}
		return string(x)
	case []any:
		if len(x) == 0 {
			return ""
		}
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = pyRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		if len(x) == 0 {
			return ""
		}
		return fmt.Sprint(x)
	}
	return fmt.Sprint(v)
}

func pyRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return "'" + x + "'"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return string(x)
	}
	return fmt.Sprint(v)
}
