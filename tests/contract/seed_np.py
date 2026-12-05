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
CYCLES = 60


def seed(db_path):
    """Replays the "wan_outage_and_loss" scenario through the real extension (the same history Go is compared on)."""
    from netprobe_extensions import Extension
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    import scenarios
    sc = scenarios.all_scenarios()[0]
    data_dir = os.path.dirname(db_path)
    ext = Extension(db_path, data_dir, clock=lambda: START + CYCLES * STEP)
    ext.roles = {k: tuple(v) for k, v in sc["roles"].items()}
    for c in sc["cycles"]:
        ext.record_probe(c["ts"], c["pings"], {s: v for s, v in c["dns"]}, dns_failed=c["dns_failed"])
    return ext
