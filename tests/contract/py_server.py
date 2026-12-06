#!/usr/bin/env python3
"""Python side of the contract harness: the real app on a copy of a database, with a fixed clock and no background threads.

    python tests/contract/py_server.py --db /tmp/copy.sqlite --port 18081 --now 1700002000

No thread ever starts, so nothing leaves the machine: no probe loop, speedtest, WAN watcher, Telegram or backup job.
"""
import argparse
import os
import sys
import threading
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "src"))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", required=True)
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--now", type=int, required=True)
    args = ap.parse_args()
    for name in list(os.environ):  # a user's shell must not change the configuration under test
        if name.startswith(("WEIGHT_", "THRESHOLD_", "DNS_", "SPEEDTEST_", "TELEGRAM_")) or name in (
                "SITES", "ROUTER_IP", "ROUTER_NAME", "PROBE_INTERVAL", "PING_COUNT", "PING_WAIT", "LIVE_LOG_POLL_SECONDS"):
            del os.environ[name]
    os.environ["DB_PATH"] = args.db
    os.environ["APP_TIMEZONE"] = "UTC"
    # No thread may ever start in this process (probe loop, turbo, WAN watcher, maintenance, Telegram, backups, speedtests):
    # the patch stays for the whole run, and the server below is single-threaded.
    threading.Thread.start = lambda self: None
    time.time = lambda: float(args.now)
    import app  # noqa: E402
    if os.environ.get("NETPROBE_TELEGRAM_API"):
        import netprobe_extensions
        netprobe_extensions.TELEGRAM_API = os.environ["NETPROBE_TELEGRAM_API"]
    if app.custom_extension is None:
        raise SystemExit("the extension failed to start (see the log above)")
    app.custom_extension.clock = time.time
    app.app.run(host="127.0.0.1", port=args.port, threaded=False, use_reloader=False)


if __name__ == "__main__":
    main()
