# Design note: acknowledged final usage reports, and no change entry for a repeat report

- **Status:** amended after the Opus review, 2026-12-01 (§6 answered). Phase 1 of the task from the #461 review: no code changes yet.
- **Phase 2:** implemented as ADR-0112. One deviation: `usage_finals` also has `created_at`, because `updated_at` moves
  with every resend and could never reach the 30-day drop.
- **Base:** `next/v0.1.21` at 533dc643. Every **[code]** fact below was read there.
- **Outcome wanted:** (1) a lost final usage report is recovered, so `run_usage.final` becomes 1 and the run's last
  growth is booked; (2) a usage report that changes nothing writes no run change entry.

## 1. What exists today [code]

### 1.1 Delivery

- The node sends `usage.report` (`proto.TypeUsage`, minor ≥ 2) twice:
  - after each idle, debounced 30 s (`usageKick`, `internal/agent/usage.go:180`), with `Final: false`;
  - once when the run ends (`usageFinal`, `internal/agent/usage.go:197`, called from `runEndHooks`,
    `internal/agent/exec.go:845`), with `Final: true`.
- Both ignore the send error (`_ = a.send(...)`). Neither is journaled, so nothing sends a report again.
- Central's hub spawns `Usage.Report` and answers nothing (`internal/fleet/hub.go:774-783`). `Report` returns
  nothing and only logs a failed transaction (`internal/usage/usage.go:139-182`). The hub's interface is
  `Report(ctx, nodeID, rep)` with no result (`internal/fleet/hub.go:267`).
- Reports are cumulative (whole-run totals). A lost idle report is made up by the next one. A lost **final** report is
  never made up: `run_usage.final` stays 0, and the growth since the last idle report is never booked into the ledger.
- Ways to lose it: the connection is down when the run ends (`a.send` fails, or `protocolAtLeast` is false and the
  send is skipped); the frame is written but the connection drops before central reads it; central reads it but the
  `usage.report` transaction fails (busy, shutdown). No loss has been observed; this is a gap, not an incident.
- The transcript upload that follows the final report is already acknowledged and resumable
  (`transcript_uploads` in the node journal, `transcript.ack`, `resumeTranscripts` after each welcome).

### 1.2 Change entries

- `Report` upserts `run_usage` (`UpsertRunUsage`, `internal/store/queries/usage.sql:1`), books the delta into the
  ledger only when the row kept the report (`kept > 0`), then **always** records a `run updated` change entry
  (`internal/usage/usage.go:177`). Each entry makes open UI tabs refetch the run.
- `kept` is 0 only when the row is final (or a Harbor Pilot rule refuses). For a non-final row, SQLite counts an
  `UPDATE` that writes the same values as a changed row, so an identical repeat report gives `kept = 1` and also
  rewrites `updated_at`. Skipping the entry when `kept == 0` therefore covers only reports after the final one; a
  repeat idle report needs the comparison in §3.

## 2. Options for the lost final report

| | A. Ack + node resends the final report (recommended) | B. Central retries (asks the node) | C. Central derives final usage from the uploaded transcript |
|---|---|---|---|
| Who notices the loss | The node: the final report stays unacked in its journal | Central: an ended run with `final = 0` after a grace | Central, when the transcript is stored |
| New protocol | `usage.ack` (central → node), minor 18 | A `usage.request` command plus the existing report | None |
| Node state | One journal table, like `transcript_uploads` | None new, but the node must still find the run's transcript, maybe long after it ended | None |
| Covers | Every harness (an `unavailable` final report too) | Every harness, if the node still has the run | Claude Code only, and only up to 64 MiB (`TranscriptMax`) |
| Precedent | `memory.renamed` / `memory.renamed.ack` (ADR-0093), `transcript.ack`, KB and relocation resends | Deadline jobs at central | None: the transcript parser lives in the node (`claudeUsage`) |

- **B** puts a deadline job and a new command at central to fix a problem the node already knows about, and still
  needs the node to rebuild the report from its transcript, which a node restart or a space cleanup may have moved.
- **C** would duplicate the transcript parser at central, double-count with a final report that did arrive unless both
  paths share the ledger mark, and leave Codex and truncated transcripts out.
- **A** follows the pattern the node already uses for every report that must arrive. The rest of this note designs A.

## 3. Design (option A)

### 3.1 Protocol (minor 18)

- New message `usage.ack` (`proto.TypeUsageAck`, central → node, minor ≥ 18):
  `UsageAck{RunID string; Final bool; Error string}`. It answers a **final** report only; idle reports stay unacked
  (the next one makes them up, and acking each would double the traffic for nothing).
- Central acks once the report is settled: stored (the transaction committed, including "already final, nothing
  kept"), or refused for good (the run is unknown or not this node's, an invalid source, too many models): `Error`
  says why, and the node stops either way, as with `memory.renamed.ack`.
- Ack with `Error` only when the refusal is certain: `sql.ErrNoRows` for the run, a node mismatch, or a validation failure
  (invalid source, too many models). Any other error (a busy database, a canceled context, a failed `GetRun`) is not a
  refusal: no ack, the node sends again. Today `usage.owned` maps every `GetRun` error to "not assigned"; phase 2 must
  split that into not-found / mismatch (refuse) and other errors (transient, no ack).
- Central does **not** ack when the transaction fails: the node sends again (§3.3). `usage.Service.Report` returns
  `(final bool, err error)` (or an ack value) so the hub can decide; `usageWithBudgets` passes it through.
- `MaxMinor` becomes 18; `TestAgentMaxMinorPinned` and `agentMaxMinor` move with it. Below 18 nothing changes on
  either side (a node at 17 or below keeps the fire-and-forget send; central never sends `usage.ack` to it).
- Mixed fleet: when the session's protocol minor is below 18 (an old central), the node sends fire-and-forget, as today,
  and marks the row acked at once, so it never holds run retention for an ack that cannot come. A run that ends while
  disconnected stays journaled unacked; the first welcome decides: minor ≥ 18 resends, below 18 marks it acked.

### 3.2 Node journal

- Migration `0011_usage_finals.sql` in `internal/agent/migrations`:
  `usage_finals(run_id TEXT PRIMARY KEY, report_json TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
  next_at INTEGER NOT NULL, acked INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL) STRICT, WITHOUT ROWID`.
- `usageFinal` builds the report as today, **stores it first** (`ON CONFLICT DO NOTHING`: the first final report of
  a run wins), then sends it. The stored JSON is what is resent, so a resend does not depend on the transcript still
  being there and cannot report more than the first final report did.
- Size: one report is bounded (≤ 50 models, a short note, two windows), so a row is a few KiB.
- Retention follows `transcript_uploads`: `deleteEndedRun` (`internal/agent/prune.go`) keeps an ended run's row while
  its final report is unacked, and deletes the acked `usage_finals` row with the run. An unacked row older than 30 days
  stops holding the run back and is dropped with one warning, so a node that can never reach central does not keep
  them forever.

### 3.3 Resend

- After every welcome at minor ≥ 18: `resendUsageFinals` sends every unacked row (next to `resumeTranscripts`).
- The resend timer stops on disconnect and restarts after the next welcome, so it never fires into a dead connection.
- While connected: one timer per agent (not per run) wakes at the earliest `next_at`; a row's `next_at` moves out
  1 min, 2, 4, … capped at 30 min after each send. This covers a frame lost on a live connection and a failed
  transaction at central, which a reconnect would never trigger.
- `usage.ack` for a known run marks the row acked (with or without `Error`); an ack for an unknown run is ignored.
- Side effect: a late resend books its delta into the hour bucket of the resend (arrival time), not of the run's end, and
  under the run's account (`runAccount(r)`: the account of the run's launch spec, not anything in the report). Hourly series can therefore show the last growth of a run later than it
  happened; totals are right.
- Windows in a resent report may be old: central already drops windows older than its validation bounds
  (`validWindow`), and `account_windows` keeps the newest observation, so a late resend cannot move them back.

### 3.4 Central side: idempotent, no double booking

- A resent final report that central already stored hits a final row: `UpsertRunUsage` keeps nothing, the ledger books
  nothing, and (with §3.5) no change entry is written. Central acks it.
- A resent final report whose first copy was lost is stored as usual: the row becomes final and the ledger books the
  delta against the run's mark (`countedFor`), so growth booked by earlier idle reports is not booked again.
- A late idle report that arrives after the final one (concurrent sends) still keeps nothing, as today.

### 3.5 No change entry for a report that changes nothing

- In the `usage.report` transaction, a report is "unchanged" when the stored row already has the same `source`,
  `models_json`, `estimate_json`, `transcript_bytes`, `final` and `note`. Implementation: add that comparison to the
  upsert's `WHERE` as `((A) OR (B)) AND (row) IS NOT (excluded row)`, where (A) and (B) are the existing conditions
  (not final; the Harbor Pilot replacement branch) and the row-value `IS NOT` compares NULLs as values. The comparison
  must wrap both branches, so an unchanged report is refused on the HP-replacement path too. `kept` is then 0 for an
  unchanged report and `updated_at` is not rewritten.
- `models_json` is compared as text, so the node must encode it deterministically (a fixed model order, stable key
  order). Phase 2 confirms that (`claudeUsage`, `internal/agent/usage.go:116`, sorts the models) and tests the same report built twice; a different order
  would only cost one extra change entry, never a wrong total.
- `kept == 0` now means either "the row is final (or HP refused)" or "unchanged"; the two need different handling.
  The transaction must read the row's `final` (a `RETURNING final` on the upsert, or a read in the same transaction)
  and, when `kept == 0` and the row is not final, record the account windows (`recordWindows` writes no change entry;
  today windows are recorded only with a kept report, so a repeat report whose windows moved would lose them). When
  the row is final they are not recorded, as today. Either way: no ledger booking and **no change entry**.
- Windows from an `unavailable`-source report: they count the same way (the window data is independent of the usage
  source), except where `validWindow` rejects them; phase 2 pins this with a test either way.
- `limits.OnUsage` (budgets) still runs; it reads the stored usage and warns at most once per budget.

### 3.6 What is not covered

- A node killed between the run's end and the journal write in `usageFinal` still loses the final report, as it
  loses the memory flush and transcript upload today (the end hooks do not survive a crash before they run). The
  adopted-run path (`endPending`) already runs `runEndHooks` once more after a restart for a program that ended while
  the agent was down; that path gets the journaled report too.
- Runs that ended before the upgrade keep `final = 0` if their report was lost; no backfill.

## 4. Tests (phase 2)

- **Lost final report recovered (node + central, `internal/app` e2e with the in-process agent):** drop the first
  `usage.report` with `final = true` (a hub hook or a node send filter), end the run, reconnect; assert
  `run_usage.final = 1`, the ledger holds the full delta once, and the journal row is acked.
- **Lost on a live connection:** central's report transaction fails once (injected error); the timer resend stores it.
- **Resend after storing:** the ack is lost; the resend is acked, books nothing and writes no change entry.
- **Refused for good:** a report for another node's run gets an ack with `Error`; the node stops resending.
- **Repeat report writes no change entry (`internal/usage`):** the same idle report twice → one change entry, the second
  `kept = 0`, `updated_at` unchanged; a report after the final one → none; a repeat with new windows → windows
  stored, no change entry.
- **Old peers:** a node at minor 17 against central at 18 and the reverse: no `usage.ack` sent or expected, reports
  stored as today. Mixed-fleet retention: a node against an old central (minor < 18) marks the row acked at once and
  does not hold `deleteEndedRun`; a run that ended while disconnected stays journaled, and the first welcome at minor
  < 18 marks it acked, at ≥ 18 resends it.
- **Upsert `WHERE`:** an unchanged report is refused on both branches, the ordinary one and the HP-replacement one; a
  changed report passes on both.
- **Ack on errors:** `GetRun` returning `sql.ErrNoRows`, a node mismatch and an invalid report are acked with `Error`; a
  `GetRun` failure other than `ErrNoRows` and a failed transaction are not acked.
- **Resend timer:** stops on disconnect, restarts after the welcome.
- **Late resend:** books into the resend's hour bucket under the run's account.

## 5. Documents to update in phase 2

- `docs/DECISIONS.md`: an ADR for the ack and resend (next free number when the implementation lands); not
  security-relevant (no relaxation; the ack carries only a run ID and a refusal reason).
- The `MaxMinor` comment in `internal/proto/proto.go` (minor 18), `CHANGELOG.md`, `docs/TRACEABILITY.md`
  (SM-REC-005 evidence), and `site/` pages that describe usage delivery.

## 6. Decisions (control, 2026-12-01)

1. Option A (ack + node resend): approved.
2. Ack final reports only.
3. Resend backoff 1 min → 30 min cap; unacked rows dropped after 30 days.
