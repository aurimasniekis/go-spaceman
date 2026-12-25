# Troubleshooting

The messages quoted here are the ones SpaceMan prints. Central and the agent log to stderr (the journal under systemd:
`journalctl -u spaceman`, `journalctl -u spaceman-agent`); logs never contain credentials, prompts or terminal output.

```mermaid
flowchart TD
  S["Something is wrong"] --> A{"Does central start?"}
  A -->|"no"| C["Configuration, KEK or data directory: read the startup error"]
  A -->|"yes"| R{"Is /readyz 200?"}
  R -->|"no (503)"| D["Database or disk: read the readiness code"]
  R -->|"yes"| N{"Is the node connected?"}
  N -->|"no"| E["Enrollment, credential, TLS, herdr-core: read the agent log"]
  N -->|"yes"| U["Runs, leases, recordings or sign-in: see below"]
```

## Central does not start

| Message | Cause and fix |
|---|---|
| `invalid configuration:` followed by a list | Every problem in the file and the environment, at once. Each line names the key; the [configuration reference](/reference/configuration) gives the allowed values. Common ones: `public_url must use https in production`, `auth.require_totp may only be disabled in development mode`, `nodes.lease_ttl must be at least 3× nodes.heartbeat_interval…`, `http.management_listen must differ from http.listen`. |
| `unknown environment override(s): SPACEMAN_…` | A `SPACEMAN_` variable that is not a configuration key (often a typo). The command-line client's, enrollment's and the Terraform provider's variables are ignored. |
| `master key (KEK) not available: … does not exist (generate one with spaceman keys init-kek …)` | `kek.file` is missing. On a new installation run `spaceman keys init-kek --out /etc/spaceman/kek`. On an existing one, put back the KEK copy you keep offline ([key recovery](./backup#key-recovery)): a new KEK cannot open existing data. |
| `invalid KEK file: … has mode 0640; it must not be accessible by group or others (chmod 0400)` | Fix the mode. |
| `invalid KEK file: … is owned by uid N, not the spaceman user or root` | The KEK belongs to another user. `chown spaceman:spaceman`, and run offline commands as that user (`sudo -u spaceman spaceman …`). |
| `keys are wrapped by KEK X but the configured KEK is Y`, `canary unreadable` | The KEK does not belong to this data directory. Configure the right one; never generate a replacement. |
| `another spaceman process owns this data directory` | Central is already running, or an offline command (`admin`, `keys`, `backup restore`) is run while it is. Stop the service first. |
| `data directory … is on a nfs filesystem; a writable SQLite database requires local storage` | Move `data_dir` to a local disk. `SPACEMAN_ALLOW_NETWORK_FS=1` overrides this in development mode only. |
| `database schema is newer than this binary` | An older binary on a newer database. Run the newer version, or restore a backup ([rollback](./upgrade#rollback)). Do not work around it. |
| `database is missing migrations lower than its schema version: … never applied NNNN (…)` | This build has a migration numbered below one the database already ran, so it was never applied. Migrations run in number order only. Restore a backup or pre-migration snapshot taken below the lowest missing version and start again, or run a build with that migration renumbered. Never insert the version row by hand. |
| `migration failed (… pre-migration snapshot in …)` | The database stays at the last good version. See [upgrade and rollback](./upgrade). |
| `… restore from the latest verified backup` | The database is corrupt. [Restore](./backup#restore) a verified backup. |
| `artifacts.s3.access_key_file: …` or `artifacts.s3: endpoint must use https` | The S3 artifact store's settings are wrong or a key file is unreadable by the service user ([Artifact storage](./storage#s3-compatible-storage)). The error never shows a key. |
| Warning `attachment content is on the local disk while artifacts.backend is s3` | Attachments were restored or written before the switch to S3 and are not served. Stop central and run `spaceman artifacts migrate --to s3` ([moving artifacts](./storage#moving-artifacts-between-the-disk-and-s3)). |
| Warning `recording not archived to the artifact store` or `transcript kept on the local disk` | The bucket refused an upload. The artifact stays on the local disk, is served from there and is uploaded at the next start. Check the bucket and its credentials. |

A warning `role memory cannot be stored centrally until git is installed` does not stop central, but role memory is not
preserved and backups leave it out until `git` is installed.

Under systemd, `AssertPathExists=` stops the unit before it runs when the KEK (central) or the node credential (agent) is
missing: `systemctl status` then shows an assertion failure rather than a log line.

## Central is not ready

`/readyz` on the management listener returns 503 with one of these codes (details only in development mode):

| Code | Meaning |
|---|---|
| `storage_failed` | The database cannot be used. Check the log and the disk. |
| `not_writable` | Writes fail. |
| `disk_full` | The data disk is full. |
| `storage_degraded`, `storage_busy`, `disk_reserve` | Degraded: still 200, but act on it. The database is slow or busy, or the data disk is below its 256 MiB / 2 % reserve. |
| `timeout` | A check did not answer in time. |

The [observability](./observability) page lists the metrics and suggested alerts.

## A node does not connect

| Symptom | Cause and fix |
|---|---|
| `read node credential (run spaceman-agent enroll first)` | The node was never enrolled, or `central.credential_file` points elsewhere. Create the node in the UI and run `spaceman-agent enroll` with its token. |
| `enroll` says the credential exists | Re-enrolling replaces the node's identity: pass `--force` only when you mean it. |
| `enrollment refused`, or HTTP 429 `too many enrollment attempts` | The token expired (`nodes.enrollment_ttl`, default 24 h), was used, or too many attempts came from this address. Issue a new token and wait. |
| Central answers 401 `unauthorized` on connect | The node credential was revoked or the node deleted. Enroll again. |
| `central refused the connection: incompatible: …` | Agent and central speak incompatible protocol versions. Upgrade central first, then the node ([upgrade](./upgrade)). |
| `herdr-core: hc server start …` or `hc dial …` | `hc` is missing from `PATH`, or the socket path is wrong or too long (`runner.socket` at most 103 bytes). The agent never uses the `default` core. |
| `another process already runs the herdr-core core` | A runner host or another agent owns this data directory's herdr-core; the message names it. With a runner host, set `runner.mode: external` ([nodes](./nodes#keep-runs-across-agent-restarts)). |
| `herdr-core runs outside the runner host's cgroup` or `the herdr-core holder that starts new runs is outside …`, or a red runner on the **Nodes** page saying so | Somebody ran `hc` by hand with the node's session, for example `hc server restart`. Drain the node, restart the runner host and lift the drain. For the holder, stop the runner host and start it again 10 seconds later instead of restarting it ([nodes](./nodes#restarts)). |
| `find the helper binary: …` (a failed run), or `launches are refused` in the agent's log | `runner.mode` is `external` and the helpers directory has no safe entry for this agent binary. Run `spaceman-agent install-helper` as root with it ([helper binaries](./nodes#helper-binaries)); the message names what is wrong. |
| `herdr-core does not answer; waiting for the runner host` | `runner.mode` is `external` and nothing answers on `runner.socket`. Start `spaceman-agent runner-host` with the same configuration. |
| TLS errors | Central's certificate is not trusted by the node: set `central.ca_file`. |
| Binaries "not found" under systemd | The unit uses `ProtectHome=`: install `hc`, `claude` and `codex` outside `/home`, or adjust the unit. |

The agent logs `central connection lost` on every disconnect and retries with backoff up to `central.reconnect_max`.

## Runs stop or show "unknown"

- A run on a disconnected node is shown as **unknown**, never failed: central does not guess. It updates when the node
  reports again, or becomes **lost** (`stale_lease_lost`) once the lease, the grace and a 15-minute margin pass with the
  node still away. A run its reconnected node didn't report becomes lost (`stale_not_on_node`) two minutes later. The
  audit event `run.reconciled_stale` records each one ([nodes and leases](./nodes#when-central-is-unreachable)).
- `lease expired without central; stopping the space's runs` (agent log) means the node lost central for longer than the
  lease (`nodes.lease_ttl`, 45 s) plus the grace (`nodes.disconnect_grace`, 2 min). The space's disconnect policy decides
  whether runs are interrupted or stopped. `lease guard: lease expired at …` means the agent itself was gone and the
  guard ended the runs ([nodes and leases](./nodes)).
- After a [restore](./backup#the-first-start-after-a-restore), every space is paused and every run from before is
  fenced. Resume each space by hand.
- A launch is refused until the space has an account for the harness ([accounts](./accounts)), and a launch whose
  account was deleted, disabled or unbound in the meantime fails with a message saying so.
- A launch waits while the space is paused, relocating, or at its run limit ([limits](/guide/limits)).

## A run says it has changed since it started

A live run's page, `GET /spaces/{space_id}/runs` and `spaceman run list` show `restart_needed` when a launch made now would
differ from the one the run had. **It only informs:** SpaceMan never restarts a run because of it. [Restart the
run](#restart-one-run) when it should pick the change up.

| Reason | What differs |
|---|---|
| `harness_version` | the node would launch another harness version (its channel or cache moved, or the profile's pin changed) |
| `model`, `settings` | the role, template or profile now resolves to another model, setting or Claude Code setting |
| `prompt` | the system text: the role prompt, instructions, memory conventions, the space's goals or standing instructions, its name, or SpaceMan's own orientation after an upgrade |
| `skills` | the role's skills or their versions |
| `mcp` | the MCP servers or tools granted to the role (a server's address or headers apply without a restart) |
| `account` | the account's secret was rotated |

Knowledge-base and dreamer runs are not compared. A run launched before this version shows `prompt` only when the role
prompt itself changed. A role that can no longer be resolved, for example one whose profile is gone, gives none of the
configuration reasons.

## Restart one run

Restart a run when it should pick up something it only reads at launch: a new harness version, model, setting, role
prompt, skill, MCP server or account credential. Use **Restart** on the run page, `spaceman run restart <run>`, or
`POST /spaces/{space_id}/runs/{run_id}/restart` (`run:control`, audited).

- **When idle** (the default) waits for the run's turn to end and interrupts it after 10 minutes. **Now**
  (`--when now`) interrupts it at once.
- The run comes back as a **new run of the same instance**, with its session, worktree and task, through the usual launch
  checks. A run interrupted in the middle of a turn, also its first, continues its conversation too. If there is none to
  resume, the run starts again with its original prompt and is told to look for earlier work in its worktree, and control is told
  that the conversation is gone. Background processes of the old run end with it.
- Until the run is idle, the run page and the space's limit waits show the restart, and **Cancel restart** calls it off
  (`spaceman run cancel-restart <run>`). A cancel that comes after the run started restarting is refused and changes nothing.
  Stopping the run cancels the restart too.
- A run whose task finishes (done, failed or cancelled) while its restart waits is not restarted (`task_moved`). It is left
  running, not stopped, and the waiting restart is removed; the audit log records why. Stop it, or let
  `worker_stop_after_handback_minutes` do so.
- A waiting restart does not stop the run while the space is paused or relocating, the node is being drained or not connected, or somebody
  has taken over the run's terminal. It waits, and its deadline moves on. **Restart now** does not wait for a takeover.
- If the new run can't start (the account is held, the space is at its run limit, the node is away), the wait retries and
  says why, like a [parked run](/guide/usage-limits#long-waits-parked).
- **Refused:** knowledge-base and dreamer runs (they are short, so let them end), a run that is stopping or already being
  moved to another account, a run whose task is already finished, and any run while its space is paused or relocating or its node is being drained or not connected.

## After a node agent restart

A restart of the node agent ends runs that it could not keep: herdr-core reports the exit as `stopped_by_restart`.

- **Worker and diagnostic runs that hold a task are resumed by central**, after 15, 30 and 60 seconds, as a new run of the same instance
  in the same worktree with the same account, continuing the session. Look at the space's limit waits: the wait has the
  cause `agent_restart` (`cause` in the API). At most 3 resumes happen in a row; a run that lived 30 minutes starts the
  count again. After that the task is `ready` again and control is told to relaunch it.
- **Not resumed:** a run without a task, a task already in review (it stays in review, and control gets the ordinary
  run-ended notice), a run somebody stopped, a control run (the supervisor restarts it), and any run whose node was gone
  so long that the stale-run sweeper ended it (control hears the run-ended notice and relaunches).
- **Recordings** show a gap where the agent was down; see below.
- **Role renames** with a memory move still open continue at the node's next start.

## The node's disk is full

A full disk on the node does not stop the run or its live terminal. The node keeps numbering and shipping the run's output
to central, so central's copy and the live view go on, and tries the disk again after 5 seconds, doubling up to a minute.
The node's own local recording has a gap until space is freed, then continues in a new segment. Output written while the
disk was full is missing from the local copy, and also from central's if it could not be shipped meanwhile (the node
disconnected during more than about 1 MiB of output, or the agent restarted while disconnected). The agent logs
`the local recording cannot be written` and, once it writes again, `the local recording is written again`. Node agents
older than v0.1.13 end the recording with a `trunc` record (`disk`) instead and drop the rest. Free space on the node
(old `runs/<id>/recording` folders and worktrees are the usual cause). Memory checkpoints and worktrees also need the
disk, so free it promptly. On central, a full data disk shows as `disk_full` or `disk_reserve` in the readiness codes
above. Central acknowledges a recording only up to what it has durably stored, so a write failure there makes the node
ship the missing records again instead of deleting them. See [known limitations](/reference/limitations).

## Live terminals are empty after an agent restart

Before v0.1.13, a restarted node agent re-shipped every journaled run's recording from the start, one run at a time, and
held back the live output of runs it had not reached, so live terminals stayed empty for a long time on a node with many
old runs. Now the agent persists what central acknowledged (`recording-acked` in each run's folder), catches up live runs
first and serves a waiting run between the batches of another, and paces the history of ended runs at 8 MiB/s. After a
restart, live terminals fill within moments. Central's old copy is unchanged, and a node first learns central's sequence
before it numbers an adopted run's new output, so nothing is numbered twice. The first restart after the upgrade still
re-ships all history once, because there is no `recording-acked` yet; that re-shipping is paced and runs behind live
output. Until central answers, a restarted agent holds a run's new output (up to 4 MiB) before numbering it, and drops
output past that with a `gap` (`sequence-unknown`). So "fill within moments" holds once central is reachable.

Before v0.1.21, live output could also stall for tens of minutes after an outage when central had deleted many runs'
recordings (retention) or refused runs that aren't this node's. Each deleted run made the agent hold back every live
run's output until its catch-up pass had gone through all runs again. Refused runs were asked about every 2 s and kept
the pass from ending. Now only the deleted run is caught up again. With central and the agent both at v0.1.21 (node
protocol minor 19), central says which runs it will never store, and the agent stops asking about them and prunes
their local recordings with the journal. The agent sums such runs up in one info line, "central will not store the
recordings of some runs", with their number in `runs`; the line for each run, with its reason, is at debug level.

## Memory checkout refused

The node refuses to use a memory checkout whose git state is unsafe (see
[what never travels through memory](../guide/memory.md#what-never-travels-through-memory)). The node logs "role memory unavailable for this run" with a reason that usually starts with `checkout refused:`,
`memory checkout:` or "the repository's git configuration sets …", and names it: `.git` is not a plain directory, the git dir, common dir or work tree is not
the checkout's own, `.git/config` or hooks would run a program, a nested `.git`, a submodule or gitlink, or a FIFO in the
work tree. The checkout lives under `<data dir>/memory/<space>/<role>/instances/<instance>`. Fix what the message names,
or delete that instance's checkout (its unsynced changes are lost; the shared history is not) so the next run creates a
clean one. The run itself still starts, without memory, and its checkpoints fail until then. Harness files such as
`.claude/skills` in a memory checkout are removed once, the first time the node guards the checkout after the upgrade (a
run start or a checkpoint); later ones stay local and unshared. That is not a fault.

## Recordings have gaps

The recorder attaches to a terminal as an observer. When it has to re-attach (for example after an agent restart),
herdr-core cannot replay what was written meanwhile, so SpaceMan records an explicit **gap** and the repaint that
follows; that output is not recoverable. A **truncated** badge means the recording reached its size limit. A node that
lost central uploads its local copy when it reconnects, live runs first. Central acknowledges a recording only up to what it has durably stored, so a storage failure on central leads the node to send the missing records again instead of deleting them. When the node's disk is full, the live view
goes on and the node's local copy has a gap until space is freed: the node agent logs `the local recording cannot be
written` and, once it writes again, `the local recording is written again`. See [terminals and recordings](./terminals).

## Sign-in problems

- `too many attempts; try again later`: after three failures each delay doubles, up to 15 minutes. Counters reset after
  a day without failures. There is no permanent lockout. TOTP codes and recovery codes share one throttle.
- `password login is disabled; sign in with SSO`: **Sign in with SSO only** is on (Access → Sign-in providers →
  Sign-in settings, or `spaceman oidc settings get`). Sign in with a provider, or, if no administrator can, use
  break-glass recovery (`spaceman admin recover` on the central host) and turn password sign-in back on
  ([single sign-on](/guide/sign-in#sign-in-settings)).
- A sign-in page that goes straight to a provider: **Direct sign-in** is set. Open `/login?password=1` for every
  sign-in method.
- A lost authenticator, a forgotten password or a full lockout: see
  [lost passwords and authenticators](./access#lost-passwords-and-authenticators). A lost root token: see
  [first administrator](./access#first-administrator).
- An SSO provider that is down affects only its own button; password sign-in and existing sessions keep working
  ([single sign-on](/guide/sign-in)).

## Still stuck

- Check the [known limitations](/reference/limitations): some behavior is a documented boundary, not a fault.
- Verify the audit chain (**Audit log → Verify chain**) after a crash.
- Report security problems as described in `SECURITY.md`, never in a public issue.
