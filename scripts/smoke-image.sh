#!/bin/bash
# Starts an Internet Health image (the Go image has no shell: helper checks use a throw-away alpine) on a throw-away data volume.
# Usage: smoke-image.sh <image> [platform] [--rollback <old-image>]
#   --rollback: afterwards the old (Python, 1.5.1) image is started on the very same /data and must serve it unchanged.
# Exit code 0: the page and the API answer; 1 otherwise. Cleans up after itself.
set -euo pipefail
IMAGE="${1:?usage: smoke-image.sh <image> [platform] [--rollback <old-image>]}"; shift
PLATFORM=""; OLD=""
while [[ $# -gt 0 ]]; do case "$1" in --rollback) OLD="${2:?--rollback needs an image}"; shift 2 ;; *) PLATFORM="$1"; shift ;; esac; done
NAME="internet-health-smoke-$$"
DATA="$NAME-data"
HELP="alpine:3"
cleanup() { docker rm -f "$NAME" "$NAME-root" "$NAME-old" >/dev/null 2>&1 || true; docker volume rm -f "$DATA" "$NAME-rootdata" >/dev/null 2>&1 || true; }
trap cleanup EXIT
fail() { echo "FAIL: $1" >&2; docker logs --tail 40 "$NAME" >&2 || true; exit 1; }
help() { docker run --rm "$@"; }
docker volume create "$DATA" >/dev/null
# an installation older than 1.4.0 has files that belong to root: the image must hand them over
help -v "$DATA:/data" "$HELP" sh -c "echo '{\"kept\": true}' > /data/old-file.json; chmod 600 /data/old-file.json; chown 0:0 /data /data/old-file.json"

args=(-d --name "$NAME" -p 127.0.0.1:0:8080 -v "$DATA:/data" -e SPEEDTEST_ENABLED=false
      -e ROUTER_IP=192.0.2.1 -e SITES=example.com -e PROBE_INTERVAL=30)
[[ -n "$PLATFORM" ]] && args+=(--platform "$PLATFORM")
docker run "${args[@]}" "$IMAGE" >/dev/null
port=$(docker port "$NAME" 8080/tcp | head -1 | sed 's/.*://')
for i in $(seq 1 60); do
    if curl -fsS -m 3 "http://127.0.0.1:$port/api/prefs" >/dev/null 2>&1; then break; fi
    [[ $i -eq 60 ]] && fail "the container did not start serving in time"
    sleep 2
done
page=$(curl -fsS -m 10 "http://127.0.0.1:$port/")
grep -q "<title>Internet Health" <<< "$page" || fail "the page is not Internet Health"
grep -q 'rel="icon"' <<< "$page" || fail "no icon in the page"
curl -fsS -m 5 "http://127.0.0.1:$port/api/prefs" | grep -q '"wan_check_min"' || fail "/api/prefs does not know the new preferences"
curl -fsS -m 5 "http://127.0.0.1:$port/api/telegram" | grep -q '"token_set":false' || fail "/api/telegram is missing"
curl -fsS -m 5 "http://127.0.0.1:$port/api/health" | grep -q '"status":"ok"' || fail "/api/health does not report ok"
[[ "$(docker inspect --format '{{.Config.Healthcheck.Test}}' "$NAME")" == *"healthcheck"* ]] || fail "no health check"
curl -fsS -m 5 -H 'Accept-Encoding: gzip' -o /dev/null -w '%{http_code}\n' "http://127.0.0.1:$port/" | grep -q 200 || fail "page request failed"

# the server runs as 99:100 with CAP_NET_RAW as an ambient capability (the fallback for hosts without unprivileged ICMP),
# not as root, and owns the data folder (also the files that were there before)
ids=$(help --pid="container:$NAME" "$HELP" sh -c 'for p in /proc/[0-9]*; do echo "$(awk "/^Uid:/{print \$2}" $p/status) $(awk "/^CapAmb:/{print \$2}" $p/status)"; done')
grep -q '^99 0000000000002000$' <<< "$ids" || fail "no process runs as uid 99 with an ambient CAP_NET_RAW: $ids"
[[ "$(help -v "$DATA:/data" "$HELP" stat -c %u:%g /data/old-file.json)" == "99:100" ]] || fail "the old file in /data was not handed to 99:100"
[[ "$(help -v "$DATA:/data" "$HELP" stat -c %u /data/netprobe.sqlite)" == "99" ]] || fail "the database is not owned by 99"
[[ "$(help -v "$DATA:/data" "$HELP" stat -c %a /data/notify-token)" == "600" ]] || fail "notify-token is not 0600"
for i in $(seq 1 20); do docker logs "$NAME" 2>&1 | grep -q "ping .* -> loss=" && break; sleep 2; done
docker logs "$NAME" 2>&1 | grep -q "ping .* -> loss=" || fail "no target was pinged (the same run command as for the Python image must ping)"
docker logs "$NAME" 2>&1 | grep -q "Permission denied\|readonly database" && fail "a permission error in the log"

# PUID=0 keeps the old behaviour (root)
docker run -d --name "$NAME-root" -e PUID=0 -v "$NAME-rootdata:/data" -e SPEEDTEST_ENABLED=false ${PLATFORM:+--platform $PLATFORM} "$IMAGE" >/dev/null
sleep 3
ids=$(help --pid="container:$NAME-root" "$HELP" sh -c 'for p in /proc/[0-9]*; do awk "/^Uid:/{print \$2}" $p/status; done' | sort -u | tr '\n' ' ')
[[ "$ids" == "0 " ]] || fail "PUID=0 does not keep root (uids: $ids)"
docker rm -f "$NAME-root" >/dev/null 2>&1
# a non-numeric PUID is refused with 64, like the old entrypoint
code=0; docker run --rm -e PUID=abc "$IMAGE" >/dev/null 2>&1 || code=$?
[[ "$code" == "64" ]] || fail "PUID=abc exits with $code, not 64"

if [[ -n "$OLD" ]]; then
    count() { help -v "$DATA:/data" "$HELP" sh -c 'apk add -q sqlite >/dev/null 2>&1; sqlite3 /data/netprobe.sqlite "select count(*) from measurements"'; }
    before=$(count)
    docker stop -t 10 "$NAME" >/dev/null
    docker run -d --name "$NAME-old" ${OLD_PLATFORM:+--platform $OLD_PLATFORM} -p 127.0.0.1:0:8080 -v "$DATA:/data" -e SPEEDTEST_ENABLED=false -e ROUTER_IP=192.0.2.1 -e SITES=example.com "$OLD" >/dev/null
    oport=$(docker port "$NAME-old" 8080/tcp | head -1 | sed 's/.*://')
    for i in $(seq 1 60); do curl -fsS -m 3 "http://127.0.0.1:$oport/api/health" >/dev/null 2>&1 && break; [[ $i -eq 60 ]] && { docker logs --tail 40 "$NAME-old" >&2; fail "the old image does not start on the data of the new one"; }; sleep 2; done
    curl -fsS -m 5 "http://127.0.0.1:$oport/api/prefs" >/dev/null || fail "the old image cannot read the preferences"
    docker stop -t 10 "$NAME-old" >/dev/null
    [[ "$(count)" -ge "$before" ]] || fail "rows were lost on the rollback"
    help -v "$DATA:/data" "$HELP" sh -c 'apk add -q jq >/dev/null 2>&1; for f in /data/*.json; do jq -e . "$f" >/dev/null || exit 1; done; [ "$(stat -c %a /data/notify-token)" = 600 ]' || fail "a JSON file is unreadable or notify-token is not 0600 after the rollback"
    echo "OK: the old image $OLD ran on the data of $IMAGE"
fi
echo "OK: $IMAGE serves Internet Health on a fresh data folder"
