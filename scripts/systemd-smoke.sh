#!/usr/bin/env bash
# Linux/systemd smoke test (SM-PKG-001, SM-PKG-003, SM-VER-002): installs a linux release archive into a Debian 13
# container whose PID 1 is systemd, following site/operators/install.md, and runs the shipped units.
#
# Usage: scripts/systemd-smoke.sh [ARCHIVE]
#   SM_SMOKE_HC=/path/to/hc (a static Linux herdr-core for the container's architecture) adds the checks that need a real
#   core: check 9. SM_SMOKE_REQUIRE_HC=1 fails the run without one (CI sets it nightly and on manual runs). The last line
#   says which it was. How to run it against a released version: site/development/testing.md.
#   ARCHIVE is a spaceman_<version>_linux_<arch>.tar.gz for the Docker VM's architecture. Without it, the script builds
#   one with scripts/release-build.sh into a temp dir (UI embedded when web/dist exists, otherwise ALLOW_NO_UI=1).
#   SMOKE_ARCH=amd64|arm64 selects another architecture under Docker's emulation. On Docker Desktop 29.8 (arm64 Mac)
#   amd64 does not get this far: systemd's own sandboxed services (journald, tmpfiles, sysusers) fail under emulation
#   and the system ends up 'degraded' (2026-11-03), so amd64 needs a real amd64 Docker host.
#
# Checks, in the container:
#   1. the archive layout (the units are deploy/systemd's); `systemd-analyze verify` of each unit once installed
#   2. central installed as the guide says: binary, system user, /etc/spaceman (0640 root:spaceman config, the
#      example configuration unchanged), `keys init-kek` (0400 spaceman:spaceman), `admin bootstrap` as the service user
#   3. `systemctl enable --now spaceman`: active, main process runs as `spaceman`, data dir 0700, /healthz and /readyz on
#      the management port, the API (and the embedded UI when built) on the public port, no error-level journal lines
#   4. `systemctl stop` (clean exit, Result=success) and `start` again, then `restart`, healthy each time
#   5. `systemd-analyze security spaceman.service` exposure score (printed; the unit is the shipped one, unedited)
#   6. the unit's AssertPathExists refuses a start without the KEK
#   7. spaceman-agent.service: without enrollment the unit's assertion refuses the start (no restart loop); with a
#      placeholder credential and no herdr-core installed, `run` refuses with a herdr-core error, and Restart=on-failure
#      retries every RestartSec until stopped (recorded, then stopped); `systemd-analyze security` score
#   8. the split (spaceman-runner.service and the agent's drop-in, ADR-0127), with a stand-in "hc" whose core fails at its
#      first start and leaves a detached process behind: the failed runner leaves no process, the agent unit installs its
#      helper as root and waits for the runner as its own user, and starts even when that install fails
#   9. with SM_SMOKE_HC: a program in the runner keeps running over an agent restart, an agent stop and a core crash, the
#      runner brings the core back without restarting itself; a core restarted by hand lands outside the unit and the
#      runner warns; a holder that core starts stays outside, and the runner still warns once its own core is back;
#      without programs, a stop of the runner and a later start replace that holder; a restart of the runner replaces a
#      core started by hand and its holder; and stopping the runner ends the program, the agent, the core and its holder
#
# Container settings, chosen as the least privilege that works on Docker Desktop 29.8 (cgroup v2, linux VM):
#   --cgroupns=private --cap-add SYS_ADMIN, and PID 1 is `sh -c 'mount -o remount,rw /sys/fs/cgroup; exec /sbin/init'`.
#     Without SYS_ADMIN Docker mounts the namespaced cgroup2 tree read-only and systemd exits ("Failed to create
#     /init.scope control group: Read-only file system"). SYS_ADMIN lets PID 1 remount its own cgroup namespace
#     read-write and lets systemd set up the units' mount namespaces (ProtectSystem=, PrivateTmp=, ...). It is not
#     --privileged: no host devices, the default seccomp profile, and the host cgroup tree is not mounted.
#   --tmpfs /run --tmpfs /run/lock: systemd expects them as tmpfs.
#   --network none: nothing is published; every HTTP check runs inside the container.
#   --security-opt apparmor=unconfined, only on a host with AppArmor (a GitHub runner): Docker's default profile denies
#     the cgroup remount above.
# Only the container and the image this script creates are removed afterwards (by recorded ID and unique tag).
#
# Needs docker and go on the host.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
archive=${1:-}
if [[ -n ${SM_SMOKE_HC:-} ]]; then
  [[ -f $SM_SMOKE_HC ]] || { echo "FAIL: SM_SMOKE_HC: no file at '$SM_SMOKE_HC'" >&2; exit 1; }
elif [[ ${SM_SMOKE_REQUIRE_HC:-} == 1 ]]; then
  echo "FAIL: SM_SMOKE_REQUIRE_HC=1 and SM_SMOKE_HC is empty: a real herdr-core is required" >&2
  exit 1
fi
mode="without a real herdr-core: check 9 skipped"

# Debian 13 (trixie), pinned by index digest (docker buildx imagetools inspect debian:trixie, 2026-11-03).
base_image=docker.io/library/debian:trixie@sha256:2dc419c6d7fe3dad0a2f9fd469c34cc90b0f9ba642d8fde837fe3d7d34a0e7f1
tag="spaceman-systemd-smoke:$$-$RANDOM"
work=$(mktemp -d)
cid=""
built_image=false

cleanup() {
  local rc=$?
  if [[ -n $cid ]]; then
    if [[ $rc -ne 0 ]]; then
      docker exec "$cid" journalctl --no-pager -n 60 -o short-precise 2>/dev/null | sed 's/^/  journal: /' >&2 || true
    fi
    docker rm -f "$cid" >/dev/null 2>&1 || true
  fi
  if $built_image; then docker rmi "$tag" >/dev/null 2>&1 || true; fi
  rm -rf "$work"
  if [[ $rc -eq 0 ]]; then echo "systemd smoke: PASS ($mode)"; else echo "systemd smoke: FAIL" >&2; fi
}
trap cleanup EXIT

step() { printf '== %s\n' "$*"; }
# fail writes to the script's own stderr, so that a failure inside a check wait_for runs, with its output dropped, is
# still named.
exec 3>&2
fail() { printf 'FAIL: %s\n' "$*" >&3; exit 1; }
in_c() { docker exec "$cid" "$@"; }
sh_c() { docker exec "$cid" sh -euc "$1"; }
# journal ARGS... prints the messages journalctl selects. A journalctl that fails says so: a check that counts or looks for
# something absent must not take no output for none. Assign its output before reading it, so that set -e sees the failure.
journal() { in_c journalctl "$@" -o cat --no-pager || fail "journalctl $* failed"; }

case "${SMOKE_ARCH:-$(docker info --format '{{.Architecture}}')}" in
  aarch64 | arm64) arch=arm64 ;;
  x86_64 | amd64) arch=amd64 ;;
  *) fail "unsupported architecture" ;;
esac
platform=(--platform "linux/$arch")

# ---- release archive -------------------------------------------------------------------------------------------------
if [[ -z $archive ]]; then
  step "build: linux/$arch release archive (scripts/release-build.sh)"
  if [[ ! -f $root/web/dist/index.html ]]; then
    echo "web/dist missing: building without the embedded UI (run 'make web-build' first to include it)"
    export ALLOW_NO_UI=1
  fi
  SBOM=skip "$root/scripts/release-build.sh" -o "$work/dist" "linux/$arch" >/dev/null
  archive=$(find "$work/dist" -name "spaceman_*_linux_${arch}.tar.gz" -print -quit)
fi
[[ -f $archive ]] || fail "no archive at '$archive'"
[[ $(basename "$archive") == *"_linux_${arch}.tar.gz" ]] || fail "archive $(basename "$archive") is not for linux/$arch"
echo "archive: $(basename "$archive")"

# ---- image and container ---------------------------------------------------------------------------------------------
step "image: $base_image + systemd, dbus, git, curl"
mkdir -p "$work/image"
cat >"$work/image/Dockerfile" <<EOF
FROM $base_image
RUN apt-get update \\
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv dbus git curl ca-certificates \\
 && rm -rf /var/lib/apt/lists/*
STOPSIGNAL SIGRTMIN+3
EOF
docker build -q "${platform[@]}" -t "$tag" "$work/image" >/dev/null
built_image=true

apparmor=()
if [[ $(docker info --format '{{.SecurityOptions}}') == *apparmor* ]]; then apparmor=(--security-opt apparmor=unconfined); fi
cid=$(docker run -d "${platform[@]}" --cgroupns=private --cap-add SYS_ADMIN "${apparmor[@]}" --tmpfs /run --tmpfs /run/lock \
  --network none "$tag" sh -c 'mount -o remount,rw /sys/fs/cgroup && exec /sbin/init')
for _ in $(seq 1 60); do
  state=$(in_c systemctl is-system-running 2>/dev/null || true)
  [[ $state == running || $state == degraded ]] && break
  sleep 0.5
done
[[ $state == running ]] || fail "systemd is '$state' (want running): $(in_c systemctl --failed --no-legend 2>&1 || true)"
version=$(in_c systemctl --version)
echo "PID 1: $(in_c cat /proc/1/comm), ${version%%$'\n'*}, system state $state"
echo "os: $(in_c grep -oP "(?<=^PRETTY_NAME=\")[^\"]+" /etc/os-release), kernel $(in_c uname -r)"

docker cp "$archive" "$cid:/root/spaceman.tar.gz" >/dev/null
sh_c 'mkdir /root/release && tar -xzf /root/spaceman.tar.gz -C /root/release --strip-components=1'

step "archive layout"
units=(spaceman.service spaceman-agent.service spaceman-runner.service spaceman-agent.service.d/10-runner.conf)
for f in spaceman spaceman-agent "${units[@]/#/systemd/}" examples/spaceman.example.yaml \
  examples/agent.example.yaml LICENSE NOTICE THIRD_PARTY.md CHANGELOG.md; do
  in_c test -f "/root/release/$f" || fail "archive lacks $f"
done
in_c /root/release/spaceman version --json | tr -d '\n'
echo
for unit in "${units[@]}"; do
  diff -q <(in_c cat "/root/release/systemd/$unit") "$root/deploy/systemd/$unit" >/dev/null || fail "$unit differs from deploy/systemd"
done

# ---- central ---------------------------------------------------------------------------------------------------------
step "central: install as site/operators/install.md says"
sh_c '
cd /root/release
install -m 0755 -o root -g root spaceman /usr/local/bin/spaceman
useradd --system --home-dir /var/lib/spaceman --shell /usr/sbin/nologin spaceman
install -d -m 0700 -o spaceman -g spaceman /var/lib/spaceman
install -d -m 0755 /etc/spaceman
install -m 0640 -o root -g spaceman examples/spaceman.example.yaml /etc/spaceman/spaceman.yaml
spaceman keys init-kek --out /etc/spaceman/kek >/dev/null
chown spaceman:spaceman /etc/spaceman/kek
install -m 0644 systemd/spaceman.service /etc/systemd/system/
systemctl daemon-reload'
in_c systemd-analyze verify /etc/systemd/system/spaceman.service
echo "systemd-analyze verify spaceman.service: clean"
# The example configuration is used unchanged: its placeholder https public_url is valid in production mode, and the
# listeners (:8080, management 127.0.0.1:9090) are the guide's.
echo "kek: $(in_c stat -c '%a %U:%G' /etc/spaceman/kek), config: $(in_c stat -c '%a %U:%G' /etc/spaceman/spaceman.yaml)"
[[ $(in_c stat -c '%a %U:%G' /etc/spaceman/kek) == "400 spaceman:spaceman" ]] || fail "KEK mode/owner"
# The root token is printed once; it is checked for, never shown.
sh_c 'runuser -u spaceman -- spaceman -c /etc/spaceman/spaceman.yaml admin bootstrap 2>/dev/null | grep -q spaceman_rt_' \
  || fail "admin bootstrap did not issue a root token"
echo "admin bootstrap: root token issued (not shown)"

wait_ready() {
  for _ in $(seq 1 120); do
    if in_c curl -fsS -o /dev/null http://127.0.0.1:9090/readyz 2>/dev/null; then return 0; fi
    sleep 0.5
  done
  fail "/readyz did not answer: $(in_c systemctl status --no-pager spaceman 2>&1 | tail -n 5)"
}
check_central() {
  [[ $(in_c systemctl is-active spaceman) == active ]] || fail "spaceman is not active"
  wait_ready
  local pid user
  pid=$(in_c systemctl show -P MainPID spaceman)
  user=$(in_c stat -c %U "/proc/$pid")
  [[ $user == spaceman ]] || fail "main process runs as $user"
  local healthz readyz
  healthz=$(in_c curl -fsS http://127.0.0.1:9090/healthz) || fail "curl of /healthz failed"
  readyz=$(in_c curl -fsS http://127.0.0.1:9090/readyz) || fail "curl of /readyz failed"
  echo "active, pid $pid as $user; healthz ${healthz//$'\n'/}; readyz ${readyz//$'\n'/}"
}

step "central: systemctl enable --now spaceman"
in_c systemctl enable --now spaceman 2>&1 | sed 's/^/  /'
check_central
[[ $(in_c stat -c '%a %U' /var/lib/spaceman) == "700 spaceman" ]] || fail "data dir mode/owner"
info=$(in_c curl -fsS http://127.0.0.1:8080/api/v1/system/info)
[[ $info == *'"version"'* ]] || fail "system info: $info"
echo "api: /api/v1/system/info answered"
# Output is read whole before it is matched, here and below: under pipefail, a reader that stops at its first match (grep
# -q, head) can fail the pipeline through the sender's broken pipe, which fails a check, or passes a negated one.
# A build without the UI answers with central's own notice (internal/app/central.go).
page=$(in_c curl -fsS http://127.0.0.1:8080/) || fail "curl of / on the public port failed"
if grep -q '<div id="app"\|<div id="root"\|<script type="module"' <<<"$page"; then
  echo "ui: embedded UI served on the public port"
elif [[ ${ALLOW_NO_UI:-} == 1 && $page == *'web UI is not embedded in this build'* ]]; then
  echo "ui: not embedded in this build (ALLOW_NO_UI=1)"
else
  fail "the embedded UI is not served on the public port"
fi
log=$(journal -u spaceman)
[[ $log != *'until git is installed'* ]] || fail "central did not find git"

step "central: stop, start, restart"
in_c systemctl stop spaceman
[[ $(in_c systemctl is-active spaceman || true) == inactive ]] || fail "spaceman did not stop"
result=$(in_c systemctl show -P Result spaceman)
status=$(in_c systemctl show -P ExecMainStatus spaceman)
[[ $result == success ]] || fail "stop result '$result' (exit status $status)"
echo "stopped: Result=$result ExecMainStatus=$status"
in_c systemctl start spaceman
check_central
in_c systemctl restart spaceman
check_central
log=$(journal -u spaceman)
errors=$(grep -c '"log.level":"error"' <<<"$log" || true)
[[ $errors -eq 0 ]] || fail "$errors error-level journal lines: $(grep -m 3 '"log.level":"error"' <<<"$log")"
echo "journal: no error-level lines across 3 starts"

step "central: systemd-analyze security spaceman.service"
in_c systemd-analyze security --no-pager spaceman.service | tail -n 1

step "central: AssertPathExists refuses a start without the KEK"
in_c systemctl stop spaceman
in_c mv /etc/spaceman/kek /etc/spaceman/kek.moved
if in_c systemctl start spaceman 2>/dev/null; then fail "spaceman started without the KEK"; fi
[[ $(in_c systemctl show -P AssertResult spaceman) == no ]] || fail "assertion did not refuse the start"
echo "refused: AssertResult=no ($(in_c systemctl is-active spaceman || true))"
in_c mv /etc/spaceman/kek.moved /etc/spaceman/kek
in_c systemctl start spaceman
check_central

# ---- node agent ------------------------------------------------------------------------------------------------------
step "agent: install as site/operators/install.md says (no herdr-core, no harnesses)"
sh_c '
cd /root/release
install -m 0755 -o root -g root spaceman-agent /usr/local/bin/spaceman-agent
useradd --system --home-dir /var/lib/spaceman-agent --shell /bin/sh spaceman-agent
install -d -m 0700 -o spaceman-agent -g spaceman-agent /var/lib/spaceman-agent
install -d -m 0755 /etc/spaceman-agent
install -m 0640 -o root -g spaceman-agent examples/agent.example.yaml /etc/spaceman-agent/agent.yaml
install -m 0644 systemd/spaceman-agent.service /etc/systemd/system/
# The agent unit alone is the embedded layout; the split is checked below.
sed -i "s/^  mode: external/  mode: embedded/" /etc/spaceman-agent/agent.yaml
systemctl daemon-reload'
in_c systemd-analyze verify /etc/systemd/system/spaceman-agent.service
echo "systemd-analyze verify spaceman-agent.service: clean"
for bin in hc claude codex; do
  if in_c sh -c "command -v $bin" >/dev/null 2>&1; then fail "$bin is installed; this check needs a node without it"; fi
done
in_c runuser -u spaceman-agent -- spaceman-agent version --json | tr -d '\n'
echo

step "agent: the unit refuses to start before enrollment"
if in_c systemctl start spaceman-agent 2>/dev/null; then fail "spaceman-agent started without a node credential"; fi
[[ $(in_c systemctl show -P AssertResult spaceman-agent) == no ]] || fail "the credential assertion did not refuse"
sleep 6
restarts=$(in_c systemctl show -P NRestarts spaceman-agent)
[[ $restarts -eq 0 ]] || fail "assertion failure restarted $restarts times"
echo "refused: AssertResult=no, $(in_c systemctl is-active spaceman-agent || true), NRestarts=$restarts after 6 s"

step "agent: with a placeholder credential, run refuses without herdr-core"
# Not a credential: the agent stops at herdr-core before it sends it anywhere (the node has no network either).
sh_c 'umask 077; echo placeholder-not-a-credential > /var/lib/spaceman-agent/node.credential; chown spaceman-agent:spaceman-agent /var/lib/spaceman-agent/node.credential'
in_c systemctl start spaceman-agent || true
# The process's own lines only (_COMM), so the unit description, which names herdr-core, does not match.
refusal=""
for _ in $(seq 1 40); do
  log=$(in_c journalctl -u spaceman-agent _COMM=spaceman-agent -o cat --no-pager) || log=""
  refusal=$(grep -m 1 'herdr-core: ' <<<"$log" || true)
  [[ -n $refusal ]] && break
  sleep 0.25
done
[[ -n $refusal ]] || fail "no herdr-core refusal in the journal: $(in_c journalctl -u spaceman-agent -o cat --no-pager | tail -n 5)"
echo "refused: $refusal"
sleep 12
restarts=$(in_c systemctl show -P NRestarts spaceman-agent)
echo "Restart=on-failure: NRestarts=$restarts after 12 s (RestartSec=5s), ExecMainStatus=$(in_c systemctl show -P ExecMainStatus spaceman-agent)"
in_c systemctl stop spaceman-agent
echo "stopped by the operator: $(in_c systemctl is-active spaceman-agent || true)"

step "agent: systemd-analyze security spaceman-agent.service"
in_c systemd-analyze security --no-pager spaceman-agent.service | tail -n 1

# ---- the split: runner host and agent (ADR-0127) ---------------------------------------------------------------------
step "split: install spaceman-runner.service and the agent's drop-in, with a stand-in hc"
sh_c '
cd /root/release
install -m 0644 systemd/spaceman-runner.service /etc/systemd/system/
install -d -m 0755 /etc/systemd/system/spaceman-agent.service.d
install -m 0644 systemd/spaceman-agent.service.d/10-runner.conf /etc/systemd/system/spaceman-agent.service.d/
sed -i "s/^  mode: embedded/  mode: external/" /etc/spaceman-agent/agent.yaml
systemctl daemon-reload
systemctl reset-failed'
# "server start" leaves a detached process behind, as a half-started core would, and fails.
docker exec -i "$cid" sh -c 'cat >/usr/local/bin/hc && chmod 0755 /usr/local/bin/hc' <<'EOF'
#!/bin/sh
[ "$1 $2" = "server start" ] || exit 0
setsid sleep 86399 </dev/null >/dev/null 2>&1 &
echo $! >>/var/lib/spaceman-agent/stub-hc.pids
exit 1
EOF
in_c systemd-analyze verify /etc/systemd/system/spaceman-runner.service /etc/systemd/system/spaceman-agent.service
echo "systemd-analyze verify of both units: clean"

# running CMDLINE prints the PIDs whose command line is exactly CMDLINE (each argument followed by a space).
running() {
  # shellcheck disable=SC2016 # expanded in the container
  in_c sh -c 'for f in /proc/[0-9]*/cmdline; do
    [ "$(tr "\0" " " <"$f" 2>/dev/null)" = "$0" ] && { d=${f%/cmdline}; echo "${d#/proc/}"; }; done; true' "$1"
}
# no_process CMDLINE succeeds when nothing runs CMDLINE. A failing docker exec is not "nothing": it fails by name.
no_process() {
  local pids
  pids=$(running "$1") || fail "listing the processes '$1' failed"
  [[ -z $pids ]]
}
no_program() { no_process "sleep 4242 "; }
# wait_for SECONDS COMMAND...: until COMMAND succeeds.
wait_for() {
  local n=$(($1 * 4))
  shift
  for _ in $(seq 1 "$n"); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 0.25
  done
  return 1
}
runner_restarting() { [[ $(in_c systemctl show -P SubState spaceman-runner) == auto-restart ]]; }

step "split: a runner whose core fails to start leaves no process behind"
in_c systemctl start spaceman-runner || true
wait_for 30 runner_restarting || fail "the runner did not fail: $(in_c journalctl -u spaceman-runner -o cat --no-pager | tail -n 5)"
in_c test -s /var/lib/spaceman-agent/stub-hc.pids || fail "the stand-in core was never started"
no_process "sleep 86399 " || fail "the failed start left a process behind: $(running "sleep 86399 ")"
echo "failed, waiting to restart, nothing left"
in_c systemctl stop spaceman-runner

step "split: the agent unit installs its helper as root and waits for the runner"
in_c systemctl start spaceman-agent || true
agent_waits() {
  local log
  log=$(in_c journalctl -u spaceman-agent _COMM=spaceman-agent -o cat --no-pager) && grep -q 'waiting for the runner host' <<<"$log"
}
wait_for 30 agent_waits || fail "the agent does not wait: $(in_c journalctl -u spaceman-agent -o cat --no-pager | tail -n 8)"
got=$(sh_c 'stat -c "%a %U" /usr/local/lib/spaceman-agent/helpers/*/spaceman-agent')
[[ $got == "755 root" ]] || fail "helper entry is '$got'"
pid=$(in_c systemctl show -P MainPID spaceman-agent)
if [[ $pid != 0 ]]; then [[ $(in_c stat -c %U "/proc/$pid") == spaceman-agent ]] || fail "the agent does not run as its user"; fi
echo "helper entry $got; the agent waits"
in_c systemctl stop spaceman-agent spaceman-runner

step "split: a failing install-helper does not keep the agent down"
in_c chmod g+w /usr/local/lib/spaceman-agent/helpers
in_c systemctl reset-failed
in_c systemctl start spaceman-agent || true
# This start's lines only: the previous one logged the same.
this_start() { in_c journalctl _SYSTEMD_INVOCATION_ID="$(in_c systemctl show -P InvocationID spaceman-agent)" -o cat --no-pager; }
agent_waits_anyway() {
  local log
  log=$(this_start) && grep -q 'waiting for the runner host' <<<"$log"
}
wait_for 30 agent_waits_anyway || fail "the agent did not start: $(in_c journalctl -u spaceman-agent -o cat --no-pager | tail -n 8)"
log=$(this_start)
grep -q 'refusing to install' <<<"$log" || fail "install-helper did not fail"
echo "install-helper refused the group-writable folder; the agent started"
in_c systemctl stop spaceman-agent spaceman-runner
in_c chmod g-w /usr/local/lib/spaceman-agent/helpers
no_process "sleep 86399 " || fail "a process of the stand-in core is left"

[[ $(in_c systemctl is-active spaceman) == active ]] || fail "central stopped while the agent was tested"

if [[ -z ${SM_SMOKE_HC:-} ]]; then
  echo "SM_SMOKE_HC unset: not checking that runs survive the agent (needs a real herdr-core)"
  exit 0
fi

step "split, real herdr-core: a program in the runner"
in_c rm /usr/local/bin/hc
docker cp "$(readlink -f "$SM_SMOKE_HC")" "$cid:/usr/local/bin/herdr-core" >/dev/null
sh_c 'chown root:root /usr/local/bin/herdr-core && chmod 0755 /usr/local/bin/herdr-core && ln -s herdr-core /usr/local/bin/hc
systemctl reset-failed'
# The session, socket and state directories the runner host gives hc with the example configuration.
runner_hc() {
  in_c runuser -u spaceman-agent -- env HC_SESSION=spaceman HC_SOCKET=/run/spaceman-agent/hc.sock \
    XDG_STATE_HOME=/var/lib/spaceman-agent/hc/state XDG_CONFIG_HOME=/var/lib/spaceman-agent/hc/config \
    XDG_RUNTIME_DIR=/var/lib/spaceman-agent/hc/runtime hc "$@"
}
# hc_pids [serve|hold] prints the PIDs of the core, of the holders, or without an argument of every herdr-core process.
hc_pids() {
  # shellcheck disable=SC2016 # expanded in the container
  in_c sh -c 'for d in /proc/[0-9]*; do
    case $(cat "$d/comm" 2>/dev/null) in herdr-core | hc) ;; *) continue ;; esac
    [ -z "$0" ] || tr "\0" "\n" <"$d/cmdline" 2>/dev/null | grep -qx "$0" || continue
    echo "${d#/proc/}"
  done; true' "${1:-}"
}
# A cgroup that can't be read is not "outside the unit": it fails by name.
in_runner_unit() {
  local cgroup
  cgroup=$(in_c cat "/proc/$1/cgroup") || fail "reading the cgroup of process '$1' failed"
  [[ $cgroup == */spaceman-runner.service ]]
}
no_holder() {
  local pids
  pids=$(hc_pids hold) || fail "listing the holders failed"
  [[ -z $pids ]]
}
# runner_logged MESSAGE counts the runner host's own journal lines with MESSAGE.
runner_logged() {
  local log
  log=$(journal -u spaceman-runner _COMM=spaceman-agent) || return 1
  grep -c "$1" <<<"$log" || true
}
runner_said() { [[ $(runner_logged "$1") -gt $2 ]]; }
runner_tail() { in_c journalctl -u spaceman-runner -o cat --no-pager | tail -n 8; }

# No hc call before the runner says its core runs: a client call starts a core when there is none, outside the unit.
started=$(runner_logged 'herdr-core is running')
in_c systemctl start spaceman-agent
wait_for 30 runner_said 'herdr-core is running' "$started" || fail "the runner started no core: $(runner_tail)"
core=$(hc_pids serve)
[[ $core =~ ^[0-9]+$ ]] || fail "want one core process, got '$core'"
in_runner_unit "$core" || fail "the core is not in the runner's unit: $(in_c cat "/proc/$core/cgroup")"
runner_hc run --bg --name smoke --cwd /var/lib/spaceman-agent -- sleep 4242 >/dev/null
program=$(running "sleep 4242 ")
[[ $program =~ ^[0-9]+$ ]] || fail "want one smoke program, got '$program'"
in_runner_unit "$program" || fail "the program is not in the runner's unit: $(in_c cat "/proc/$program/cgroup")"
alive() { [[ $(running "sleep 4242 ") == "$program" ]]; }
echo "core $core and program $program run in spaceman-runner.service"

step "split: the program survives an agent restart, an agent stop and a core crash"
runner_pid=$(in_c systemctl show -P MainPID spaceman-runner)
in_c systemctl restart spaceman-agent
alive || fail "lost at an agent restart"
in_c systemctl stop spaceman-agent
alive || fail "lost when the agent stopped"
in_c test -S /run/spaceman-agent/hc.sock || fail "the sockets went away with the agent"
in_c systemctl start spaceman-agent
[[ $(in_c systemctl is-active spaceman-agent) == active ]] || fail "the agent did not come back"
[[ $(hc_pids serve) == "$core" ]] || fail "the core changed with the agent: '$(hc_pids serve)', was $core"
back=$(runner_logged 'herdr-core is back')
# The shell's kill: the image has no kill program (that is procps).
# shellcheck disable=SC2016 # expanded in the container
in_c sh -c 'kill -9 "$1"' _ "$core"
# No hc call until the runner is shown to have brought the core back: a client call would start one itself. So does the
# program's holder, after about 3 s (docs/contracts/herdr-core.md S-12), but its core stays its child, while the
# runner's "hc server start" leaves one that is not.
wait_for 30 runner_said 'herdr-core is back' "$back" ||
  fail "the runner did not bring the core back (core processes now: '$(hc_pids serve | tr '\n' ' ')'): $(runner_tail)"
new_core=$(hc_pids serve)
[[ $new_core =~ ^[0-9]+$ && $new_core != "$core" ]] || fail "want one new core process, got '$new_core' (was $core)"
in_runner_unit "$new_core" || fail "the new core is not in the runner's unit: $(in_c cat "/proc/$new_core/cgroup")"
parent=$(in_c sed -n 's/^PPid:[[:space:]]*//p' "/proc/$new_core/status")
holders=$(hc_pids hold)
[[ -n $holders ]] || fail "no holder"
if grep -qx "$parent" <<<"$holders"; then fail "the holder started the new core (parent $parent), not the runner"; fi
[[ $(in_c systemctl show -P MainPID spaceman-runner) == "$runner_pid" ]] || fail "the runner host restarted"
alive || fail "lost when the core crashed"
listed=$(runner_hc ls)
[[ $listed == *'"name":"smoke","state":"live"'* ]] || fail "the new core does not list the program as live: $listed"
echo "core $core killed; the runner (PID $runner_pid, not restarted) brought back core $new_core (parent $parent)"
echo "same program, PID $program"

step "split: a core restarted by hand runs outside the unit, and the runner warns"
outside='herdr-core runs outside'
n=$(runner_logged "$outside")
[[ $n == 0 ]] || fail "warned about a core of the runner's own: $(runner_tail)"
runner_hc server restart >/dev/null
wait_for 30 runner_said "$outside" 0 || fail "no warning after hc server restart: $(runner_tail)"
hand_core=$(hc_pids serve)
[[ $hand_core =~ ^[0-9]+$ && $hand_core != "$new_core" ]] || fail "want one new core process, got '$hand_core' (was $new_core)"
if in_runner_unit "$hand_core"; then fail "the core restarted by hand is in the runner's unit"; fi
alive || fail "lost when the core was restarted by hand"
echo "core $hand_core is in $(in_c cat "/proc/$hand_core/cgroup"), and the runner warned"

step "split: a holder the outside core started is reported after the runner's core is back"
holder_outside='holder that starts new runs is outside'
# The core of the same version kept the holder that was there, in the unit.
n=$(runner_logged "$holder_outside")
[[ $n == 0 ]] || fail "warned about the runner's own holder: $(runner_tail)"
# Without a holder, the next program makes the outside core start one. This ends the first program with its holder.
for holder in $(hc_pids hold); do
  # shellcheck disable=SC2016 # expanded in the container
  in_c sh -c 'kill -9 "$1"' _ "$holder"
done
wait_for 30 no_holder || fail "the holder is still there: $(hc_pids hold)"
runner_hc run --bg --name smoke2 --cwd /var/lib/spaceman-agent -- sleep 4242 >/dev/null
holder=$(hc_pids hold)
[[ $holder =~ ^[0-9]+$ ]] || fail "want one new holder, got '$holder'"
if in_runner_unit "$holder"; then fail "the holder of the outside core is in the runner's unit"; fi
back=$(runner_logged 'herdr-core is back')
# shellcheck disable=SC2016 # expanded in the container
in_c sh -c 'kill -9 "$1"' _ "$hand_core"
wait_for 30 runner_said 'herdr-core is back' "$back" || fail "the runner did not bring the core back: $(runner_tail)"
own_core=$(hc_pids serve)
[[ $own_core =~ ^[0-9]+$ ]] || fail "want one core process, got '$own_core'"
in_runner_unit "$own_core" || fail "the core is not in the runner's unit: $(in_c cat "/proc/$own_core/cgroup")"
wait_for 30 runner_said "$holder_outside" 0 || fail "no warning about the outside holder: $(runner_tail)"
echo "core $own_core is in the unit, holder $holder is not, and the runner warned"

step "split: without programs, as after a drain, stopping the runner and starting it later replaces the outside holder"
# A unit stop does not end what an outside holder runs: end its program first.
program=$(running "sleep 4242 ")
# shellcheck disable=SC2016 # expanded in the container
in_c sh -c 'kill "$1"' _ "$program"
wait_for 30 no_program || fail "the program is still there: $(running "sleep 4242 ")"
starts=$(runner_logged 'herdr-core is running')
# An idle holder exits a few seconds after its core is gone, so a restart, which brings a core back at once, keeps it.
in_c systemctl stop spaceman-runner
sleep 10
no_holder || fail "the idle outside holder is still there 10 s after the stop: $(hc_pids hold)"
in_c systemctl start spaceman-agent
wait_for 30 runner_said 'herdr-core is running' "$starts" || fail "the runner started no core: $(runner_tail)"
runner_hc run --bg --name smoke3 --cwd /var/lib/spaceman-agent -- sleep 4242 >/dev/null
holder=$(hc_pids hold)
[[ $holder =~ ^[0-9]+$ ]] || fail "want one new holder, got '$holder'"
in_runner_unit "$holder" || fail "the new holder is not in the runner's unit: $(in_c cat "/proc/$holder/cgroup")"
echo "new holder $holder is in the unit"

step "split: a restart of the runner replaces a core started by hand and its holder"
warned=$(runner_logged "$outside")
runner_hc server restart >/dev/null
wait_for 30 runner_said "$outside" "$warned" || fail "no warning after hc server restart: $(runner_tail)"
hand_core=$(hc_pids serve)
[[ $hand_core =~ ^[0-9]+$ ]] || fail "want one core process, got '$hand_core'"
if in_runner_unit "$hand_core"; then fail "the core restarted by hand is in the runner's unit"; fi
# A holder of that core's own, so that it is outside too. This ends the program of the holder that was there.
# shellcheck disable=SC2016 # expanded in the container
in_c sh -c 'kill -9 "$1"' _ "$holder"
wait_for 30 no_holder || fail "the holder is still there: $(hc_pids hold)"
wait_for 30 no_program || fail "the program outlived its holder: $(running "sleep 4242 ")"
runner_hc run --bg --name smoke4 --cwd /var/lib/spaceman-agent -- sleep 4242 >/dev/null
holder=$(hc_pids hold)
[[ $holder =~ ^[0-9]+$ ]] || fail "want one new holder, got '$holder'"
if in_runner_unit "$holder"; then fail "the holder of the outside core is in the runner's unit"; fi
program=$(running "sleep 4242 ")
[[ $program =~ ^[0-9]+$ ]] || fail "want one smoke program, got '$program'"
starts=$(runner_logged 'herdr-core is running')
in_c systemctl restart spaceman-runner
wait_for 30 runner_said 'herdr-core is running' "$starts" || fail "the runner started no core: $(runner_tail)"
left=$(hc_pids)
if grep -qx "$hand_core\|$holder" <<<"$left"; then
  fail "the restart left the outside core $hand_core or its holder $holder: $(tr '\n' ' ' <<<"$left")"
fi
no_program || fail "the program of the outside holder is still there: $(running "sleep 4242 ")"
own_core=$(hc_pids serve)
[[ $own_core =~ ^[0-9]+$ ]] || fail "want one core process, got '$own_core'"
in_runner_unit "$own_core" || fail "the new core is not in the runner's unit: $(in_c cat "/proc/$own_core/cgroup")"
runner_hc run --bg --name smoke5 --cwd /var/lib/spaceman-agent -- sleep 4242 >/dev/null
holder=$(hc_pids hold)
[[ $holder =~ ^[0-9]+$ ]] || fail "want one new holder, got '$holder'"
in_runner_unit "$holder" || fail "the new holder is not in the runner's unit: $(in_c cat "/proc/$holder/cgroup")"
echo "outside core $hand_core and its holder are gone; core $own_core and holder $holder are in the unit"

step "split: stopping the runner ends the program, the agent, the core and its holder"
in_c systemctl stop spaceman-runner
no_program || fail "the program outlived the runner"
left=$(hc_pids)
[[ -z $left ]] || fail "herdr-core processes left after the stop: $(tr '\n' ' ' <<<"$left")"
[[ $(in_c systemctl is-active spaceman-agent || true) == inactive ]] || fail "the agent is still active"
echo "gone; no herdr-core process; agent inactive"
mode="with a real herdr-core"
