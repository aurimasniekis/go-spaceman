# Retention and export

SpaceMan keeps a space's recordings, transcripts, attachments and human actions until their **retention period** has
passed, and lets space admins **export** a space's records and files as one archive.

## Retention periods

Retention periods are [limits](/guide/limits): the installation sets a default for each in the `limits:` section of
the configuration file, and a space may override any of them on its **Limits** page, with the API
(`PUT /spaces/{id}/limits`), the CLI (`spaceman limits set`) or Terraform (`spaceman_space_limits`). Every default is 0,
which keeps the data until someone deletes it or the space is purged.

| Period | Configuration key | What is deleted once it has passed | What is never deleted |
|---|---|---|---|
| Recording retention | `limits.retention_recordings_days` | central's copy of a run's terminal recording, counted from the end of the run | the recording of a run that is still active; the node's own copy (the node prunes that with its journal, see `journal_retention` in [configuration](/reference/configuration)) |
| Transcript retention | `limits.retention_transcripts_days` | a run's stored native transcript, counted from when it was stored | the run's usage record |
| Attachment retention | `limits.retention_attachments_days` | an attachment older than the period whose items are all finished: done or rejected inbox items, unchanged for the period, with no open task or human action linked to them | an attachment that an open inbox item, or an item linked to open work, uses |
| Finished human-action retention | `limits.retention_human_actions_days` | a resolved, cancelled or expired human action (with its comments and notifications), counted from when it finished | an action that an open task, an open follow-up or an open inbox item refers to, or whose response was not acknowledged yet |

What an [inquiry](/operators/inquiries) leaves is not under these periods: its text, and central's transcript and
recording of its run, are deleted 30 days after it ended.

The audit log has its own, installation-wide period, `retention.audit_days` in the configuration file (0, the default,
keeps it forever; otherwise at least 30 days). It cannot be set per space.

Changing a space's retention periods needs the `retention:write` permission, which only admins hold: a shorter period
deletes data. The worktree retention period (`limits.worktree_retention_days`, 0 by default, up to 36,500 days) needs it
too. It is the number of days after its work finished that a worktree SpaceMan created may be pruned: every task of the
worktree's run is done or cancelled and the run has ended, counted from the later of the run's end and the tasks' latest
finish time.

The daily pass reads it in its own step (it is not in the table above, which lists data deletions). For each space with
a value above 0 it asks the node to remove the worktrees of finished work that finished at least that many days ago,
oldest first (ones the node refused at their current state last), at most 10 per space and 50 per pass (the next pass
continues, starting at a different space). The node checks every worktree again and refuses one with uncommitted
changes, untracked files or commits no remote has; central never asks for one a live run holds. Worktrees without an
owner task, those with a failed or open task (or a task without a finish time) and a space whose node is too old are
left alone. A refused worktree is tried again on the next pass. The pass's count `worktrees` is the number removed.
Other limits on the same page stay editable by the space's operators.

The same pass also sends each space's control a message asking it to tidy the space's repositories, once per
`limits.worktree_cleanup_message_days`-day period when that limit is above 0 (it is 0, never, by default; set it to 7 for
a weekly message; any space can override it, and it needs no `retention:write`, because the message removes nothing).
It is sent only when the space has a finished worktree that the node has not refused, once per period even across restarts, and counts nothing in the pass's `deleted` counts. See
[Repositories](/guide/repositories#the-weekly-cleanup-message).

Uploads that no item ever used are still collected after a day by the hourly attachment collection, whatever the
retention period.

A file [handed to the requester](/guide/agent-tools#files-for-the-requester) of a task is in use: the hourly collection
leaves it alone. The daily pass deletes it only when the hand-over is at least 30 days old and older than the space's
attachment retention, the task finished before that period, no open inbox item is linked to the task and nothing else
uses the file. A space that keeps attachments forever keeps these too. After a take-back, a file that nothing else uses
stays for another 24 hours.

## Scratch folders of ended runs

Claude Code keeps a scratch folder for each session outside the instance's folder, in
`<tmp>/claude-<uid>/<working folder>/<session>` (`<tmp>` is `CLAUDE_CODE_TMPDIR`, else `/tmp`), and it can grow to many
gigabytes. The same pass removes a session's scratch folder once its run has ended for good, within about an hour and
without waiting for `instance_retention`: nothing of SpaceMan's will resume the instance and its task is done or
cancelled, or the run's worktree is gone. A run without a task and outside a worktree counts once it has ended longer ago
than `instance_retention`. Only a session SpaceMan recorded at a launch is removed; other folders there, such as your own
Claude Code sessions, stay. `instance_retention: 0` turns this off too, and it needs a central of the same release or later.

The agent must see the folder: a `/tmp` private to another systemd unit (`PrivateTmp` with the separate runner host) is
not visible to it. Set `CLAUDE_CODE_TMPDIR` to a folder in the data directory and pass it through
(`harness.env_passthrough`) to have these folders removed and counted in [disk usage](/operators/disk-usage).

## Ended instances' folders on the node

Each agent instance has a folder on its node with the harness's configuration, caches, saved attachments and local
transcripts. The node agent deletes it once the instance's last run ended longer ago than `instance_retention`, a setting
of the **node agent** ([configuration](/reference/configuration), 24 hours by default), not a limit of the space:

```yaml
instance_retention: 24h      # 1h to 1 year; 0 keeps every folder
```

The agent reads its configuration when it starts, so restart it after a change. A pass runs every hour (the first one 10
to 20 minutes after the agent starts) and deletes at most 50 folders, slowly and at idle I/O priority, so a backlog clears
over several passes. The node asks central about each folder first. Kept, whatever their age:

- instances with a program still running on the node, whatever is recorded about its run, and every folder while the
  node can't tell which programs are running;
- instances with a run that was on another herdr-core than the one the node uses now (another core ID), unless that core
  reported that the run ended: its program may still be running there. This lasts as long as the node's journal keeps
  ended runs (`journal_retention`, 30 days by default);
- instances that may run again: a live run, a usage-limit wait, an account switch, a relocation of the space, an open
  knowledge-base session, control, a dream's own instance, or a run that holds an unfinished task;
- instances with a transcript or recording central has not stored in full, a session with transcripts in two project
  folders, or role memory it has not acknowledged;
- instances with a transcript over 64 MiB, because central keeps only its start, and instances with Codex sessions, which
  are never uploaded;
- instances whose transcripts a scheduled dream still has to read, reduced to those transcripts when nothing else on this
  list applies (see below);
- every folder, while central is not reachable or older than this release.

Only the instance's own folder goes: worktrees, repositories, role memory and recordings are elsewhere and stay. After
that the instance's old conversation can't be resumed, and the transcripts of Claude Code's subagents, which are never
uploaded, are gone.

A scheduled dream reads a limited number of files and bytes per run, newest first, so in a busy space many folders wait
for it. Such a folder keeps only what the dream may still read: the transcripts (`.jsonl` files under
`claude/projects`, subagents' included), unchanged and in place. Everything else in it, such as plugins, caches,
configuration and saved attachments, is deleted, under the same checks and limits as a whole folder. The folder itself
goes once the dream has read the transcripts, once the unread ones are older than the node agent's
`dream_unread_retention` (7 days by default and never less than two of the dream's intervals plus a day,
[Dreams](./dreams#what-a-dream-sees)), or when the node's journal forgets the
instance's runs (`journal_retention`). A launch that names such an instance gets its configuration written anew.

Each pass writes one log line, `instance folders pruned`, with the number of folders deleted (`folders`) and reduced to
their transcripts (`reduced`), the bytes deleted (`bytes`, of which `reduced_bytes` from reduced folders) and how many
folders were kept for each reason. A reduced folder still counts as kept for `dream`. Reductions take at most half of a
pass's folders, so full deletions don't wait behind them, and passes take turns at which space they start with.

## The daily pass

One retention pass a day applies every period, in every space, on central's shared deadline timer: nothing polls per
space. The first pass runs ten minutes after central starts when none ran before, then a day after the previous one
started. Administrators see the installation defaults, audit retention, the next pass and recent passes on the
**Backups** page, and can run a pass at once (**Run a pass now**, or `spaceman system retention run`; it needs a
recent step-up).

- Every deletion is audited (`recording.deleted`, `transcript.deleted`, `attachment.deleted`, `human_action.deleted`,
  `audit.pruned`, by the system actor `retention`) and recorded in the change feed, so open pages update.
- Files are removed before the database change is recorded, never inside a database transaction.
- Nothing is deleted while central was restored from a backup and the restore is not acknowledged yet: the pass waits
  until an administrator has looked at the restored installation.
- Deleted data comes back only by restoring a backup.
- A pass you start by hand runs synchronously, so it returns only when it is done. The worktree step waits up to 30 seconds
  per space for the node's answers, and a pass asks for at most 50 removals in at most 50 spaces' turns: in the worst case
  (every node slow) a manual pass can take about 50 × 30 seconds, roughly 25 minutes.
- A deleted recording stays deleted even if the node still holds it: central acknowledges what the node ships for it without
  storing it. The node then counts its own copy as fully shipped, so its journal prune may remove that copy.

### Audit retention and the hash chain

When audit retention deletes the oldest events, SpaceMan records the sequence and hash of the last deleted event.
**Verify chain** then checks the chain from the first retained event onwards, so tampering is still detected. The
newest event is never deleted. A consumer that reads the audit log forward (`GET /audit?after=<seq>`, see
[Access and audit](/operators/access#audit-log)) and whose position is older than the retained events gets a `gap`
in the response, like the change feed's gap event.

## Recording size

Each run's terminal recording is bounded on the node by the space's `recording_quota_bytes` limit (default 512 MiB,
1 MiB to 64 GiB). The node receives the bound with the launch; when a recording reaches it, the recording ends with a
truncation record and the run is unaffected. Runs already started keep the bound they started with. A node agent older
than this release ignores the setting and keeps 512 MiB.

## Exporting a space

Space admins export a space from the **Export** button on its overview, with the CLI
(`spaceman space export download --space payments --out payments.zip`), or with `GET /spaces/{id}/export`. The archive
is a ZIP file:

<Shot name="space-export" alt="The Export this space dialog: what the archive holds, a warning that it is not encrypted, the size estimate and the space's export limit" caption="Exporting a space" />

| File | Holds |
|---|---|
| `manifest.json` | the format (`spaceman.space-export/v1`), who exported it and when, counts, and every file with its size and SHA-256 |
| `README.txt` | the layout and the warning below |
| `space.json` | the space |
| `inbox_items.jsonl` | inbox items, one JSON object per line |
| `tasks.jsonl`, `task_dependencies.jsonl`, `task_blockers.jsonl` | queue tasks and how they relate |
| `human_actions.jsonl`, `human_comments.jsonl` | human actions with their requests and responses, and their comments |
| `messages.jsonl` | messages between agents, control and operators |
| `inquiries.jsonl` | who asked [inquiries](/operators/inquiries), when and how they ended, without their text |
| `attachments.jsonl`, `attachment_refs.jsonl`, `attachments/<id>` | attachment metadata, which item uses which, and the content |

::: warning The archive is not encrypted
Unlike backups, an export is meant to leave SpaceMan, so it is plain JSON and files. It holds the space's content as
SpaceMan received it (bodies and attachments are untrusted content) and no credentials, tokens or sealed secrets. Store
and share it like the data it holds. Central streams it straight to you from one consistent snapshot and keeps no copy.
:::

Recordings and transcripts are not part of an export; download them per run. `GET /spaces/{id}/export/summary` (the
dialog, or `spaceman space export summary`) shows the counts, the estimated uncompressed size and the space's export
limit, `export_max_bytes` (default 2 GiB). An export over the limit is refused before it starts. Every export is
audited (`space.exported`).
