# Переход Internet Health с Python на Go — план

> **Для исполнителей-агентов:** ОБЯЗАТЕЛЬНЫЙ подскилл: superpowers:subagent-driven-development (рекомендуется) или superpowers:executing-plans. Шаги — чекбоксы (`- [ ]`).

**Цель:** заменить Python-сервер (Flask + gunicorn + `ping`/`ip` из Debian) одним статическим Go-бинарником с тем же API, той же базой и теми же файлами в `/data`, чтобы снизить RAM и размер образа минимум вдвое без потери функций.

**Архитектура:** Go-код живёт рядом с Python в `go/` до переключения. Совместимость доказывается двумя способами: (1) «золотые» векторы — Python-скрипт выгружает входы/выходы чистых функций в JSON, Go-тесты сверяются с ними; (2) контрактный стенд — оба сервера поднимаются на копии одной фикстурной базы с фиксированным «сейчас», ответы всех GET-эндпоинтов сравниваются побайтно (после нормализации порядка ключей). Python-образ и Go-образ взаимозаменяемы на одном `/data` — это и есть откат.

**Технологии:** Go (последний стабильный, точная версия фиксируется в Task 1), только `CGO_ENABLED=0`; `modernc.org/sqlite` (SQLite без CGO), `github.com/prometheus-community/pro-bing` (ICMP), `github.com/miekg/dns` (замер DNS на конкретном сервере), stdlib `net/http` (маршруты с методами, Go ≥1.22), `embed`, `time/tzdata`. Версии библиотек не проверены в этой сессии — Task 1 фиксирует и проверяет их.

**Спецификация:** текущее поведение Python-версии 1.5.1 — `src/app.py`, `src/netprobe_extensions.py`, `docs/API.md`, `docs/ARCHITECTURE.md`, 436 тестов в `tests/`. Где план молчит, правило одно: Go делает то же, что Python.

## Global Constraints

- **Развёртывание не меняется:** тот же Docker-образ `ghcr.io/d1-m4ss/internet-health`, тот же шаблон Unraid, тот же том `/data`, порт `WEB_PORT`, те же переменные окружения (цели пинга, роутер, пороги, веса, интервалы, Telegram, PUID/PGID). Обновление с 1.5.x — обычный pull + пересоздание контейнера, без новых параметров, `--sysctl`, `--cap-add` или `--privileged`.
- Версия на Go выходит как **2.0.0**; 1.5.x остаётся последней Python-линией.
- Файлы в `/data` не меняют формат: `netprobe.sqlite` (схема таблиц `measurements`, `dns_measurements`, `speedtests`, `np_targets`, `np_state`, `np_events`, `np_notifications`, `np_speedtest_extra`, `np_flap`, `np_outages` без изменений), `alert-settings.json`, `netprobe-prefs.json`, `history-cleanup.json`, `wan-state.json`, `speedtest-state.json`, `telegram.json` (права 0600), `telegram-state.json`, `db-backups/netprobe-YYYYMMDD-HHMMSS.sqlite`, `ookla/speedtest` (скачанный CLI).
- Все переменные окружения сохраняют имя и смысл: `APP_TIMEZONE TZ DB_PATH DNS_TEST_SITE DNS_TEST_SITES DNS_NAMESERVER_1..4 DNS_NAMESERVER_1..4_IP LIVE_LOG_POLL_SECONDS PING_COUNT PING_WAIT PROBE_INTERVAL ROUTER_IP ROUTER_NAME SITES SPEEDTEST_BACKEND SPEEDTEST_ENABLED SPEEDTEST_INTERVAL TELEGRAM_BOT_TOKEN TELEGRAM_CHAT_ID THRESHOLD_* WEIGHT_* WEB_PORT PUID PGID`. `DB_ENGINE=postgres`/`USE_POSTGRES` дают то же предупреждение, что `app.py:169` (Postgres убран в 1.3.0). `GUNICORN_*` игнорируются с одной строкой в логе. Полный список Task 1 берёт из `grep -n getenv src/*.py`, а не из этого абзаца.
- Все фоновые части Go получают внедряемые зависимости: `Clock` (now), `Pinger`, `Resolver`, HTTP-клиент; в контрактном и сценарном режиме (`NETPROBE_TEST_MODE=1`) фоновые циклы (probe, turbo, WAN, maintenance, speedtest по расписанию, Telegram) не стартуют.
- HTTP API: те же пути, методы, коды ответов, JSON-поля и заголовки (`X-NetProbe-Request: settings` + проверка Origin, `X-NetProbe-Notify-Key`, gzip от `GZIP_MIN`, слабый ETag и `Cache-Control: no-cache` на `/`, `X-Export-Truncated`, `X-Export-Row-Limit: 50000`).
- `src/index.html` — единственный источник страницы; Go встраивает его копию, UI-тесты (`tests/*.cjs`) идут против Go-сервера без правок.
- SQLite: `journal_mode=WAL`, `synchronous=NORMAL`, как в 1.5.1.
- Один процесс, без внешних утилит: шлюз — из `/proc/net/route`, ping — ICMP-сокет, Ookla — по-прежнему скачиваемый бинарник в `/data`.
- Права: старт от root только для chown `/data` на `PUID:PGID` (по умолчанию 99:100), затем `setgid/setuid` до запуска любых горутин; `PUID=0` — остаться root.
- Образ `FROM scratch` + CA-сертификаты; `HEALTHCHECK` — `internet-health healthcheck`.
- Целевые числа (проверяются в Task 4 и Task 12): RSS в покое ≤ 50 % от замера Python в Task 0, образ ≤ 25 МБ.
- Правила проекта: коммиты без соавтора, push и релиз — только по слову пользователя, на сервере трогать только контейнер `InternetHealth` (второй контейнер для теневого прогона — только с явного разрешения), cleanup/retention на реальных данных не запускать.

## Review Focus

1. **Существующая база 59 МБ из 1.5.x** — Go открывает её без миграций и потери строк; тест: Task 3 открывает фикстурную базу, созданную Python-кодом, и сверяет число строк каждой таблицы.
2. **Пинг без root в контейнере с текущим шаблоном** — после `setuid 99` ICMP работает без новых параметров: неprivileged ICMP, иначе raw-сокет через сохранённый `CAP_NET_RAW`; если недоступно ни то, ни другое — понятная ошибка в логе. Тест в Task 4 и Task 12, ручная проверка в Task 0.
3. **Перезапуск посреди серии событий** — подтверждения, flap-окна, незакрытые outage и неотправленные Telegram-сообщения переживают рестарт (они в `np_state`/`telegram-state.json`); тест в Task 6: прогнать половину сценария, пересоздать монитор, догнать вторую половину, сравнить с «золотым» результатом.
4. **Одновременная запись (probe loop, turbo, speedtest, cleanup, backup)** — без `database is locked`; тест в Task 3: 4 горутины пишут 1000 транзакций параллельно с `VACUUM INTO`.
5. **Часовой пояс и смена DST** для расписания speedtest/cleanup — тест в Task 9 с `Europe/Moscow` и `America/New_York` на дату перехода.
6. **Откат на 1.5.1 после Go** — образ 1.5.1 стартует на `/data`, записанном Go: число строк, все JSON читаются, `telegram.json` 0600, `ookla/` на месте; тест в Task 12 (`smoke-image.sh --rollback`).

---

## Структура файлов

```
go/
  go.mod                          module github.com/d1-m4ss/internet-health
  cmd/internet-health/main.go     подкоманды: serve (по умолчанию) | cleanup | healthcheck
  internal/config/config.go       env → Config, значения по умолчанию как в app.py
  internal/logbuf/logbuf.go       кольцевой буфер логов для /api/logs/live
  internal/store/store.go         открытие SQLite, WAL, схема, миграции колонок
  internal/store/queries.go       insert/fetch measurements, dns, speedtests
  internal/probe/ping.go          Ping(host, count, wait) PingResult
  internal/probe/dns.go           DNSLatency(domains, server, count)
  internal/probe/gateway.go       DefaultGateway() из /proc/net/route
  internal/probe/score.go         ComputeScore
  internal/monitor/*.go           порт класса Extension: record_probe, state, flap, outages, events, compose, diagnose
  internal/monitor/history.go     recent_targets, history, target_history, loss_report, wan_sources, export
  internal/settings/*.go          alert-settings, prefs, telegram.json: чтение/валидация/запись атомарно
  internal/speedtest/{fast,cloudflare,ookla,schedule}.go
  internal/wan/wan.go             public IP, watcher
  internal/telegram/telegram.go   отправка и очередь
  internal/maint/{cleanup,backup}.go
  internal/turbo/turbo.go
  internal/api/{server,middleware,handlers_*.go}
  internal/web/embed.go           //go:embed index.html (копия src/index.html, кладёт make/Dockerfile; в .gitignore)
  internal/privdrop/privdrop.go   chown /data + setuid/setgid
  Makefile                        sync-web, test, build
tests/golden/dump.py              выгрузка золотых векторов из Python в tests/golden/*.json
tests/contract/compare.py         контрактный стенд Python vs Go
Dockerfile.go                     до переключения; в Task 12 становится Dockerfile
```

---

### Task 0: Базовый замер и проверка ICMP без root (без кода)

**Files:** Create: `docs/superpowers/plans/2026-12-05-go-migration-baseline.md`

- [ ] **Step 1:** На Unraid, только чтение: `docker stats --no-stream InternetHealth` (в покое и во время speedtest), `docker image ls ghcr.io/d1-m4ss/internet-health`, `docker exec InternetHealth sh -c 'cat /proc/sys/net/ipv4/ping_group_range; cat /proc/1/status | grep -E "VmRSS|VmHWM"'`. Записать числа в baseline-файл.
- [ ] **Step 2:** Записать, каким способом пинг работает сейчас под uid 99 (`ping_group_range` или capability `NET_RAW`, которую Docker даёт по умолчанию). Go-версия обязана работать с тем же шаблоном: сначала неprivileged ICMP; если `ping_group_range` не покрывает gid — raw-сокет, для чего `privdrop` сохраняет `CAP_NET_RAW` в ambient-наборе при сбросе прав (Task 12). Новые параметры контейнера не допускаются.
- [ ] **Step 3: Commit** `docs: baseline RSS and image size before the Go port`

### Task 1: Каркас модуля, конфиг, логи, /api/about, /api/health, страница

**Files:** Create: `go/go.mod`, `go/cmd/internet-health/main.go`, `go/internal/config/config.go`, `go/internal/logbuf/logbuf.go`, `go/internal/web/embed.go`, `go/internal/api/server.go`, `go/internal/api/middleware.go`, `go/Makefile`, `.gitignore` (+`go/internal/web/index.html`). Test: `go/internal/config/config_test.go`, `go/internal/api/middleware_test.go`.

**Interfaces — Produces:**
- `config.Load(getenv func(string) string) (Config, error)`; `Config` содержит все переменные из Global Constraints с теми же значениями по умолчанию, что `app.py:112-275`.
- `logbuf.New(size int) *Buffer`; `(*Buffer).Since(seq int64, limit int) []Entry`; `Entry{Seq int64; TS float64; Level, Message string}`; buffer реализует `slog.Handler`.
- `api.New(deps Deps) http.Handler`; `api.Deps` расширяется в следующих задачах.
- `middleware.Gzip`, `middleware.PageETag`, `middleware.SameOrigin(r *http.Request) bool`.

- [ ] **Step 1:** Зафиксировать версии Go и трёх библиотек (последние стабильные на дату выполнения), `go mod tidy`.
- [ ] **Step 2: Тесты** `TestLoadDefaults` (пустое окружение → значения как в Python, сверка с `tests/golden/config_defaults.json`, который выгружает `dump.py`), `TestLoadInvalidSpeedtestBackend` (ошибка с именем переменной), `TestGzipOnlyAboveMin`, `TestPageETag304`, `TestSameOriginRejectsForeignOrigin`.
- [ ] **Step 3:** Реализовать; `GET /`, `/api/about` (`{"name":"Internet Health","version":...}`), `/api/health` (503, если нет цикла дольше порога из `app.py:1056`), `/api/logs/live`, `/api/config`.
- [ ] **Step 4:** `cd go && go test ./... && go vet ./...` — PASS.
- [ ] **Step 5: Commit** `go: skeleton, config, live logs, page, about/health`

### Task 2: Золотые векторы и контрактный стенд

**Files:** Create: `tests/golden/dump.py`, `tests/contract/compare.py`, `tests/contract/endpoints.json`, `tests/contract/py_server.py`. Python-код в `src/` **не меняется**.

**Детерминизм Python-стороны:** `py_server.py` импортирует `app` так же, как `tests/simulate_network.py` (патчит `time.time`, ping, DNS и `start_background_thread` до запуска), поэтому фоновые циклы не стартуют и «сейчас» фиксировано. Go-сторона запускается с `NETPROBE_TEST_MODE=1 NETPROBE_FAKE_NOW=<ts>`.

**Interfaces — Produces:**
- `tests/golden/<name>.json`: массив `{"in": ..., "out": ...}` для `compute_score`, `classify`, `diagnose`, `compose`, `compose_outage`, `duration_text`, `short_duration_text`, `reason_text`, `schedule_slots`, `next_speedtest`, `speedtest_due`, `validate`, `validate_prefs`, `loss_report`, `turbo_step`, `next_cleanup`.
- `compare.py --python-port P --go-port G --db fixture.sqlite` → exit 0 при совпадении, иначе diff по эндпоинтам.

- [ ] **Step 1:** `dump.py` вызывает Python-функции на входах, собранных из существующих тестов (`tests/test_messages.py`, `test_turbo.py`, `test_speedtest_schedule.py`, `test_loss_window.py`, `test_wan_history.py`, `test_extensions.py`) и пишет JSON.
- [ ] **Step 2:** `compare.py` поднимает оба сервера на копиях `tests/fixture_db.py`-базы с `NETPROBE_FAKE_NOW`, обходит `endpoints.json` (каждый GET с вариантами `range`, `from/to`, `wan_ip`, `target`) и сравнивает JSON (ключи сортируются, float — до 1e-9). CSV — построчно после разбора `csv`, плюс заголовки `Content-Disposition`, `X-Export-*`; скачивание бэкапа — `Content-Type`, `Content-Disposition`, `PRAGMA integrity_check` = ok и одинаковое число строк по таблицам.
- [ ] **Step 2a:** Сценарный режим: `tests/simulate_network.py` выносит сценарии в `tests/contract/scenarios.json` (последовательность циклов с результатами ping/DNS); Python-прогон пишет эталон `np_events`/`np_notifications`/`np_outages` в `tests/golden/scenarios_out.json`. Go-тест Task 6 подаёт те же циклы через `Pinger`/`Resolver`/`Clock`-заглушки.
- [ ] **Step 3:** `python -m unittest discover -s tests` — 436 OK (Python-код не менялся).
- [ ] **Step 4: Commit** `tests: golden vectors and Python/Go contract harness`

### Task 3: Хранилище SQLite

**Files:** Create: `go/internal/store/store.go`, `go/internal/store/queries.go`. Test: `go/internal/store/store_test.go`.

**Interfaces — Produces:** `store.Open(path string) (*Store, error)` — два пула на один файл: `writer` (`SetMaxOpenConns(1)`, `_txlock=immediate`) и `reader` (`SetMaxOpenConns(4)`, `mode=ro`), чтобы чтения (в т.ч. `/api/health`) не ждали `VACUUM INTO`/cleanup, как в Python с WAL. `journal_mode=WAL`, `synchronous=NORMAL`, `busy_timeout=5000` задаются на каждом соединении через `_pragma=` в DSN modernc; `(*Store).DB() *sql.DB`; `InsertMeasurement`, `InsertDNS`, `FetchRecent(limit int)`, `FetchLatest()`, `InsertSpeedtest`, `FetchSpeedtests(limit int)`, `Bytes() int64`, `BackupInto(path string) error` (VACUUM INTO).

- [ ] **Step 1: Тесты** `TestOpenPythonFixture` (база, созданная `tests/fixture_db.py`, открывается, `count(*)` каждой из 10 таблиц совпадает), `TestLegacyRollbackSwitchesToWAL`, `TestConcurrentWritersAndBackup` (Review Focus 4), `TestBackupIntegrity`.
- [ ] **Step 2–4:** реализовать, `go test ./internal/store/` — PASS.
- [ ] **Step 5: Commit** `go: sqlite store compatible with the 1.5.x schema`

### Task 4: Пробы (ping, DNS, шлюз, score) и цикл — точка go/no-go

**Files:** Create: `go/internal/probe/{ping,dns,gateway,score}.go`, `go/internal/monitor/loop.go`. Test: `go/internal/probe/*_test.go`.

**Interfaces — Produces:**
- `probe.Ping(ctx, host string, count int, wait time.Duration) PingResult`; `PingResult{Host, Address string; Latency, Jitter, Loss float64; Measured bool; SampleTS int64}`. Jitter = max − min RTT, как `app.py:630`; при отсутствии ответов `Latency = THRESHOLD_LATENCY*2`, `Jitter = THRESHOLD_JITTER*2`, `Loss = 100`, `Measured=false` — как `app.py:657-665`.
- `probe.DNSLatency(ctx, domains []string, server string, count int) (ms float64, ok bool)`.
- `probe.DefaultGateway() (string, error)` — парсинг `/proc/net/route`.
- `probe.ComputeScore(loss, latency, jitter, dns float64, w Weights, t Thresholds) float64`.
- `type Pinger interface{ Ping(ctx, host string, count int, wait time.Duration) PingResult }`, `type Resolver interface{ Latency(ctx, domains []string, server string, count int) (float64, bool) }`, `type Clock interface{ Now() time.Time }` — в `internal/probe/iface.go`; реальные реализации и заглушки для тестов.
- `monitor.RunCycle(ctx, p Pinger, r Resolver, c Clock, gw string) CycleResult` — порт `run_probe_cycle` (`app.py:934`), горутина на цель.

- [ ] **Step 1: Тесты** `TestComputeScoreGolden`, `TestGatewayFromProcRoute` (фикстурный файл), `TestPingUnreachableFallback` (адрес из TEST-NET-1 `192.0.2.1` → Loss 100, Measured false), `TestPingUnprivileged` (пропуск, если `ping_group_range` не разрешает — с сообщением, Review Focus 2).
- [ ] **Step 2–4:** реализовать, тесты PASS.
- [ ] **Step 5 (go/no-go):** собрать образ с Task 1–4, запустить локально 1 час с `SITES` по умолчанию, замерить RSS (`/proc/1/status VmRSS`). Если RSS > 50 % от baseline Task 0 — остановиться и доложить пользователю до Task 5.
- [ ] **Step 6: Commit** `go: probes, score and the probe cycle`

### Task 5: Чтение истории и базовые API (контракт)

**Files:** Create: `go/internal/monitor/history.go`, `go/internal/api/handlers_history.go`. Test: `history_test.go`, контрактный прогон.

**Interfaces — Produces:** `monitor.History` с методами-аналогами `recent_targets(seconds, end, wan)`, `wan_sources`, `target_history`, `history`, `loss_report`, `events`, `export`, `speedtest_series`; эндпоинты `/api/score/recent|latest`, `/api/targets/recent|history`, `/api/history`, `/api/events`, `/api/loss`, `/api/wan/sources`, `/api/export/targets.csv`, `/api/speedtest/history|latest|series`; валидация `range/from/to/wan_ip/wan_isp` с теми же текстами 400.

- [ ] **Step 1:** `TestLossReportGolden`, `TestWindowValidation400` (range=0, range>MAX_RANGE, from≥to, wan_ip=мусор, wan_isp 121 символ).
- [ ] **Step 2:** `python tests/contract/compare.py` — все GET из `endpoints.json` совпадают.
- [ ] **Step 3: Commit** `go: history read API, contract-equal to 1.5.x`

### Task 6: Монитор: состояния целей, подтверждения, flap, события, outage, сообщения

**Files:** Create: `go/internal/monitor/{record,state,flap,outage,compose,diagnose}.go`. Test: `monitor_test.go`.

**Interfaces — Produces:** `(*Monitor).RecordProbe(cycleTS int64, results []probe.PingResult, gw string)`; `Compose(...) Message`, `ComposeOutage(...)`, `Diagnose(...)`; запись в `np_targets/np_state/np_events/np_notifications/np_flap/np_outages` теми же SQL, что Python.

- [ ] **Step 1:** `TestComposeGolden`, `TestDiagnoseGolden`, `TestFlapGolden`, `TestScenarioMatchesPython` (циклы из `tests/contract/scenarios.json` подаются через заглушки `Pinger`/`Resolver`/`Clock`; `np_events`, `np_notifications`, `np_outages` совпадают с `tests/golden/scenarios_out.json` из Task 2), `TestRestartMidScenario` (Review Focus 3).
- [ ] **Step 2–4:** реализовать, PASS.
- [ ] **Step 5: Commit** `go: target state machine, outages and alert texts`

### Task 7: Настройки, prefs, уведомления Unraid

**Files:** Create: `go/internal/settings/*.go`, `go/internal/api/handlers_settings.go`. Test: `settings_test.go`, контракт POST.

**Interfaces — Produces:** `/api/settings`, `/api/prefs`, `/api/notifications/pending`, `/api/notifications/{id}/ack`; атомарная запись JSON (temp + rename), тексты ошибок 400/403/503 как в `netprobe_extensions.py:2377-2407, 2533-2553`.

- [ ] **Step 1:** `TestValidateGolden`, `TestValidatePrefsGolden`, `TestSettingsRequireSameOrigin`, `TestNotifyKeyConstantTime`, контракт: одинаковая последовательность POST на оба сервера → одинаковые файлы и ответы.
- [ ] **Step 2–4:** реализовать, PASS; `src/netprobe-unraid-notify.sh` работает против Go без изменений.
- [ ] **Step 5: Commit** `go: settings, prefs and the Unraid notify bridge`

### Task 8: Telegram

**Files:** Create: `go/internal/telegram/telegram.go`, `go/internal/api/handlers_telegram.go`. Test: `telegram_test.go` (httptest-сервер вместо api.telegram.org).

**Interfaces — Produces:** `telegram.Worker` (тик как `telegram_tick`, очередь из `np_notifications`, `late_note`, состояние в `telegram-state.json`); `/api/telegram` GET/POST, `/api/telegram/test`. Токен не попадает в логи и в GET.

- [ ] **Step 1:** перенести сценарии `tests/test_telegram.py` (39 тестов) как таблицу; плюс `TestTokenNeverLogged`.
- [ ] **Step 2–4:** реализовать, PASS.
- [ ] **Step 5: Commit** `go: Telegram alerts`

### Task 9: Speedtest (Fast.com, Cloudflare, Ookla) и расписание

**Files:** Create: `go/internal/speedtest/{fast,cloudflare,ookla,schedule,notify}.go`, `go/internal/api/handlers_speedtest.go`. Test: httptest-серверы, имитирующие fast.com/Cloudflare; фейковый ookla-бинарник-скрипт.

**Interfaces — Produces:** `speedtest.Run(ctx, service string) (Result, error)`; одна задача за раз (`/api/speedtest/run` → 409 при занятом), `/api/speedtest/status`; `ScheduleSlots`, `Due`, `Next`; уведомление о падении скорости (`SPEED_DROP_*`).

- [ ] **Step 1:** `TestScheduleGolden`, `TestDSTTransition` (Review Focus 5), `TestFastAgainstFakeServer`, `TestCloudflareAgainstFakeServer`, `TestOoklaTimeoutAndBadJSON`, `TestSpeedDropGolden`.
- [ ] **Step 2–4:** реализовать (загрузка/выгрузка — N горутин с общим счётчиком байт, разогрев `FAST_WARMUP`), PASS.
- [ ] **Step 5:** ручной прогон всех трёх сервисов из Go-контейнера, сравнить скорость с Python на той же машине (расхождение ≤ 10 %).
- [ ] **Step 6: Commit** `go: speedtests and their schedule`

### Task 10: WAN/публичный IP, turbo, обслуживание (cleanup, backup, VACUUM)

**Files:** Create: `go/internal/wan/wan.go`, `go/internal/turbo/turbo.go`, `go/internal/maint/{cleanup,backup}.go`, `go/internal/api/handlers_maint.go`. Test: соответствующие `_test.go`.

**Interfaces — Produces:** `/api/public-ip`, `/api/public-ip/refresh`, `/api/wan/forget`, `/api/history/cleanup`, `/api/backups` GET/POST, `/api/backups/{name}`, `/api/backups/{name}/delete`; подкоманда `internet-health cleanup --days N [--dry-run] [--db PATH]` с тем же JSON-выводом.

- [ ] **Step 1:** `TestTurboGolden`, `TestNextCleanupGolden`, `TestCleanupBatchesAndBusy409`, `TestBackupKeepsNewest5`, `TestBackupNameRejectsTraversal`, `TestWanFlapRateLimit` — все на временных копиях фикстурной базы (никогда на реальных данных).
- [ ] **Step 2–4:** реализовать, PASS.
- [ ] **Step 5: Commit** `go: WAN watcher, turbo, cleanup and backups`

### Task 11: Полный контракт и UI-тесты против Go

**Files:** Modify: `tests/contract/endpoints.json` (все ~40 эндпоинтов), `package.json` (скрипт `test:ui:go`).

- [ ] **Step 1:** `python tests/contract/compare.py` — 0 расхождений.
- [ ] **Step 2:** Существующие `tests/*.cjs` перехватывают все запросы (`page.route('**/*')`) и Go не проверяют — они остаются тестами страницы. Новый `tests/test_go_live.cjs`: Playwright открывает реальный Go-сервер на фикстурной базе (`NETPROBE_TEST_MODE=1`) без перехвата, проверяет: дашборд рисует цели и графики, Classic/UniFi/Control, EN/RU, сохранение настроек, создание бэкапа; ноль ошибок в консоли — PASS.
- [ ] **Step 3:** Сценарный тест Task 6 (`scenarios.json`) — PASS.
- [ ] **Step 4:** проверка свежим агентом без контекста (reviewer + bug-hunter) по всему `go/`.
- [ ] **Step 5: Commit** `go: full API and UI parity`

### Task 12: Образ, права, healthcheck, CI

**Files:** Create: `go/internal/privdrop/privdrop.go`; Modify: `Dockerfile` (multi-stage: `golang` → `scratch`), `scripts/smoke-image.sh`, `.github/workflows/ci.yml`, `.github/workflows/release.yml`, `scripts/release.py` (версия в `go/internal/version` вместо `VERSION` в Python), `unraid-plugin/*`, `scripts/build-plugin.py`.

**Механизм сброса прав** (setuid в уже запущенном Go-процессе не сохраняет capabilities для всех потоков, а ambient-набор действует только через `execve`): процесс под root делает chown `/data`, затем `execve` самого себя (`/proc/self/exe serve --dropped`) с `SysProcAttr{Credential{Uid,Gid,Groups:[]}, AmbientCaps:[CAP_NET_RAW]}` — то же, что `setpriv` в `src/docker-entrypoint.sh:23`. Пинг: сначала неprivileged ICMP, при отказе — raw-сокет. Образ создаёт `/tmp` с правами 1777 (`HOME=/tmp` из `Dockerfile:27` нужен Ookla CLI под uid 99).

- [ ] **Step 1:** `TestPrivdropChownsOnlyForeignFiles`, `TestPUIDZeroStaysRoot`, `TestPrivdropKeepsNetRaw` (в контейнере: после сброса `CapAmb` содержит NET_RAW, ping 127.0.0.1 работает), `TestStartedWithUserFlag` (`docker run --user 99:100` — ничего не меняет, как `docs/INSTALL.md:155`), `TestNonNumericPUIDExits64`, `TestHealthcheckExitCodes`.
- [ ] **Step 1b:** Ookla из финального scratch-образа под uid 99: скачивание в `/data/ookla/`, запуск, результат в базе.
- [ ] **Step 1c (откат):** `smoke-image.sh --rollback`: Go-образ поработал на `/data` → образ 1.5.1 стартует на нём же, `/api/health` 200, число строк не уменьшилось, JSON читаются, `telegram.json` 0600.
- [ ] **Step 1a:** Шаблон Unraid (`docs/unraid`) и `docs/INSTALL*.md` не меняются по параметрам; контейнер из Go-образа стартует командой `docker run` из `docs/INSTALL.md` 1.5.1 без правок и пингует цели (проверка в `smoke-image.sh`).
- [ ] **Step 2:** `docker build` → образ ≤ 25 МБ; `scripts/smoke-image.sh` — PASS.
- [ ] **Step 3:** замер RSS 24 ч локально: ≤ 50 % от baseline (Global Constraints).
- [ ] **Step 4: Commit** `build: Go image from scratch, CI on the Go code`

### Task 13: Теневой прогон на Unraid и переключение (только с разрешения пользователя)

- [ ] **Step 1:** С разрешения пользователя: второй контейнер `InternetHealth-go` на другом порту, **копия** `/data` в отдельной папке, Telegram и уведомления Unraid выключены в копии `alert-settings.json`/`netprobe-prefs.json`. 48 ч.
- [ ] **Step 2:** Сравнить события и outage обеих версий за 48 ч, RSS и CPU; отчёт пользователю.
- [ ] **Step 3:** По слову пользователя — релиз 2.0.0 (`scripts/release.py release 2.0.0`), обновление `InternetHealth` по обычной процедуре с бэкапом. Откат — образ `1.5.1` на том же `/data`.
- [ ] **Step 4:** Через один выпуск после 2.0.0 — удалить Python-код (`src/*.py`, `requirements.txt`, Python-тесты, оставив `tests/golden`, `tests/contract`, `*.cjs`).

---

## Что не входит

- DoH: в текущем коде его нет (проверено `grep -ci "doh\|dns-query"` по `src/*.py` → 0); добавлять — отдельная задача после 2.0.0.
- ARM-сборка, webhook/ntfy/Discord — отложены по решению пользователя.
- Postgres — уже убран в 1.3.0 (`src/app.py:166-170`); Go только повторяет предупреждение.
