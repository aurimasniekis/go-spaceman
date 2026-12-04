# Design note: disk usage per space and node (ADR-0121)

- **Status:** proposed, 2026-12-04. Design only; nothing is implemented. The operator answers §9 before the build.
- **Base:** `next/v0.1.25` at 3ee01fd2. Every **[code]** fact below was read there.
- **Request:** "a way to list how much disk each space uses on a node; it doesn't need to be live: a periodic
  calculation, for example hourly, is enough; also in the usage would be great to see" (cut off; read as: show it on the
  Usage page).

## 1. What exists today [code]

- Node data directory layout (`internal/agent`):
  - `spaces/<workdir>/`: the space folder (`Agent.spaceDir`, `agent.go:352`). Configured repositories at their
    configured paths; reserved folders `worktrees/` (`worktree.go:26`), `work/` (default work folder, `exec.go:428`),
    `dreams/<run_id>/` (`dream.go:229`) (`repos.go:52` reserves the three) and `instances/<instance_id>/` with
    `claude/` (Claude Code config dir; transcripts in `claude/projects/<key>/*.jsonl`), `codex/` (sessions in
    `codex/sessions`, `dream.go:152`) and `attachments/` (`attachments.go:34`).
  - `memory/<space_id>/<role>/instances/<instance_id>` and the shared history (`memory.go:86`, `:117`).
  - `automemory/<space_id>/<instance_id>` (`automemory.go:18`).
  - `runs/<run_id>/` (`agent.go:353`); the node journal's `runs` table maps a run to its space (`migrations/0001`).
  - `tmp/`: the service's temporary folder. SpaceMan does not set `TMPDIR`; Claude Code puts scratch folders in
    `tmp/claude-<uid>/<project key>/`, where the key is `ClaudeProjectKey(<work folder>)` (`automemory.go:180`: every
    character other than an ASCII letter or digit becomes `-`, so a key cannot always be decoded to one path).
  - Node-level: `harness/` (managed versions; `HarnessInfo.CacheBytes` already reports their size, `claude.go:282`),
    `journal/`, `hc/`, `leases/`, `secrets/`, `imports/`, `relocations/<id>/` (transient spools,
    `relocation.go:341`), `retained/<name>/` (copies of moved spaces, `relocation.go:687`).
- The node knows a space's workdir only while it holds the lease (`leases` journal table, deleted on revoke,
  `exec.go:72`). Central stores every space's `workdir` (`spaces.workdir`, migration 0003).
- Periodic reports today follow events (repository reports: `repos.OnRunEnded`, `OnNodeConnected`); GOAL SM-ARCH-004
  forbids a polling loop or timer per idle task or sleeping space. One node-wide timer is within it (memory status
  reports already use one coalesced timer, `memstatus.go`).
- Protocol: `MaxMinor = 19` (`proto.go:43`); `MaxMessage` 4 MiB.
- Usage API: `get-space-usage` etc. are `InSpace(authz.RunRead)`; the global Usage page scope is
  `Deps.readableScope` (run:read, `api/usage_series.go:56`). Nodes: `Global(authz.NodeRead)` (`api/fleet.go:18`).
- Web: `/usage` (`UsageExplorer`) and `/spaces/$spaceId/usage` (`SpaceUsage`), `web/src/features/usage`.

## 2. Categories and attribution

Attribution is by path only. File contents are never read.

| Category | Paths (per space) | Notes |
|---|---|---|
| `repositories` | `spaces/<w>/` minus `worktrees`, `work`, `dreams`, `instances` | Clones, and anything else an agent left in the space root |
| `worktrees` | `spaces/<w>/worktrees/*` | |
| `work` | `spaces/<w>/work`, `spaces/<w>/dreams` | |
| `sessions` | `spaces/<w>/instances/*/claude/projects`, `.../codex/sessions` | Transcripts |
| `harness` | the rest of `spaces/<w>/instances/*/claude` and `.../codex` | Claude Code and Codex caches, plugins, file history, shell snapshots |
| `attachments` | `spaces/<w>/instances/*/attachments` | |
| `memory` | `memory/<space_id>/`, `automemory/<space_id>/` | Role memory and Claude Code auto memory |
| `runs` | `runs/<run_id>/` of the space's runs (journal), `tmp/claude-<uid>/<key>/` when `<key>` starts with the key of exactly one space folder | |

Node-level categories: `harness_versions` (`harness/`), `journal` (`journal/`, `hc/`, `leases/`, `secrets/`, `imports/`),
`retained`, `relocations`, `tmp` (the rest of `tmp/`), `unattributed` (a space folder, memory folder or run folder
no known space owns), `other` (top-level folders SpaceMan does not create). Plus `fs_total`/`fs_free` of the data
directory's file system (`statfs`).

Space identity: the node reports a space folder with its workdir and, when it holds the lease, the space ID; memory
folders carry the space ID in their path; run folders get it from the journal. Central resolves a workdir without an
ID through `spaces.workdir`; what still has no space goes to `unattributed`. Retained copies stay node-level (their
names are not reliably a space's; §9 Q6).

Overlap: a file is counted once, under the first category that reaches it in a fixed order (space folders in workdir
order, then memory, automemory, runs, tmp, node-level). Hard links between spaces (local clones) therefore count for the
first space walked; the ADR records this.

## 3. Node scanner

- Config (`internal/config/agent.go`, `AgentConfig.DiskUsage`): `interval` (default 1h; 0 off; 10m–24h), `budget`
  (default 10m; 1m–1h, at most the interval), `max_entries_per_second` (default 20,000; 0 unlimited).
- Schedule: one timer per agent. First scan at start + 2 min + jitter (0–5 min). The next one is due `interval` after
  the previous one **started**; a due scan while one runs is skipped. Shutdown cancels a running scan.
- Walk: one goroutine, `runtime.LockOSThread`, then on that thread `ioprio_set(IOPRIO_WHO_PROCESS, 0,
  IOPRIO_CLASS_IDLE)` and `setpriority(PRIO_PROCESS, gettid, 19)` (`golang.org/x/sys/unix`, Linux only; other systems
  only throttle). Both are per-thread on Linux, which is why the walk stays on one locked thread and never spawns
  helpers. The thread is not unlocked at the end, so Go discards it rather than reuse it with lowered priority.
- Per entry: `fstatat(dirfd, name, AT_SYMLINK_NOFOLLOW)` (or `os.Lstat`); directories are opened with
  `O_RDONLY|O_DIRECTORY|O_NOFOLLOW` and read with `ReadDir` in batches; an explicit stack, no recursion. Count
  `st_blocks*512` and one file. Skip a directory whose `st_dev` differs from the data directory's (counted as
  `skipped_mounts`). Hard links: remember (dev, ino) of non-directories with `st_nlink > 1` in a set for the scan (bounded:
  past 1,000,000 entries the set stops growing and the scan is marked incomplete).
- Budget: check elapsed time every 1,000 entries; at the budget stop, report what was measured, mark every category not
  finished incomplete. Rate limit: sleep between batches to stay under `max_entries_per_second`.
- Errors: an unreadable folder (`EACCES`, vanished) marks its category incomplete and goes on; no path is logged, only
  the category and the error class.
- Result: kept in memory (`a.diskUsage`), sent at once when connected with minor ≥ 20, sent again after each welcome
  if younger than the interval. Not journaled: a lost report is replaced by the next scan.
- Metrics: `spaceman_agent_disk_scan_seconds` (histogram), `spaceman_agent_disk_scan_entries_total`,
  `spaceman_agent_disk_scan_incomplete_total` (no space labels: bounded labels only).

## 4. Protocol (minor 20)

`MinorDiskUsage = 20`, `TypeDiskUsage = "disk.usage"` (node → central), body:

```json
{
  "scan_id": "<random>", "started_at": "...", "finished_at": "...", "complete": true,
  "interval_ns": 3600000000000, "entries": 812345, "skipped_mounts": 0,
  "fs": {"total_bytes": 0, "free_bytes": 0},
  "spaces": [
    {"space_id": "spc_...", "workdir": "...",
     "categories": {"worktrees": {"bytes": 0, "files": 0, "complete": true}, "...": {}}}
  ],
  "node": {"journal": {"bytes": 0, "files": 0, "complete": true}, "...": {}}
}
```

- Validation in `proto`: space ID pattern or empty with a valid workdir name; categories from the allowlist (unknown
  ones dropped by central, counted); sizes 0 to 2^62; at most 1,000 spaces; times ordered.
- Unacknowledged (like `repos.status`). The hub hands it to `diskusage.Service.Report(ctx, nodeID, rep)` in its own
  goroutine with the usual per-node concurrency bound.
- Compatibility: sent only when the session negotiated ≥ 20; `TestAgentMaxMinorPinned` and `agentMaxMinor` move.

## 5. Central storage (migration 0077 or the next free number)

```sql
CREATE TABLE disk_usage (
  node_id     TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  space_id    TEXT NOT NULL DEFAULT '',   -- '' = node-level
  category    TEXT NOT NULL,
  bytes       INTEGER NOT NULL,
  files       INTEGER NOT NULL,
  complete    INTEGER NOT NULL,
  PRIMARY KEY (node_id, space_id, category)
);
CREATE INDEX ix_disk_usage_space ON disk_usage (space_id);
CREATE TABLE disk_usage_scans (
  node_id     TEXT PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
  scan_id     TEXT NOT NULL, started_at INTEGER NOT NULL, finished_at INTEGER NOT NULL,
  reported_at INTEGER NOT NULL, complete INTEGER NOT NULL, interval_us INTEGER NOT NULL,
  fs_total    INTEGER NOT NULL, fs_free INTEGER NOT NULL, dropped INTEGER NOT NULL DEFAULT 0
);
-- optional (§9 Q3): one total per node, space and UTC day, kept 90 days by retention
CREATE TABLE disk_usage_daily (
  node_id TEXT NOT NULL, space_id TEXT NOT NULL, day INTEGER NOT NULL, bytes INTEGER NOT NULL,
  PRIMARY KEY (node_id, space_id, day)
);
```

- `Report` runs one write transaction: ignore a report whose `finished_at` is not newer than the stored one (a
  re-send), delete the node's `disk_usage` rows, insert the new ones, upsert the scan row, upsert today's daily rows
  (last value of the day wins). Space IDs that do not exist and workdirs central cannot resolve go into `unattributed`.
  No file or network I/O in the transaction.
- Space purge deletes its rows (`fleet.PurgeSpace`); node delete cascades. No change-feed entries (hourly data; the
  page refetches on open and every few minutes).
- Retention: `disk_usage_daily` older than 90 days, in `internal/retention` with the usage-ledger jobs.

## 6. API

| Operation | Path | Permission | Returns |
|---|---|---|---|
| `get-space-disk-usage` | `GET /spaces/{space_id}/disk-usage` | `InSpace(authz.SpaceRead)` | Per node: categories, total, measured/reported times, complete, stale |
| `list-disk-usage` | `GET /disk-usage?node_id=&space_id=` | signed in; rows limited to spaces with space:read (a `readableScope`-style helper on SpaceRead); node-level rows and `fs` only with `Global(NodeRead)` | Per (space, node) rows with categories, plus per node the scan header |
| `get-node-disk-usage` | `GET /nodes/{node_id}/disk-usage` | `Global(authz.NodeRead)` | The node's scan header, `fs`, node-level categories, per-space totals (space names as labels) |
| `get-space-disk-usage-history` (only with Q3) | `GET /spaces/{space_id}/disk-usage/history?days=` | `InSpace(authz.SpaceRead)` | Daily totals per node |

- `stale` = `now - finished_at > 3 × interval` (or the node is disconnected), computed at read time.
- New-op checklist: `make api` (openapi + `schema.gen.ts`), CLI (`spaceman disk-usage [--space] [--node]`, `spaceman
  nodes disk-usage <node>`), `make cli-docs`, `internal/telegram/ops.go` class (read), `spacemanmcp/classify.go`
  (read), rules in `internal/app/central.go`, `site/reference/api.md` via `make site-verify`.
- Agent tool: none in this design (§9 Q7).

## 7. Web

- `/usage`: a "Tokens / Disk" switch (search parameter `view=disk`). Disk view: a table with one row per (space,
  node): space, node, total, a stacked bar of the eight categories (legend; colors from the usage palette), "measured 23
  min ago" (relative, exact time on hover), an "incomplete" badge and a "stale" badge. Sort by total (default), space or
  node; filter by node and space like the token view. Below, for node:read, one card per node: file system used/free,
  node-level categories, the sum over spaces, the last scan's duration.
- `/spaces/$spaceId/usage`: a "Disk" card per node with the same breakdown and age.
- Empty states: "No measurement yet" (node never reported, or minor < 20: "this node's agent is too old to report disk
  usage"), "Disk usage measurement is off on this node" (interval 0, sent as `interval_ns: 0` in an empty report once).
- Byte formatting: binary units (KiB, MiB, GiB), one decimal.

## 8. Terraform

**No data source.** The values are observations that change every hour; Terraform manages configuration, and nothing
an operator configures would be decided from them. A data source would only re-read a value the UI and API already
show, and make plans depend on a measurement. The scan interval is node agent config (deployed with the node, not
through central), so there is no provider resource either. Revisit if Q2 moves the interval into central settings.

## 9. Open questions for the operator

1. **Reading of the cut-off message.** We read it as "show it on the Usage page" (a Disk view there, plus the
   space's Usage page). Anything else meant, such as an alert or a quota?
2. **Where the interval lives.** Proposed: node agent config (`disk_usage.interval`, default 1h), like the other agent
   settings. Alternative: an installation setting in central sent with the welcome (changeable in the UI and through
   Terraform, one value for all nodes).
3. **History.** Proposed: one total per (node, space) per day, kept 90 days, shown as a small trend line. Or latest value
   only?
4. **Detail inside a category.** Proposed: categories only. Should a later step list the largest worktrees (by name) or
   the largest instances in a space?
5. **Permission for the per-space view.** Proposed: space:read (the space's members see their own disk usage).
   Alternative: run:read, like token usage.
6. **Retained copies of moved spaces** (`retained/`): node-level (proposed), or attributed to the space they came from?
7. **Agent access.** Should control get a read tool (`spaceman_space_disk_usage`) to see its own space's usage, for
   example to decide on worktree cleanup?
8. **Alerts.** Out of scope here. Should a later step publish an event or notify people when a node's free space or a
   space's total crosses a threshold?

## 10. Task breakdown

Dependencies: T1 first; T2 and T3 after T1 (in parallel); T4 after T3; T5 last (or with T4).

### T1 — Protocol, central store and migration (implementor-medium)

- `internal/proto/diskusage.go`: `MinorDiskUsage = 20`, `TypeDiskUsage`, `DiskUsageReport` and its `Validate`, the
  category allowlist; `MaxMinor = 20` and the minor list comment; proto tests (validation, bounds, round-trip).
- Migration (next free number), sqlc queries, `internal/diskusage` service: `Report` (§5 rules), `ForSpace`,
  `ForNode`, `List(scope)`; purge hook; retention of `disk_usage_daily` (if Q3 is yes).
- Hub: dispatch `disk.usage` to the service (bounded, like `repos.status`); `app/central.go` wiring.
- Tests: replace semantics, older re-send ignored, unknown categories dropped and counted, unknown workdir to
  `unattributed`, purge, cascade, retention.
- **Done when:** a scripted node's report is stored and read back through the service; `make check-fast` green.

### T2 — Node scanner (implementor-hard)

- `internal/agent/diskusage.go` (+ `_linux.go` for ioprio/setpriority): config, timer, walk (§3), attribution (§2),
  send and resend after welcome, metrics; `internal/config/agent.go` fields and validation; `make config-docs`.
- Tests: categories and attribution on a built tree; symlinks not followed (to a folder and to a file outside the data
  dir); hard links counted once across two spaces; a bind mount or a different device is skipped (simulated through a
  `statDev` hook where a real mount is impossible); budget expiry gives `complete: false`; unreadable folder;
  FIFO/socket; deep nesting (10,000 levels) without a stack overflow; run folders via the journal; tmp key matching
  (unique prefix vs two candidates); no scan overlap; send only at minor ≥ 20; resend after welcome; shutdown cancels.
  A benchmark on a 1,000,000-entry tree for the entry rate and memory.
- **Why hard:** the walk runs over trees agents write (races, crafted names, links, mounts), the per-thread priority
  must be correct under Go's scheduler, and the budget must turn every failure into an incomplete figure, never a
  wrong complete one.
- **Done when:** an in-process agent harness reports a scan central stores (app e2e with T1), tests above pass under
  `-race`.

### T3 — API, CLI and permissions (implementor-medium)

- `internal/api/diskusage.go` with the operations of §6 and their rules; a space:read scope helper next to
  `readableScope`; node-level fields only with node:read.
- CLI commands, Telegram and MCP classes, `make api`, `make cli-docs`, `make site-verify`.
- Tests: permission matrix (member, other space, node:read admin, scoped token), stale flag, empty states.
- **Done when:** the operations are in `api/openapi.json` and covered; `make check-fast` green.

### T4 — Web Usage view (implementor-medium)

- `web/src/features/usage/DiskUsage*.tsx`: the Disk view on `/usage`, the card on `/spaces/$spaceId/usage`, node cards
  for node:read (§7). Unit tests; a Playwright check of the view; screenshots if the page set is listed.
- **Done when:** `make web-check` and `make e2e` (UI changed) green.

### T5 — Documentation (implementor-light)

- `site/` operator guide section "Disk usage" (what counts, how often, cost, how to turn it off), configuration
  reference (generated by T2), API reference (generated by T3); ADR-0121 status to Accepted with evidence;
  `docs/TRACEABILITY.md` rows; `docs/LIMITATIONS.md` (figures up to one interval old; hard-link and tmp attribution
  rules; non-Linux nodes have no I/O priority); CHANGELOG.
- **Done when:** `make site-check` green.
