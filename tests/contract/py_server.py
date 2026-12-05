#!/usr/bin/env python3
"""Python side of the contract harness: the real app on a copy of a database, with a fixed clock and no background threads.

    python tests/contract/py_server.py --db /tmp/copy.sqlite --port 18081 --now 1700002000

Nothing leaves the machine: no probe loop, no speedtest, no WAN watcher, no Telegram, no maintenance thread.
"""
import argparse
import os
import sys
import threading
import time
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "src"))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--db", required=True)
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--now", type=int, required=True)
    args = ap.parse_args()
    os.environ["DB_PATH"] = args.db
    os.environ.setdefault("APP_TIMEZONE", "UTC")
    with patch.object(threading.Thread, "start", lambda self: None), patch.object(time, "time", lambda: float(args.now)):
        import app  # noqa: E402  (importing starts the threads; they are disabled above)
    # the patched clock must outlive the import: handlers read it per request
    time.time = lambda: float(args.now)
    if app.custom_extension is not None:
        app.custom_extension.clock = time.time
    app.app.run(host="127.0.0.1", port=args.port, threaded=True, use_reloader=False)


if __name__ == "__main__":
    main()
