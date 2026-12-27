# Disk usage

SpaceMan measures how much disk each space uses on each node. Every node agent walks its data directory on a timer and
reports the sizes to central, which shows them in the **Disk** view of the [Usage page](/guide/usage-page) and in a Disk
card on each space's Usage page. The figures are a periodic measurement, never live. Nothing alerts on them and no quota
acts on them.

## What is counted

Each figure is allocated bytes (the space a file takes on disk, what `du` shows), with a file count. The walk reads
metadata only: it never opens a file, never reads its contents and never follows a symbolic link. Every file is
attributed by its path.

Per space, eight categories:

| Category | What it holds |
|---|---|
| `repositories` | Configured repository clones, and anything else an agent left in the space folder |
| `worktrees` | The worktrees of the space's repositories (`worktrees/`) |
| `work` | The default work folder (`work/`) and dreams (`dreams/`) |
| `sessions` | Run transcripts: each instance's Claude Code projects and Codex sessions |
| `harness` | The rest of each instance's Claude Code and Codex folders: caches, plugins, file history, shell snapshots |
| `attachments` | Attachments saved for each instance |
| `memory` | The space's role memory and Claude Code auto memory |
| `runs` | The run folders of the space's runs, and its Claude Code scratch folders under `tmp/` |

Node-level figures belong to no space: `harness_versions` (managed harness versions), `journal` (the node's journal,
hc, leases, secrets and imports), `retained` (copies of moved spaces), `relocations` (relocation spools), `tmp` (scratch
folders that match no single space), `unattributed` (space, memory or run folders no known space owns) and `other`
(top-level folders SpaceMan does not create). The file system's total and free bytes are reported with them.

### Attribution rules

- **Hard links count once.** A file with several links is counted once per scan, under the first place the walk reaches:
  space folders first (in name order), then memory, auto memory, runs, `tmp`, and the node's own folders. A file linked
  from two spaces (a local clone sharing objects with its source, say) counts for the first one walked; the other shows
  less.
- **Scratch folders in `tmp/` match by key.** Claude Code keeps its scratch folders in `tmp/claude-<uid>/<project key>/`. A
  scratch folder counts for a space when its key is that space folder's key, or starts with it followed by a dash. When
  two space folders match, or none does, it stays in the node-level `tmp`. A key cannot always be turned back into a
  path, so a match is a best guess.
- **A space's bytes count only where it is.** A space's bytes on a node count for that space only while the space is
  placed on the node, moving to it, or has runs or repositories there. Otherwise they are `unattributed`.
- **Retained copies stay node-level.** Copies of moved spaces are not reliably one space's, so they are not attributed.

## How often

- One scan per node every `disk_usage.interval` (1 hour by default). The first scan runs 2 to 7 minutes after the agent
  starts.
- The next scan is due one interval after the previous one **started**. A scan never starts while another is running.
- The node sends a scan's result when the scan ends, and again after each reconnect while the result is younger than the
  interval, so central does not wait for the next scan.
- Figures are therefore up to one interval old, plus the time the scan took. The Disk view shows how long ago each node
  measured. A measurement is **stale** when it is older than three intervals or its node is disconnected.

## What it costs

- **One metadata walk per interval.** The walk runs on one thread at idle I/O priority and the lowest CPU priority, so
  other work on the node takes precedence. This is Linux only: other Unix systems have no I/O priority, and the walk is
  only throttled by its entry rate.
- **A rate cap.** `disk_usage.max_entries_per_second` (default 20,000) limits how many files and folders a scan reads per
  second. At the cap, a data directory with a million entries takes about 50 seconds to walk. Without the cap, a scan on a
  desktop CPU with a warm cache reads about 1.3 million entries per second.
- **A time budget.** `disk_usage.budget` (default 10 minutes) bounds one scan. At the default cap that is about 12 million
  entries; a larger tree gives an incomplete figure on each scan until the budget or the cap is raised.
- **Memory.** The walk keeps one frame per folder level, a few hundred bytes each, so a very deep tree needs more memory.
  The set of hard-linked files and the queue of folders waiting to be read are each capped at 1,000,000 entries.
  Past a cap the scan goes on and the figures that could be wrong are marked incomplete.

## Complete and incomplete figures

A figure is **complete** only when every folder that could add to it was read. It is **incomplete** when the scan stopped at
its budget or was cancelled, met an unreadable folder, found a folder replaced under the walk, or hit a cap. Each category
is marked on its own, so an incomplete figure is a lower bound, never a guess. A file moved between two folders during a
scan may be counted twice or not at all, because the walk takes no snapshot.

## Turning it off or changing it

The interval, budget and rate cap are node agent settings. Set them in the agent's YAML file, or through the environment
variables listed in the [configuration reference](/reference/configuration) (`disk_usage`):

```yaml
disk_usage:
  interval: 0                # 0 turns the measurement off
  budget: 10m
  max_entries_per_second: 20000
```

`max_entries_per_second: 0` means no cap. The agent reads its configuration when it starts, so restart it after a change. With `interval: 0` the node sends one empty report marked off, and again after each reconnect. Central then shows the measurement as off for that node, and the report replaces the node's earlier
figures, so none are shown. The interval must be between 10 minutes and 24 hours when it is not 0; the budget must be
between 1 minute and 1 hour and no more than the interval.

## Who sees what

- **One space**: `space:read` in that space shows its own figures, on its Usage page and in `get-space-disk-usage`.
- **Across spaces**: `list-disk-usage` and the Disk view's space rows show the spaces you can read, and nothing else.
  `get-node-disk-usage` and the node cards (`node:read`) list the spaces you can read by name and fold the rest into one
  **Other spaces** total, with no ID and no name, so the node's total still adds up.
- **Node-level figures**: the categories that belong to no space, the file system figures and the scan's counters need
  `node:read`, as on the node card and in `get-node-disk-usage`.
- **Deleted spaces** keep their figures until the next scan, with an empty name.

## The trend

A space's Usage page shows a 90-day trend of its daily totals, one line per node. Each day keeps the node's last report of
that UTC day, and days older than 90 days are removed. A day is drawn as incomplete when a node that reported before and
after it is missing from that day. The newest day is incomplete until every node that reported the day before has reported
it, so the line does not dip while a node's scan of today is still to come.

## Where to see it

- The Usage page: `/usage?view=disk`, the **Disk** switch.
- The API: `list-disk-usage`, `get-space-disk-usage`, `get-space-disk-usage-history` and `get-node-disk-usage` in the
  [API reference](/reference/api).
- The command line: `spaceman disk-usage`, `spaceman space disk-usage`, `spaceman space disk-usage-history` and
  `spaceman node disk-usage` (see [Command line](/operators/cli)).

## Making room

The node agent deletes the folders of ended agent instances (the `sessions`, `harness` and `attachments` categories) after
`instance_retention`, 24 hours by default. See
[Ended instances' folders on the node](/guide/retention#ended-instances-folders-on-the-node) for what it keeps. It also
removes the [scratch folders](/guide/retention#scratch-folders-of-ended-runs) of runs that ended for good, much sooner.

## What it does not do

- It raises no alerts, sends no events and enforces no quota.
- No agent has a tool for it.
- It is not a Terraform data source: the values are measurements that change every hour, and the interval is node agent
  configuration.
- It reports categories only, not sizes per worktree, instance or file.
- It does not report the figures of a node whose agent is older than this release.
