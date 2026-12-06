// Package speedtest measures the connection with Fast.com, Cloudflare or the Ookla CLI, runs the schedule and queues
// the completion and "slowed down" messages.
package speedtest

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Defaults copied from netprobe_extensions.py.
const (
	FastPage        = "https://fast.com/"
	FastAPI         = "https://api.fast.com/netflix/speedtest/v2"
	CloudflareURL   = "https://speed.cloudflare.com/__down"
	fastLoadedEvery = 400 * time.Millisecond
	fastLoadedMin   = 3
)

// Params are the knobs of a measurement (tests use short ones).
type Params struct {
	Page, API, CloudflareURL string
	Servers                  int
	DownConns, UpConns       int
	DownSeconds, UpSeconds   float64
	Warmup                   float64
	Chunk, UploadBody        int
	Timeout                  time.Duration
}

// DefaultParams are the FAST_* constants.
func DefaultParams() Params {
	return Params{Page: FastPage, API: FastAPI, CloudflareURL: CloudflareURL, Servers: 5, DownConns: 8, UpConns: 4,
		DownSeconds: 8, UpSeconds: 8, Warmup: 2, Chunk: 25_000_000, UploadBody: 1_000_000, Timeout: 12 * time.Second}
}

// Server describes where the test ran.
type Server struct {
	ID      *string `json:"id"`
	Name    *string `json:"name"`
	Host    *string `json:"host"`
	Country *string `json:"country"`
}

// Normalized is what every backend returns.
type Normalized struct {
	PingMS, DownloadMbps, UploadMbps *float64
	Server                           Server
	JitterMS, PacketLossPct          *float64
	ISP, ResultURL                   *string
	LoadedPingMS, LoadedUpPingMS     *float64
	Protocol                         string
	Secure                           *bool
}

// Error is a failure whose message is shown in the UI (FastTestError).
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func errf(format string, a ...any) error { return &Error{Msg: fmt.Sprintf(format, a...)} }

func fp(v float64) *float64 { return &v }
func sp(v string) *string   { return &v }

func label(u *url.URL) string {
	if strings.HasSuffix(u.Path, "/__down") || strings.HasSuffix(u.Path, "/__up") {
		return "Cloudflare"
	}
	return "fast.com"
}

// reqPath is _fast_path: the request path (with query) of a target; size adds fast.com's "/range/0-<size>".
func reqPath(u *url.URL, size int, hasSize, upload bool) string {
	path := u.Path
	if strings.HasSuffix(path, "/__down") || strings.HasSuffix(path, "/__up") {
		base := path[:strings.LastIndex(path, "/")]
		if upload {
			return base + "/__up"
		}
		if !hasSize {
			size = 0
		}
		return fmt.Sprintf("%s/__down?bytes=%d", base, size)
	}
	if hasSize {
		if strings.Contains(path, "/range/") {
			path = strings.Replace(path, "/range/", fmt.Sprintf("/range/0-%d", size), 1)
		} else {
			path = strings.Replace(path, "/speedtest", fmt.Sprintf("/speedtest/range/0-%d", size), 1)
		}
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return path
}

func newTransport(keepAlive bool) *http.Transport {
	return &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 12 * time.Second}).DialContext,
		TLSHandshakeTimeout: 12 * time.Second,
		DisableKeepAlives:   !keepAlive,
		MaxIdleConns:        1,
		MaxConnsPerHost:     0,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{}, // HTTP/1.1 only: one TCP connection per worker
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
	}
}

func (p Params) request(ctx context.Context, tr *http.Transport, method string, u *url.URL, path string, body io.Reader, ctype string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.Scheme+"://"+u.Host+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Internet-Health")
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return (&http.Client{Transport: tr, Timeout: 0, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
}

func (p Params) get(ctx context.Context, target string, limit int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Internet-Health")
	c := http.Client{Timeout: p.Timeout}
	resp, err := c.Do(req)
	if err != nil {
		return "", unwrap(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP Error %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return strings.ToValidUTF8(string(b), "�"), err
}

func unwrap(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

var (
	scriptRe = regexp.MustCompile(`src="(/?app-[\w.-]+\.js)"`)
	tokenRe  = regexp.MustCompile(`token:"([A-Za-z0-9=_-]{8,})"`)
)

type fastTarget struct {
	URL      string
	City     string
	Country  *string
	parsed   *url.URL
	Location map[string]any
}

// Targets is fast_targets: the closest Netflix servers from fast.com's own API.
func (p Params) Targets(ctx context.Context) (map[string]any, []fastTarget, error) {
	page, err := url.Parse(p.Page)
	if err != nil {
		return nil, nil, errf("fast.com is not reachable: %v", err)
	}
	html, err := p.get(ctx, p.Page, 4_000_000)
	if err != nil {
		return nil, nil, errf("fast.com is not reachable: %s", errText(err))
	}
	script := scriptRe.FindStringSubmatch(html)
	if script == nil {
		return nil, nil, errf("fast.com page layout changed: no application script found")
	}
	ref, _ := url.Parse(script[1])
	js, err := p.get(ctx, page.ResolveReference(ref).String(), 4_000_000)
	if err != nil {
		return nil, nil, errf("fast.com is not reachable: %s", errText(err))
	}
	token := tokenRe.FindStringSubmatch(js)
	if token == nil {
		return nil, nil, errf("fast.com page layout changed: no API token found")
	}
	body, err := p.get(ctx, fmt.Sprintf("%s?https=true&token=%s&urlCount=%d", p.API, token[1], p.Servers), 4_000_000)
	if err != nil {
		return nil, nil, errf("fast.com is not reachable: %s", errText(err))
	}
	var data map[string]any
	if err := jsonUnmarshal([]byte(body), &data); err != nil {
		return nil, nil, errf("fast.com is not reachable: %s", err.Error())
	}
	var targets []fastTarget
	list, _ := data["targets"].([]any)
	for _, t := range list {
		m, ok := t.(map[string]any)
		if !ok {
			continue
		}
		raw, ok := m["url"].(string)
		if !ok {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			continue
		}
		ft := fastTarget{URL: raw, parsed: u}
		if loc, ok := m["location"].(map[string]any); ok {
			ft.Location = loc
		}
		targets = append(targets, ft)
	}
	if len(targets) == 0 {
		return nil, nil, errf("fast.com returned no test servers")
	}
	if len(targets) > p.Servers {
		targets = targets[:p.Servers]
	}
	client, _ := data["client"].(map[string]any)
	if client == nil {
		client = map[string]any{}
	}
	return client, targets, nil
}

func errText(err error) string {
	if s := err.Error(); s != "" {
		return s
	}
	return fmt.Sprintf("%T", err)
}

// Latency is fast_latency: the median time in ms of a one-byte request on an open connection (the first, with TLS
// setup, is dropped) and the population standard deviation of the rest (nil with fewer than three samples).
func (p Params) Latency(ctx context.Context, u *url.URL, rounds int) (float64, *float64, error) {
	tr := newTransport(true)
	defer tr.CloseIdleConnections()
	var times []float64
	for i := 0; i < rounds; i++ {
		start := time.Now()
		rctx, cancel := context.WithTimeout(ctx, p.Timeout) // Python: 12 s socket timeout
		resp, err := p.request(rctx, tr, http.MethodGet, u, reqPath(u, 0, true, false), nil, "")
		if err != nil {
			cancel()
			return 0, nil, unwrap(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		cancel()
		if resp.StatusCode >= 400 {
			return 0, nil, errf("%s server answered HTTP %d", label(u), resp.StatusCode)
		}
		times = append(times, float64(time.Since(start).Microseconds())/1000)
	}
	use := times
	if len(times) > 1 {
		use = times[1:]
	}
	var sd *float64
	if len(times) > 2 {
		sd = fp(pstdev(times[1:]))
	}
	return median(use), sd, nil
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

func pstdev(v []float64) float64 {
	var mean float64
	for _, x := range v {
		mean += x
	}
	mean /= float64(len(v))
	var ss float64
	for _, x := range v {
		ss += (x - mean) * (x - mean)
	}
	return math.Sqrt(ss / float64(len(v)))
}

type worker func(ctx context.Context, deadline time.Time, counter *atomic.Int64) error

// run is _fast_run: workers in goroutines; Mbit/s counted after the warm-up (decimal, like fast.com).
func (p Params) run(ctx context.Context, workers []worker, seconds, warmup float64, lbl string) (float64, error) {
	var counter atomic.Int64
	start := time.Now()
	deadline := start.Add(time.Duration(seconds * float64(time.Second)))
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	cctx, cancel := context.WithDeadline(ctx, deadline.Add(p.Timeout))
	defer cancel()
	for _, w := range workers {
		wg.Add(1)
		go func(w worker) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("transfer worker failed: %v", r))
					mu.Unlock()
				}
			}()
			if err := w(cctx, deadline, &counter); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(w)
	}
	if d := time.Duration(warmup*float64(time.Second)) - time.Since(start); d > 0 {
		time.Sleep(d)
	}
	markBytes, markTime := counter.Load(), time.Now()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(max(100*time.Millisecond, time.Until(deadline.Add(p.Timeout)))):
		cancel()
	}
	endBytes, endTime := counter.Load(), time.Now()
	if endTime.After(deadline) {
		endTime = deadline
	}
	if !endTime.After(markTime) || endBytes <= markBytes { // too short for a warm-up: use the whole run
		markBytes, markTime = 0, start
	}
	if endBytes <= markBytes {
		mu.Lock()
		defer mu.Unlock()
		if len(errs) > 0 {
			return 0, errf("%s transfer failed: %s", lbl, errText(errs[0]))
		}
		return 0, errf("%s transfer failed: no data", lbl)
	}
	return float64(endBytes-markBytes) * 8 / endTime.Sub(markTime).Seconds() / 1e6, nil
}

// loadedProbe is _fast_loaded_probe: a one-byte request every 0.4 s on its own connection once the ramp-up is over.
func (p Params) loadedProbe(u *url.URL, delay float64, out *[]float64, mu *sync.Mutex) worker {
	return func(ctx context.Context, deadline time.Time, _ *atomic.Int64) error {
		tr := newTransport(true)
		defer tr.CloseIdleConnections()
		one := func() (float64, int, error) {
			start := time.Now()
			resp, err := p.request(ctx, tr, http.MethodGet, u, reqPath(u, 0, true, false), nil, "")
			if err != nil {
				return 0, 0, err
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return float64(time.Since(start).Microseconds()) / 1000, resp.StatusCode, nil
		}
		if _, _, err := one(); err != nil { // the first request pays for the TLS handshake and is not counted
			return err
		}
		sleep(ctx, time.Duration(delay*float64(time.Second)))
		for time.Now().Before(deadline.Add(-200 * time.Millisecond)) {
			ms, status, err := one()
			if err != nil {
				return err
			}
			if status < 400 {
				mu.Lock()
				*out = append(*out, ms)
				mu.Unlock()
			}
			sleep(ctx, fastLoadedEvery)
		}
		return nil
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func medianOrNil(v []float64) *float64 {
	if len(v) < fastLoadedMin {
		return nil
	}
	return fp(median(v))
}

// Download is fast_download.
func (p Params) Download(ctx context.Context, urls []*url.URL, seconds, warmup float64, conns int, loaded *[]float64) (float64, error) {
	var lmu sync.Mutex
	mk := func(u *url.URL) worker {
		return func(ctx context.Context, deadline time.Time, counter *atomic.Int64) error {
			buf := make([]byte, 65536)
			for time.Now().Before(deadline) {
				if err := func() error {
					tr := newTransport(false)
					defer tr.CloseIdleConnections()
					resp, err := p.request(ctx, tr, http.MethodGet, u, reqPath(u, p.Chunk, true, false), nil, "")
					if err != nil {
						return unwrap(err)
					}
					defer resp.Body.Close()
					if resp.StatusCode >= 400 {
						return errf("%s server answered HTTP %d", label(u), resp.StatusCode)
					}
					for time.Now().Before(deadline) {
						n, err := resp.Body.Read(buf)
						counter.Add(int64(n))
						if err != nil {
							if err == io.EOF || ctx.Err() != nil || !time.Now().Before(deadline) {
								return nil // end of this response (or the deadline): the next request opens a new connection
							}
							return unwrap(err)
						}
					}
					return nil
				}(); err != nil {
					return err
				}
			}
			return nil
		}
	}
	var ws []worker
	for i := 0; i < conns; i++ {
		ws = append(ws, mk(urls[i%len(urls)]))
	}
	if loaded != nil {
		ws = append(ws, p.loadedProbe(urls[0], warmup, loaded, &lmu))
	}
	res, err := p.run(ctx, ws, seconds, warmup, label(urls[0]))
	if loaded != nil {
		lmu.Lock()
		lmu.Unlock()
	}
	return res, err
}

// Upload is fast_upload.
func (p Params) Upload(ctx context.Context, urls []*url.URL, seconds, warmup float64, conns int, loaded *[]float64) (float64, error) {
	body := make([]byte, p.UploadBody)
	rand.Read(body)
	var lmu sync.Mutex
	mk := func(u *url.URL) worker {
		return func(ctx context.Context, deadline time.Time, counter *atomic.Int64) error {
			tr := newTransport(true)
			defer tr.CloseIdleConnections()
			for time.Now().Before(deadline) {
				resp, err := p.request(ctx, tr, http.MethodPost, u, reqPath(u, 0, false, true), strings.NewReader(string(body)), "application/octet-stream")
				if err != nil {
					return unwrap(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode >= 400 {
					return errf("%s server answered HTTP %d", label(u), resp.StatusCode)
				}
				counter.Add(int64(len(body)))
			}
			return nil
		}
	}
	var ws []worker
	for i := 0; i < conns; i++ {
		ws = append(ws, mk(urls[i%len(urls)]))
	}
	if loaded != nil {
		ws = append(ws, p.loadedProbe(urls[0], warmup, loaded, &lmu))
	}
	return p.run(ctx, ws, seconds, warmup, label(urls[0]))
}

// RunFast is run_fast_test.
func (p Params) RunFast(ctx context.Context) (Normalized, error) {
	client, targets, err := p.Targets(ctx)
	if err != nil {
		return Normalized{}, err
	}
	urls := make([]*url.URL, len(targets))
	for i, t := range targets {
		urls[i] = t.parsed
	}
	ping, jitter, err := p.Latency(ctx, urls[0], 6)
	if err != nil {
		return Normalized{}, err
	}
	var loadedDown, loadedUp []float64
	down, err := p.Download(ctx, urls, p.DownSeconds, math.Min(p.Warmup, p.DownSeconds/2), p.DownConns, &loadedDown)
	if err != nil {
		return Normalized{}, err
	}
	var upPtr *float64
	if up, err := p.Upload(ctx, urls, p.UpSeconds, math.Min(p.Warmup, p.UpSeconds/2), p.UpConns, &loadedUp); err != nil {
		logWarn("fast.com upload failed: " + err.Error()) // download is still a real result; upload stays unknown
	} else {
		upPtr = &up
	}
	name := "Netflix"
	var country *string
	if loc := targets[0].Location; loc != nil {
		if city, _ := loc["city"].(string); city != "" {
			name = "Netflix, " + city
		}
		if c, ok := loc["country"].(string); ok {
			country = &c
		}
	}
	var isp *string
	if v, ok := client["isp"].(string); ok {
		isp = &v
	}
	return Normalized{PingMS: fp(ping), DownloadMbps: fp(down), UploadMbps: upPtr,
		Server: Server{Name: sp(name), Host: sp(urls[0].Hostname()), Country: country}, JitterMS: jitter, ISP: isp,
		LoadedPingMS: medianOrNil(loadedDown), LoadedUpPingMS: medianOrNil(loadedUp), Protocol: "https", Secure: bp(true)}, nil
}

func bp(b bool) *bool { return &b }

var coloRe = regexp.MustCompile(`^[A-Za-z]{3,4}$`)

func (p Params) colo(ctx context.Context, u *url.URL) *string {
	tr := newTransport(true)
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	resp, err := p.request(ctx, tr, http.MethodGet, u, reqPath(u, 0, true, false), nil, "")
	if err != nil {
		return nil
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if c := resp.Header.Get("colo"); coloRe.MatchString(c) {
		return &c
	}
	return nil
}

// RunCloudflare is run_cloudflare_test.
func (p Params) RunCloudflare(ctx context.Context) (Normalized, error) {
	u, err := url.Parse(p.CloudflareURL)
	if err != nil {
		return Normalized{}, errf("Cloudflare is not reachable: %v", err)
	}
	ping, jitter, err := p.Latency(ctx, u, 6)
	if err != nil {
		return Normalized{}, cfErr(err)
	}
	var loadedDown, loadedUp []float64
	down, err := p.Download(ctx, []*url.URL{u}, p.DownSeconds, math.Min(p.Warmup, p.DownSeconds/2), p.DownConns, &loadedDown)
	if err != nil {
		return Normalized{}, cfErr(err)
	}
	var upPtr *float64
	if up, err := p.Upload(ctx, []*url.URL{u}, p.UpSeconds, math.Min(p.Warmup, p.UpSeconds/2), p.UpConns, &loadedUp); err != nil {
		logWarn("Cloudflare upload failed: " + err.Error())
	} else {
		upPtr = &up
	}
	name := "Cloudflare"
	if c := p.colo(ctx, u); c != nil {
		name = *c
	}
	return Normalized{PingMS: fp(ping), DownloadMbps: fp(down), UploadMbps: upPtr, Server: Server{Name: sp(name), Host: sp(u.Hostname())},
		JitterMS: jitter, LoadedPingMS: medianOrNil(loadedDown), LoadedUpPingMS: medianOrNil(loadedUp), Protocol: "https", Secure: bp(true)}, nil
}

func cfErr(err error) error {
	var te *Error
	if errors.As(err, &te) {
		return err
	}
	return errf("Cloudflare is not reachable: %s", errText(err))
}
