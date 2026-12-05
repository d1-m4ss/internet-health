#!/usr/bin/env python3
"""Contract harness: the Python app and the Go binary answer the same GET requests on copies of one fixture database.

    python tests/contract/compare.py [--skip-missing] [--only /api/config ...]

--skip-missing counts an endpoint the Go side does not serve yet (404) as "pending" instead of a mismatch;
the final gate (Task 11) runs without it. Exit code 1 on any mismatch.
"""
import argparse
import csv
import io
import json
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "tests"))
from fixture_db import make_database  # noqa: E402

NOW = 1_700_002_000
HERE = Path(__file__).resolve().parent
PY = sys.executable


def fetch(port, path):
    req = urllib.request.Request("http://127.0.0.1:%d%s" % (port, path), headers={"Accept-Encoding": "identity"})
    try:
        with urllib.request.urlopen(req, timeout=15) as r:
            return r.status, dict(r.headers), r.read()
    except urllib.error.HTTPError as exc:
        return exc.code, dict(exc.headers), exc.read()


def wait_up(port, proc, name):
    for _ in range(100):
        if proc.poll() is not None:
            raise SystemExit("%s exited early with code %s" % (name, proc.returncode))
        try:
            fetch(port, "/api/about")
            return
        except OSError:
            time.sleep(0.1)
    raise SystemExit("%s did not start" % name)


def norm(value, ignore):
    if isinstance(value, dict):
        return {k: norm(v, ignore) for k, v in sorted(value.items()) if k not in ignore}
    if isinstance(value, list):
        return [norm(v, ignore) for v in value]
    if isinstance(value, float) and value == int(value) and abs(value) < 1e15:
        return float(value)
    return value


def close(a, b, tol=1e-9):
    if isinstance(a, float) or isinstance(b, float):
        return isinstance(a, (int, float)) and isinstance(b, (int, float)) and abs(a - b) <= tol * max(1.0, abs(a), abs(b))
    if isinstance(a, dict):
        return isinstance(b, dict) and a.keys() == b.keys() and all(close(a[k], b[k], tol) for k in a)
    if isinstance(a, list):
        return isinstance(b, list) and len(a) == len(b) and all(close(x, y, tol) for x, y in zip(a, b))
    return a == b


def compare_one(path, py, go, ignore):
    ps, ph, pb = py
    gs, gh, gb = go
    if ps != gs:
        return "status %s (python) vs %s (go)" % (ps, gs)
    ctype = ph.get("Content-Type", "").split(";")[0]
    if ctype != gh.get("Content-Type", "").split(";")[0]:
        return "content-type %r vs %r" % (ctype, gh.get("Content-Type"))
    if ctype == "application/json":
        a, b = norm(json.loads(pb), ignore), norm(json.loads(gb), ignore)
        if not close(a, b):
            return "json differs:\n  python: %s\n  go:     %s" % (json.dumps(a)[:600], json.dumps(b)[:600])
    elif ctype == "text/csv":
        a, b = list(csv.reader(io.StringIO(pb.decode()))), list(csv.reader(io.StringIO(gb.decode())))
        if a != b:
            return "csv differs (%d vs %d rows)" % (len(a), len(b))
        for h in ("Content-Disposition", "X-Export-Truncated", "X-Export-Row-Limit"):
            if ph.get(h) != gh.get(h):
                return "header %s: %r vs %r" % (h, ph.get(h), gh.get(h))
    elif pb != gb:
        return "body differs"
    return None


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--skip-missing", action="store_true")
    ap.add_argument("--only", nargs="*")
    ap.add_argument("--go-bin", default=str(ROOT / "go/bin/internet-health"))
    ap.add_argument("--py-port", type=int, default=18081)
    ap.add_argument("--go-port", type=int, default=18082)
    args = ap.parse_args()
    spec = json.loads((HERE / "endpoints.json").read_text())
    ignore = set(spec["ignore_keys"])
    paths = [p for p in spec["get"] if not args.only or p.split("?")[0] in args.only]
    tmp = Path(tempfile.mkdtemp(prefix="contract-"))
    procs = []
    try:
        for name in ("py", "go"):
            d = tmp / name
            d.mkdir()
            make_database(d / "netprobe.sqlite")
        env_base = {"PATH": "/usr/bin:/bin", "HOME": str(tmp), "APP_TIMEZONE": "UTC"}
        procs.append(subprocess.Popen([PY, str(HERE / "py_server.py"), "--db", str(tmp / "py/netprobe.sqlite"),
                                       "--port", str(args.py_port), "--now", str(NOW)], env=env_base,
                                      stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))
        env_go = dict(env_base, WEB_PORT=str(args.go_port), DB_PATH=str(tmp / "go/netprobe.sqlite"),
                      NETPROBE_TEST_MODE="1", NETPROBE_FAKE_NOW=str(NOW))
        procs.append(subprocess.Popen([args.go_bin], env=env_go, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))
        wait_up(args.py_port, procs[0], "python")
        wait_up(args.go_port, procs[1], "go")
        bad = pending = ok = 0
        for path in paths:
            py, go = fetch(args.py_port, path), fetch(args.go_port, path)
            if args.skip_missing and go[0] == 404 and py[0] != 404:
                pending += 1
                print("PENDING  " + path)
                continue
            problem = compare_one(path, py, go, ignore)
            if problem:
                bad += 1
                print("MISMATCH %s\n  %s" % (path, problem))
            else:
                ok += 1
                print("ok       " + path)
        print("\n%d ok, %d mismatched, %d pending" % (ok, bad, pending))
        return 1 if bad else 0
    finally:
        for p in procs:
            p.terminate()
        for p in procs:
            try:
                p.wait(5)
            except subprocess.TimeoutExpired:
                p.kill()
        shutil.rmtree(tmp, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
