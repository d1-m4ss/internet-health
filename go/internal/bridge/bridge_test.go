//go:build !windows

package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const token = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// TestMain lets the test binary stand in for `flock` (macOS has none): it takes a non-blocking exclusive lock on descriptor 9,
// which the script opened with `exec 9>lockfile`, exactly like `flock -n 9`.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "flock" {
		fd, err := strconv.Atoi(os.Args[len(os.Args)-1])
		if err != nil {
			os.Exit(2)
		}
		if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			if errors.Is(err, syscall.EWOULDBLOCK) {
				os.Exit(1)
			}
			os.Exit(2)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func scriptPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("../../../src/netprobe-unraid-notify.sh")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type request struct{ path, key string }
type ack struct{ path, key, length string }

// fixture is one test's world: the files the script reads, the HTTP server it polls and the fake commands on its PATH.
type fixture struct {
	t                          *testing.T
	root, bin, callsDir        string
	clock, failFlag, delayFlag string
	tokenFile, settings, state string
	env                        map[string]string
	server                     *httptest.Server
	mu                         sync.Mutex
	records                    []map[string]any
	monitoring                 map[string]any
	raw                        []byte
	status, ackStatus          int
	requests                   []request
	acks                       []ack
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	for _, tool := range []string{"bash", "jq", "curl", "timeout"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	root := t.TempDir()
	f := &fixture{t: t, root: root, bin: filepath.Join(root, "bin"), callsDir: filepath.Join(root, "calls"),
		clock: filepath.Join(root, "clock"), failFlag: filepath.Join(root, "fail"), delayFlag: filepath.Join(root, "delay"),
		tokenFile: filepath.Join(root, "notify-token"), settings: filepath.Join(root, "alert-settings.json"), state: filepath.Join(root, "bridge-state.json"),
		monitoring: map[string]any{}, status: 200, ackStatus: 200}
	for _, d := range []string{f.bin, f.callsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.write(f.clock, "1000")
	f.write(f.tokenFile, token+"\n")
	if err := os.Chmod(f.tokenFile, 0o600); err != nil {
		t.Fatal(err)
	}
	f.write(f.settings, `{"enabled":true}`)
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	f.env = map[string]string{
		"NETPROBE_API_BASE": f.server.URL, "NETPROBE_NOTIFY_TOKEN_FILE": f.tokenFile, "NETPROBE_STATE_FILE": f.state,
		"NETPROBE_SETTINGS_FILE": f.settings, "UNRAID_NOTIFY": filepath.Join(f.bin, "notify"), "FIXTURE_CLOCK": f.clock,
		"FIXTURE_CALLS": f.callsDir, "FIXTURE_FAIL": f.failFlag, "FIXTURE_DELAY": f.delayFlag,
		"NETPROBE_LOCK_FILE": filepath.Join(root, "bridge.lock"), "PATH": f.bin + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
	f.executable("date", "#!/bin/sh\ncat \"$FIXTURE_CLOCK\"\n")
	// every call is one file of NUL-terminated arguments, numbered in order
	f.executable("notify", "#!/bin/sh\nn=$(( $(ls \"$FIXTURE_CALLS\" | wc -l) + 1 ))\nprintf '%s\\000' \"$@\" > \"$FIXTURE_CALLS/$(printf '%04d' $n)\"\n"+
		"[ -e \"$FIXTURE_DELAY\" ] && sleep 1\n[ -e \"$FIXTURE_FAIL\" ] && exit 1\nexit 0\n")
	if _, err := exec.LookPath("flock"); err != nil {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(self, filepath.Join(f.bin, "flock")); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fixture) write(path, text string) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) executable(name, text string) {
	f.t.Helper()
	path := filepath.Join(f.bin, name)
	f.write(path, text)
	if err := os.Chmod(path, 0o700); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Header.Get("X-NetProbe-Notify-Key")
	if r.Method == http.MethodPost {
		f.acks = append(f.acks, ack{r.URL.Path, key, strconv.FormatInt(r.ContentLength, 10)})
		w.WriteHeader(f.ackStatus)
		if f.ackStatus == 200 {
			var rest []map[string]any
			for _, rec := range f.records {
				if r.URL.Path != fmt.Sprintf("/api/notifications/%v/ack", rec["id"]) {
					rest = append(rest, rec)
				}
			}
			f.records = rest
		}
		return
	}
	f.requests = append(f.requests, request{r.URL.Path, key})
	body := f.raw
	if body == nil {
		body = f.payloadJSON()
	}
	w.WriteHeader(f.status)
	w.Write(body)
}

func (f *fixture) clockNow() int {
	data, _ := os.ReadFile(f.clock)
	n, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return n
}

func (f *fixture) payload() map[string]any {
	records := f.records
	if records == nil {
		records = []map[string]any{}
	}
	p := map[string]any{"notifications": records, "latest_probe_ts": f.clockNow() - 1, "process_started_at": 900, "max_sample_age": 180}
	for k, v := range f.monitoring {
		p[k] = v
	}
	return p
}

func (f *fixture) payloadJSON() []byte {
	data, err := json.Marshal(f.payload())
	if err != nil {
		f.t.Error(err)
	}
	return data
}

func record(updates ...map[string]any) map[string]any {
	r := map[string]any{"id": 1, "ts": 999, "level": "warning", "subject": "Internet Health: degraded", "message": "Loss 20%; $(touch /tmp/no-eval)"}
	for _, u := range updates {
		for k, v := range u {
			r[k] = v
		}
	}
	return r
}

func (f *fixture) setRecords(r ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records = r
}

// bridge runs the script with the clock at `now` and reports its exit code and stderr.
func (f *fixture) bridge(now ...int) (int, string) {
	f.t.Helper()
	at := 1000
	if len(now) > 0 {
		at = now[0]
	}
	f.write(f.clock, strconv.Itoa(at))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", scriptPath(f.t))
	cmd.Env = f.environ()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	return exitCode(f.t, err), stderr.String()
}

func (f *fixture) environ() []string {
	env := os.Environ()
	for k, v := range f.env {
		env = append(env, k+"="+v)
	}
	return env
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	t.Fatal(err)
	return -1
}

func (f *fixture) ok(now ...int) {
	f.t.Helper()
	if code, stderr := f.bridge(now...); code != 0 {
		f.t.Fatalf("the bridge exited %d: %s", code, stderr)
	}
}

func (f *fixture) fails(now ...int) {
	f.t.Helper()
	if code, _ := f.bridge(now...); code == 0 {
		f.t.Fatal("the bridge should have failed")
	}
}

// calls are the arguments of every notify call, in order.
func (f *fixture) calls() [][]string {
	entries, _ := os.ReadDir(f.callsDir)
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	var out [][]string
	for _, n := range names {
		data, _ := os.ReadFile(filepath.Join(f.callsDir, n))
		out = append(out, strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00"))
	}
	return out
}

func (f *fixture) snapshot() ([]request, []ack) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]request(nil), f.requests...), append([]ack(nil), f.acks...)
}

func (f *fixture) noCallsNoAcks() {
	f.t.Helper()
	_, acks := f.snapshot()
	if n := len(f.calls()); n != 0 || len(acks) != 0 {
		f.t.Fatalf("expected no delivery and no ack, got %d calls and %d acks", n, len(acks))
	}
}

func after(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return "\x00missing"
}

func has(args []string, flag string) bool { return after(args, flag) != "\x00missing" }

func (f *fixture) subjectOf(call int) string { return after(f.calls()[call], "-s") }

func TestDeliveryUsesLiteralArgumentsAndAuthenticatedEmptyAck(t *testing.T) {
	f := newFixture(t)
	f.setRecords(record())
	f.ok()
	reqs, acks := f.snapshot()
	if len(reqs) != 1 || reqs[0] != (request{"/api/notifications/pending", token}) {
		t.Fatalf("requests: %v", reqs)
	}
	if len(acks) != 1 || acks[0] != (ack{"/api/notifications/1/ack", token, "0"}) {
		t.Fatalf("acks: %v", acks)
	}
	args := f.calls()[0]
	want := record()
	for flag, value := range map[string]string{"-i": "warning", "-m": want["message"].(string), "-s": "Internet Health: degraded", "-e": "Internet Health"} {
		if got := after(args, flag); got != value {
			t.Errorf("%s = %q, want %q", flag, got, value)
		}
	}
	if has(args, "-l") {
		t.Error("a link was passed although none is configured")
	}
}

func TestTheDataFolderAloneLocatesTheTokenTheSettingsAndTheState(t *testing.T) {
	f := newFixture(t)
	folder := filepath.Join(f.root, "data-folder")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for src, dst := range map[string]string{f.tokenFile: "notify-token", f.settings: "alert-settings.json"} {
		data, _ := os.ReadFile(src)
		if err := os.WriteFile(filepath.Join(folder, dst), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"NETPROBE_NOTIFY_TOKEN_FILE", "NETPROBE_SETTINGS_FILE", "NETPROBE_STATE_FILE"} {
		delete(f.env, k)
	}
	f.env["NETPROBE_DATA_DIR"] = folder
	f.setRecords(record())
	f.ok()
	reqs, _ := f.snapshot()
	if len(reqs) != 1 || reqs[0] != (request{"/api/notifications/pending", token}) {
		t.Fatalf("requests: %v", reqs)
	}
	if _, err := os.Stat(filepath.Join(folder, "notify-bridge-state.json")); err != nil {
		t.Error("the state is not kept in the same folder")
	}
}

func TestExplicitWebLinkIsLiteralAndRejectsNonHTTPOrControls(t *testing.T) {
	f := newFixture(t)
	f.env["NETPROBE_WEB_URL"] = "http://192.168.1.4:8788/"
	f.setRecords(record())
	f.ok()
	if got := after(f.calls()[0], "-l"); got != "http://192.168.1.4:8788/" {
		t.Errorf("link %q", got)
	}
	for _, invalid := range []string{"javascript:alert(1)", "http://localhost/\nbad"} {
		f.env["NETPROBE_WEB_URL"] = invalid
		f.fails()
	}
	if n := len(f.calls()); n != 1 {
		t.Errorf("%d calls", n)
	}
}

func TestEmptyQueueInitializesWithoutSyntheticNotification(t *testing.T) {
	f := newFixture(t)
	f.ok()
	f.noCallsNoAcks()
}

func TestFailedNotifyRemainsQueuedForLaterRetry(t *testing.T) {
	f := newFixture(t)
	f.setRecords(record())
	f.write(f.failFlag, "")
	f.fails()
	if _, acks := f.snapshot(); len(acks) != 0 {
		t.Fatal("acked although notify failed")
	}
	os.Remove(f.failFlag)
	f.ok(1060)
	_, acks := f.snapshot()
	if len(f.calls()) != 2 || len(acks) != 1 || len(f.records) != 0 {
		t.Fatalf("calls %d acks %d records %d", len(f.calls()), len(acks), len(f.records))
	}
}

func TestAckFailureRetriesWithoutResendingDeliveredNotification(t *testing.T) {
	f := newFixture(t)
	f.setRecords(record())
	f.ackStatus = 503
	f.fails()
	f.ackStatus = 200
	f.ok(1060)
	_, acks := f.snapshot()
	if len(f.calls()) != 1 || len(acks) != 2 || len(f.records) != 0 {
		t.Fatalf("calls %d acks %d records %d", len(f.calls()), len(acks), len(f.records))
	}
}

func TestMalformedRecordRejectsEntireBatchBeforeDelivery(t *testing.T) {
	bad := []map[string]any{{"id": "../../oops"}, {"id": true}, {"level": "critical"}, {"message": nil}, {"ts": "123"},
		{"subject": "bad\nheader"}, {"message": strings.Repeat("x", 4097)}}
	for i, b := range bad {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			f := newFixture(t)
			if _, hasID := b["id"]; hasID {
				f.setRecords(record(), record(b))
			} else {
				f.setRecords(record(), record(map[string]any{"id": 2}, b))
			}
			f.bridge()
			f.noCallsNoAcks()
		})
	}
}

func TestInvalidJSONAndOversizedBodyNeverAck(t *testing.T) {
	for _, raw := range [][]byte{[]byte("not json"), []byte(`{"notifications":null}`), bytes.Repeat([]byte("x"), 600000)} {
		f := newFixture(t)
		f.raw = raw
		f.bridge()
		f.noCallsNoAcks()
	}
}

func TestMultipleJSONDocumentsAreNotAcceptedAsOneResponse(t *testing.T) {
	f := newFixture(t)
	f.setRecords(record())
	one := f.payloadJSON()
	f.raw = append(append([]byte{}, one...), one...)
	f.fails()
	f.noCallsNoAcks()
}

func TestCorruptCheckpointRefusesDeliveryInsteadOfForgettingIDs(t *testing.T) {
	f := newFixture(t)
	f.write(f.state, `{"delivered": [1]`)
	f.setRecords(record())
	f.fails()
	f.noCallsNoAcks()
}

func TestDuplicateRecordInResponseIsDeliveredOnce(t *testing.T) {
	f := newFixture(t)
	f.setRecords(record(), record())
	f.ok()
	if n := len(f.calls()); n != 1 {
		t.Errorf("%d calls", n)
	}
}

func TestDisabledAlertsDoNotPollOrNotify(t *testing.T) {
	f := newFixture(t)
	f.write(f.settings, `{"enabled":false}`)
	f.setRecords(record())
	f.status = 503
	f.bridge()
	f.bridge(1060)
	if reqs, _ := f.snapshot(); len(reqs) != 0 || len(f.calls()) != 0 {
		t.Fatalf("%d requests, %d calls", len(reqs), len(f.calls()))
	}
}

func TestInvalidSettingsFailClosed(t *testing.T) {
	for _, text := range []string{`{"enabled":null}`, `{"enabled":"false"}`, `{}`, `invalid`, `{"enabled":false}{"enabled":true}`} {
		f := newFixture(t)
		f.write(f.settings, text)
		f.fails()
		if reqs, _ := f.snapshot(); len(reqs) != 0 || len(f.calls()) != 0 {
			t.Fatalf("%q: %d requests, %d calls", text, len(reqs), len(f.calls()))
		}
	}
}

func TestTwoDistinctSpacedPollsConfirmUnavailableThenRecovery(t *testing.T) {
	f := newFixture(t)
	f.status = 503
	f.bridge(1000)
	f.bridge(1000)
	f.bridge(1049)
	if len(f.calls()) != 0 {
		t.Fatal("notified too early")
	}
	f.bridge(1060)
	f.bridge(1120)
	if len(f.calls()) != 1 || !strings.Contains(f.subjectOf(0), "monitoring is not working") {
		t.Fatalf("calls: %v", f.calls())
	}
	f.status = 200
	f.bridge(1180)
	f.bridge(1180)
	if len(f.calls()) != 1 {
		t.Fatal("recovered after one poll")
	}
	f.bridge(1240)
	f.bridge(1300)
	if len(f.calls()) != 2 || after(f.calls()[1], "-i") != "normal" {
		t.Fatalf("calls: %v", f.calls())
	}
}

func TestFailedHealthNotificationRetriesWithoutRepeatAfterSuccess(t *testing.T) {
	f := newFixture(t)
	f.status = 503
	f.bridge(1000)
	f.write(f.failFlag, "")
	f.bridge(1060)
	os.Remove(f.failFlag)
	f.bridge(1120)
	f.bridge(1180)
	if n := len(f.calls()); n != 2 {
		t.Errorf("%d calls", n)
	}
}

func TestHTTP200WithStaleSamplesWarnsAndRequiresTwoFreshPollsToRecover(t *testing.T) {
	f := newFixture(t)
	f.monitoring["latest_probe_ts"] = 600
	f.bridge(1000)
	f.bridge(1049)
	if len(f.calls()) != 0 {
		t.Fatal("notified too early")
	}
	f.bridge(1060)
	f.bridge(1120)
	if len(f.calls()) != 1 || !strings.Contains(f.subjectOf(0), "monitoring is not working") {
		t.Fatalf("calls: %v", f.calls())
	}
	f.monitoring["latest_probe_ts"] = 1170
	f.bridge(1180)
	if len(f.calls()) != 1 {
		t.Fatal("recovered after one fresh poll")
	}
	f.bridge(1240)
	if len(f.calls()) != 2 || after(f.calls()[1], "-i") != "normal" {
		t.Fatalf("calls: %v", f.calls())
	}
}

func TestReachableButStaleAPIDoesNotClearConfirmedOutage(t *testing.T) {
	f := newFixture(t)
	f.status = 503
	f.bridge(1000)
	f.bridge(1060)
	if len(f.calls()) != 1 {
		t.Fatalf("%d calls", len(f.calls()))
	}
	f.status = 200
	f.monitoring["latest_probe_ts"] = 600
	f.bridge(1120)
	f.bridge(1180)
	if len(f.calls()) != 1 {
		t.Fatalf("%d calls", len(f.calls()))
	}
}

func TestFutureSampleIsUnhealthyAndQueuedEventsAreNotDeliveredOrAcked(t *testing.T) {
	f := newFixture(t)
	f.monitoring["latest_probe_ts"] = 2000
	f.setRecords(record())
	f.fails(1000)
	if len(f.calls()) != 0 {
		t.Fatal("delivered on a future sample")
	}
	f.bridge(1060)
	if len(f.calls()) != 1 || !strings.Contains(f.subjectOf(0), "monitoring is not working") {
		t.Fatalf("calls: %v", f.calls())
	}
	if _, acks := f.snapshot(); len(acks) != 0 {
		t.Fatal("acked")
	}
}

func TestStartupGraceIsQuietButCannotConfirmRecoveryWithoutASample(t *testing.T) {
	f := newFixture(t)
	f.monitoring["latest_probe_ts"] = nil
	f.monitoring["process_started_at"] = 1000
	f.bridge(1000)
	f.bridge(1060)
	f.bridge(1180)
	if len(f.calls()) != 0 {
		t.Fatal("notified during the startup grace")
	}
	f.bridge(1240)
	f.bridge(1300)
	if len(f.calls()) != 1 {
		t.Fatalf("%d calls", len(f.calls()))
	}
	f.monitoring["process_started_at"] = 1300
	f.bridge(1360)
	f.bridge(1420)
	if len(f.calls()) != 1 {
		t.Fatalf("%d calls", len(f.calls()))
	}
	f.monitoring["latest_probe_ts"] = 1470
	f.bridge(1480)
	if len(f.calls()) != 1 {
		t.Fatalf("%d calls", len(f.calls()))
	}
	f.bridge(1540)
	if len(f.calls()) != 2 {
		t.Fatalf("%d calls", len(f.calls()))
	}
}

func TestMalformedOrMissingMonitoringMetadataFailsClosed(t *testing.T) {
	type bad struct {
		key   string
		value any // "missing" removes the key; "inf" sends the non-standard Infinity
	}
	for _, b := range []bad{{"latest_probe_ts", "missing"}, {"process_started_at", "missing"}, {"max_sample_age", "missing"},
		{"latest_probe_ts", true}, {"latest_probe_ts", 999.5}, {"latest_probe_ts", "inf"}, {"process_started_at", nil},
		{"process_started_at", 1001}, {"max_sample_age", "180"}, {"max_sample_age", nil}} {
		t.Run(fmt.Sprintf("%s=%v", b.key, b.value), func(t *testing.T) {
			f := newFixture(t)
			f.setRecords(record())
			p := f.payload()
			switch b.value {
			case "missing":
				delete(p, b.key)
			case "inf":
				p[b.key] = "__INF__"
			default:
				p[b.key] = b.value
			}
			data, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			f.raw = bytes.ReplaceAll(data, []byte(`"__INF__"`), []byte("Infinity"))
			f.fails()
			f.noCallsNoAcks()
		})
	}
}

func TestSampleExactlyAtAgeLimitStillDelivers(t *testing.T) {
	f := newFixture(t)
	f.monitoring["latest_probe_ts"] = 820
	f.setRecords(record())
	f.ok(1000)
	if _, acks := f.snapshot(); len(f.calls()) != 1 || len(acks) != 1 {
		t.Fatalf("calls %d acks %d", len(f.calls()), len(acks))
	}
}

func TestMissingOrPermissiveTokenDoesNotPoll(t *testing.T) {
	f := newFixture(t)
	if err := os.Chmod(f.tokenFile, 0o644); err != nil {
		t.Fatal(err)
	}
	f.fails()
	os.Remove(f.tokenFile)
	f.fails()
	if reqs, _ := f.snapshot(); len(reqs) != 0 {
		t.Fatalf("%d requests", len(reqs))
	}
}

func TestNotifyReadingStdinCannotSwallowRemainingRecords(t *testing.T) {
	f := newFixture(t)
	f.executable("notify", "#!/bin/sh\ncat > /dev/null\nn=$(( $(ls \"$FIXTURE_CALLS\" | wc -l) + 1 ))\nprintf '%s\\000' \"$@\" > \"$FIXTURE_CALLS/$(printf '%04d' $n)\"\n")
	f.setRecords(record(map[string]any{"id": 1}), record(map[string]any{"id": 2, "subject": "Internet Health: second"}))
	f.ok()
	_, acks := f.snapshot()
	if len(f.calls()) != 2 || len(acks) != 2 || acks[0].path != "/api/notifications/1/ack" || acks[1].path != "/api/notifications/2/ack" {
		t.Fatalf("calls %d acks %v", len(f.calls()), acks)
	}
}

func TestCheckpointIDsThatAreNoLongerPendingAreForgotten(t *testing.T) {
	f := newFixture(t)
	f.write(f.state, `{"health":"OK","candidate":"OK","streak":0,"last_poll":0,"delivered":[7,8]}`)
	f.setRecords(record(map[string]any{"id": 8}))
	f.ok()
	if len(f.calls()) != 0 {
		t.Fatal("id 8 was already delivered: only its ack is retried")
	}
	data, _ := os.ReadFile(f.state)
	var state struct{ Delivered []int }
	if err := json.Unmarshal(data, &state); err != nil || len(state.Delivered) != 0 {
		t.Fatalf("state %s (%v)", data, err)
	}
}

func TestLockFileLocationIsConfigurableAndOffTheUserShare(t *testing.T) {
	f := newFixture(t)
	lock := filepath.Join(f.root, "elsewhere.lock")
	f.env["NETPROBE_LOCK_FILE"] = lock
	f.setRecords(record())
	f.ok()
	if _, err := os.Stat(lock); err != nil {
		t.Error("the configured lock file was not created")
	}
	if _, err := os.Stat(f.state + ".lock"); err == nil {
		t.Error("a lock file was made next to the state file")
	}
}

func TestTokenOfAtLeast32HexCharactersIsAccepted(t *testing.T) {
	f := newFixture(t)
	short := strings.Repeat("b", 32)
	f.write(f.tokenFile, short+"\n")
	f.setRecords(record())
	f.ok()
	if reqs, _ := f.snapshot(); len(reqs) != 1 || reqs[0] != (request{"/api/notifications/pending", short}) {
		t.Fatalf("requests: %v", reqs)
	}
}

func TestDescriptionFromTheAPIIsUsedAndMessageIsPassedUnchanged(t *testing.T) {
	f := newFixture(t)
	f.setRecords(record(map[string]any{"description": "Нет интернета. Проверьте провайдера.", "message": `🔴 Нет интернета\nGoogle — нет ответа`}))
	f.ok()
	args := f.calls()[0]
	if after(args, "-d") != "Нет интернета. Проверьте провайдера." || after(args, "-m") != `🔴 Нет интернета\nGoogle — нет ответа` {
		t.Fatalf("args: %q", args)
	}
}

func TestMissingDescriptionFallsBackToAFlatExcerptWithoutLiteralNewlines(t *testing.T) {
	f := newFixture(t)
	f.setRecords(record(map[string]any{"message": `Line one\nLine two`}))
	f.ok()
	if got := after(f.calls()[0], "-d"); got != "Line one Line two" {
		t.Errorf("description %q", got)
	}
}

func TestInvalidDescriptionRejectsTheWholeBatch(t *testing.T) {
	for _, bad := range []any{strings.Repeat("x", 241), "bad\nline", 5} {
		f := newFixture(t)
		f.setRecords(record(map[string]any{"description": bad}))
		f.fails()
		f.noCallsNoAcks()
	}
}

func TestHealthMessagesAreRussianWithIcons(t *testing.T) {
	f := newFixture(t)
	f.monitoring = map[string]any{"latest_probe_ts": 100}
	f.fails(1000)
	f.fails(1100)
	subject := f.subjectOf(0)
	if !strings.HasPrefix(subject, "⚠️") || !strings.Contains(subject, "Internet Health") {
		t.Errorf("subject %q", subject)
	}
}

func TestConcurrentInvocationSkipsLockedDelivery(t *testing.T) {
	f := newFixture(t)
	f.setRecords(record())
	f.write(f.delayFlag, "")
	f.write(f.clock, "1000")
	first := exec.Command("bash", scriptPath(t))
	first.Env = f.environ()
	var out bytes.Buffer
	first.Stdout, first.Stderr = &out, &out
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- first.Wait() }()
	defer first.Process.Kill()
	var firstErr error
	exited := false
	deadline := time.Now().Add(5 * time.Second)
	for len(f.calls()) == 0 && !exited && time.Now().Before(deadline) {
		select {
		case firstErr = <-done:
			exited = true
		case <-time.After(20 * time.Millisecond):
		}
	}
	f.ok()
	if !exited {
		select {
		case firstErr = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the first run did not finish")
		}
	}
	if firstErr != nil {
		t.Fatalf("the first run failed: %v: %s", firstErr, out.String())
	}
	if reqs, _ := f.snapshot(); len(f.calls()) != 1 || len(reqs) != 1 {
		t.Fatalf("calls %d requests %d", len(f.calls()), len(reqs))
	}
}
