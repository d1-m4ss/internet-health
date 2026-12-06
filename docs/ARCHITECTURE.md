# Architecture

## Components

Internet Health is one static Go program (`go/`) built by this repository's `Dockerfile` into an image on an empty `scratch` base, together with the single-file page.
`.github/workflows/ci.yml` runs the tests and builds/starts the image; a version tag runs `release.yml` (checks, tests, build, smoke test with a rollback to the previous
image, publish to GHCR, GitHub Release); Dependabot proposes newer Go modules and base digests weekly. The project started as a fork of NetProbe_Python (`upstream/`);
the Python server of 1.x is in the git history up to the tag `v2.0.2`.

| Path | Runs | Role |
|---|---|---|
| `go/cmd/internet-health` | in the container (`/internet-health`) | the entry point: `serve`, `healthcheck`, `cleanup`; wires the packages below |
| `go/internal/probe`, `monitor` | in the container | the probe loop (ping, DNS), the state machine, flood control and the composition of messages |
| `go/internal/store` | in the container | SQLite in WAL mode (one writer, several readers), the same schema as 1.x so a rollback works |
| `go/internal/api`, `history` | in the container | the HTTP API and the history queries |
| `go/internal/speedtest`, `wan`, `turbo`, `maint`, `telegram`, `settings`, `sched` | in the container | Fast.com / Cloudflare / Ookla tests, the WAN / ISP watcher, turbo mode, retention and backups, Telegram, settings files, schedules |
| `go/internal/privdrop` | in the container | starts as root only to hand the data folder to `PUID:PGID`, then re-executes itself without root and with only `CAP_NET_RAW` |
| `src/index.html` | embedded in the binary | the single-file UI (two styles, two languages, no external assets) |
| `src/netprobe-unraid-notify.sh` | on the Unraid host (cron, every minute), optional | the Unraid integration: drains the queue through Unraid's `notify` (email and the Unraid agents), acknowledges what was delivered. Telegram does not need it: the container sends to Telegram itself |

## Data

Only additive tables are created in the existing SQLite file: `np_targets` (every sample of every target),
`np_state` (current state and streaks), `np_events` (confirmed changes), `np_notifications` (the delivery queue),
`np_flap` (muting state). Settings live in `/data/alert-settings.json` and the bridge token in
`/data/notify-token`. Nothing is deleted unless a retention period is chosen (below).

## WAN history

`np_targets.wan_ip` / `wan_isp` (added by `ALTER TABLE` when missing) hold the address and provider confirmed recently (within 15 minutes, or two check intervals if longer) when the sample was stored; they stay empty while *Show my external IP* is off. A watcher goroutine
wakes up every minute and, when the chosen interval (`wan_check_min`: 15, 1 or 0 = manual, never) is due, checks the address with a plain-text request (`api.ipify.org`) and only asks `ipwho.is` for the provider when it
changed or is a day old. The same observation feeds the WAN-change message (two checks in a row, state kept in
`/data/wan-state.json`). Queries accept a `(wan_ip, wan_isp)` filter; the per-WAN summary is rebuilt from `np_targets`, so the native
quality score is not available for it.

## History retention

`history_retention_days` in `/data/netprobe-prefs.json` is `0` (keep everything, the default) or one of 7, 30, 90, 180,
365. With a period chosen, a background task checks every ten minutes and, in the quiet hours 03:00–05:59 of the
`APP_TIMEZONE` day (and at most once per night; a night missed for two days is made up at any hour), deletes records
older than the period from `measurements`, `dns_measurements`, `speedtests`, `np_targets`, `np_events`, delivered
`np_notifications` and finished `np_outages`. `np_state`, `np_flap`, undelivered notifications and open or pending
outages are never touched. Deletion runs in batches of 20 000 rows with a pause between them and waits for the probe
loop's write lock instead of failing; afterwards the WAL is checkpointed and, for databases under 256 MiB, the file is
`VACUUM`ed. Choosing a period never deletes at once: the first run waits for the next quiet window at least three
hours later. The same code serves the settings page (`POST /api/history/cleanup`: preview with `dry_run`, deletion needs
`confirm`) and a command line: `docker exec --user 99:100 InternetHealth /internet-health cleanup --days 90 --dry-run` (run it as the container's user, so the state file stays readable by the server).
The result of the last run is kept in `/data/history-cleanup.json`.

## State machine

Per target, each probe sample is classified `OK` / `DEGRADED` / `DOWN` (thresholds from the settings; a ping with
100 % loss or no reply is `DOWN`; a DNS server that produced no reply is `DOWN`). A change of state is
**confirmed** after N consecutive samples: leaving `OK` counts any non-OK samples, while moving between `DOWN`
and `DEGRADED` needs the same state to repeat. Duplicate or replayed timestamps never advance a streak, and the
state survives container restarts.

## No invented data

A ping with no reply stores `NULL` RTT/jitter (the upstream app substitutes a penalty value for its own score;
that value never reaches the per-target history). Missing samples are drawn as gaps; DNS servers have no loss
series; the path view and uptime bar are computed from stored samples only.

## Notification pipeline

probe sample → state machine → flood control: per-hour limit for Down↔Degraded updates, flap
muting) → `compose` (diagnosis from the states of all targets, readable lines, size bounds) → row in
`np_notifications` → bridge `GET /pending` → Unraid `notify` → bridge `POST /ack`. The bridge keeps a small
checkpoint so a crash between "sent" and "acknowledged" cannot resend more than that one message (at-least-once delivery), and runs under `flock` in `/var/run`.

### Telegram

A second consumer of the same queue: `np_notifications.tg` is 0 (not sent), 1 (sent) or 2 (skipped). A sender goroutine
(started at launch when Telegram is on and configured, or when it is switched on) looks every 5 s for
rows with `tg=0`, sends them oldest first with the Bot API (one message a second, a batch of 10), and marks
them. Rows created before it was switched on (`armed_at`) or older than a day are skipped, a failure backs off 30 s doubling to
15 min (or the `retry_after` Telegram asks for). Delivery to Telegram and acknowledgement by the Unraid bridge are independent:
neither takes the message away from the other. The token lives only in `/data/telegram.json` (or the environment).

## Testing strategy

- `go/internal/*/*_test.go` — unit tests per package, run with the race detector in CI; `monitor` replays 13 failure scenarios (each also with a restart in the middle) on a virtual clock
  (`tests/golden/scenarios.json`) through the real state machine and message composer, `tests/golden/*.json` pin the score, schedule and speedtest message texts.
- `tests/run_go_live.sh` + `tests/test_go_live.cjs` — the real Go server on an invented history (`tests/fixtures/live-seed.sql`), driven by a browser.
- `tests/test_notify_bridge.py` — the real Bash bridge against a fixture HTTP server and a fake `notify`.
- `tests/test_release.py`, `tests/test_unraid_plugin.py` — the release script and the Unraid plugin build.
- `tests/test_ui.cjs`, `test_mobile_nav.cjs`, `test_speedtest_ui.cjs` — Playwright: behaviour, both styles, both colour schemes, narrow layout, WCAG AA contrast.
- `scripts/smoke-image.sh` — starts the built image on an empty folder, then the previous release on the same data (the rollback path).
