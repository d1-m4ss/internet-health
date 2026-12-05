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


if __name__ == "__main__":
    write("compute_score", score_cases())
    (OUT / "scenarios.json").write_text(json.dumps(scenario_outputs(), separators=(",", ":"), sort_keys=True) + "\n")
    print("scenarios.json written")
