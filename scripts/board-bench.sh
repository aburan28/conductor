#!/usr/bin/env bash
#
# Measure what the board changes for a swarm (docs/BOARD.md, "Measured"): a seeded, two-arm
# benchmark on a throwaway control plane. Arm "events" coordinates the way Conductor could
# before the board (blockers in progress reports, observers scanning /events); arm "board"
# uses coord_board_post / board reads with a cursor. Same agents, chatter, seeds and poll
# period in both arms. Prints a per-run JSON line and a median table.
#
# Requires: a running Postgres (make db-up, or DATABASE_URL) and the built binaries
# (make build). Knobs: N agents, DURATION_S, POLL_S, FACT_S, CHATTER_S, REPS.
#
#   scripts/board-bench.sh                     # N=8, 90 s runs, 3 repetitions (about 10 minutes)
#   N=32 CHATTER_S=0.4 REPS=1 scripts/board-bench.sh    # the load condition

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$ROOT/bin"
PORT="${CONDUCTOR_BENCH_PORT:-8092}"
ENDPOINT="http://127.0.0.1:$PORT"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/conductor-board-bench.XXXXXX")"
export DATABASE_URL="${DATABASE_URL:-postgres://conductor:conductor@localhost:55432/conductor?sslmode=disable}"
N="${N:-8}"
SUFFIX="$(date +%s)"
ORG="bench-$SUFFIX"
PROJECT="swarm-$SUFFIX"

SERVER_PID=""
cleanup() {
  [[ -n "$SERVER_PID" ]] && kill "$SERVER_PID" 2>/dev/null || true
  echo "results and logs in $WORK" >&2
}
trap cleanup EXIT

for binary in conductord; do
  [[ -x "$BIN/$binary" ]] || { echo "missing $BIN/$binary — run: make build" >&2; exit 1; }
done

mkdir -p "$WORK/repo" && (cd "$WORK/repo" && git init -q && git commit -q --allow-empty -m init)
: > "$WORK/tokens.env"
for i in $(seq 0 $((N - 1))); do
  H="$WORK/home$i"; mkdir -p "$H"
  role=""; [[ $i -gt 0 ]] && role="--role contributor"
  tok=$(HOME="$H" "$BIN/conductord" bootstrap --org "$ORG" --project "$PROJECT" --principal "agent$i" $role \
        --repo "$WORK/repo" --no-login | grep -o 'cdt_[A-Za-z0-9_-]*')
  echo "agent$i=$tok" >> "$WORK/tokens.env"
done

"$BIN/conductord" --addr "127.0.0.1:$PORT" >"$WORK/conductord.log" 2>&1 &
SERVER_PID=$!
for _ in $(seq 1 40); do
  curl --max-time 1 -sf "$ENDPOINT/v1/health" >/dev/null 2>&1 && break
  sleep 0.25
done
curl --max-time 1 -sf "$ENDPOINT/v1/health" >/dev/null || { cat "$WORK/conductord.log" >&2; exit 1; }

ENDPOINT="$ENDPOINT" PROJECT="$PROJECT" TOKENS_FILE="$WORK/tokens.env" OUT="$WORK/results.jsonl" N="$N" \
  python3 "$ROOT/scripts/board_bench.py"
python3 "$ROOT/scripts/board_bench.py" --summary "$WORK/results.jsonl"
