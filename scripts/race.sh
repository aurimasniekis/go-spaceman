#!/usr/bin/env bash
# The race-detector run behind `make race` (and so `make check`): every Go package under -race, as concurrent go test
# invocations.
#
# internal/app is the critical path. Its end-to-end tests add up to about an hour of test time under the race
# detector, in two parts:
#   - about 20 tests that can't call t.Parallel (they restart central within a node lease, or change the process
#     environment or a package variable). go test runs these one after another before any parallel test starts:
#     about 260 s on a 32-core machine, whatever -parallel is;
#   - about 90 parallel tests, bounded by -parallel: at 4 (the cap the other packages need) they take about 5 minutes
#     more, so the package alone took about 9.
# So internal/app runs as its own invocation with its own cap (RACE_APP_PARALLEL), started first. On a machine with
# 16 or more CPUs (RACE_APP_SPLIT) it runs as two processes at the same time: one with its non-parallel tests (-run)
# and one with the rest (-skip, the same pattern), so every test still runs exactly once whatever the split finds.
# The tests that are serial are found in the source: a top-level Test function whose first statement isn't
# t.Parallel(). The other packages run alongside with RACE_PARALLEL, so a many-core machine doesn't starve their
# leases and write transactions. The output of internal/app is held back and printed when it finishes, so the
# invocations don't interleave.
#
# internal/agent is the other long one (about 15 minutes on a 4-vCPU runner): nearly all its tests run one after
# another and mostly wait on git, sockets and timers. With RACE_AGENT_SHARDS above 1 its top-level tests are dealt out to
# that many processes running at the same time. Each process still runs its tests one at a time, so package variables
# and the environment stay private to a test, and no test needs to know. All shards but the last run their names
# (-run); the last skips those names (-skip), so every test, fuzz seed and example runs exactly once whatever the source
# scan finds. CI runs the shards in a job of their own (RACE_SCOPE=agent) and everything else in another
# (RACE_SCOPE=rest), so the shards don't share a runner with the other packages.
#
# Environment (the Makefile passes its variables through):
#   GO                 go binary (default go)
#   RACE_PARALLEL      go test -parallel for every package except internal/app (default 4, CI's runner size)
#   RACE_APP_PARALLEL  go test -parallel for internal/app (default min(16, nproc/2), at least 4; CI sets 2)
#   RACE_APP_SPLIT     1 runs internal/app's serial tests in a process of their own, 0 doesn't (default 1 with 16 or
#                      more CPUs, else 0)
#   RACE_SCOPE         all (default), agent (only internal/agent) or rest (every package except internal/agent)
#   RACE_AGENT_SHARDS  processes internal/agent's tests are split into; 1 leaves it with the other packages (default 4
#                      with RACE_SCOPE=agent or 16 or more CPUs, else 1)
#   RACE_TIMEOUT       go test -timeout for every package except internal/app, per process (default 25m)
#   RACE_APP_TIMEOUT   go test -timeout for internal/app, per process (default 25m)
#   RACE_P             go test -p (packages run at once) for the other packages when set (default: go's, GOMAXPROCS)
#   RACE_OUT_DIR       when set, every invocation's output is kept there (app*.out, agent*.out, others.out) instead of a
#                      temporary directory, so CI can upload it as an artifact when a run fails or hangs
#   RACE_COUNT         go test -count when set (CI sets 1, so a cached pass never stands in for a run)
#   SM_TEST_TX_MAX     write-transaction guard (default 500ms, relaxed for the race detector as in CI)
set -euo pipefail

GO="${GO:-go}"
APP_PKG=github.com/aurimasniekis/go-spaceman/internal/app
APP_DIR=internal/app
AGENT_PKG=github.com/aurimasniekis/go-spaceman/internal/agent
AGENT_DIR=internal/agent

cpus=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
app_default=$(( cpus / 2 ))
(( app_default > 16 )) && app_default=16
(( app_default < 4 )) && app_default=4
split_default=0
(( cpus >= 16 )) && split_default=1
RACE_PARALLEL="${RACE_PARALLEL:-4}"
RACE_APP_PARALLEL="${RACE_APP_PARALLEL:-$app_default}"
RACE_APP_SPLIT="${RACE_APP_SPLIT:-$split_default}"
RACE_SCOPE="${RACE_SCOPE:-all}"
shards_default=1
[[ "$RACE_SCOPE" == agent ]] || (( cpus >= 16 )) && shards_default=4
RACE_AGENT_SHARDS="${RACE_AGENT_SHARDS:-$shards_default}"
for v in RACE_PARALLEL RACE_APP_PARALLEL RACE_AGENT_SHARDS; do
  [[ "${!v}" =~ ^[1-9][0-9]*$ ]] || { echo "race: $v must be a positive integer" >&2; exit 2; }
done
[[ "$RACE_APP_SPLIT" =~ ^[01]$ ]] || { echo "race: RACE_APP_SPLIT must be 0 or 1" >&2; exit 2; }
[[ "$RACE_SCOPE" =~ ^(all|agent|rest)$ ]] || { echo "race: RACE_SCOPE must be all, agent or rest" >&2; exit 2; }
[[ -z "${RACE_COUNT:-}" || "$RACE_COUNT" =~ ^[1-9][0-9]*$ ]] || { echo "race: RACE_COUNT must be a positive integer" >&2; exit 2; }
RACE_TIMEOUT="${RACE_TIMEOUT:-25m}"
RACE_APP_TIMEOUT="${RACE_APP_TIMEOUT:-25m}"
[[ -z "${RACE_P:-}" || "$RACE_P" =~ ^[1-9][0-9]*$ ]] || { echo "race: RACE_P must be a positive integer" >&2; exit 2; }
# A hung test must end as a Go panic that dumps every goroutine (go test -timeout, on top of GOTRACEBACK=all for
# crashes), never as a run that starves the machine until the CI runner is lost.
export GOTRACEBACK=all
export SM_TEST_TX_MAX="${SM_TEST_TX_MAX:-500ms}"

# -race also turns on the compiler's checkptr instrumentation (unsafe.Pointer rule checks) in every package. In
# modernc.org's SQLite, C transpiled to Go with unsafe pointer arithmetic on almost every line, it was about a quarter
# of all test CPU and half the CPU spent inside write transactions, so on a CPU-bound runner it doubled how long they
# held the write lock (HP-DB-004 guard). It stays on for every other package, ours included; the race detector itself
# stays on everywhere. The non-race runs (coverage) have no checkptr to begin with.
flags=(-race '-gcflags=modernc.org/...=-d=checkptr=0')
build_flags=("${flags[@]}")
[[ -n "${RACE_COUNT:-}" ]] && flags+=("-count=$RACE_COUNT")

# The package list is captured first, so a failing go list fails the run instead of testing less.
all="$("$GO" list ./...)"
# internal/agent is left with the other packages when it isn't split and runs with them anyway.
agent_apart=0
[[ "$RACE_SCOPE" == all ]] && (( RACE_AGENT_SHARDS > 1 )) && agent_apart=1
[[ "$RACE_SCOPE" == agent ]] && agent_apart=1
others=()
while read -r p; do
  [[ "$p" == "$APP_PKG" || "$RACE_SCOPE" == agent ]] && continue
  [[ "$p" == "$AGENT_PKG" ]] && { [[ "$RACE_SCOPE" == rest ]] || (( agent_apart )); } && continue
  others+=("$p")
done <<<"$all"
want=("$APP_PKG")
[[ "$RACE_SCOPE" == all ]] || want=("$AGENT_PKG")
[[ "$RACE_SCOPE" != rest ]] || want+=("$APP_PKG")
(( ! agent_apart )) || want+=("$AGENT_PKG")
for p in "${want[@]}"; do
  grep -qxF "$p" <<<"$all" || { echo "race: $p not found in go list ./..." >&2; exit 1; }
done

# internal/app's serial tests: top-level `func TestX(t *testing.T) {` whose first statement (comments and blank lines
# skipped) isn't t.Parallel(). A wrong guess only changes which process runs a test, never whether it runs.
serial=""
if [[ "$RACE_SCOPE" != agent ]] && (( RACE_APP_SPLIT )); then
  serial=$(awk '
    /^func Test[A-Za-z0-9_]*\(t \*testing\.T\) \{$/ { name = $2; sub(/\(.*/, "", name); want = 1; next }
    want && /^[[:space:]]*(\/\/.*)?$/ { next }
    want { if ($0 !~ /^[[:space:]]*t\.Parallel\(\)[[:space:]]*$/) print name; want = 0 }
  ' "$APP_DIR"/*_test.go | sort -u | paste -sd'|' -)
fi

# internal/agent's shards: its top-level test names, sorted and dealt out in turn, so tests of one file (and prefix),
# which tend to take about as long as each other, spread over the shards. shard_names[i] is shard i's "a|b|c"; the last
# shard has none, it runs whatever the others don't.
shard_names=()
dealt=""
if (( agent_apart && RACE_AGENT_SHARDS > 1 )); then
  tests=$(sed -nE 's/^func (Test[A-Za-z0-9_]*)\(.*\*testing\.T\).*/\1/p' "$AGENT_DIR"/*_test.go | sort -u)
  for (( i = 0; i < RACE_AGENT_SHARDS - 1; i++ )); do
    names_i=$(awk -v n="$RACE_AGENT_SHARDS" -v i="$i" '(NR - 1) % n == i' <<<"$tests" | paste -sd'|' -)
    [[ -n "$names_i" ]] || { echo "race: fewer internal/agent tests than RACE_AGENT_SHARDS=$RACE_AGENT_SHARDS" >&2; exit 1; }
    shard_names+=("$names_i")
    dealt+="${dealt:+|}$names_i"
  done
fi

# The agent job builds the test binary once first, or every shard would compile it, and its dependencies, at once.
if [[ "$RACE_SCOPE" == agent ]] && (( RACE_AGENT_SHARDS > 1 )); then
  "$GO" test "${build_flags[@]}" -c -o /dev/null "$AGENT_PKG"
fi

if [[ -n "${RACE_OUT_DIR:-}" ]]; then
  mkdir -p "$RACE_OUT_DIR"
  tmp=$RACE_OUT_DIR
  keep=1
else
  tmp=$(mktemp -d)
  keep=0
fi
pids=()
monitor_pid=
peak_pid=
outs=()
interrupted=
# stop_samplers stops the memory samplers; a sampler's sleep is a child of its subshell, so it is stopped too, or it
# outlives this script for up to 20 s.
stop_samplers() {
  local p
  for p in "$monitor_pid" "$peak_pid"; do
    [[ -z "$p" ]] || { pkill -TERM -P "$p" 2>/dev/null || true; kill -TERM "$p" 2>/dev/null || true; }
  done
  monitor_pid=''
  peak_pid=''
}
# app_peak prints internal/app's peak resident memory so far (see the sampler below), or nothing before the first sample.
app_peak() {
  [[ -s "$tmp/app-peak-kb" ]] && echo "internal/app peak RSS $(( $(<"$tmp/app-peak-kb") / 1024 )) MB"
}
# shellcheck disable=SC2329 # invoked by the EXIT trap
cleanup() {
  # Interrupted (a runner that is going down sends TERM, and then may skip every later step, the artifact upload too):
  # put what the artifact would have shown into the log itself, the last memory sample and the end of internal/app's
  # held-back output, so the log alone says how far the run got and what it held.
  if [[ -n "$interrupted" ]]; then
    echo "race: interrupted (SIG$interrupted) after $(( SECONDS - ${start:-0} )) s${tmp:+$(app_peak | sed 's/^/, /')}"
    if [[ -s "$tmp/mem.log" ]]; then
      echo "== last memory sample (mem.log)"
      awk 'BEGIN { RS = ""; } { last = $0 } END { print last }' "$tmp/mem.log"
    fi
    for o in "${outs[@]}"; do
      [[ -s "$o" ]] || continue
      echo "== last lines of $(basename "$o")"
      tail -n 40 "$o"
    done
  fi
  # Interrupted: stop the internal/app runs too, and the test binaries go test started for them.
  stop_samplers
  for pid in "${pids[@]}"; do
    pkill -TERM -P "$pid" 2>/dev/null || true
    kill -TERM "$pid" 2>/dev/null || true
  done
  (( keep )) || rm -rf "$tmp"
}
trap cleanup EXIT
trap 'interrupted=INT; exit 130' INT
trap 'interrupted=TERM; exit 143' TERM

# With RACE_OUT_DIR set (CI), sample memory and the biggest processes every 20 s into mem.log next to the test output:
# if a runner is lost again, the artifact shows whether memory ran out and which test binary held it.
if (( keep )); then
  (
    while :; do
      { date -u +%T; free -m; ps -eo rss,pcpu,args --sort=-rss | head -8 | cut -c1-160; echo; } >>"$tmp/mem.log" 2>&1 || true
      sleep 20
    done
  ) >/dev/null 2>&1 &
  monitor_pid=$!
fi

start=$SECONDS
names=()
outs=()
# held starts "go test <args>" in the background with its output held back in $tmp/<file>.out until it finishes.
held() {
  local name=$1 out="$tmp/$2.out"
  shift 2
  "$GO" test "${flags[@]}" "$@" >"$out" 2>&1 &
  pids+=($!); names+=("$name"); outs+=("$out")
}
if [[ "$RACE_SCOPE" != agent ]]; then
  if [[ -n "$serial" ]]; then
    echo "race: internal/app serial tests ($(tr -cd '|' <<<"$serial" | wc -c | awk '{print $1 + 1}')) and parallel tests" \
      "(-parallel $RACE_APP_PARALLEL) as two processes, ${#others[@]} other packages with -parallel $RACE_PARALLEL (SM_TEST_TX_MAX=$SM_TEST_TX_MAX)"
    held "internal/app (serial tests)" app-serial -timeout "$RACE_APP_TIMEOUT" -run "^($serial)\$" "$APP_PKG"
    held "internal/app (parallel tests)" app-parallel -timeout "$RACE_APP_TIMEOUT" -parallel "$RACE_APP_PARALLEL" -skip "^($serial)\$" "$APP_PKG"
  else
    echo "race: internal/app with -parallel $RACE_APP_PARALLEL, ${#others[@]} other packages with -parallel $RACE_PARALLEL (SM_TEST_TX_MAX=$SM_TEST_TX_MAX)"
    held "internal/app" app -timeout "$RACE_APP_TIMEOUT" -parallel "$RACE_APP_PARALLEL" "$APP_PKG"
  fi
fi
app_pids="${pids[*]}"
if (( agent_apart )); then
  echo "race: internal/agent in $RACE_AGENT_SHARDS process(es) (SM_TEST_TX_MAX=$SM_TEST_TX_MAX)"
  for (( i = 0; i < RACE_AGENT_SHARDS; i++ )); do
    pick=()
    if (( i < ${#shard_names[@]} )); then
      pick=(-run "^(${shard_names[$i]})\$")
    elif [[ -n "$dealt" ]]; then
      pick=(-skip "^($dealt)\$")
    fi
    held "internal/agent (shard $(( i + 1 )) of $RACE_AGENT_SHARDS)" "agent-$(( i + 1 ))" \
      -timeout "$RACE_TIMEOUT" -parallel "$RACE_PARALLEL" ${pick[@]+"${pick[@]}"} "$AGENT_PKG"
  done
fi

# internal/app's peak resident memory: the sum over its test binaries (app.test, run by the go test invocations above),
# sampled every 5 s and printed with the summary, so growth shows up in every run's last line before it runs a 16 GB
# runner out of memory again. With the release of each test's central after its cleanup (cleanupReleased in
# internal/app/helpers_test.go) it stays under 2 GB at CI's -parallel 2; before that, 13-15 GB. A sample can miss a short
# spike between two samples.
app_ppids=" $app_pids "
(
  peak=0
  while :; do
    cur=$(ps -eo rss=,ppid=,comm= 2>/dev/null | awk -v pp="$app_ppids" '$3 == "app.test" && index(pp, " " $2 " ") { s += $1 } END { print s + 0 }')
    if (( cur > peak )); then
      peak=$cur
      echo "$peak" >"$tmp/app-peak-kb"
    fi
    sleep 5
  done
) >/dev/null 2>&1 &
peak_pid=$!

# The other packages stream their output as they go, but run in the background like the rest: bash runs a trap only
# between commands, and `wait` returns at once on a trapped signal, so a TERM stops every invocation right away. (A
# kill -9 of this script can't run the trap: its go test children go on running; stop the process group instead.)
pflag=()
[[ -n "${RACE_P:-}" ]] && pflag=(-p "$RACE_P")
rc=0
summary=""
if (( ${#others[@]} )); then
  # tee keeps a copy for the artifact; the pipeline's status is go test's (pipefail), and the subshell is the job we wait for.
  ( "$GO" test "${flags[@]}" -timeout "$RACE_TIMEOUT" ${pflag[@]+"${pflag[@]}"} -parallel "$RACE_PARALLEL" "${others[@]}" 2>&1 | tee "$tmp/others.out" ) &
  others_pid=$!
  pids+=("$others_pid")
  wait "$others_pid" || rc=$?
  summary="other packages done after $(( SECONDS - start )) s (exit $rc), "
fi

for (( i = 0; i < ${#names[@]}; i++ )); do
  prc=0
  wait "${pids[$i]}" || prc=$?
  echo "== ${names[$i]}"
  cat "${outs[$i]}"
  summary+="${names[$i]} (exit $prc), "
  (( prc == 0 )) || rc=$prc
done
pids=()
stop_samplers
peak=$(app_peak) || true
echo "race: ${summary}total $(( SECONDS - start )) s${peak:+, $peak}"
exit "$rc"
