# Contract: herdr-core (`hc`)

- **Revision inspected:** `hc 0.1.16` binary (`~/.local/bin/hc` → `herdr-core`, Rust, Apache-2.0). No source checkout was available.
  Sources: `hc --help`, `hc schema` (OpenRPC 1.3.2), `hc --skill`, the live `hc get` output on the operator's machine. Inspected 2026-11-02.
- **Release CI runs against:** `hc 0.1.17` (`HC_VERSION` in `.github/workflows/ci.yaml`). Findings below that name 0.1.17 or a
  later version were verified with that version; the others date from 0.1.16.
- **Upstream:** https://github.com/herdrdev/herdr-core

## Transport (verified from schema `info`)
- JSON-RPC 2.0, one message per line on the hc socket, or framed after `hello{framed:true}`. Protocol generation 1. Errors carry a stable `data.kind`.
- Socket path: `$XDG_STATE_HOME/herdr-core/<session>/<session>.sock`. `HC_SESSION`, `HC_SOCKET` and the config `socket` key override it.
- `hc connect [--session S]` speaks the same protocol over stdin/stdout.
- Inside a terminal, hc sets `HC_TERMINAL_ID` and `HC_TERMINAL_SOCKET`.
- Process model: `herdr-core serve` (the core) plus `herdr-core hold` holders that own the PTYs. `server.restart` saves screens, and the
  next core adopts programs that are still running. `server.stop` stops the core *and its programs*.

## Methods SpaceMan uses (verified signatures)
| Method | Params (subset) | Result / notes |
|---|---|---|
| `hello` | `generation?, framed?` | `{generation, version, core{id,name}, framed, methods[], features[]}`; error `unsupported_generation` |
| `terminal.run` | `argv[] \| line, cwd, env{}, labels{}, name (a-z0-9-_, 1–32, unique among live), keep, rm, parent, no_parent, outlive_parent, no_notify, wait, timeout` | Terminal; errors `name_taken, spawn_failed, unavailable, invalid_params, …`. **No cols/rows.** |
| `terminal.list` | `all?, labels{}` (AND match) | `{terminals[], hidden_finished, machines[]}` |
| `terminal.get` / `terminal.kill` | `terminal` | Terminal. Kill sends HUP→TERM→KILL. |
| `terminal.rm` | `terminal` | removes a finished terminal |
| `terminal.label` | `terminal, labels` (`key=` removes) | |
| `terminal.read` | `terminal, lines` | `{text, complete, how: screen\|history\|stitched}`. Text only, no offsets. |
| `terminal.attach` | `terminal, cols, rows, history?, observe?` | **framed only**: `{channel, terminal}`; DATA/RESIZE/FOCUS/FACTS/CREDIT/CLOSE frames (layout **unverified**, K-1) |
| `terminal.send` | `terminal, text, force?, if?: idle\|working, wait?, timeout?` | pastes the text and presses Enter after ~3 s without human typing; `{turn, started, status}`; errors `blocked, status_mismatch, finished` |
| `terminal.keys` | `terminal, keys[]` | e.g. `enter`, `esc`, `ctrl+c` |
| `terminal.interrupt` | `terminal` | Esc if the program reports status, else Ctrl+C; `outcome: stopped\|exited\|still_working\|unknown` |
| `terminal.wait` | `terminal?, children?, output?, timeout?` | `{ended, reason, status, turn, exit_code}` |
| `events.subscribe` | `terminal?, children_of?, labels{}` | `{seq, terminals[] snapshot}`, then `event` notifications: created, lost, restarted, keep, finished, removed, status, turn, title, labels, size, doc. 15 s `heartbeat`. `missed` brings a fresh snapshot. |
| `doc.get` / `doc.set` | key, value, version | CAS JSON KV (≤1 MiB) |

Terminal object: `address` (permanent on that core), `name`, `labels`, `argv`, `cwd`, `pid`, `foreground{pid,…}`, `state live|finished`,
`created_ms`, `finished_ms`, `exit_code`, `signal`, `reason` (`exited, killed, server_stop, host_shutdown, signaled, holder_lost,
stopped_by_restart, spawn_pending`), `status{state,app,kind,msg,progress,title}`, `turn`, `reported`, `cols`, `rows`, `screen exact|inexact`.
**There is no process start-time field.** SpaceMan's identity tuple is `core.id + address + created_ms + pid`.

## Agent status (verified)
- Programs report status via OSC 7501. States are `idle, working, done, blocked, error`, and kinds are `permission, question, auth`.
- **Claude Code 2.1.316** probes `OSC 7501 ; ?` at startup and reports natively, unless the answer comes later than 2 s: then it never does (harnesses.md, "Turn hooks"). Live `hc get` showed `status.app=claude-code` with `reported:true`.
- **Codex 0.163.0** contains the `]7501;state=` emitter strings. The hc manual says Codex must run with `--no-daemon`, or its commands run outside hc.
- herdr-core never infers status from screen text, and neither does SpaceMan.
- `turn` (`Terminal`, `RunResult`) "goes up each time the status leaves `working`" (`hc schema`, 0.1.17). A turn that ends
  `blocked`, as at Claude Code's sign-in prompt, is counted like one that ends `done` or `error`.

## Open verification items
- K-1: framed byte layout.
- K-2: whether `env` is persisted in `terminals.json`.
- K-3: `parent` / `outlive_parent` kill semantics. Results go in the section below as spikes complete.

## Spike results

All spikes ran against an **isolated** core:
- `HC_SESSION=smspike`, with private `XDG_STATE_HOME` and `XDG_CONFIG_HOME`, and the `HC_TERMINAL_*` variables unset.
- `config.toml` sets `socket=<short path>` and `notes=false`.
- Run on 2026-11-02 with hc 0.1.16 on macOS. Scripts are kept out of the repo, and the procedure is reproduced in `test/real/hc_contract_test.go` (M1-06).

### S-0: socket path limit
`hc server start` with a long `XDG_STATE_HOME` failed:
`{"kind":"usage","message":"the socket path for session \"smspike\" is too long here (167 bytes; this system allows 103)"}`.
→ `spaceman-agent` always writes `config.toml` with an explicit short `socket` path in a 0700 directory, and checks its length (≤103 bytes
on macOS, ≤107 on Linux `sun_path`).

### S-1 (K-2): env persistence — **hc persists env in plaintext**
`terminal.run{env:{SM_SPIKE_CANARY:"canary-value-7731"}}` → `terminals.json` contained `"restart_env": {"SM_SPIKE_CANARY": "canary-value-7731"}`.
The file mode was **0644** inside a 0700 directory. The persisted record also had `program_started_ms`, `holder`, `scope` and `foreground`.
→ **Secrets must never be passed through `terminal.run.env`.** ADR-0009 (launcher shim reading a 0600 file it unlinks) is now required.

### S-2 (K-3): parent/child lifetime — **children end with the parent's program**
- Schema text: `parent` = "Parent terminal (default: the terminal it is started from)". `outlive_parent` = "Keep it running when its parent's
  program ends (by default it ends too)". `no_parent` = "No parent, even when started from a terminal". `die_with_parent` = "Ignored".
- Parent program **exited by itself** (`sleep 3`, exit 0) → child `state=finished, reason=killed, exit_code=129` (SIGHUP).
- Parent **killed** (`terminal.kill`) → plain child `reason=killed`. A child with `outlive_parent:true` stayed `live`.
- **A finished parent is accepted** (2026-12-22, hc 0.1.17, Linux, `TestRealFinishedParentIsAccepted`): `terminal.run` with a `parent`
  whose program has already ended returns a live terminal, which stays live with nothing that ends it. Removing that parent changes
  nothing for the child, which keeps naming it. A `parent` that was removed before the start is refused (`not_found`).
→ The agent resolves the lease guard right before every start and stops a started or adopted program whose guard is not live.
→ A **lease-guard parent terminal** is a real dead-daemon mechanism:
  - The guard is a separate `spaceman-agent lease-guard` process inside hc. It reads a lease file that the daemon renews, and it exits
    when the lease expires. hc then ends every run terminal parented to it.
  - **Limits:**
    - It relies on the hc core and holder being alive. If hc itself dies, programs are lost anyway (`holder_lost`).
    - Ending a terminal's program does not prove the program's own descendants (processes it spawned outside hc) stopped (SM-SEC-001).
    - Every SpaceMan-launched terminal passes `parent` or `no_parent` explicitly, so it never inherits the caller's terminal as parent by accident.

### S-3 (K-1): framed protocol — **decoded from real `hc attach` traffic**
Method: `hc attach` (hc 0.1.16) was run under a PTY through a logging Unix-socket proxy against the isolated core, and an independent client was then written from the decoded layout.
- **Handshake.** The client sends the newline-delimited JSON `{"jsonrpc":"2.0","id":0,"method":"hello","params":{"framed":true}}`. The server replies with one JSON line.
  From then on both directions use frames.
- **Frame layout.**

  | Field | Encoding |
  |---|---|
  | channel | u32 little-endian |
  | kind | u8 |
  | length | u32 little-endian |
  | payload | `length` bytes |

  Channel `0` carries JSON-RPC requests and responses (kind 0). `terminal.attach` returns `{channel:N, terminal:{…}}`, and the stream then flows on
  channel N.
- **Kinds observed on an attach channel.**

  | Kind | Name | Direction | Payload |
  |---|---|---|---|
  | `0` | DATA | server→client | terminal output bytes |
  | `0` | DATA | client→server | keystrokes; ignored in `observe` mode |
  | `1` | CREDIT | client→server | u32 LE count of bytes consumed |
  | `2` | CLOSE | server→client | JSON `{"exit_code":3,"finished_ms":…,"reason":"exited","signal":null}` |
  | `3` | RESIZE | client→server | u16 LE cols, u16 LE rows |

  - CREDIT is flow control: the real client returns the size of each DATA frame it consumed.
  - FOCUS and FACTS were not observed, so their numbers are unknown and SpaceMan does not send them.
- **First paint.** The first DATA frame is a screen repaint: a reset of terminal modes, then the visible screen.
- **`observe:true`.** Input is not delivered (verified), and the terminal keeps its size: 200×120 stayed 200×120 with an observer at 40×10.
  An interactive (non-observe) attach **resizes the terminal** to its cols and rows (80×24 verified).
- **No sequence numbers.** The stream carries no byte offsets. After a reattach, the new first paint follows a gap that SpaceMan records
  explicitly.
- **Default size.** Terminals start at **200×120**, because `terminal.run` takes no size parameters.
→ ADR-0010 accepted: the recorder attaches with `observe:true` and writes DATA, CLOSE and `size` events (from `events.subscribe`) to zstd segments.

### S-4: details found by the real suite (`internal/runner/hc/hc_real_test.go`, 2026-11-02)
- `terminal.run` with `"labels": null` fails with `invalid_params: invalid type: null, expected a map`. Omit `labels` when there are none.
- `signal` (on the Terminal object and in CLOSE) is a **number**, e.g. SIGHUP = 1.
- **Framed event lines.** Each event is one newline-terminated JSON-RPC notification on the subscription channel:
  `{"jsonrpc":"2.0","method":"event","params":{"type":"finished","seq":37,"terminal":"t11","data":{…}}}`.
  For `created`, `data` is the full Terminal. For `finished`, it is `{exit_code, finished_ms, reason, signal}`. A `foreground` event type also exists.
  The `missed` event shape has **not** been observed: SpaceMan treats `type:"missed"` as a missed signal and re-snapshots, and that
  path is unverified.

### S-5: interactive attach for terminal takeover (SM-UI-004), and key names
Run on 2026-11-03 with hc 0.1.16 on macOS against an isolated core (own `HC_SESSION`, XDG directories and short `socket`,
`HC_TERMINAL_*` unset), by hand and in `internal/runner/hc` `TestRealTakeoverTypesAndDetaches` (`go test -tags real`).
- **Schema text (`hc schema`).** `terminal.attach` params: `terminal`, `cols`, `rows` (required), `history`, `observe` ("Watch only:
  never type or resize"), `resumed` ("Back after a dropped line: sets the size only once active again"), `display`, `caller`.
  `terminal.send`: "Paste text and press Enter, once nobody has typed for ~3 s; keys a person presses meanwhile are held, then
  delivered. Refuses a blocked program unless `force`." `terminal.keys`: "Press named keys, encoded for the program's current
  keyboard modes. Same quiet rule as send."
- **Interactive attach types bytes.** An attach with `observe:false` opened at the terminal's current size (200×120) on a
  connection of its own: DATA frames written by the client reach the program verbatim (`typed $HOME ~ "q" \x` then `\r`
  arrived as one line in `cat`), and the terminal keeps its size. After the client closes that connection the terminal still
  has its size, and a later `terminal.send` is delivered (about 3 s after the last typed key, the quiet rule).
- **No client detach frame is used.** A client-side CLOSE on an attach channel was not observed in real traffic (S-3), so
  SpaceMan detaches a takeover by closing its dedicated connection.
- **`terminal.keys` names.** Accepted: single letters and digits, `.`, `/`, `'`, `space`, `tab`, `enter`, `esc`/`escape`,
  `backspace`, `delete`, `up`/`down`/`left`/`right`, `home`, `end`, `pgup`, `pgdn`, `f1`…, `ctrl+<k>`, `alt+<k>`, `shift+<k>`,
  `ctrl+left`. Refused with `invalid_params` ("unknown key"): `"`, `\`, `$`, `~`. Keys cannot carry arbitrary text, so
  takeover types through the interactive attach rather than `terminal.keys`.
→ Terminal takeover (ADR-0046) uses an interactive attach on a dedicated connection, at the current size.

### S-6: idle-gated input and terminal size (2026-11-03, hc 0.1.16, isolated core)
- **`terminal.send` with `if` takes one exact status.** `hc send --help`: "Only type if the status is exactly this
  [possible values: idle, working]". A program reporting `done` is refused: `status_mismatch`, "t2 is done, not idle".
  Claude Code reports `done` after every turn and stays there until it gets input, so an `if: idle` gate alone refused
  every SpaceMan notice after a run's first turn. `internal/runner/hc.Runner.Send` treats `done` like `idle` (a
  finished turn waiting for input): when the gate refuses and `terminal.get` still reports `done`, it sends ungated;
  the core still waits ~3 s without human typing before pressing Enter. `TestRealSendIdleOrDone` (idle and done
  accepted, working refused).
- **Per-task reports stay apart, and `working` is refused (2026-11-19, hc 0.1.17, isolated core).** A program that
  reports `state=done` and then `state=working:id=bg1` keeps `status` `done`; the second report appears only under
  the terminal's `records` (`{"bg1":{"state":"working",…}}`) and disappears with `state=clear:id=bg1`. A program
  reporting `state=working` with a `msg` is refused by `if: idle` ("… is working, not idle"), and `terminal.get`
  returns the decoded `msg`. `hc.Runner.Send` therefore also sends ungated to a Claude Code run whose `working` report
  says "… still running" (ADR-0100); `TestSendIdleGateFallback`.
- **Programs start at the core's `headless` size.** `terminal.run` takes no size (`hc schema`: `cols`/`rows` appear
  only in `Terminal` and `RunResult`). The default is 200×120. `config.toml` `headless = "COLSxROWS"` sets it (an
  invalid value lets the core start but its terminals fail to spawn). A running core uses a rewritten value for the
  programs it starts next, without a restart. The agent writes `runner.terminal_size` (default 160×48) there.
- **An interactive attach resizes only while attached.** At another size it resizes the program at once (the program's
  `stty size` changes); once the attach's connection closes, the program is back at the headless size. An observer
  never resizes. `TestRealTerminalSize`.

### S-7: holding a size, several interactive attaches and size events (2026-11-09, hc 0.1.17, isolated core)
Method: a temporary probe and then `internal/runner/hc` `TestRealTerminalSizeHold` (`go test -tags real`) against an
isolated core, with a program that prints `stty size` in a loop.
- **RESIZE frames on an open interactive attach** (kind 3, u16 LE cols, u16 LE rows, S-3) resize the program at once,
  as often as they are sent. The size lasts as long as that attach's connection is open.
- **The newest interactive attach sets the size.** With one attach held at 90×25, a second interactive attach (at the
  same size) that resizes to 70×20 sets 70×20. Closing it brings back 90×25. After all interactive attaches close,
  the program is back at the headless size.
- **`events.subscribe` reports every change** as `{"type":"size","terminal":"t1","data":{"cols":N,"rows":M}}`,
  including the fallback when an attach closes.
- **An open interactive attach that never writes does not hold back `terminal.send`.** With a hold open, a
  `terminal.send` was delivered about 1 s later (the quiet rule counts typed keys, S-5, S-6).
→ ADR-0075: the node holds a run's size through `runner.Takeover` plus RESIZE, never writes to it, and records sizes
from its own resizes and from these events.

### S-8: reading a startup dialog and answering it with keys (2026-11-19, hc 0.1.17, isolated core)
Method: Claude Code 2.1.328 started under `hc run --bg` in an isolated core (own `HC_SESSION`, XDG directories and short
`socket`, `HC_TERMINAL_*` unset), with a fresh config directory and no credentials; `hc read`, `hc get` and `hc keys` by
hand. The screens are fixtures in `internal/dialog/testdata`.
- **`terminal.read` with `lines: 0` returns the visible screen** (`how: screen`, `complete: true`), lines trimmed of
  trailing blanks only as Claude Code draws them; the selection cursor is `❯` before the option text.
- **A program at a startup dialog reports no status:** `status: null`, `reported: false`, turn 0 for the theme picker, the
  login choice and the add-dir dialog. Once Claude Code's main screen is up it reports `idle` (`reported: true`).
- **`terminal.keys` answers a selection dialog:** `down`, `enter` moved from the default "No, exit" to "Yes, add it" and
  confirmed it; `enter` alone took the theme picker's default.
→ ADR-0102: the node reads the screen with `terminal.read` and answers known dialogs with `terminal.keys` only.

### S-9: programs across core, agent and container restarts (2026-12-22, hc 0.1.17, Linux, isolated cores)
Method: an isolated core (own `HC_SESSION`, XDG directories and short `socket`, `HC_*` unset) with three `sleep` programs, one of
them the child of another; then throwaway containers with a real `spaceman-agent` that had no central to reach. By hand;
no test covers it yet.
- **Process tree:** `herdr-core serve` → one `herdr-core hold` → every program. Each program has a session of its own.
- **The core can go away.** After `hc server restart`, after SIGKILL and after SIGTERM of the core followed by
  `hc server start`, every program had the same PID, address, `created_ms` and parent, and the core kept its ID.
- **Parenting holds without a core.** With the core killed, killing the parent program ended the child within 3 s, before a
  new core was started. The next core reported the child `finished`, reason `killed`.
- **The holder is the single point of failure.** Killing it ended its programs: `holder_lost`.
- **One container:** `docker restart` ended the program, reported by the next core as `stopped_by_restart`.
- **Two containers** sharing the state and socket directories (one ran the core, the other the agent): the program survived
  a restart and a recreation of the agent container. With the agent gone and the lease file expired, the lease guard exited
  with code 3 and its child was `killed`.
- **Unverified:** a core restart into another herdr-core version (`hc update` says "terminals keep running"), and systemd.
→ ADR-0127 (accepted): herdr-core moves out of the agent's unit or container.

### S-10: what a connected client sees when the core restarts (2026-12-22, hc 0.1.17, Linux, isolated cores)
Method: a temporary probe with 8 programs, an observer, an interactive attach and a subscription open, then `TestRealCoreRestart`
in `internal/runner/hc` (`go test -tags real`). The core was ended by `hc server restart`, by SIGTERM and by SIGKILL.
- **Every connection ends with EOF.** No CLOSE frame arrives on an attach channel and no `finished` event on a subscription, so a
  lost connection can't be mistaken for a program's end.
- **The first answer is complete.** The first `terminal.list` and the first `events.subscribe` snapshot after the restart held every
  terminal, live, with the same address, `created_ms` and PID, and the core kept its ID. Attaching again worked at once.
- **Timing:** `hc server restart` was reachable again after about 6 ms.
- **`hc server start` is idempotent, also when run twice at once:** both calls succeed and report the same core PID.
- **Unverified:** a restart into another herdr-core version, and a core that lost its state directory (a new core ID is assumed).
→ ADR-0127: `hc.NewReconnecting` dials again and requires the same core ID; the agent reconciles from the first snapshot.

### S-14: what a core with another ID lists (2026-12-25, hc 0.1.17, Linux, isolated cores)
Method: by hand, each case on an isolated core of its own with one `sleep` program.
- **`core.json` removed, core killed:** the next core had a new ID, took over the holder and listed the program, which
  stayed live.
- **The whole state directory removed, core killed or its socket removed, same socket path for the next core:** the next
  core had a new ID and listed nothing. It took over the holder, and the program ended.
- **A second core with another session and socket while the first still ran:** another ID, an empty list, and the first
  core's program stayed live.
→ A new core's list does not prove that an older core's program ended. The instance prune keeps the folder of a run of
another core unless that core reported its end (ADR-0126).

### S-11: `hc server stop` (2026-12-22, hc 0.1.17, Linux, isolated cores)
Method: by hand on isolated cores with `sleep` programs and a shell loop that ignores SIGTERM and SIGHUP, then the same through
`spaceman-agent runner-host` built from the T4 branch.
- **It ends every program**, also one that ignores both signals, within about 1 s, and prints `{"stopped":true}`.
- **Without a running core it does nothing:** `{"stopped":false}`, exit code 0. When the core is dead but its holder lives, the
  programs therefore go on. `hc server start` followed by `hc server stop` ends them.
- **Runner host:** a program survived the agent's SIGTERM and restart and a SIGKILL of the core (back after about 1.6 s, same core
  ID), and ended when the runner host got SIGTERM. A second runner host was refused by the core lock.
- **Unverified:** the runner host under systemd or in a container of its own, and with a real harness.
→ ADR-0127: the runner host always ends with `server stop`, also when it can't talk to the core; what a dead core left behind ends
with the unit or container.

### S-12: one core upgrade across two versions, 0.1.17 to 0.1.23 (T8, 2026-12-22, Linux, isolated core)
Method: the node's `hc` 0.1.17 (system install, only read: its binary ran a separate isolated session and was never pointed at the default session) and herdr-core 0.1.23 (`linux-x86_64` from the public release host; sha256 checked against its `latest.json`, both `generation 1`). The isolated session had `HC_SESSION` set to a spike name, private `HOME` and `XDG_*` directories under a 0700 directory, a short `socket` in `config.toml`, and `HC_SOCKET`, `HC_TERMINAL_ID` and `HC_TERMINAL_SOCKET` unset. Programs were stubs only, no harness and no central: `sh` appending a timestamp each second, `sleep`, and `sh -c 'sleep 2; exit 7'`. Every core, holder and program was ended by the spike; `server stop` from the 0.1.23 binary left no process of the session.

| Case | Result |
|---|---|
| 0.1.23 `server restart` over a live 0.1.17 core with two programs | the new core (0.1.23) started with the same core ID. The old holder (0.1.17) stayed and kept its two programs: same PIDs and `created_ms`, and the timestamp file grew by one line a second across the switch with no gap |
| A new program after the switch | it went to a **new 0.1.23 holder**, which became current. The old holder was listed as not current, with its programs |
| 0.1.17 client (`ls`, `get`) against the 0.1.23 core | works |
| `hello` 0.1.17 to 0.1.23 | generation 1 on both, no `unsupported_generation`. Methods 32 to 36: added `terminal.put_begin`, `put_chunk`, `put_finish`, `put_abort`; none removed. Features added: `automatic_input`, `restart_environment`, `put_chunks`; none removed |
| SIGKILL of the 0.1.23 core (a client command ran first) | a core came back at once with ppid 1: the client's own binary, started by the client call, not by a holder |
| SIGKILL of the 0.1.23 core, no client call | within about 3 s of the **first** kill a **holder** started a new core: the 0.1.17 holder started a 0.1.17 core. The next SIGKILL of a core (0.1.17) was followed by a 0.1.23 holder starting a 0.1.23 core. Repeated kills with one holder were restarted after 3, 5, 11, 23, 47 and 59 s; after 70 s of a stable core the delay was 3 s again, so a holder is no replacement for the host's own restart. Each replacement runs the binary of the holder that started it, and its programs stayed live over every switch. A core a holder started is that holder's child; one started by `hc server start` is not (checked on 0.1.17, 2026-12-25; `scripts/systemd-smoke.sh` tells them apart by it) |
| 0.1.17 core over a 0.1.23 holder (after the holder's programs were left running) | the 0.1.17 core adopted the 0.1.23 holder as not current; its programs stayed live with the same PIDs |
| Program exit under the 0.1.23 core | `sh -c 'sleep 2; exit 7'`: `finished`, `reason exited`, `exit_code 7` (it started after the switch, so the exit was not carried across one) |
| Run env on 0.1.23 (fake canary value) | the value is written in plaintext to `terminals.json` under `restart_env`, as S-1 found on 0.1.16. The file was mode 0600 in a 0700 directory. **S-1 still holds: no secrets through `terminal.run.env`** |
| `server stop` (0.1.23 client, two holders) | ended every program, both holders included, and nothing came back in the 5 s after it. Without a core the holders' programs would have gone on (S-11) |

Not tested: a deliberate downgrade through `hc update` (it swaps the system binary, which this spike did not touch), a change of protocol generation (both are 1), a real harness, systemd, and any other version pair. Each result above is for one pair in one direction, so it is not yet a rule for upgrades in general.

Consequences for the design (docs/plans/2026-12-22-agent-restart-keeps-runs.md):
- §4 "herdr-core upgrade": for this pair a core swap kept every program and a holder kept its programs, so the upgrade path can be a core restart, not a drain. Keep the drain rule until more pairs and a real harness have been run. A new protocol generation still needs a drain.
- **A surviving holder restarts a dead core on its own, with no client command: about 3 s after the first kill, then backing off (see the table).** S-9 assumed a core only comes back through `hc server start`. The runner host (T4) may rely on its own restart, but it must not depend on a holder never starting a core. A surviving holder restarts a dead core on its own, with the same core ID (checked on 0.1.17). The runner host normally starts it first (after about 1.6 s) and otherwise connects to the holder's core; starting twice leaves one core. No change to the host lock or `EnsureCore` is needed. The core may run the holder's older binary. For G6 (`EnsureCore`): an agent in `external` mode can find a core that a holder started with a different binary.
- The 0.1.23 core keeps the core ID of the 0.1.17 core it replaced.
- A holder never switches to a newer binary: each holder keeps the binary it was started with, which is why the old holder's programs survived.

### S-13: `terminal.send` to a program at `error` (2026-12-23, hc 0.1.17, Linux, isolated core)
Method: Claude Code against a scripted local API (harnesses.md, "A turn that stops with an API error"), `hc send` by hand.
- **`if: idle` and `if: working` are refused:** `status_mismatch`, "t1 is error, not idle", "nothing was typed".
- **Without `if` the text is typed** and starts a turn: `{"started":true,"status":"error","turn":1}`.
- **Only `blocked` is refused without `if`** (`permission` and `auth` seen), unless `force`. `hc --skill` says the same: "`error`: read why, then
  send or kill".
- The turn counter advances when a working program reports `error`.
→ ADR-0128: the gate sends ungated to a Claude Code at `error`, as it does at `done`.

### S-15: the holder that takes new terminals (2026-12-25, hc 0.1.17, Linux, isolated core)
Method: `hc schema`, then `server.status` over the socket of an isolated core with one `sleep` program, before and after a
SIGKILL of the core. `TestRealHolderPlacement` in `internal/runner/hc` (`go test -tags real`) covers the first two.
- **`server.status`** takes no params and answers `{core, version, pid, uptime_ms, holder, holders[], live, finished, …}`.
  `holder` is "the holder new terminals go to", `{current, instance, pid, terminals}`; `holders` lists every one.
- **Without a program there may be none:** a fresh core answered `holder: null`.
- **The holder keeps its PID and command line (`herdr-core hold --socket …`)** over a core crash, and the core it then
  started was its child.
- **A unit stop, as the core's SIGTERM followed by `server stop`** (systemd signals the core and the runner host together):
  a holder that got no signal stays with its programs, and the next core adopts it as current. A holder whose programs have
  all ended exited about 3 s after its core was gone. **A core that is back sooner keeps it:** with a new core 0, 0.5 or
  2 s later the idle holder stayed and stayed current, with 4 s it was gone. `systemctl restart` of the runner host is that
  quick. CI checks the stop, wait and start under systemd (`scripts/systemd-smoke.sh`).
- **The runner host's own `server stop` can get the unit's SIGTERM** (seen in CI, 2026-12-27: `hc server stop: signal:
  terminated` during `systemctl restart`): with `KillMode=control-group` systemd signals the cgroup until it finds no
  process it has not signalled, a command started meanwhile included. The host runs a stop command ended by SIGTERM
  again. A container stop signals only PID 1's child (`tini` without `-g`), so this is systemd only.
- **`hc schema` starts a core** when none answers, like other client commands: isolate it as for any spike.
- **Unverified:** what `holder` says between a restart into another herdr-core version and the next new terminal.
