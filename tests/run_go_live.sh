#!/bin/sh
# Builds a fixture database, starts the Go binary on it (test mode, no background work) and runs the live browser test.
set -eu
cd "$(dirname "$0")/.."
PY="${PYTHON:-python3}"
DIR=$(mktemp -d)
PID=""
trap '[ -z "$PID" ] || kill $PID 2>/dev/null || true; rm -rf "$DIR"' EXIT
"$PY" -c "
import sys; sys.path.insert(0,'tests'); sys.path.insert(0,'tests/contract')
from fixture_db import make_database; import seed_np
make_database('$DIR/netprobe.sqlite'); seed_np.seed('$DIR/netprobe.sqlite')"
(cd go && go build -o bin/internet-health ./cmd/internet-health)
PORT=${PORT:-18093}
NETPROBE_TEST_MODE=1 NETPROBE_FAKE_NOW=1700002000 DB_PATH="$DIR/netprobe.sqlite" WEB_PORT=$PORT APP_TIMEZONE=UTC HOME="$DIR" go/bin/internet-health serve >"$DIR/go.log" 2>&1 &
PID=$!
up=0
for i in $(seq 1 50); do
    kill -0 $PID 2>/dev/null || { cat "$DIR/go.log" >&2; echo "the Go server stopped (is port $PORT taken?)" >&2; exit 1; }
    curl -fs "http://127.0.0.1:$PORT/api/health" >/dev/null 2>&1 && { up=1; break; }
    sleep 0.2
done
[ "$up" = 1 ] || { cat "$DIR/go.log" >&2; echo "the Go server did not come up" >&2; exit 1; }
node tests/test_go_live.cjs "http://127.0.0.1:$PORT"
