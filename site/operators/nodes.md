# Nodes and leases

## Enrollment

A node is created in central (**Nodes → Add node**), which returns a single-use enrollment token. `spaceman-agent
enroll` exchanges it for a node credential (`spaceman_nd_…`, stored with mode 0600). The credential identifies the node
on every connection; **Revoke credential** in the node's menu ends its access, and **New enrollment token** lets a node
enroll again. Edit a node's name, description and labels with `spaceman node update` or `PUT /api/v1/nodes/{id}` (send
`If-Match`). Terraform can register nodes and hand out their tokens too ([`spaceman_node`](./terraform#nodes)).

<Shot name="setup-node-enroll" alt="Nodes page with build-01 connected, its agent version, herdr-core core and harnesses" caption="Nodes, their runner and detected harnesses" />

When it connects, the agent reports its version, operating system, its herdr-core version and core ID, and which
harnesses it found (with their versions). Central checks the protocol version and refuses incompatible agents.

## Node capacity

A node's capacity is how many worker and diagnostic runs it takes at once, over every space on it. The agent's
`capacity` setting (4 by default) is the default value, reported when the agent connects. An admin can override it on
central, without touching the node: open the node under **Nodes** and set **Capacity override** (1 to 256), or run

```sh
spaceman node set-capacity build-01 8
spaceman node clear-capacity build-01
```

The override applies to the next launch and stays when the agent reconnects or restarts. Clearing it brings back the
reported value. A capacity below the number of live runs stops none of them: new launches are refused until enough have
ended. Each change is audited as `node.capacity_set`.

## Sharing a full node

Worker and diagnostic runs take a node's slots; control, KB support, dreamer and inquiry runs don't. While a node has a free slot nothing changes. The one exception is reserved slots.

On a full node, a launch refused to a space's control or to a parked run records the space's place. The next free slot is held for five minutes for the waiting space with the fewest slots in use, then the one that asked first: its parked run resumes, or its control gets a message. A space that doesn't use its hold loses its place and asks again. A launch by a person or token records nothing. Nothing running is stopped. A run SpaceMan itself restarts or moves keeps its slot for up to ten minutes.

An administrator can reserve slots for a space, in the node's details on the Nodes page or with `spaceman node reserve-slots <node> <space> <slots>` (0 removes it); `spaceman node slots <node>` shows the state. Unused reserved slots stay empty, also while the space has no work. A reservation can't be raised above the capacity; if the capacity drops below the reservations, not all can be kept.

A reservation **counts**, that is, keeps slots free, only while its space is active and on this node. The reservation of a
paused space, of an archived one or of a space that moved away stays listed as "does not count": its slots are open to
everyone. A paused space's reservation counts again when the space is resumed, so it stays part of the sum that can't
pass the capacity. Remove it to reserve those slots for someone else.

A space that comes back to the node, moved back from another node or restored from the archive, counts again with its
reservation, and the reservations can then add up to more than the capacity. Nothing is refused for that and nothing
stops: the Nodes page warns that not all reservations can be kept. Free slots are kept only while they are free, so a
reservation can get fewer slots than it asks for until a reservation or the capacity changes. If you
gave those slots to another space while it was gone, lower or remove the returning space's reservation.

A space that waits behind other spaces' reservations is told so, in the refusal and on the Nodes and Limits pages:
either the slots free now are reserved for others, or all the node's slots are, and then it gets none until a
reservation changes. Reserving the whole capacity means other spaces can't start workers there. Changes are audited as `node.slots_reserved`.

Incidents get no priority on a full node. With `incident_workers: interrupt`, the slot of a stopped worker can go to another space; reserve a slot for a space that must always be able to react.

**For agents:** after a `node_full` refusal, don't ask again or wait in a loop: SpaceMan sends a message when a slot is held. Each further worker needs its own launch. Stopping a worker of your own gives no right to its slot.

## Draining a node

Drain a node to empty it on purpose, for example before you restart its host or change the environment its runs start in.
A draining node takes no new run, from anyone. An admin starts the drain under **Nodes** (open the node, **Drain**) or with

```sh
spaceman node drain build-01 --mode park --reason "new toolchain"
spaceman node get build-01      # live_runs: how many runs are left
spaceman node undrain build-01
```

| Mode | Live runs |
|---|---|
| `wait` | go on until they end by themselves |
| `park` | stop at their next idle point, or are interrupted after 10 minutes without one, and resume when the drain is lifted |
| `stop` | are stopped now and do not resume |

A draining node's `state` stays `active`, and the drain is in its `drain` field. The API's `effective_state` puts the two
together: it is `draining` for an active node with a drain and otherwise equals `state`. `spaceman node list` shows it in the
STATE column. A script that asks whether a node takes new runs reads `effective_state`, not `state`.

When no live run is left, the node page says that it is safe to restart the runner. Lift the drain afterwards: runs can start
again, and parked runs resume a few at a time, with their session, worktree and task, through every launch check. That includes
runs that were interrupted in the middle of a command; the command itself is not continued.

- **`park` leaves some runs alone**, and they still count as live: knowledge-base and dreamer runs, workers whose task is
  finished, runs whose terminal somebody has taken over and runs of a space that is relocating. Wait for them, stop them, or
  change the mode to `stop`.
- You can change the mode while the node drains. Runs that are already parked still resume when the drain is lifted.
- Lifting a drain early leaves the runs it has not reached yet running.
- A space can't be relocated to a draining node.
- A knowledge-base request that needs a new session on a draining node is retried until its deadline, then times out.
- A parked worker waits as long as after a usage limit (`usage_limit_max_wait_hours`, 7 days by default). After that its
  task goes back to the queue.
- Control is not started on a draining node, and nobody is alerted about that. Work that arrives waits for the drain to end.
- A control that is still live (`wait`) is not reminded about ready tasks, which it could not start. If it leaves messages
  unanswered, the [control watchdog](/guide/control) still reminds it and tells people, but does not restart it.
- A drain survives restarts of central and of the agent. It is audited as `node.drain_started` and `node.drain_lifted`.
  Agents have no tool for it.

## Execution leases

Central grants each active space an **execution lease** for its pinned node: a generation number and an expiry. The agent
renews it with every heartbeat (`nodes.heartbeat_interval`) for `nodes.lease_ttl`. Commands and run reports carry the
generation; central fences off anything from an older generation and stops runs it does not recognise. Archiving a space
revokes its lease.

## When a node goes silent

A node whose host vanishes without closing its connection (power loss, a cut network) just stops sending. Central closes
a connection from which nothing has arrived for six `nodes.heartbeat_interval`s, and never less than 90 seconds: with
the default interval the node is no longer listed as connected within about 95 seconds of the last data. It then counts
as any disconnect: its runs show as **unknown**, and `fleet.node.disconnected` follows after
`nodes.offline_event_grace`.

Any data counts, not only whole heartbeats, so a node in the middle of a large transfer over a slow link stays connected.
A node that was only unreachable, such as a suspended laptop, reconnects as after any lost connection. Node agents of
every release send heartbeats at the interval central gives them, so none needs an upgrade.

A long `nodes.heartbeat_interval` lengthens this limit: at one minute it is six minutes, more than the shortest lease
(three minutes) with the default grace (two), so a silent node's runs can end before central has closed the connection.

If central stops without recording the end of a node's connection (a crash, say) and the node does not connect again,
its runs are marked **unknown** `nodes.offline_event_grace` after central has started. A node that is back within that
time keeps them as they are.

The node agent watches its side the same way. A connection that has brought nothing for 60 seconds is closed and dialled
again, well before the lease guard would end the runs. A quiet connection is pinged first, which every central answers,
so this does not depend on the heartbeat interval.

## When central is unreachable

```mermaid
stateDiagram-v2
  direction LR
  state "Connected" as C
  state "Disconnected: no new work" as D
  state "Lease + grace expired" as E
  C --> D: connection lost
  D --> C: reconnected within grace
  D --> E: lease_ttl + disconnect_grace
  E --> C: reconnected (runs reported as ended)
```

While disconnected, the agent starts no new work and rejects authoritative operations; recording and bookkeeping
continue. After the lease and the grace period (`nodes.disconnect_grace`) it applies each space's disconnect policy:
**interrupt** (the harness session stays resumable) or **stop**. Central shows such runs as **unknown** until the node
reports again.

If the node doesn't come back, central's stale-run sweeper records the space's runs on it as **lost** (end reason
`stale_lease_lost`) once the lease, the larger of the disconnect grace the lease was granted with and the current one,
and a further 15 minutes have passed. That frees their slots in the space's limit and the node's capacity. If the node
reconnects and its hello doesn't report a run central still counts as live (its agent restarted and the process didn't
survive), the sweeper records that run as lost (`stale_not_on_node`) two minutes after the connection. It never ends a
pending launch, a run whose launch is still unacknowledged, or a run no node has reported, and it does not use a
revoked lease (a revoke records the revoke time, while the node may hold the lease for up to `nodes.lease_ttl`, at
most 10 minutes, longer): those runs wait for the node to report. Each sweep writes the audit
event `run.reconciled_stale` and counts in `spaceman_runs_reconciled_stale_total` (ADR-0074).

::: warning Keep node clocks synchronised
The lease guard compares central's lease expiry with the node's own clock, and the sweeper relies on that. Run NTP (or
another time sync) on central and on every node. A node whose clock is more than about 15 minutes behind central's
could still be running a process when central records it lost; the fence then kills it at its next report.
:::

## When the agent itself dies

A process cannot enforce its own timeout after it has died. SpaceMan therefore starts a **lease guard** per space: a small
`spaceman-agent lease-guard` process in its own herdr-core terminal that watches a lease file the agent renews. Every run
terminal is a child of the guard, and herdr-core ends child terminals when their parent exits. When the lease file is not
renewed in time, the guard exits and herdr-core ends the space's runs, with no agent involved. The guard lives only while
the space has runs on the node: it is started before the space's first run and ended with its last one, so an idle
space keeps no process on the node.

The guard also ends the runs when the agent is alive but was stalled long enough (a machine out of memory, say) for the
lease file to go stale. The agent then logs `the space's lease guard ended its runs` with the space and why, and each
run shows the end reason `lease_expired` with the same explanation, which control's message about it carries too.

This was verified on macOS against herdr-core 0.1.16 by killing the agent with `SIGKILL` (`test/real`). It depends on the
herdr-core core itself staying alive, a node operator can defeat it, and it cannot stop processes an agent started
outside herdr-core. See [known limitations](/reference/limitations).

## Restarts

Run terminals are named after the run and labelled with it. On start, the agent reconciles its journal with
herdr-core and adopts every run it finds; central re-sends unacknowledged commands after its own restart, and the agent
answers a repeated launch by adopting the existing terminal. A live run terminal that the journal does not know, for example
after the journal was restored from a snapshot, can't be adopted: the agent stops it, and central resumes the run's task as
for a run the restart stopped. It only stops programs it started itself, from its own `data_dir`; another terminal with a
run label is left running, with a warning in the agent's log. While a program it started has no run in its journal and is
still live, it removes no ended instance's folder; the Nodes page then shows a warning. Don't set `spaceman.*` labels on terminals of the agent's core yourself. Runs the restart
stopped (`stopped_by_restart`) are resumed by central within a cap; see [after a node agent restart](./troubleshooting#after-a-node-agent-restart). Tests cover an
agent killed between starting a program and recording it, a program that exits while the agent is down, and central and
the agent restarting together.

herdr-core itself may crash or restart without ending the runs. The agent reconnects by itself, finds its runs again and
continues their recordings after a marked gap. Stops wait until herdr-core is back; input sent meanwhile is refused, and an
open terminal takeover ends. Without a [runner host](#keep-runs-across-agent-restarts), the agent starts a herdr-core that
stays away for 3 seconds again, so stop the agent before you stop its herdr-core on purpose. `hc server stop` ends every
run on the node.

**Don't run `hc` by hand against the herdr-core of a node with a runner host**, above all not `hc server restart`. The new
core starts from your shell, so it runs outside the runner host's unit (`spaceman-runner.service` by default), and new runs
can end up outside too, without the unit's sandbox and resource limits. It depends on the holder, the herdr-core process
that starts each run. A new core of the same version keeps using the holder that is already there, so new runs normally
stay in the unit. They start outside when the outside core starts a holder of its own: there was none yet, or the
herdr-core version changed. Any `hc` command in the second or two after a herdr-core crash, while no core answers, starts a
core in the same way.

To restart herdr-core, [drain](#draining-a-node) the node with `park`, restart the runner host
(`sudo systemctl restart spaceman-runner`, or your name for the unit; in containers, the runner's container) and lift the
drain. The same puts a core that is already outside back. You can tell that it is: the runner host logs the warning
`herdr-core runs outside the runner host's cgroup`, and the **Nodes** page shows the node's runner in red with the reason.
Both only warn; SpaceMan never stops or moves such a core by itself.
Both look at the holder that starts new runs too. A holder that the outside core started stays outside when that core dies
and the runner host brings back a core inside the unit; the warning and the red runner then name the holder.

A restart does not replace such a holder. Drain the node with `park`, stop the runner host, wait 10 seconds and start it
again, then lift the drain:

```sh
sudo systemctl stop spaceman-runner   # stops spaceman-agent too
sleep 10
sudo systemctl start spaceman-agent   # brings the runner host with it
```

A holder without programs exits a few seconds after its herdr-core is gone, and a restart brings herdr-core back sooner.
The drain matters too: stopping the runner host's systemd unit does not end what an outside holder runs, so a holder with
programs stays, keeps taking new runs and is reported again. In containers, restarting the runner's container is enough,
since it ends every process in it.

Where this can't be told, neither the warning nor the red runner says anything: for one, the agent running on the host of a
runner host's container, whose own log still warns. A red runner that went away therefore does not prove that new runs are
inside the unit.

### Keep runs across agent restarts

Whether an agent restart ends the runs depends on who runs herdr-core. The agent's `runner.mode` says so, and the node's
capabilities in the API show it (`runner.mode`):

| `runner.mode` | Who runs herdr-core | Stopping the agent's unit or container |
|---|---|---|
| `embedded` (default) | the agent | ends every run on the node |
| `external` | `spaceman-agent runner-host`, in a unit or container of its own | leaves the runs going; the restarted agent adopts them |

How to set it up is in [installation](/operators/install#node-agent-with-systemd) (systemd) and
[containers](/operators/containers#node-agent-in-containers-operator-built).

- **The runner host** starts herdr-core, starts it again when it dies, and stops it with every run on `SIGTERM`. It reads the
  agent's configuration file (it needs only `data_dir`, `runner` and `log`), reads no credential and opens no network
  connection. Runs inherit its environment, such as `PATH`, instead of the agent's.
- **To stop everything on the node at once, stop the runner host.** After stopping only an `external` agent, runs go on until
  the agent is back or the [lease guard](#when-central-is-unreachable) ends them, at most about 3 minutes later by default.
  After stopping `spaceman-runner`, start `spaceman-agent`, which brings the runner with it: starting only the runner
  leaves the agent stopped.
- **An `external` agent never starts herdr-core.** It waits for the runner host, at the start and whenever herdr-core is away.
- **Only one owner.** The runner host, or an `embedded` agent, holds a lock in `<data_dir>/hc`. A second one refuses to start and
  names the holder.
- **Switching a node over ends its runs once:** they can't move to another unit or container
  ([how to switch](/operators/upgrade#switch-a-node-to-a-runner-host)).
- **`runner.terminal_size` belongs to the runner host.** It reads the setting and starts herdr-core with it, so with
  `external` a change takes effect only after the runner host restarts, which ends every run on the node.
  [Drain](#draining-a-node) first. A space's own terminal size is not affected.
- **An `external` agent launches runs with a [helper binary](#helper-binaries)**, not with its own file.

### Helper binaries

Runs call back into `spaceman-agent` (the launcher, the lease guard, the MCP bridge, hooks and the status line) through a path
fixed when they start. With `runner.mode: external` they outlive the agent's binary, so they are launched with a copy of it
in a versioned directory that only root can write:

```text
<runner.helpers_dir>/<version>-<sha256 of the binary>/spaceman-agent
```

Install the new binary's entry as root before you restart the agent:

```sh
sudo ./spaceman-agent -c /etc/spaceman-agent/agent.yaml install-helper
```

The shipped units and the container example do this themselves: the agent's drop-in runs it as root before each start of the agent, and the Compose example has a one-shot service for it that runs as uid 0.

- `runner.helpers_dir` is `/usr/local/lib/spaceman-agent/helpers` by default. `--dir` names another directory, but the agent
  only looks in `runner.helpers_dir`: set both to the same path.
- The agent and the runner host must see the directory **at the same path**. The runner host, and so every run, only needs
  to read it; in containers, mount it read-only in both.
- The agent launches with the entry whose content matches its own binary. **It refuses every launch** when there is none,
  and when the entry or a folder above it is not owned by root, is writable by its group or by everyone, or can be written
  by the agent itself. So don't run an `external` agent as root. The agent still starts and adopts live runs.
- `install-helper` applies the same ownership rule before it writes anything, and also refuses a directory reached through a
  symbolic link. When `runner.helpers_dir` goes through one, set it to the real folder, or run
  `install-helper --dir /real/folder` (in the systemd drop-in too). It replaces its own entry when the content, owner or
  mode is wrong.
- Each run keeps the entry it was launched with. `install-helper` adds entries and removes none; delete an old version's
  folder only when no run started with it is left.
- An `embedded` agent does not use the directory.

### Check before a restart

Run the new binary's `check` before you stop the old agent, as the agent's user and with its configuration:

```sh
sudo -u spaceman-agent HOME=/var/lib/spaceman-agent \
  ./spaceman-agent -c /etc/spaceman-agent/agent.yaml check
```

It checks the configuration, the node credential, `runner.mode` against who really runs herdr-core, the new binary's
[helper entry](#helper-binaries) (with `external`), herdr-core's protocol, and
that the new binary can migrate the node's journal, which it tries on a temporary copy in the journal's folder. It changes
nothing of the node's and does not contact central. It exits with 1 when a check fails.

Reading the journal can leave SQLite's `spaceman.db-wal` and `spaceman.db-shm` files in the journal's folder, for example
when the agent is stopped. They are part of the journal: don't delete them. They belong to the user who ran `check`, which
is why it must be the agent's user.
