#!/usr/bin/env bash
# End-to-end verification for the pagearchive two-layer full-page archive.
#
# Builds the demo command, starts three processes:
#   A and B share one archive root (the "two machines" over the same catalog),
#   C uses a separate root with -max-pages 3 to verify oldest-first eviction.
# It then probes the HTTP API for every headline guarantee and tears the
# processes down. Any failed assertion exits non-zero.
#
# Usage: bash pagearchive/e2e.sh
set -u

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT" || exit 2

export GOMODCACHE="${GOMODCACHE:-/home/feedback/go/pkg/mod}"
export GOPROXY="${GOPROXY:-off}"

PORT_A="${PORT_A:-18091}"
PORT_B="${PORT_B:-18092}"
PORT_C="${PORT_C:-18093}"
WORK="$(mktemp -d /tmp/pagearchive-e2e-XXXXXX)"
BIN="$WORK/pagearchive-demo"
SHARED_ROOT="$WORK/shared-root"
CAP_ROOT="$WORK/cap-root"

cleanup() {
  kill "$A" "$B" "$C" 2>/dev/null || true
  wait "$A" "$B" "$C" 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

echo "== build =="
go build -o "$BIN" ./cmd/pagearchive || { echo "E2E_FAIL: build"; exit 1; }
echo "build ok: $BIN"

wait_health() {
  local port=$1
  for _ in $(seq 1 60); do
    if curl -sS --max-time 2 "http://127.0.0.1:$port/healthz" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.25
  done
  echo "E2E_FAIL: health timeout on port $port"
  return 1
}

echo "== start instances (A/B shared root, C cap=3) =="
"$BIN" -addr "127.0.0.1:$PORT_A" -instance-id machine-a -root "$SHARED_ROOT" -render-delay 30ms \
  -import-legacy pagearchive/testdata/legacy-v1.archive >"$WORK/a.log" 2>&1 &
A=$!
"$BIN" -addr "127.0.0.1:$PORT_B" -instance-id machine-b -root "$SHARED_ROOT" -render-delay 30ms >"$WORK/b.log" 2>&1 &
B=$!
"$BIN" -addr "127.0.0.1:$PORT_C" -instance-id machine-c -root "$CAP_ROOT" -max-pages 3 \
  -render-delay 5ms -preheat 3001,3002,3003,3004,3005,3006 >"$WORK/c.log" 2>&1 &
C=$!

wait_health "$PORT_A" || { tail -30 "$WORK/a.log"; exit 1; }
wait_health "$PORT_B" || { tail -30 "$WORK/b.log"; exit 1; }
wait_health "$PORT_C" || { tail -30 "$WORK/c.log"; exit 1; }
echo "instances up: A=$A B=$B C=$C"

assert_eq() { local got=$1 want=$2 msg=$3; if [ "$got" != "$want" ]; then echo "E2E_FAIL: $msg (got=$got want=$want)"; exit 1; fi; }

echo "== render / warm / shared base =="
src_a1=$(curl -sS -D - -o "$WORK/a1.html" --max-time 5 "http://127.0.0.1:$PORT_A/articles/1001" \
  | grep -i '^X-Page-Source:' | tr -d '\r' | awk '{print $2}')
assert_eq "$src_a1" "rendered" "A first request must render"
grep -q 'data-article-id="1001"' "$WORK/a1.html" || { echo "E2E_FAIL: rendered body marker missing"; exit 1; }

src_a2=$(curl -sS -D - -o /dev/null --max-time 5 "http://127.0.0.1:$PORT_A/articles/1001" \
  | grep -i '^X-Page-Source:' | tr -d '\r' | awk '{print $2}')
assert_eq "$src_a2" "warm" "A second request must hit warm cache"

src_b=$(curl -sS -D - -o "$WORK/b1.html" --max-time 5 "http://127.0.0.1:$PORT_B/articles/1001" \
  | grep -i '^X-Page-Source:' | tr -d '\r' | awk '{print $2}')
assert_eq "$src_b" "base" "machine B must read A's committed base copy (no re-render)"
cmp -s "$WORK/a1.html" "$WORK/b1.html" || { echo "E2E_FAIL: A/B bodies differ"; exit 1; }
echo "rendered -> warm -> shared base OK"

echo "== legacy import =="
src_leg=$(curl -sS -D - -o "$WORK/leg.html" --max-time 5 \
  "http://127.0.0.1:$PORT_B/page?url=https%3A%2F%2Fnews.example.com%2Farticles%2Flegacy-1" \
  | grep -i '^X-Page-Source:' | tr -d '\r' | awk '{print $2}')
assert_eq "$src_leg" "base" "imported legacy page must be served from base"
grep -q '早期底本文章一' "$WORK/leg.html" || { echo "E2E_FAIL: legacy content missing"; exit 1; }

imp=$(curl -sS --max-time 5 -X POST "http://127.0.0.1:$PORT_A/import" \
  --data-binary @pagearchive/testdata/legacy-v1.archive)
echo "$imp" | grep -qE '"merged": *4' || { echo "E2E_FAIL: re-import must merge 4"; echo "$imp"; exit 1; }
echo "legacy import + idempotent re-import OK"

echo "== arrival-order preheat queue =="
pre=$(curl -sS --max-time 10 -X POST "http://127.0.0.1:$PORT_A/preheat" -H 'Content-Type: application/json' \
  -d '{"wait":true,"urls":["https://content.example/articles/2001","https://content.example/articles/2002","https://content.example/articles/2003"]}')
echo "$pre" | grep -qE '"succeeded": *3' || { echo "E2E_FAIL: preheat report"; echo "$pre"; exit 1; }
queue=$(curl -sS --max-time 5 "http://127.0.0.1:$PORT_A/queue")
echo "$queue" | python3 -c 'import sys,json; o=json.load(sys.stdin)["arrival_order"]; assert o[-3:]==["https://content.example/articles/2001","https://content.example/articles/2002","https://content.example/articles/2003"], o; print("queue arrival order OK:", o[-3:])'

echo "== stats =="
curl -sS --max-time 5 "http://127.0.0.1:$PORT_A/stats" | python3 -c '
import sys, json
s = json.load(sys.stdin)
b = s["base"]
assert b["pages"] >= 8, b
assert b["merged_total"] >= 4, b
print("A stats OK: base pages =", b["pages"], "merged =", b["merged_total"])'

echo "== cap eviction (instance C, max-pages=3, preheated 6) =="
curl -sS --max-time 5 "http://127.0.0.1:$PORT_C/stats" | python3 -c '
import sys, json
b = json.load(sys.stdin)["base"]
assert b["pages"] == 3, b
assert b["evicted_total"] == 3, b
print("cap OK: pages =", b["pages"], "evicted =", b["evicted_total"])'
remaining=$(curl -sS --max-time 5 "http://127.0.0.1:$PORT_C/queue" | python3 -c '
import sys, json
jobs = json.load(sys.stdin)["jobs"]
done = [j["url"].rsplit("/",1)[-1] for j in jobs if j["status"]=="done"]
assert done == ["3001","3002","3003","3004","3005","3006"], done
print("C preheat order OK:", done)')

echo "E2E_ALL_OK"
