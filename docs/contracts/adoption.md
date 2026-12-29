# Contract: adoption of runs across agent versions

A node agent takes over the programs an earlier agent started: after a restart, an upgrade or a rollback (ADR-0127,
SM-NODE-009). What the earlier agent left behind is therefore an interface between releases. This page lists it.

**Rule: changes are additive only.** A new release may add a label, a file, a field, a tool or a flag. It may not rename,
remove or change the meaning of one listed here while a run started by an earlier release can still be live. A reader
ignores what it does not know and treats a missing addition as "not there".

## Terminals

| Terminal | Name | Labels | Parent | Command |
|---|---|---|---|---|
| Run | `r-<run ID without run_>` | `spaceman.managed=1`, `spaceman.run=<run ID>`, `spaceman.space=<space ID>` | the space's lease guard | `spaceman-agent launch --secrets-file <file> -- <harness…>` |
| Lease guard | `g-<space ID without spc_>` | `spaceman.guard=<space ID>` | none | `spaceman-agent lease-guard --lease-file <file>` |

- A run is found by its `spaceman.run` label. The name is unique among live terminals, so a second launch can't start it twice.
- All of them belong to the agent's own herdr-core core. Nothing else may set a `spaceman.*` label on that core: **a live
  terminal of this agent with a `spaceman.run` label that the journal does not have as a live run is killed** (below).
- **A terminal is this agent's only if its command names `--secrets-file <data_dir>/runs/<run ID>/secrets.json`** before the
  `--`, with this agent's own `data_dir` and the labelled run. Any other is never killed or reported, only logged as a
  warning: it may belong to a second agent that was configured with the same `runner.socket`. So a change of `data_dir`
  leaves earlier programs running.
- Two agents with the same `data_dir` text in separate containers that share one core socket are not told apart: each
  sees the other's `--secrets-file` path as its own, so each may kill or report the other's runs. Don't share a core socket
  across containers.

## Files in the data directory

| Path | Content | Read by |
|---|---|---|
| `journal/spaceman.db` | the journal; migrations are forward-only and keep the rows of live runs valid | the agent |
| `leases/<space ID>.json` | `space_id`, `generation`, `valid_until` (RFC 3339) | the lease guard, once a second |
| `runs/<run ID>/` | `secrets.json` (removed by `launch`), `mcp.json`, `workdir`, `dialog.json`, `recording/` and its bookkeeping | the harness and the agent |
| `spaces/<folder>/instances/<instance ID>/` | the harness's configuration; its hooks and status line call the helpers | the harness and the agent |

The lease guard ends the space's runs when it can't read the lease file or `valid_until`, so that field is the strictest
part of this contract.

## Helper binaries

With an external runner host, the program named in the run and lease guard commands above, and in the run's hooks, status
line and MCP server, is `<runner.helpers_dir>/<version>-<sha256>/spaceman-agent`, a root-owned copy of the launching
agent's binary. A later agent launches with its own entry and leaves the earlier ones: **an entry is never changed, and is
removed only when no run started with it is left.** An old run therefore calls the old helper, which talks to the new agent:
the lease file, the run's files and the bridge protocol below stay additive for that reason. The one exception is a damaged
entry: `install-helper` replaces it, atomically and with the same binary, when its content, owner or mode is wrong. With an
embedded runner the program is the agent's own file.

## Helper commands and the bridge

A running harness keeps calling the commands it was launched with, so these forms stay valid:

```text
mcp-bridge --run <run> --socket <socket>
hook permission-request
hook stop-failure --run <run> --socket <socket>
hook turn --event <prompt|stop|idle> --run <run> --socket <socket>
statusline --run <run> --socket <socket> [--wrap <command>]
```

They reach the agent on its bridge socket, whose path must stay the same: `bridge.sock` next to the core's socket. Each
request is one JSON line, `{"run", "token", "tool", "args"}`, and so is each answer, `{"ok", "result", "error", "code"}`. The
tools the agent answers itself are `whoami`, `ping`, `hook.stop_failure`, `hook.turn`, `hook.statusline`, `spaceman_attachment_save`
and `spaceman_attachment_upload`; every other one goes to central. An answer with the `code` `agent_restarting` says that the
agent did nothing with the call: the bridge sends it again for up to 60 s, and one of v0.1.29 or older shows the `error` to
the model.

The run's token comes from its environment (`SPACEMAN_RUN_TOKEN`). The journal holds only its SHA-256.

## What the next agent does with a terminal

| Journal | Terminal | Result |
|---|---|---|
| live run | live | adopted |
| live run | finished or missing | the run ends with the terminal's reason, or as `lost` |
| no row, or an ended run | live, this agent's | an **orphan**: killed |
| no row, or an ended run | live, not this agent's | left alone, with a warning |
| no row | killed, this agent's | reported like an orphan, if central lists the run |

An orphan's tool calls can't be authenticated and its lease generation is unknown, so it is never adopted. The usual cause is
a journal restored from a snapshot older than the launch. If central still lists the run as active, the agent reports it
`exited` with the reason `stopped_by_restart`, so central resumes a worker's open task as after any agent restart
(ADR-0098). The agent does this once the program is gone, and with the generation central names in its reconcile. It never
kills when the journal can't be read or while the run's launch is in progress.

A report that waits for central is held in memory only. The killed terminal stays in the core, so an agent that restarted,
or lost the core connection right after the kill, finds it again and reports it. If the core itself restarts first, the
terminal is gone and central ends the run as `lost`, without resuming its task.

## Known exception: runs started by v0.1.29 or older

Those releases stored no token hash (node journal migration 0012 added it). A later agent adopts such a run, and its
program, recording, lease enforcement and stop work. Its SpaceMan tools, its StopFailure hook and its status line are
refused as `unauthenticated run` until the run is restarted. The token was never stored, so the node can't repair this.

## Tests

- `internal/agent` `TestAdoptsRunsOfPreviousReleases` opens the golden data directories in
  `internal/agent/testdata/adoption/<version>` with a fake runner, on every check.
- `cmd/spaceman-agent` `TestHelperCommandsOfPreviousReleasesParse` pins the command forms.
- `test/real` `TestRealAdoptsRunOfPreviousRelease` builds the previous release's agent, lets it launch a run on a real core and
  takes the run over. It needs `hc` and the release tag, so public CI does not run it.

**With each release,** add its golden directory. Run this on the released commit, for an older release after copying
`adoption_golden_test.go` into a checkout of its tag, and review the result for local paths before committing it:

```sh
SM_ADOPTION_GOLDEN_OUT="$PWD/internal/agent/testdata/adoption/vX.Y.Z" go test ./internal/agent -run '^TestWriteAdoptionGolden$'
```

Golden directories of older releases stay as long as an upgrade from them is supported. Never edit one to make a test pass.
