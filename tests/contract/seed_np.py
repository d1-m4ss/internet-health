"""Fills a fixture database with realistic np_* rows by running the REAL Python extension over a scripted outage.

The same file is copied for the Python and the Go server, so the history endpoints are compared on non-empty data.
Deterministic: a fixed clock and fixed ping results; nothing leaves the machine.
"""
import os
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "src"))
START = 1_700_000_000
STEP = 30
GATEWAY, ROUTER = "172.17.0.1", "192.168.1.1"
SITES = ["fast.com", "google.com", "youtube.com", "1.1.1.1"]
DNS = ["8.8.8.8", "9.9.9.9", "1.1.1.1"]
CYCLES = 60


def ping(host, loss, latency, jitter=1.0):
    measured = loss < 100
    return {"host": host, "address": None if host == "fast.com" else host, "latency": latency if measured else 200.0,
            "jitter": jitter if measured else 60.0, "loss": float(loss), "measured": measured, "sample_ts": 0}


def scenario(i):
    """cycle index -> (ping results, dns {server: latency}, dns_failed)."""
    ts = START + i * STEP
    wan_down = 20 <= i < 26          # everything silent for six cycles
    lossy = 40 <= i < 46             # 50 % loss on the sites
    hosts = [GATEWAY, ROUTER] + SITES
    results = []
    for h in hosts:
        if wan_down and h not in (GATEWAY, ROUTER):
            results.append(ping(h, 100, 0))
        elif lossy and h in SITES:
            results.append(ping(h, 50, 120.0, 25.0))
        else:
            results.append(ping(h, 0, 22.0 + (i % 5)))
    dns = {} if wan_down else {s: 4.0 + (i % 3) for s in DNS}
    failed = list(DNS) if wan_down else []
    for r in results:
        r["sample_ts"] = ts
    return ts, results, dns, failed


def seed(db_path):
    from netprobe_extensions import Extension
    data_dir = os.path.dirname(db_path)
    ext = Extension(db_path, data_dir, clock=lambda: START + CYCLES * STEP)
    ext.roles = {GATEWAY: ("gateway", "Docker gateway"), ROUTER: ("router", "Router"),
                 **{s: ("site", s) for s in SITES}, **{"dns:" + s: ("dns", "DNS " + s) for s in DNS}}
    for i in range(CYCLES):
        ts, results, dns, failed = scenario(i)
        ext.record_probe(ts, results, dns, dns_failed=failed)
    return ext
