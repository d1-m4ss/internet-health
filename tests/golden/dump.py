#!/usr/bin/env python3
"""Writes the golden vectors the Go tests compare with: inputs and outputs of the pure Python functions.

    python tests/golden/dump.py            # rewrites tests/golden/*.json
Each Go task adds its functions here (compute_score now; the monitor, schedule and message functions later).
"""
import json
import os
import sys
import threading
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "src"))
OUT = Path(__file__).resolve().parent
for name in list(os.environ):  # a user's shell must not change the vectors
    if name.startswith(("WEIGHT_", "THRESHOLD_", "DNS_", "SPEEDTEST_", "TELEGRAM_")) or name in ("SITES", "ROUTER_IP", "ROUTER_NAME"):
        del os.environ[name]
os.environ["DB_PATH"] = "/tmp/netprobe-golden/netprobe.sqlite"
Path(os.environ["DB_PATH"]).parent.mkdir(parents=True, exist_ok=True)

with patch.object(threading.Thread, "start", lambda self: None):
    import app  # noqa: E402


def write(name, cases):
    (OUT / (name + ".json")).write_text(json.dumps(cases, indent=1, sort_keys=True) + "\n")
    print("%s: %d cases" % (name, len(cases)))


def score_cases():
    cases = []
    for loss in (0, 2, 5, 40, 100):
        for lat in (0, 20, 100, 300):
            for jit in (0, 10, 30, 90):
                for dns in (0, 50, 100, 400):
                    cases.append({"in": [float(loss), float(lat), float(jit), float(dns)],
                                  "out": app.compute_score(float(loss), float(lat), float(jit), float(dns))})
    return cases


TABLES = (("np_targets", "id"), ("np_state", "rowid"), ("np_events", "id"), ("np_notifications", "id"),
          ("np_flap", "rowid"), ("np_outages", "id"))


def scenario_outputs():
    """Runs every scripted scenario through the REAL extension and records the tables it produced."""
    import sqlite3
    import tempfile
    import time
    sys.path.insert(0, str(ROOT / "tests" / "contract"))
    import scenarios
    from netprobe_extensions import DEFAULTS, Extension
    os.environ["TZ"] = "UTC"
    time.tzset()
    out = []
    for sc in scenarios.all_scenarios():
        with tempfile.TemporaryDirectory() as tmp:
            end = sc["cycles"][-1]["ts"] + 30
            ext = Extension(os.path.join(tmp, "n.sqlite"), tmp, clock=lambda: end)
            ext._write_settings(dict(DEFAULTS, **sc["settings"]))
            ext.roles = {k: tuple(v) for k, v in sc["roles"].items()}
            for c in sc["cycles"]:
                ext.record_probe(c["ts"], c["pings"], {srv: v for srv, v in c["dns"]}, dns_failed=c["dns_failed"])
            conn = sqlite3.connect(os.path.join(tmp, "n.sqlite"))
            conn.row_factory = sqlite3.Row
            expect = {t: [dict(r) for r in conn.execute("SELECT * FROM %s ORDER BY %s" % (t, order))] for t, order in TABLES}
            conn.close()
        expect["np_targets"] = len(expect["np_targets"])  # only the count: the rows are covered by the history contract
        out.append(dict(sc, expect=expect))
    return out


def schedule_cases():
    """schedule_slots and next_cleanup of the real extension around DST changes (every zone, many instants)."""
    import random
    import tempfile
    from datetime import datetime, timezone
    from netprobe_extensions import Extension
    zones = ["UTC", "Europe/Berlin", "America/New_York", "Australia/Lord_Howe", "Asia/Kolkata", "America/Sao_Paulo", "Pacific/Apia",
             "Europe/Kyiv", "America/St_Johns", "Africa/Casablanca"]
    times = [["03:00"], ["02:30"], ["01:30", "02:30", "03:30"], ["00:00", "23:59"], ["02:00", "03:00", "04:00", "05:00"]]
    rnd = random.Random(11)
    out = []
    with tempfile.TemporaryDirectory() as tmp:
        ext = Extension(os.path.join(tmp, "n.sqlite"), tmp)
        for zone in zones:
            os.environ["APP_TIMEZONE"] = zone
            instants = [int(datetime(y, m, d, h, 30, tzinfo=timezone.utc).timestamp())
                        for (y, m, d) in ((2024, 3, 10), (2024, 3, 31), (2024, 10, 27), (2024, 11, 3), (2024, 4, 7), (2024, 10, 6), (2024, 3, 30), (2024, 10, 26))
                        for h in (0, 1, 2, 3, 5, 8, 20)]
            instants += [rnd.randrange(1_700_000_000, 1_760_000_000) for _ in range(25)]
            for now in instants:
                t = rnd.choice(times)
                state = rnd.choice([{}, {"armed_at": now - rnd.randrange(0, 40000)}, {"last": {"ts": now - rnd.randrange(0, 90000)}}])
                ext._write_settings(state, ext.cleanup_path)
                ext._write_settings(dict(__import__("netprobe_extensions").PREFS_DEFAULTS, history_retention_days=30), ext.prefs_path)
                out.append(dict(zone=zone, times=t, now=now, state=state, slots=ext.schedule_slots(t, now), next_cleanup=ext.next_cleanup(now)))
    os.environ.pop("APP_TIMEZONE", None)
    return out


def speedtest_cases():
    """Completion and "slowed down" messages of the real extension for scripted histories."""
    import sqlite3
    import tempfile
    sys.path.insert(0, str(ROOT / "tests"))
    from fixture_db import make_database
    import netprobe_extensions as npx
    from netprobe_extensions import Extension
    day = 86400
    base = 1_700_000_000

    def res(down, up, ts, backend="fast", **kw):
        r = dict(timestamp=ts, ping_ms=12.34, download_mbps=down, upload_mbps=up, backend=backend, jitter_ms=1.25, loaded_ping_ms=45.6,
                 server=dict(id=None, name="Netflix, Bucharest", host="h", country="RO"))
        r.update(kw)
        return r
    hist = lambda vals, backend="fast": [(base + i * day // 2, d, u, backend) for i, (d, u) in enumerate(vals)]
    steady = [(500.0, 100.0), (510.0, 98.0), (490.0, 102.0), (505.0, 101.0)]
    cases = [
        dict(name="plain_scheduled", prefs=dict(speedtest_notify=True), history=hist(steady), calls=[dict(now=base + 3 * day, result=res(480.5, 99.5, base + 3 * day))]),
        dict(name="manual_and_no_upload", prefs=dict(speedtest_notify_manual=True), history=hist(steady),
             calls=[dict(now=base + 3 * day, manual=True, result=res(480.5, None, base + 3 * day, ping_ms=None, jitter_ms=None, loaded_ping_ms=None,
                                                                    server=dict(id=None, name=None, country=None)))]),
        dict(name="failure_and_odd_text", prefs=dict(speedtest_notify=True, speedtest_notify_manual=True), history=[],
             calls=[dict(now=base + 3 * day, error="fast.com is not reachable: boom\n  \\ x" + "y" * 400, backend="fast"),
                    dict(now=base + 3 * day + 1, manual=True, error="", backend="ookla"), dict(now=base + 3 * day + 2, error="no backend known", backend="weird")]),
        dict(name="disabled_global", settings=dict(enabled=False), prefs=dict(speedtest_notify=True, speedtest_drop_pct=20), history=hist(steady),
             calls=[dict(now=base + 3 * day, result=res(10.0, 1.0, base + 3 * day))]),
        dict(name="drop_then_recover", prefs=dict(speedtest_drop_pct=30), history=hist(steady),
             calls=[dict(now=base + 3 * day, result=res(200.0, 40.0, base + 3 * day)), dict(now=base + 3 * day + 100, result=res(150.0, 30.0, base + 3 * day + 100)),
                    dict(now=base + 3 * day + 200, result=res(495.0, 99.0, base + 3 * day + 200)), dict(now=base + 3 * day + 300, result=res(490.0, 99.0, base + 3 * day + 300))]),
        dict(name="drop_download_only_and_few_tests", prefs=dict(speedtest_drop_pct=20, speedtest_notify=True), history=hist(steady[:2]) + hist(steady, "cloudflare"),
             calls=[dict(now=base + 3 * day, result=res(1.0, 1.0, base + 3 * day)), dict(now=base + 3 * day + 10, result=res(100.0, 99.0, base + 3 * day + 10, backend="cloudflare"))]),
        dict(name="manual_never_drops", prefs=dict(speedtest_drop_pct=20), history=hist(steady), calls=[dict(now=base + 3 * day, manual=True, result=res(1.0, 1.0, base + 3 * day))]),
        dict(name="old_history_ignored", prefs=dict(speedtest_drop_pct=20), history=[(base - 30 * day + i, 900.0, 90.0, "fast") for i in range(5)] + hist(steady[:2]),
             calls=[dict(now=base + 3 * day, result=res(10.0, 1.0, base + 3 * day))]),
    ]
    out = []
    os.environ["APP_TIMEZONE"] = "Europe/Berlin"
    for case in cases:
        with tempfile.TemporaryDirectory() as tmp:
            db = os.path.join(tmp, "n.sqlite")
            make_database(db)
            conn = sqlite3.connect(db)
            conn.execute("DELETE FROM speedtests")
            for ts, d, u, backend in case["history"]:
                conn.execute("INSERT INTO speedtests(ts,ping_ms,download_mbps,upload_mbps,backend) VALUES (?,?,?,?,?)", (ts, 10.0, d, u, backend))
            conn.commit()
            conn.close()
            clock = [0]
            ext = Extension(db, tmp, clock=lambda: clock[0])
            ext._write_settings(dict(npx.DEFAULTS, **case.get("settings", {})))
            ext._write_settings(dict(npx.PREFS_DEFAULTS, **case["prefs"]), ext.prefs_path)
            for call in case["calls"]:
                clock[0] = call["now"]
                if "result" in call:
                    conn = sqlite3.connect(db)  # the app stores the test before it notifies
                    r = call["result"]
                    conn.execute("INSERT INTO speedtests(ts,ping_ms,download_mbps,upload_mbps,backend) VALUES (?,?,?,?,?)",
                                 (r["timestamp"], r["ping_ms"], r["download_mbps"], r["upload_mbps"], r["backend"]))
                    conn.commit()
                    conn.close()
                    ext.notify_speedtest(r, manual=call.get("manual", False))
                else:
                    ext.notify_speedtest(error=call["error"], backend=call["backend"], manual=call.get("manual", False))
            conn = sqlite3.connect(db)
            conn.row_factory = sqlite3.Row
            case = dict(case, expect=[dict(r) for r in conn.execute("SELECT ts,level,subject,message,description FROM np_notifications ORDER BY id")],
                        state=ext._read_json(ext.speed_state_path))
            conn.close()
            out.append(case)
    os.environ.pop("APP_TIMEZONE", None)
    return out


if __name__ == "__main__":
    write("speedtest_messages", speedtest_cases())
    write("schedule", schedule_cases())
    write("compute_score", score_cases())
    (OUT / "scenarios.json").write_text(json.dumps(scenario_outputs(), separators=(",", ":"), sort_keys=True) + "\n")
    print("scenarios.json written")
