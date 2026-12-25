# Design note: restart or upgrade the node agent without ending its runs (ADR-0127)

- **Status:** accepted, 2026-12-22 (ADR-0127), with the operator's answers to §11: Q1, Q2, Q3 and Q5 yes as proposed; Q4 still open. Nothing here is implemented yet.
- **Base:** `next/v0.1.30` at da05f357. **[code]** facts were read there. **[spike]** facts were measured on 2026-12-22
  (§1.4). **[docs]** facts come from the systemd manual pages and were not run.
- **Request (operator, 2026-12-22):** restart or update the node agent without closing the running agents and without
  waiting for a quiet period. Where a change really needs a run to restart, that should be possible too, deliberately.
- **Trigger:** a node agent was restarted for an upgrade and a capacity change, and every run on the node ended.

## 0. Summary

1. **Cause:** the agent starts herdr-core, so herdr-core and every run live in the agent's cgroup or container. Stopping
   the agent's unit or container ends them all.
2. **Fix:** a small, rarely changed **runner host** owns herdr-core and the runs, in its own systemd unit or container.
   The agent becomes a client that can be restarted, upgraded or recreated at any time.
3. **Moving processes is not enough.** An adopted run is broken today: the agent keeps run tokens in memory only, so after
   a restart every SpaceMan tool call of an adopted run is refused as `unauthenticated run` (§1.3). This has to be fixed
   first, and it affects every deployment.
4. **The lease guard keeps working unchanged**, because it runs under the runner host. An agent that stays away still loses
   its runs, about 3 minutes after the last lease renewal with the default settings.
5. **Deliberate restarts** use the park-and-resume path that account switches already use: one run, or all runs of a node.

## 1. Why runs die today

### 1.1 Who owns the processes

The agent runs `hc server start` when no core answers on its socket (`hc.EnsureCore`). The core detaches, starts a holder,
and the holder is the parent of every program [spike]:

```text
agent unit or container
├─ spaceman-agent run
└─ herdr-core serve          (the core; detached from the agent)
   └─ herdr-core hold        (one holder; owns the pseudo terminals)
      ├─ spaceman-agent lease-guard      (one per space with live runs)
      └─ claude / codex                  (one per run, a child of its space's guard in herdr-core's terms)
         └─ spaceman-agent mcp-bridge
```

Detaching changes the session and the parent, not the cgroup, the container or the mount namespace.

### 1.2 By deployment

| Deployment | What a restart of the agent does | Result |
|---|---|---|
| systemd, shipped unit (`KillMode=control-group`) | systemd signals every process in the unit's cgroup [docs] | every run ends |
| One container (`tini` + agent) | the container's PID namespace ends | every run ends as `stopped_by_restart` [spike] |
| Plain process (development, `test/real`) | only the agent ends | runs live on and are adopted (`TestRealNodeEndToEnd`) |

After a loss, ADR-0098 resumes task workers as new runs. That limits the damage but costs the turn in progress, every
background process and an uncached first request, and it covers neither runs without a task nor tasks in review.

### 1.3 What else breaks when the processes do survive [code]

| # | Gap | Effect after an agent restart |
|---|---|---|
| G1 | `Agent.runTokens` is memory only; only a launch fills it (`rememberRunToken`) | every bridge call of an adopted run is refused: SpaceMan tools, the StopFailure hook and the status line |
| G2 | The journal's `leases` table stores neither the disconnect policy nor the grace | until central grants again, the agent uses grace 0 and policy `interrupt`: if central is away too, it stops runs when the lease expires instead of after the grace, and a `kill` policy is not honored |
| G3 | `hc.Client` is one connection and never redials | a restart of the core leaves a live agent without a runner until the agent is restarted too |
| G4 | The bridge dials once per call and fails at once | tool calls made while the agent is down return an error to the model |
| G5 | `reconcileRunner` walks journal rows only | a live terminal with a run label but no journal row (a journal restored from a snapshot) is neither adopted nor stopped |
| G6 | `EnsureCore` starts a core whenever none answers | with a separate runner host, an agent that starts first would quietly own the runs again |

G1 was confirmed with a throwaway Go test: one journal, one live run, two `Agent` values in turn. The first answers `whoami`,
the second answers `unauthenticated run`. G2 to G6 were read in the code, not run.

Known and accepted: the recording has a marked gap, an open terminal takeover ends, and a launch still in progress when
the 30 s shutdown drain ends is reported failed.

### 1.4 Spike results

hc 0.1.17 on Linux, isolated cores and throwaway containers, with `sleep` as the program. The agent binary was real but had
no central and no journaled runs, so this shows process survival, not adoption of a run. Recorded as S-9 in
`docs/contracts/herdr-core.md`.

| Case | Result |
|---|---|
| `hc server restart` | programs keep running: same PID, address, `created_ms` and core ID, parent kept |
| Core killed with SIGKILL, or stopped with SIGTERM, then `hc server start` | same: everything is adopted |
| Core dead, then the parent program killed | the child was gone within 3 s, before a new core was started |
| Holder killed | its programs end, `holder_lost` |
| One container, `docker restart` | the program ends, `stopped_by_restart` |
| Runner container + agent container: agent restarted, then removed and created again | the program keeps running, same PID; the new agent connects to the same core |
| Same, agent removed for good, lease file left to expire | the guard exits with code 3 and the program is `killed` |

**Not tested:** systemd (the Docker daemon available here gives containers a read-only cgroup tree), two different
herdr-core versions, and a real harness.

## 2. Options

| Option | Runs survive | For | Against | Verdict |
|---|---|---|---|---|
| **A. Runner host**: herdr-core in its own unit or container | agent restart, crash, upgrade, recreate | the same model for systemd and containers; each unit still owns its whole cgroup, so "stop" stays exact; the guard is untouched | two units to deploy; helpers and versions need rules (§4) | **chosen** |
| **B. `KillMode=process`** + `RuntimeDirectoryPreserve` | agent restart under systemd | two lines | systemd advises against it; `systemctl stop` leaves unowned runs; `PrivateTmp` files are removed when the unit stops, under the live runs [docs]; nothing for containers | rejected |
| **C. Agent re-executes itself** | binary change only | no unit change | a unit restart or container recreate still kills everything; the running binary no longer matches the image | rejected; a config reload could use it later |
| **D. systemd FD store or socket activation** | nothing by itself | keeps sockets open | keeps file descriptors, not processes; the holder already owns the terminals; systemd only | rejected; §3.4 covers the socket gap |
| **E. One scope or container per run** | agent restart | per-run limits | needs manager or Docker rights for the agent, a large increase in privilege | rejected here |
| **F. Resume better after a loss** | nothing | no deployment change | loses the turn and background work every time | kept as the fallback (ADR-0098) |

## 3. Design

### 3.1 The runner host

A new subcommand, `spaceman-agent runner-host`, is the main process of the runner unit or container. It:

- writes the core's configuration, starts the core, and starts it again if it dies (the holder and the runs survive that);
- holds a lock file next to the core's state, so two hosts, or a host and an old-style agent, never run cores on one state
  directory;
- on SIGTERM asks the core to stop with its programs, then exits; the cgroup or container ends whatever is left;
- opens no network connection, reads no credential and knows nothing about spaces.

It has to be the supervisor rather than herdr-core itself: if the core were the unit's main process, a core crash would end
the unit and with it the holder. It stays small because its death ends every run.

### 3.2 The agent

- `runner.mode: embedded | external`. `embedded` is today's behavior and stays the default for existing configurations.
- With `external` the agent only dials. It never starts a core, and it waits and retries while the runner host is away.
- The hc client reconnects by itself (G3). After a reconnect it checks the core ID, reconciles and re-attaches the recorders.
- The hello reports the runner mode, so central and the UI can say whether a restart of this node's agent is safe.

### 3.3 Adoption that works (all deployments)

- **G1:** journal the SHA-256 of the run token with the run, and load the hashes of live runs at start. The token is
  random and high-entropy and is never stored itself. The hash is cleared when the run ends.
- **G2:** journal the disconnect policy and the grace with the lease.
- **G5:** a live run terminal without a journal row is stopped and reported. It cannot be authenticated or fenced, so
  stopping it is the safe choice, and central may resume it.

### 3.4 Tool calls during a restart

The bridge retries **connecting** for up to 60 s. Nothing was sent yet, so that is safe. A call that was sent and lost its
connection is not repeated: it returns today's "may or may not have taken effect" wording. Hooks and the status line do
not wait, because the harness must not be held up.

### 3.5 Disconnect enforcement

| Situation | What ends the runs | When (defaults: lease 45 s, grace 2 min) |
|---|---|---|
| Central away, agent up | the agent, by the space's policy | 165 s after the last renewal |
| Agent down or crashed | the lease guard, under the runner host | 175 s after the last renewal |
| Agent back within that time | nothing; the lease is renewed | |
| Core down, holder up | the guard still exits, and its children end with it [spike] | 175 s |
| Runner host stopped | everything ends at once | now |

The renewal is up to 10 s old when the agent stops, so **a restart has about 165 s**. The agent's own shutdown can take up
to about 50 s of that. Images and binaries must therefore be fetched before the old agent stops. The bound is not
extended for planned restarts: a longer outage should end the runs.

### 3.6 Stopping everything on purpose

| Intent | How |
|---|---|
| Stop the agent only | stop the agent unit or container; runs end within the bound above if it stays down |
| Stop everything on the node now | stop the **runner** unit or container; with `Requires=` the agent stops too |
| Stop from central | node drain with mode `stop` (§5.3); disabling the node still works, within the bound |
| Emergency for one space | pause the space with `emergency`, as today |

**This changes what "stop the agent" means**, so the ADR is a security-relevant change: today it ends all runs at once,
afterwards it takes up to 175 s unless the runner is stopped.

## 4. Version skew

| Pair | Rule |
|---|---|
| New agent, old run's **journal row** | migrations stay forward-only and keep live rows valid. An older agent refuses a newer journal, as today |
| New agent, old run's **terminals** | terminal names, the `spaceman.*` labels, the lease file and the run directory's files become a written adoption contract: additive changes only |
| Old run's **helpers**, new agent | a run keeps the helper binary it was launched with (below). Bridge requests and responses are additive only |
| Agent and **core** | the `hello` generation is checked, as today. A mismatch makes the preflight fail before anything is stopped |
| Agent and **central** | negotiated protocol minor, as today. The upgrade order stays: central first |

**Helpers.** Runs call back into `spaceman-agent`: `launch`, `lease-guard`, `mcp-bridge`, `hook`, `statusline`. Hooks and the
status line are executed again and again through a path fixed at launch. In a runner container that path must exist, and it
must not be an older binary that lacks a flag the new agent just wrote. So helpers live in a **versioned, root-owned
directory** (`<helpers>/<version>-<digest>/spaceman-agent`) that the runner sees read-only. The agent launches with the entry
whose digest matches its own binary and refuses to launch when there is none, or when it could write to it itself. Under
systemd this is a versioned install directory; for containers a one-shot `install-helper` step fills a shared volume.
Putting the helpers in the agent's own data directory was rejected: any run could replace the binary that handles other
spaces' secrets.

**Rollback.** An older agent cannot open a migrated journal. The store already keeps pre-migration snapshots; restoring one
loses the rows of runs launched since, and G5's rule then stops those terminals. A release with a journal migration says so
in its notes.

**Preflight.** `spaceman-agent check`, run with the new binary before the old agent stops, verifies the configuration, the
core's generation, that the journal can be migrated, the helper entry and the runner mode. A failed check costs nothing.

**When herdr-core itself must upgrade.** A core restart keeps programs (same version, [spike]), and herdr-core documents the
same for updates. The old holder keeps serving old programs. **Across two versions this is unverified.** Until task T8 has
shown it, a herdr-core upgrade is treated as a runner host restart: drain, or park and resume. **T8 (S-12) observed one pair, 0.1.17 to 0.1.23, in which a core swap ended no program; the rule stays until more pairs and a real harness are run.** Afterwards it becomes a core
restart with no run ended. A new protocol generation always needs a drain.

## 5. Restart runs only when needed

### 5.1 What each change needs

| Change | Agent restart | Run restart |
|---|---|---|
| Agent version; `capacity`, logging, intervals | yes | **no** |
| Agent settings read at launch: harness channel, `env_passthrough` | yes | only runs that should pick it up |
| Harness version, model, settings, role prompt, skills, MCP servers, account credential | no | only the runs concerned |
| herdr-core binary | no (after T2) | no once T8 has verified it; until then all runs of the node |
| Runner image, toolchains, the runner's environment, sandbox options or mounts | no | **all runs of the node** |
| Host reboot, or a Docker daemon restart without live-restore | yes | all runs of the node |

Runs inherit their environment from the runner host, not from the agent. `PATH`, proxy settings and similar therefore move
to the runner's unit or container.

### 5.2 One run

- **Operation:** `POST /spaces/{space}/runs/{run}/restart` with `when: idle | now` and a reason; permission `run:control`, audited.
  Also in the CLI and the run page. An agent tool for control within its own space only if Q4 is answered yes.
- **Mechanism:** the parking that ADR-0090 built. The run is armed, stopped at its next idle point (after at most
  10 minutes, then interrupted), and resumed as a new run of the same instance, session, worktree and task, through every
  launch check. The limit wait gets a new cause, `planned_restart`, which counts neither toward ADR-0098's cap nor toward the
  account switch budget.
- **Finished task:** a run whose task is done, failed or cancelled has nothing for a new run to continue. The request is
  refused; an armed restart whose task finishes meanwhile is settled as `task_moved` when it would park. The live run is
  left running, not stopped: a restart was asked for, not a stop, and worker auto-stop (ADR-0120) already stops finished
  workers. Its wait is deleted then, as by a cancel, because a run has one wait and may still need it for a usage limit; a
  run that ended by itself keeps the wait, cancelled.
- **Without a session to resume** (its program never got to its prompt; before 2026-12-25: no finished turn) it starts again with its original prompt, as ADR-0079 does. Dreams and
  knowledge-base sessions are refused; they are short, so let them end.
- **Restart needed:** central compares what a live run was launched with to what a launch would use now, and shows a
  `restart_needed` list of fixed reasons (`harness_version`, `model`, `settings`, `prompt`, `skills`, `mcp`, `account`). It only informs.
  SpaceMan never restarts a run for it by itself.

### 5.3 All runs of a node

`POST /nodes/{node}/drain` (`node:write` with step-up, audited) refuses new launches on the node and then:

| Mode | Live runs |
|---|---|
| `wait` | continue until they end |
| `park` | are parked at idle, or at the deadline, and resume when the drain is lifted |
| `stop` | are stopped and not resumed |

The node page shows how many runs are left, and "safe to restart the runner" at zero. Lifting the drain resumes parked runs
in batches within the usual limits.

## 6. What the deployment must change

**systemd**

- Add `spaceman-runner.service`: today's agent sandbox, user, environment and limits, `KillMode=control-group`,
  `ExecStart=… runner-host`. It owns the runtime directory with the sockets.
- `spaceman-agent.service`: `Requires=` and `After=` the runner, `JoinsNamespaceOf=` the runner (shared `/tmp`), no
  `RuntimeDirectory=` of its own, write access to the runtime directory. The runner must not refer to the agent in a way that
  passes a restart on.
- Install binaries into a root-owned versioned directory with a stable link.

**Containers**

- Two services from the operator's runtime image: `runner` (`tini` + `runner-host`) and `agent`. Both mount the data volume and one
  shared socket directory **at the same paths** and use the same UID. A per-container tmpfs for the sockets does not work.
- **Separate image variables for the two services.** If both use one tag, an agent upgrade recreates the runner and ends
  every run.
- A one-shot service that installs the helper into a shared volume; the runner and the agent mount it read-only.
- Move devices, `PATH`, resource limits and Docker access for builds to the runner. Give both services a stop grace period of
  at least 60 s.
- Optional hardening the split makes possible: mount the node credential into the agent container only.

**Procedure for an agent upgrade:** fetch the image or binary, install the helper, run `spaceman-agent check`, restart the agent
only, then check that the node is connected and its run count is unchanged.

## 7. Migration and rollout

1. **Release 1: T1 to T3.** Useful in every deployment, no deployment change.
2. **Release 2: T4 to T7.** The runner host, new units and the container example. `embedded` stays the default for existing configurations (Q1); new installations get the split, which the install guide documents (T6).
3. **Cutover, once per node.** Running processes cannot move into another cgroup or container, so **this step ends the node's
   runs one last time**. Pause the spaces with `hold`, let runs finish or accept ADR-0098's resume, stop the old unit, switch
   to `external`, start the runner, then the agent. Start with a node that has little work.
4. **Release 3: T9 to T11.** Planned restarts and drain. Later runner upgrades use `park`.
5. **Going back:** drain, stop both, set `embedded`, start the old unit. The data directory is the same.

## 8. Tests

| Test | Level |
|---|---|
| A fake harness calls a SpaceMan tool, the agent restarts, it calls again: same PID, same terminal, both calls succeed. **The second call fails today** | `test/real`, extends `TestRealNodeEndToEnd` |
| 20 agent restarts in a loop, by SIGTERM and SIGKILL, while runs work and call tools: no run lost, none started twice | `test/real` |
| Central and the agent restart together with policy `kill` and a non-zero grace | `internal/app`, `test/real` |
| The core restarts and is killed under a live agent: reconnect, reconcile, recorder re-attached | `internal/runner/hc`, `test/real` |
| The agent stays away: the guard ends the runs under an external runner | `test/real` |
| A run launched by the **previous release's** binary is adopted by the current one; hooks, tools and stop work | `test/real`, needs the last tag's build |
| A golden data directory of the previous release opens and adopts, with a fake runner | `internal/agent`, every check |
| Unit restart keeps a program, runner stop ends all, a core crash keeps all | `scripts/systemd-smoke.sh` |
| Agent container restart and recreate keep a program | a new container smoke test |
| `external` never starts a core; the lock refuses a second host | `internal/runner/hc` |
| Restart a run at idle and now, without a session, twice at once; drain in each mode | `internal/fleet` |

herdr-core is not redistributed by this project, so the tests with a real core run where an operator installed it, not in
public CI. The systemd test needs a host whose Docker gives containers a writable cgroup tree.

## 9. Risks

| Risk | Mitigation |
|---|---|
| The runner host dies and takes every run along | it is minimal and never restarted by an agent upgrade; ADR-0098 stays as the fallback |
| An operator upgrades both services out of habit | separate image variables, `check`, a warning in the guide, the node page |
| "Stop the agent" no longer stops runs at once | documented; the runner unit is the stop switch; the guard bounds the rest |
| Old runs meet a much newer agent | the adoption contract, the previous-release test, pinned helpers |
| The runner is never updated, so its toolchain and herdr-core age | the node page shows its version and age; drain with `park` makes updating cheap |
| Persisted token hashes | hashes of random tokens in a 0600 database that the node's user already controls; cleared at the run's end |
| A restart takes longer than about 165 s | fetch and check first; otherwise the runs end safely and are resumed |

## 10. Tasks

| Task | Content | Depends on | Tier |
|---|---|---|---|
| **T1** | G1 and G2: journal token hashes, disconnect policy and grace; the fake-harness restart test with tool calls | – | hard (authentication, enforcement) |
| **T2** | G3: a reconnecting hc client; recorders, monitor and takeovers across a core restart | – | hard |
| **T3** | G4: the bridge waits for the agent's socket; wording for calls lost in flight | – | medium |
| **T4** | `runner-host`, `runner.mode`, the host lock, runner mode in the hello, `spaceman-agent check` | T2 | hard |
| **T5** | Versioned helpers: `install-helper`, digest and ownership check, additive-only helper contract | T4 | medium |
| **T6** | Units, container example, both smoke tests, install and upgrade guides | T4, T5 | medium |
| **T7** | G5 orphans; the written adoption contract; golden data directory and previous-release tests | T1 | hard |
| **T8** | Spike: herdr-core upgrade across two real versions, and record it in the contract | – | light |
| **T9** | Restart one run: operation, `planned_restart` cause, CLI, UI action; agent tool only if Q4 is answered yes | – | hard |
| **T10** | Node drain with `wait`, `park` and `stop`; launch admission; node page | T9 | hard |
| **T11** | `restart_needed` on runs, API and UI | T9 | medium |
| **T12** | Deployment cutover per node (§6, §7), done by whoever runs the nodes; record real evidence | T6 | medium |

T1 to T3 and T8 can start at once and in parallel. **T1 first**: without it, keeping processes alive leaves agents that cannot
reach SpaceMan.

## 11. Questions for the operator

| # | Question | Proposed | Operator answer (2026-12-22) |
|---|---|---|---|
| Q1 | Make the split the documented default for new installations, with `embedded` kept for existing ones? | yes | **Yes**, as proposed |
| Q2 | Is it acceptable that stopping only the agent leaves runs alive for up to about 3 minutes? | yes; stop the runner to stop everything | **Yes**, as proposed |
| Q3 | Should `restart_needed` only inform, never restart by itself? | inform only | **Yes**, as proposed: inform only |
| Q4 | May a control agent restart runs in its own space? Draining a node stays with people | yes | **Open.** Not decided; until it is, no control agent gets this right under ADR-0127 |
| Q5 | A planned restart waits up to 10 minutes for idle, then interrupts? | yes, as account switches do | **Yes**, as proposed |

Q4 is the only open question. The answers to Q1, Q2, Q3 and Q5 are the proposals as written, so the design, tasks T1–T12 and the rejected options stand. Q1 changes the rollout note in §7 only. The control agent tool in §5.2 and T9 is conditional on Q4 and stays out until Q4 is answered yes.
