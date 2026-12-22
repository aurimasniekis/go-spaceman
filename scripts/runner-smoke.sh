#!/usr/bin/env bash
# Container smoke test of the two-container node (ADR-0127, deploy/examples/node/compose.yaml).
#
# Usage: scripts/runner-smoke.sh [AGENT_IMAGE]
#   AGENT_IMAGE is a spaceman-agent base image (Dockerfile.agent); without it the script builds one.
#
# Without a real herdr-core (public CI), with a stand-in "hc" whose core fails at its first start and leaves a detached
# process behind:
#   1. install-helper runs as uid 0 and writes a root-owned entry
#   2. agent and runner run as the non-root user and can't write the helpers
#   3. the runner container ends after the failed first start, and so takes the left-behind process with it
# With SM_SMOKE_HC=/path/to/hc (a static Linux herdr-core for the Docker host's architecture) also:
#   4. a program in the runner keeps running over a restart and a recreation of the agent container
#   5. stopping the runner ends it
#
# It uses a Compose project of its own and removes only that project, its volumes and the images it built.
# Needs docker with the compose plugin.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
base=${1:-}
id="spaceman-runner-smoke-$$"
work=$(mktemp -d)
images=()
export SM_AGENT_CONFIG_FILE="$root/deploy/examples/node/agent.yaml"
export SM_RUNNER_IMAGE="$id:stub" SM_AGENT_IMAGE="$id:stub"

compose() { docker compose -p "$id" -f "$root/deploy/examples/node/compose.yaml" "$@"; }
cleanup() {
  local rc=$?
  if [[ $rc -ne 0 ]]; then compose logs --no-color --tail 40 >&2 || true; fi
  compose down -v --remove-orphans >/dev/null 2>&1 || true
  if ((${#images[@]})); then docker rmi "${images[@]}" >/dev/null 2>&1 || true; fi
  rm -rf "$work"
  if [[ $rc -eq 0 ]]; then echo "runner smoke: PASS"; else echo "runner smoke: FAIL" >&2; fi
}
trap cleanup EXIT

step() { printf '== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

if [[ -z $base ]]; then
  step "build: the agent base image"
  base="$id:base"
  docker build -q -f "$root/Dockerfile.agent" -t "$base" "$root" >/dev/null
  images+=("$base")
fi

# runtime_image TAG HC: the base image with HC as its hc and herdr-core.
runtime_image() {
  mkdir -p "$work/$1"
  cp "$2" "$work/$1/herdr-core"
  cat >"$work/$1/Dockerfile" <<EOF
FROM $base
USER 0:0
COPY --chmod=0755 herdr-core /usr/local/bin/herdr-core
RUN ln -s herdr-core /usr/local/bin/hc
USER 65532:65532
EOF
  docker build -q -t "$id:$1" "$work/$1" >/dev/null
  images+=("$id:$1")
}

cat >"$work/stub-hc" <<'EOF'
#!/bin/sh
# Stand-in for hc: "server start" leaves a detached process behind, as a half-started core would, and fails.
[ "$1 $2" = "server start" ] || exit 0
setsid sleep 86399 </dev/null >/dev/null 2>&1 &
echo "stub-hc: left a process behind, failing the start" >&2
exit 1
EOF
runtime_image stub "$work/stub-hc"

step "compose file is valid"
compose config -q

step "install-helper runs as root and writes a root-owned entry"
entry=$(compose run --rm -T install-helper)
[[ $entry == /usr/local/lib/spaceman-agent/helpers/*/spaceman-agent ]] || fail "install-helper printed '$entry'"
echo "entry: $entry"

step "agent and runner: non-root, the entry is root's and read-only"
for service in agent runner; do
  # shellcheck disable=SC2016 # expanded in the container
  got=$(compose run --rm -T --no-deps --entrypoint sh "$service" -c '
    set -u
    [ "$(id -u)" != 0 ] || { echo "runs as root"; exit 1; }
    [ "$(stat -c "%u %a" "$0")" = "0 755" ] || { echo "entry is $(stat -c "%u %a" "$0")"; exit 1; }
    if touch /usr/local/lib/spaceman-agent/helpers/probe 2>/dev/null; then echo "helpers are writable"; exit 1; fi
    grep -q " /usr/local/lib/spaceman-agent/helpers [^ ]* ro[, ]" /proc/mounts || { echo "not mounted read-only"; exit 1; }
    echo ok' "$entry") || fail "$service: $got"
  echo "$service: $got"
done

step "a failed first start ends the runner container"
rc=0
out=$(timeout 90 docker compose -p "$id" -f "$root/deploy/examples/node/compose.yaml" \
  run --name "$id-failed" --no-deps -T runner 2>&1) || rc=$?
[[ $rc -ne 0 && $rc -ne 124 ]] || fail "runner-host with a core that fails to start: exit $rc: $out"
[[ $out == *"left a process behind"* ]] || fail "the stand-in core was not started: $out"
[[ $(docker inspect -f '{{.State.Running}}' "$id-failed") == false ]] || fail "the runner container still runs"
docker rm "$id-failed" >/dev/null
echo "exit $rc, container ended with the process the failed start left"

if [[ -z ${SM_SMOKE_HC:-} ]]; then
  echo "SM_SMOKE_HC unset: not checking that runs survive the agent (needs a real herdr-core)"
  exit 0
fi

runtime_image real "$(readlink -f "$SM_SMOKE_HC")"
export SM_RUNNER_IMAGE="$id:real" SM_AGENT_IMAGE="$id:real"
# hc as runner.session, runner.socket and data_dir of the example configuration make the runner host run it.
runner_hc() {
  compose exec -T -e HC_SESSION=spaceman -e HC_SOCKET=/run/spaceman-agent/hc.sock \
    -e XDG_STATE_HOME=/var/lib/spaceman-agent/hc/state -e XDG_CONFIG_HOME=/var/lib/spaceman-agent/hc/config \
    -e XDG_RUNTIME_DIR=/var/lib/spaceman-agent/hc/runtime runner hc "$@"
}
# program_pid prints the PID in the runner container of the smoke program, nothing when it is gone.
program_pid() {
  # shellcheck disable=SC2016 # expanded in the container
  compose exec -T runner sh -c 'for f in /proc/[0-9]*/cmdline; do
    [ "$(tr "\0" " " <"$f" 2>/dev/null)" = "sleep 4242 " ] && { d=${f%/cmdline}; echo "${d#/proc/}"; }; done; true'
}

step "real herdr-core: start the node"
# Not a credential: central does not exist, so the agent keeps trying to connect.
compose run --rm -T --no-deps --entrypoint sh agent \
  -c 'umask 077; echo placeholder-not-a-credential >/var/lib/spaceman-agent/node.credential'
compose up -d
for _ in $(seq 1 60); do
  runner_hc ls >/dev/null 2>&1 && break
  sleep 0.5
done
runner_hc run --bg --name smoke --cwd /tmp -- sleep 4242 >/dev/null
pid=$(program_pid)
[[ -n $pid ]] || fail "the smoke program did not start"

step "the program survives an agent restart and a recreation"
compose restart agent >/dev/null
[[ $(program_pid) == "$pid" ]] || fail "lost after a restart of the agent"
compose up -d --no-deps --force-recreate agent >/dev/null
sleep 3
[[ $(program_pid) == "$pid" ]] || fail "lost after the agent container was recreated"
[[ $(compose ps --status running --services | sort | tr '\n' ' ') == "agent runner " ]] || fail "not both running"
echo "same program, PID $pid"

step "stopping the runner ends the program"
compose stop runner >/dev/null
compose start runner >/dev/null
for _ in $(seq 1 60); do
  runner_hc ls >/dev/null 2>&1 && break
  sleep 0.5
done
[[ -z $(program_pid) ]] || fail "still there after the runner stopped"
echo "gone"
