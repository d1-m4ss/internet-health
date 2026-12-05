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


if __name__ == "__main__":
    write("compute_score", score_cases())
