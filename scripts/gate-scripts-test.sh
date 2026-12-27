#!/usr/bin/env bash
# Usage: scripts/gate-scripts-test.sh
#
# Quick checks of scripts/gate-slot.sh, scripts/race.sh and scripts/store-tests.sh (a few seconds, no Go build): run it
# after changing any of them.
#   - without flock in PATH, gate-slot warns and runs the command;
#   - CI=true disables the slots even when SM_GATE_SLOTS is set;
#   - with SM_GATE_SLOTS=1 a second run prints a waiting line and runs after the first;
#   - a holder killed with kill -9 releases its slot;
#   - race.sh stopped with TERM exits at once and stops every go test invocation (a fake GO);
#   - race.sh exiting normally with RACE_OUT_DIR leaves no sampler sleep behind (a fake GO and sleep);
#   - race.sh in every RACE_SCOPE tests exactly the packages of go list ./... that belong to it, always with -race
#     (a fake GO);
#   - internal/agent's shards deal out every top-level test once (a fake GO);
#   - internal/app's two processes, when split, run and skip the same pattern (a fake GO);
#   - race.sh fails whichever of its go test invocations fails (a fake GO);
#   - store-tests.sh tests every package whose tests use storetest, without -race (a fake GO);
#   - only test files import storetest, so no helper can hide one of those packages from that list.
# The machine may be busy, so no check depends on how fast it is: waits poll for what they expect, and the time limits
# only end a run that hangs.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
gate="$root/scripts/gate-slot.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fails=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1" >&2; fails=$((fails + 1)); }
export SM_GATE_LOCK_DIR="$tmp/locks"
unset CI SM_GATE_HELD
unset RACE_SCOPE RACE_AGENT_SHARDS RACE_APP_SPLIT RACE_PARALLEL RACE_APP_PARALLEL RACE_OUT_DIR RACE_COUNT RACE_P \
  RACE_TIMEOUT RACE_APP_TIMEOUT
# until_true <command>: polls the command for up to a minute or so.
until_true() {
  local i
  for (( i = 0; i < 600; i++ )); do "$@" && return 0; sleep 0.1; done
  return 1
}
# running <pid>: the process exists and isn't a zombie.
running() {
  local st
  st=$(ps -o stat= -p "$1" 2>/dev/null) && [[ "$st" != Z* ]]
}

# No flock: a PATH with only getconf.
mkdir "$tmp/bin"
ln -s "$(command -v getconf)" "$tmp/bin/getconf"
out=$(timeout 60 env PATH="$tmp/bin" SM_GATE_SLOTS=1 "$BASH" "$gate" t /bin/echo ran 2>&1) || true
if [[ "$out" == *"flock not found"* && "$out" == *ran* ]]; then ok "no flock: warns and runs"; else bad "no flock: $out"; fi

# A slot held for the next checks.
# shellcheck disable=SC2016 # expanded by the inner bash
SM_GATE_SLOTS=1 "$gate" holder bash -c 'echo $$ >"$1"; exec sleep 300' _ "$tmp/holder-child" &
holder=$!
until_true test -e "$SM_GATE_LOCK_DIR/slot-0.owner" || true

out=$(CI=true SM_GATE_SLOTS=1 timeout 60 "$gate" t echo ran 2>&1) || true
if [[ "$out" == ran ]]; then ok "CI=true ignores SM_GATE_SLOTS"; else bad "CI=true: $out"; fi

SM_GATE_SLOTS=1 timeout 120 "$gate" waiter echo ran >"$tmp/waiter.out" 2>&1 &
waiter=$!
until_true grep -q "waiting for a heavy-gate slot" "$tmp/waiter.out" || true
sleep 0.5 # a waiter that doesn't wait has had time to run
if grep -q "waiting for a heavy-gate slot" "$tmp/waiter.out" && ! grep -q '^ran$' "$tmp/waiter.out"; then
  ok "busy slot: prints a waiting line and waits"
else
  bad "busy slot: $(cat "$tmp/waiter.out")"
fi

kill -9 "$holder"
wait "$holder" 2>/dev/null || true
rc=0
wait "$waiter" || rc=$?
if (( rc == 0 )) && grep -q '^ran$' "$tmp/waiter.out" && grep -q "got slot 0" "$tmp/waiter.out"; then
  ok "kill -9 of the holder releases its slot"
else
  bad "kill -9: exit $rc: $(cat "$tmp/waiter.out")"
fi
kill "$(cat "$tmp/holder-child")" 2>/dev/null || true # the command itself outlives a kill -9 of the wrapper

# race.sh with a fake go: every `go test` records its pid and sleeps.
cat >"$tmp/go" <<'EOF'
#!/usr/bin/env bash
case "$1" in
  list) printf 'github.com/aurimasniekis/go-spaceman/internal/%s\n' app agent x ;;
  test) echo $$ >>"$FAKE_GO_PIDS"; sleep 60 & wait ;;
esac
EOF
chmod +x "$tmp/go"
export FAKE_GO_PIDS="$tmp/pids"
: >"$FAKE_GO_PIDS"
(cd "$root" && GO="$tmp/go" RACE_APP_SPLIT=1 RACE_AGENT_SHARDS=1 exec ./scripts/race.sh) >"$tmp/race.out" 2>&1 &
race=$!
three_started() { (( $(wc -l <"$FAKE_GO_PIDS") >= 3 )); }
until_true three_started || true
start=$SECONDS
kill -TERM "$race" 2>/dev/null || true # gone already: the check below reports how it ended
rc=0
wait "$race" || rc=$?
elapsed=$(( SECONDS - start ))
# all_stopped <file of pids>: none of them is running; sets alive to how many still are.
all_stopped() {
  local p
  alive=0
  while read -r p; do ! running "$p" || alive=$((alive + 1)); done <"$1"
  (( alive == 0 ))
}
until_true all_stopped "$FAKE_GO_PIDS" || true
# The fake go test sleeps for 60 s: a race.sh that waits for it instead of stopping it takes that long.
if (( rc == 143 && elapsed < 45 && alive == 0 )) && [[ $(wc -l <"$FAKE_GO_PIDS") -eq 3 ]]; then
  ok "race.sh on TERM: exits 143 at once and stops all 3 invocations"
else
  bad "race.sh on TERM: exit $rc after $elapsed s, $alive of $(wc -l <"$FAKE_GO_PIDS") still running: $(cat "$tmp/race.out")"
  while read -r p; do pkill -P "$p" 2>/dev/null; kill "$p" 2>/dev/null; done <"$FAKE_GO_PIDS" || true
fi

# race.sh with RACE_OUT_DIR (the mem.log sampler) exits normally: the sampler's sleep 20 must not outlive it, or a
# caller that captures the output waits for it. A sleep wrapper records its pid (exec keeps it) and stretches the
# samplers' sleeps, so one left behind is still there however slow the machine is; the fake go waits until both samplers
# have started a sleep, so the exit happens mid-sleep and none is forked after race.sh stopped the samplers. race.sh
# signals the sleeps without waiting for them, so they may take a moment to die.
export REAL_SLEEP SLEEP_PIDS="$tmp/sleep-pids"
REAL_SLEEP=$(command -v sleep)
mkdir "$tmp/sleepbin"
cat >"$tmp/sleepbin/sleep" <<'EOF'
#!/usr/bin/env bash
echo $$ >>"$SLEEP_PIDS"
case "$1" in 5 | 20) set -- 300 ;; esac
exec "$REAL_SLEEP" "$@"
EOF
cat >"$tmp/go-quick" <<'EOF'
#!/usr/bin/env bash
case "$1" in
  list) printf 'github.com/aurimasniekis/go-spaceman/internal/%s\n' app agent x ;;
  test) for _ in $(seq 600); do (( $(wc -l <"$SLEEP_PIDS") >= 2 )) && break; "$REAL_SLEEP" 0.1; done ;;
esac
EOF
chmod +x "$tmp/sleepbin/sleep" "$tmp/go-quick"
: >"$SLEEP_PIDS"
rc=0
out=$(cd "$root" && PATH="$tmp/sleepbin:$PATH" GO="$tmp/go-quick" RACE_OUT_DIR="$tmp/out" RACE_APP_SPLIT=0 \
  RACE_AGENT_SHARDS=1 timeout 120 ./scripts/race.sh 2>&1) || rc=$?
sleeps=$(wc -l <"$SLEEP_PIDS")
until_true all_stopped "$SLEEP_PIDS" || true
while read -r p; do kill "$p" 2>/dev/null || true; done <"$SLEEP_PIDS"
if (( rc == 0 && sleeps >= 2 && alive == 0 )) && [[ "$out" == *"race: other packages done"* ]]; then
  ok "race.sh exits at once with RACE_OUT_DIR: no sampler sleep left behind"
else
  bad "race.sh normal exit: exit $rc, $sleeps sampler sleep(s), $alive still running: $out"
fi

# Which packages race.sh tests, how, and with what result: a fake go lists packages race.sh has never heard of too, and
# records each `go test` command line in a file of its own (the shards run at once, and their lines are long).
pkg=github.com/aurimasniekis/go-spaceman
agent=$pkg/internal/agent
all_pkgs=("$pkg" "$pkg/cmd/tool" "$agent" "$agent/sub" "${agent}x" "$pkg/internal/app" "$pkg/internal/app/sub"
  "$pkg/internal/x" "$pkg/web")
rest_pkgs=()
for p in "${all_pkgs[@]}"; do [[ "$p" == "$agent" ]] || rest_pkgs+=("$p"); done
export FAKE_GO_PKGS="$tmp/pkgs" FAKE_GO_ARGS="$tmp/args"
printf '%s\n' "${all_pkgs[@]}" >"$FAKE_GO_PKGS"
cat >"$tmp/go-args" <<'EOF'
#!/usr/bin/env bash
case "$1" in
  list) [[ "$*" == "list ./..." ]] && cat "$FAKE_GO_PKGS" ;;
  test)
    printf '%s\n' "$*" >"$(mktemp "$FAKE_GO_ARGS/XXXXXX")"
    [[ "$*" != "${FAKE_GO_FAIL:-}" ]] ;;
esac
EOF
chmod +x "$tmp/go-args"

# run_race VAR=value...: race.sh with the fake go; sets rc and out.
run_race() {
  rm -rf "$FAKE_GO_ARGS"
  mkdir "$FAKE_GO_ARGS"
  rc=0
  out=$(cd "$root" && env GO="$tmp/go-args" "$@" timeout 120 ./scripts/race.sh 2>&1) || rc=$?
}

# check_packages <label> <packages, one per line and invocation> VAR=value...: the run passes, tests exactly these
# (the -c build not counted) and passes -race to every go test.
check_packages() {
  local label=$1 want got norace
  want=$(sort <<<"$2")
  shift 2
  run_race "$@"
  got=$(cat "$FAKE_GO_ARGS"/* | grep -v -- ' -c ' | tr ' ' '\n' | grep -E "^$pkg(/|\$)" | sort) || true
  norace=$(grep -L -- ' -race ' "$FAKE_GO_ARGS"/* | wc -l) || true
  if (( rc == 0 && norace == 0 )) && [[ "$got" == "$want" ]]; then
    ok "race.sh $label: its packages, all with -race"
  else
    bad "race.sh $label: exit $rc, $norace go test without -race, tested: ${got//$'\n'/ }: $out"
  fi
}

# check_shards <label>: of the last run's 3 internal/agent processes, the -run lists are disjoint tests of the package,
# the last one skips exactly those, and it keeps some tests for itself.
check_shards() {
  cat "$FAKE_GO_ARGS"/* | grep "$agent\$" | grep -v -- ' -c ' >"$tmp/shards" || true
  sed -n 's/.* -run ^(\([^)]*\))\$ .*/\1/p' "$tmp/shards" | tr '|' '\n' | sort >"$tmp/run"
  sed -n 's/.* -skip ^(\([^)]*\))\$ .*/\1/p' "$tmp/shards" | tr '|' '\n' | sort >"$tmp/skip"
  if [[ $(wc -l <"$tmp/shards") -eq 3 && -s "$tmp/run" && -z $(uniq -d "$tmp/run") ]] &&
    cmp -s "$tmp/run" "$tmp/skip" && [[ -z $(comm -23 "$tmp/run" "$tmp/tests") && -n $(comm -13 "$tmp/run" "$tmp/tests") ]]; then
    ok "race.sh $1: internal/agent's shards run every test once"
  else
    bad "race.sh $1: internal/agent's shards: $out"
  fi
}
# check_split <label>: of the last run's 2 internal/app processes, one runs (-run) the pattern the other skips (-skip).
check_split() {
  cat "$FAKE_GO_ARGS"/* | grep "$pkg/internal/app\$" >"$tmp/app" || true
  sed -n 's/.* -run ^(\([^)]*\))\$ .*/\1/p' "$tmp/app" >"$tmp/run"
  sed -n 's/.* -skip ^(\([^)]*\))\$ .*/\1/p' "$tmp/app" >"$tmp/skip"
  if [[ $(wc -l <"$tmp/app") -eq 2 && $(wc -l <"$tmp/run") -eq 1 ]] && cmp -s "$tmp/run" "$tmp/skip"; then
    ok "race.sh $1: internal/app's processes split its tests with one pattern"
  else
    bad "race.sh $1: internal/app's split: $out"
  fi
}
sed -nE 's/^func (Test[A-Za-z0-9_]*)\([A-Za-z_][A-Za-z0-9_]* \*testing\.T\).*/\1/p' "$root"/internal/agent/*_test.go |
  sort -u >"$tmp/tests"

every=$(printf '%s\n' "${all_pkgs[@]}")
sharded=$(printf '%s\n' "${all_pkgs[@]}" "$agent" "$agent")
check_packages "default scope, unsplit" "$every" RACE_APP_SPLIT=0 RACE_AGENT_SHARDS=1
check_packages "default scope, sharded" "$sharded" RACE_APP_SPLIT=0 RACE_AGENT_SHARDS=3
check_shards "default scope"
check_packages "default scope, split" "$(printf '%s\n' "${all_pkgs[@]}" "$pkg/internal/app")" RACE_APP_SPLIT=1 RACE_AGENT_SHARDS=1
check_split "default scope"
check_packages "RACE_SCOPE=agent" "$(printf '%s\n' "$agent" "$agent" "$agent")" RACE_SCOPE=agent RACE_AGENT_SHARDS=3
check_shards "RACE_SCOPE=agent"
check_packages "RACE_SCOPE=rest" "$(printf '%s\n' "${rest_pkgs[@]}")" RACE_SCOPE=rest RACE_APP_SPLIT=0

# check_failures <label> <invocations> VAR=value...: whichever go test invocation fails, race.sh fails.
check_failures() {
  local label=$1 n=$2 f line lines=() ignored=0
  shift 2
  run_race "$@"
  for f in "$FAKE_GO_ARGS"/*; do [[ ! -e "$f" ]] || lines+=("$(<"$f")"); done
  if (( rc != 0 || ${#lines[@]} != n )); then
    bad "race.sh $label: exit $rc with ${#lines[@]} go test invocations, want 0 with $n: $out"
    return
  fi
  for line in "${lines[@]}"; do
    run_race "$@" FAKE_GO_FAIL="$line"
    (( rc != 0 )) || { ignored=$((ignored + 1)); echo "ignored the failure of: go test ... ${line##* }" >&2; }
  done
  if (( ignored == 0 )); then ok "race.sh $label: fails when any of its $n invocations fails"; else bad "race.sh $label: $ignored failure(s) ignored"; fi
}
# internal/app twice (split), internal/agent's 3 shards and the other packages; the agent scope also builds first.
check_failures "default scope" 6 RACE_APP_SPLIT=1 RACE_AGENT_SHARDS=3
check_failures "RACE_SCOPE=agent" 4 RACE_SCOPE=agent RACE_AGENT_SHARDS=3
check_failures "RACE_SCOPE=rest" 3 RACE_SCOPE=rest RACE_APP_SPLIT=1

# store-tests.sh: every package whose tests import storetest is in its run, which is without -race. The fake go lists
# and records; the packages come from the sources, not from the script's own query.
cat >"$tmp/go-store" <<'EOF'
#!/usr/bin/env bash
case "$1" in
  test) printf '%s\n' "$*" >"$FAKE_GO_ARGS/store" ;;
  *) exec go "$@" ;;
esac
EOF
chmod +x "$tmp/go-store"
rm -rf "$FAKE_GO_ARGS"
mkdir "$FAKE_GO_ARGS"
rc=0
out=$(cd "$root" && GO="$tmp/go-store" timeout 300 ./scripts/store-tests.sh 2>&1) || rc=$?
users=$(cd "$root" && grep -rl --include='*_test.go' '"github.com/aurimasniekis/go-spaceman/internal/store/storetest"' cmd internal test |
  { xargs grep -L '^//go:build' || true; } | xargs -n1 dirname | sort -u) # grep -L's status says nothing here
covered=$(tr ' ' '\n' <"$FAKE_GO_ARGS/store" | sed -n 's|^\./||p' | sort -u) || true
missing=$(comm -23 <(printf '%s\n' "$users") <(printf '%s\n' "$covered")) || true
if (( rc == 0 )) && [[ -n "$users" && -z "$missing" ]] && ! grep -q -- ' -race' "$FAKE_GO_ARGS/store"; then
  ok "store-tests.sh: every store-backed package, without -race"
else
  bad "store-tests.sh: exit $rc, not tested: ${missing//$'\n'/ }: $out"
fi

# Both lists above see only a test's own import of storetest, so nothing else may import it: a package that wraps it for
# other packages' tests would keep those tests out of the store-tests run.
# web/ holds Go of the same module too (the embedded UI).
helpers=$(cd "$root" && grep -rl --include='*.go' --exclude='*_test.go' --exclude-dir=node_modules \
  '"github.com/aurimasniekis/go-spaceman/internal/store/storetest"' cmd internal test web) || true # no match is the pass
if [[ -z "$helpers" ]]; then
  ok "storetest: imported by test files only"
else
  bad "storetest: imported outside a test file (store-tests.sh would miss its users): ${helpers//$'\n'/ }"
fi

(( fails == 0 )) || { echo "$fails check(s) failed" >&2; exit 1; }
echo "all gate script checks passed"
