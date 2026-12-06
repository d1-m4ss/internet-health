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


class FakeTelegram:
    """api.telegram.org stand-in: the token in the URL chooses the answer; every request is recorded."""

    def __init__(self):
        import http.server
        import threading
        outer = self
        self.requests = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                path = self.path
                outer.requests.append((path, body, self.headers.get("Content-Type")))
                if "REFUSE" in path:
                    code, out = 400, {"ok": False, "error_code": 400, "description": "Bad Request: chat not found " + path.split("/")[1][3:]}
                elif "RATELIMIT" in path:
                    code, out = 429, {"ok": False, "description": "Too Many Requests: retry after 17", "parameters": {"retry_after": 17}}
                elif "NODETAIL" in path:
                    code, out = 500, None
                else:
                    code, out = 200, {"ok": True, "result": {}}
                self.send_response_only(code)
                self.send_header("Content-Type", "application/json")
                data = b"oops" if out is None else json.dumps(out).encode()
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = "http://127.0.0.1:%d" % self.server.server_address[1]
        threading.Thread(target=self.server.serve_forever, daemon=True).start()


def request(port, step, key):
    headers = {"Accept-Encoding": "identity"}
    for k, v in step.get("hdr", {}).items():
        headers[k] = v.replace("PORT", str(port))
    if step.get("ct"):
        headers["Content-Type"] = step["ct"]
    if step.get("key"):
        headers["X-NetProbe-Notify-Key"] = key if step["key"] == "good" else "wrong-key"
    data = None
    if "raw" in step:
        data = step["raw"].encode()
    elif "body" in step:
        data = json.dumps(step["body"]).encode()
    elif step["m"] == "POST":
        data = b""
    req = urllib.request.Request("http://127.0.0.1:%d%s" % (port, step["path"]), data=data, method=step["m"], headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=15) as r:
            return r.status, dict(r.headers), r.read()
    except urllib.error.HTTPError as exc:
        return exc.code, dict(exc.headers), exc.read()


STATE_FILES = ("alert-settings.json", "netprobe-prefs.json", "telegram.json", "telegram-state.json")


def run_posts(args, tmp, top, anywhere):
    """The same request sequence on both servers: every answer, then the settings files, must be identical."""
    steps = json.loads((HERE / "posts.json").read_text())
    keys = {n: (tmp / n / "notify-token").read_text().strip() for n in ("py", "go")}
    bad = 0
    for i, step in enumerate(steps):
        py = request(args.py_port, step, keys["py"])
        go = request(args.go_port, step, keys["go"])
        problem = compare_one(step["path"], py, go, top, anywhere)
        if not problem and py[2] != go[2] and py[1].get("Content-Type", "").startswith("text/html"):
            problem = "html body differs:\n  python: %r\n  go:     %r" % (py[2][:300], go[2][:300])
        if not problem:
            for path in ("/api/settings", "/api/prefs", "/api/telegram"):
                problem = compare_one(path, fetch(args.py_port, path), fetch(args.go_port, path), top, anywhere)
                if problem:
                    problem = "state after the step, %s: %s" % (path, problem)
                    break
        if not problem:
            for name in STATE_FILES + ("history-cleanup.json",):
                a, b = tmp / "py" / name, tmp / "go" / name
                if a.exists() != b.exists():
                    problem = "%s exists on one side only" % name
                elif a.exists():
                    if name in STATE_FILES and a.read_bytes() != b.read_bytes():
                        problem = "%s differs:\n  python: %r\n  go:     %r" % (name, a.read_bytes(), b.read_bytes())
                    elif name not in STATE_FILES and json.loads(a.read_text()) != json.loads(b.read_text()):
                        problem = "%s differs: %s vs %s" % (name, a.read_text(), b.read_text())
                if problem:
                    break
        if not problem and args.fakes["py"].requests != args.fakes["go"].requests:
            problem = "requests to the Telegram API differ:\n  python: %r\n  go:     %r" % (args.fakes["py"].requests[-3:], args.fakes["go"].requests[-3:])
        label = "step %d %s %s %s" % (i, step["m"], step["path"], json.dumps(step.get("body", step.get("raw")))[:80])
        if problem:
            bad += 1
            print("MISMATCH %s\n  %s" % (label, problem))
        else:
            print("ok       %s -> %s" % (label, py[0]))
    return bad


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


def norm(value, anywhere):
    if isinstance(value, dict):
        return {k: norm(v, anywhere) for k, v in sorted(value.items()) if k not in anywhere}
    if isinstance(value, list):
        return [norm(v, anywhere) for v in value]
    return value


def is_num(x):
    return isinstance(x, (int, float)) and not isinstance(x, bool)


def close(a, b, tol=1e-9):
    if isinstance(a, bool) or isinstance(b, bool):
        return isinstance(a, bool) and isinstance(b, bool) and a == b
    if is_num(a) or is_num(b):
        if not (is_num(a) and is_num(b)):
            return False
        if a != a or b != b:  # NaN equals NaN here: both sides produced the same non-finite value
            return a != a and b != b
        return a == b or abs(a - b) <= tol * max(1.0, abs(a), abs(b))
    if isinstance(a, dict):
        return isinstance(b, dict) and a.keys() == b.keys() and all(close(a[k], b[k], tol) for k in a)
    if isinstance(a, list):
        return isinstance(b, list) and len(a) == len(b) and all(close(x, y, tol) for x, y in zip(a, b))
    return a == b


def compare_one(path, py, go, top, anywhere):
    ps, ph, pb = py
    gs, gh, gb = go
    if ps != gs:
        return "status %s (python) vs %s (go)" % (ps, gs)
    ctype = ph.get("Content-Type", "").split(";")[0]
    if ctype != gh.get("Content-Type", "").split(";")[0]:
        return "content-type %r vs %r" % (ctype, gh.get("Content-Type"))
    if ctype == "application/json":
        a, b = json.loads(pb), json.loads(gb)
        for doc in (a, b):
            if isinstance(doc, dict):
                for k in top:
                    doc.pop(k, None)
        a, b = norm(a, anywhere), norm(b, anywhere)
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
    top, anywhere = set(spec["ignore_top_level"]), set(spec["ignore_anywhere"])
    paths = [p for p in spec["get"] if not args.only or p.split("?")[0] in args.only]
    if not paths:
        raise SystemExit("--only matched no endpoint of endpoints.json")
    tmp = Path(tempfile.mkdtemp(prefix="contract-"))
    procs = []
    try:
        for port in (args.py_port, args.go_port):
            try:
                fetch(port, "/api/about")
            except OSError:
                continue
            raise SystemExit("port %d is already in use; a stale server would be compared instead of the new one" % port)
        base = tmp / "base"
        base.mkdir()
        make_database(base / "netprobe.sqlite")
        sys.path.insert(0, str(HERE))
        import seed_np  # noqa: E402
        seed_np.seed(str(base / "netprobe.sqlite"))
        for name in ("py", "go"):
            d = tmp / name
            shutil.copytree(base, d)
        fakes = {"py": FakeTelegram(), "go": FakeTelegram()}
        args.fakes = fakes
        env_base = {"PATH": "/usr/bin:/bin", "HOME": str(tmp), "APP_TIMEZONE": "UTC"}
        for name in ("py", "go"):
            (tmp / name / "netprobe.sqlite-wal").unlink(missing_ok=True)
        procs.append(subprocess.Popen([PY, str(HERE / "py_server.py"), "--db", str(tmp / "py/netprobe.sqlite"),
                                       "--port", str(args.py_port), "--now", str(NOW)],
                                      env=dict(env_base, NETPROBE_TELEGRAM_API=fakes["py"].url),
                                      stdout=subprocess.DEVNULL, stderr=open(tmp / "py.err", "wb")))
        env_go = dict(env_base, WEB_PORT=str(args.go_port), DB_PATH=str(tmp / "go/netprobe.sqlite"),
                      NETPROBE_TEST_MODE="1", NETPROBE_FAKE_NOW=str(NOW),
                      NETPROBE_TELEGRAM_API=fakes["go"].url)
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
            problem = compare_one(path, py, go, top, anywhere)
            if problem:
                bad += 1
                print("MISMATCH %s\n  %s" % (path, problem))
            else:
                ok += 1
                print("ok       " + path)
        if not args.only:
            bad += run_posts(args, tmp, top, anywhere)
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
