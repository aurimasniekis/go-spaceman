# Changelog

All notable changes to this project are documented in this file.
The format is based on [Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/), and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- An attached Markdown file (.md or .markdown) opens rendered in a viewer, wherever attachments are listed, in the web UI and the Telegram Mini App; the download stays. A link in a text opens it too when the link's text is the file's name. Files over 512 KB are only offered as a download.
- Control and the operators each get one message about a Claude Code run that got its prompt but has had no status for 10 minutes, with what to do about it. The control watchdog's state for such a control says `no_status` instead of `busy` (ADR-0133).
- An MCP client can hand over a file: the tool `create_attachment_upload` (`POST /spaces/{space_id}/attachment-uploads`) returns a one-time upload URL with a ready `curl` command. The upload needs no API token, and its bytes don't pass through the model. It answers like `upload-attachment`, and the `id` works wherever `attachment_ids` is taken. The URL is for one file of the given name and size, works once and for 10 minutes. The operations that take `attachment_ids` say how to get one, and the refusal of a too long inbox item body points to attachments. It needs an API token with `attachment:write`; agents inside a space keep using `spaceman_attachment_upload` (ADR-0134). Restoring central from a backup drops the open upload URLs. Central applies migration 0104, which is forward-only.
- The server side of connecting MCP clients such as ChatGPT and Claude to `/api/v1/mcp` with OAuth, off by default (`mcp.oauth.enabled`, ADR-0135). **The web UI's consent page is still missing, so clients can't finish connecting yet.** Their user signs in, chooses spaces, viewer or operator access and a life of 30, 90 or 366 days; the client never gets more than its user has, works on this endpoint only, and dangerous tools still need another person's approval. ChatGPT, Claude, Claude Code and Visual Studio Code may ask by default; others are listed in the configuration. Restoring central from a backup ends every connection. Central applies migration 0105, which is forward-only.
- An inbox item lists the files taken back from the requester: `requester_files_taken_back` holds the task, the attachment ID and the time, for the task the item is linked to now. It gives no access to the content, and a file handed over again leaves the list (ADR-0132).

### Changed

- **A status change keeps an inbox item's link.** Before, a change that didn't name `linked_kind` and `linked_id` removed the link, so an item marked done lost the files handed over for its task. This holds for the API, `spaceman_inbox_set_status`, the web UI, Telegram, `spaceman inbox set-status` and cross-space requests. To remove a link, send `unlink: true` (CLI `--unlink`). While the linked work is open, retention now keeps the attachments of such an item, and an `attachment:read_own` or `queue:read_own` token keeps what the link shows it. Links removed before stay removed.
- Every answer with one inbox item has `requester_files`, also when it is empty. The inbox list still leaves it out.
- Addresses below `/.well-known/`, and `/oauth/authorize`, `/oauth/token` and `/oauth/revoke`, answer 404 instead of the web UI's page while OAuth for MCP clients is off.

### Fixed

- The MCP endpoint's 401 for an invalid or expired API token now has the `WWW-Authenticate` header; it was missing.
- A Claude Code run whose program never reports a status (it stops trying when the terminal answers its question at the start too late) no longer goes unnoticed (ADR-0133). SpaceMan learns from Claude Code's hooks when its turns start and end, so it gets message notices and watchdog reminders at its prompt, its turns count, and everything that waits for an idle run works. After an interrupt, which Claude Code's hooks don't mention, such a run has no status after 5 minutes instead of looking busy for good. Nothing is typed in the middle of a turn known this way, also with `notice_while_working` on. A run that reports its status works as before, and inquiry runs get no new hooks. The node agent adds the hooks, so upgrade it too; runs started before that don't have them. While the node agent is down, the added hook delays a prompt by about 2 seconds, also in a run that reports its status.
- Such a run keeps its conversation when it is stopped, restarted or crashes: a turn known from the hooks or a SpaceMan tool call now shows that it got its prompt. Before, it started over in a new one. The tool call counts with older node agents too.
- A message notice or reminder that waits while the node updates the run's memory checkout is checked right before it is typed. Before, it could still be typed into a dialog that opened during the wait.

## [0.1.35] - 2026-12-29

This release lets agents hand files to whoever filed a request, makes the run list reach every run of a space, and fixes
how the folders of older runs are recognised and how refused recordings and usage limits are handled. **Upgrade central
first, then the node agents.** Central applies migrations 0102 and 0103, both forward-only: take a sealed backup first,
because going back to v0.1.34 needs the snapshot made before the upgrade. The node agent's journal and the node protocol
(minor 23) do not change. Read
[Upgrade and rollback](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md#version-notes-v0135)
before you start: a narrowed token can now refer to fewer files, and automatic worktree clean-up can remove folders of
older runs.

### Added

- The run list reaches every run of a space. `GET /spaces/{space_id}/runs` returns `next_cursor` while there are older runs and takes it as `cursor`, `spaceman run list` has `--cursor` and `--all`, and a space's **Run history** has **Show older runs**. Without a cursor the answer is what it was: the newest runs and every live one.
- Agents can hand a file (a screenshot, a report) to whoever filed the request: `spaceman_requester_file_share` hands over one attachment for a task, and the task and the inbox items linked to it list it in `requester_files`. Nothing is handed over without this step. Control, or anyone with `queue:write` through `DELETE /spaces/{space_id}/tasks/{task_id}/requester-files/{attachment_id}`, takes a file back; both are audited. A handed-over file is kept at least 30 days, whatever shorter attachment retention the space has. It is on in every space (ADR-0132). Central applies migration 0103, which is forward-only.
- The web UI shows handed-over files on the inbox item and the task, apart from their attachments, with the caption, time and run that handed each one over; images open in the image viewer, and someone with write access can take a file back after a confirmation. `spaceman task take-back-file <task> <attachment>` does the same from the command line. `requester_files` entries carry `handed_over_by` (the run), except for callers without `queue:read` (on a task) or `inbox:read` (on an item).
- The permission `attachment:read_own` lets a narrowed API token read only the files handed over for the inbox items it filed; every other attachment is not found. Existing narrowed tokens don't get it: issue a new token with it, which doesn't see the items of the old one. A service that files inbox items and wants the handed-over files needs a new token with `attachment:write` and `attachment:read_own`, which come in addition to the permissions it already has (`inbox:write`, `inbox:read_own`, `queue:read_own`). Own-only reads belong to the token that filed the item, so let the old token finish its open items.

### Changed

- **Stricter check of attachment references (security-relevant, ADR-0132).** A caller without `attachment:read` can put only files it uploaded itself, with the same API token, and files handed over for the inbox items it filed in `attachment_ids` of inbox items, tasks, messages and human actions; any other ID is refused like an unknown one. In short, a narrowed token without `attachment:read` can now refer only to files it uploaded itself or may read. Files uploaded before the upgrade count as nobody's own: upload them again. Nothing changes for callers with `attachment:read`, which every whole role includes, or for agents.
- **Stricter access check when a task is created from an inbox item (security-relevant).** `from_inbox_item` (`create-task`, `spaceman task create --from-inbox`) now needs read access to the item: `inbox:read`, or `inbox:read_own` when the same API token filed it. Otherwise the answer is the same 404 as for an unknown item and nothing is created. Every whole role includes `inbox:read`, so only narrowed tokens can notice.
- The admin MCP's `list_runs` pages through the API, so it reaches runs older than the newest 500. It still returns 20 rows by default; the live runs older than those come on top of the first page, `limit` goes up to 500 instead of 100, and the answer no longer has `total` or `total_at_least`.
- Central sums up the recordings it refuses for runs it has no record of (those of a purged space) in one warning per node connection, with their number and space IDs, instead of one warning for each. A refused run that exists is still warned about, now with the run and space IDs.

### Fixed

- A worktree or repository folder keeps its owning run however old it is, so automatic worktree clean-up now recognises folders of older runs (at most 10 per space and pass). In a space with many runs (more than 1000 for the worktree list, 500 for the Repositories page), older ones showed as made by hand. Finished worktrees of those runs now count as SpaceMan's own: where `worktree_retention_days` is set, the next daily passes can remove them, and the clean-up message counts them as finished. The node's checks before a removal are unchanged.
- The web UI's run history no longer stops at the newest 200 runs without saying so.
- The node agent no longer warns that a transcript holds no usage-limit record when Claude Code writes the record shortly after its hook: it looks again after 30 seconds.
- A usage limit hit by a resumed session is no longer stored on the run before it, when the session was resumed while the node agent still looked at that run's transcript. Central then also held the earlier run's account, which can be another one.
- A recording central refused (while it ran on a wrong backup) is shipped again once the node connects to the right database, instead of being deleted with the run after `journal_retention` without having reached it, also when the run ended meanwhile. The node agent now keeps central's answer that it will never store a recording only for the connection, and asks about each such run once on the next one.
- The Repositories page shows each repository's own run for a worktree folder; two repositories with a branch of the same name both showed the newer run.
- The worktree list and the Repositories page no longer read the launch data of every run of a space to find who owns a folder: with 20,000 runs of 16 KiB launch data, a worktree list spent 1.3 s on it, now a few milliseconds for a handful of folders. Central applies migration 0102 (an index), which is forward-only.
- A node agent started after a space was purged now deletes that space's old runs after `journal_retention`. Before, their journal rows and recordings stayed until the agent had connected a second time.
- Deleting a schedule in the web UI no longer reports an error for a delete that worked, and the list refreshes.

## [0.1.34] - 2026-12-27

This release adds GitLab events by webhook, read-only inquiries from outside (off by default), fair sharing of a full
node's worker slots with reservations, and clean-up of old scratch files, and it hardens relocations, restores and the
connections between central and the node agents. **Upgrade central first, then the node agents.** Central applies
migrations 0086 to 0101 and the node agent's journal 0013 to 0016, all forward-only, and the node protocol is now minor
23: take a sealed backup first. Read
[Upgrade and rollback](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md#version-notes-v0134)
before you start: some fixes need the runner host restarted, unread dream transcripts are now given up after 7 days by
default, and the Terraform provider needs a newer release for the new settings.

### Added

- Administrators can reserve a node's worker slots for a space (`spaceman node reserve-slots`, the Nodes page); the Nodes and Limits pages show who uses, holds and waits for slots, and new `spaceman_node_slot_*` metrics count it. A `node_full` refusal says how many spaces go before and whether other spaces' reserved slots are in the way, and the watchdog reminds control only of a slot its space can use. Migration 0099 (an index) is forward-only.
- **Pages for read-only inquiries (ADR-0130).** A space lists its inquiries, shows a held answer with what the scan found
  for release or denial, and lets installation administrators set it up and confirm its account. A held answer's human
  action links to its page. The list of the API tells who asked to a web session only.
- **What an inquiry leaves is deleted after 30 days (ADR-0130, security-relevant).** Central deletes the transcript and
  recording of an inquiry run, a node the run's folders and recording, also while it can't reach central. Deleting a
  space deletes its inquiries on the nodes too; a node that fails to is named on the Attention page. A space export
  lists inquiries without their text. Guides for operators and integrators.
- **`dream_unread_retention` on the node agent (ADR-0027), 7 days by default.** A transcript that no dream has read within
  it is skipped: it is no longer offered and no longer holds its instance's folder, and the next dream says how many were
  skipped. The age counts from no earlier than the first start with a limit, anew after the agent was stopped for more
  than a day, and for a dream on a schedule the limit is never less than two of its intervals plus a day. `0` keeps the
  previous behaviour (until `journal_retention` ends). Journal migration 0015.
- **The Nodes page warns when a node's clean-up is held back (ADR-0126).** A live program that no journaled run accounts
  for keeps ended instances' folders from being removed; the node now says so, not only in its log.

- **The node removes the scratch folders of runs that ended for good (ADR-0126, node protocol minor 23).** Claude Code's
  per-session folders under `<tmp>/claude-<uid>` go within about an hour once the run can't be resumed: its task is done or
  cancelled, or its worktree is gone. Only sessions SpaceMan recorded from this release on; `instance_retention: 0` turns
  it off, and it needs both central and node upgraded. Journal migration 0014.
- **Spaces share the worker slots of a full node in order (ADR-0131).** The next free slot goes to the waiting space with the
  fewest running workers there, then to the one that has waited longest. A refused launch by control or of a parked run
  records the space's place, so asking in a loop gains nothing; SpaceMan holds a free slot for five minutes and resumes the
  parked run or messages control. A run that SpaceMan restarts or moves to another account keeps its slot. Nothing running is
  stopped, and nothing changes while no node is full. Refusals for want of a slot start with `node_full`. Migration 0096
  (forward-only).

- **Attention notice for webhook sources (ADR-0129).** Installation administrators see a GitLab webhook source that keeps
  failing, is silent although it used to send, or loses events to a budget, once per source and cause, until the cause is
  gone. `GET /attention` has a new section `webhooks`. Migration 0092.

- **Agents can wait for GitLab pipelines and merge requests (ADR-0129).** `spaceman_wait_for` has the kinds
  `gitlab_pipeline` (by commit, merge request or pipeline ID) and `gitlab_merge_request` (merged, closed, approved, new
  commits). A success counts although the subscription drops it, a retried pipeline does not answer with its old result,
  and equal projects of two webhook sources stay apart. Migration 0091. Untried against a live GitLab.

- **The web UI manages GitLab webhooks (ADR-0129).** Installation administrators add sources under Events → GitLab webhooks,
  with the setup steps for GitLab, the secret shown once, the reasons of refused requests, rotation, mode change, grants and
  recent events. A space sees the sources it may use and subscribes to them; a subscription shows what waits or expired,
  its confidential setting and, for administrators, a button to move it to a newer template version. Untried against a live
  GitLab.
- **GitLab webhook sources can be managed (ADR-0129, security-relevant).** Installation administrators create, change,
  enable, disable, rotate and delete them and grant spaces their projects, over the new API under `/webhook-sources`
  (step-up for every write) and with `spaceman event webhook`. A space reads the sources it may use under
  `/spaces/{space_id}/webhook-sources`, without hook IDs. Subscriptions gain `include_confidential`, which only an
  installation administrator turns on (publishing a template holds such a following subscription at its version, and a
  space's own list of recent events leaves confidential ones out), and the nine GitLab templates are now seeded. Administrators
  get each source's full URL where `webhooks.public_base_url` is set. Secrets are shown once. Refused
  requests are summed up in the audit log. No part has been tried against a live GitLab.
- **Central cleans up after GitLab webhooks and reports on them (ADR-0129).** Hourly it deletes event bodies nobody waits
  for, message records older than 30 days or over 100,000 per source, expired secrets,
  the per-project last event times of a space's own source older than 30 days (at most 5,000 projects per source are kept), and old or excess quarantine
  entries of webhook subscriptions (30 days; 100 and 16 MiB per subscription, 1,000 and 64 MiB per space), and once a day
  repairs wrong running totals. New `spaceman_webhook_*` metrics, among them events lost to a budget and silent sources,
  and an operator guide. A restore no longer resets webhook subscriptions, and disables every webhook source until an
  installation administrator has enabled it again. A space sees that reason, and the restore notice counts the sources. Old delivery history is now deleted in batches. Partly written attachment uploads that a stop
  of central left behind are removed after a day.
- **An event when an inbox item changes status.** SpaceMan publishes `evt.spaceman.inbox.item.status_changed`
  (`spaceman.inbox.item_status_changed.v1`) once for every change of an item's status, with the item's and space's IDs,
  the old and new status, its link, version and correlation ID, so an integration no longer has to poll for it. It never
  carries the title, body or status reason.
- **Filter the inbox by correlation ID.** `GET /spaces/{space_id}/inbox` takes `correlation_id` (exact match, at most
  256 bytes, an empty value is no filter) and `spaceman inbox list` takes `--correlation-id`. It combines with status
  and paging and narrows the counts too; a token with `inbox:read_own` searches only the items it filed.
- **Groundwork for read-only inquiries (security-relevant, ADR-0130).** Runs can have the kind `inquiry`, which nothing
  but central starts. Such a run may use six tools and nothing else, takes no messages, input or terminal takeover, and its
  transcript, recording and terminal open only in a web session with the new permission `inquiry:review` (operators and
  admins). Nothing else resumes its conversation or instance. No new role can be named `inquiry`; a role that has the name
  keeps working. Central's migration 0089 rebuilds the table of runs and is forward-only. It runs before central serves
  and copies every run: about a second at the size most installations have, and in tests with 100,000 runs 12 seconds on a
  normally loaded machine and 127 seconds on a heavily loaded one. It needs free disk space for a copy of the table, and
  central refuses to start the migration, with nothing changed, when there is too little. It is forward-only, like the release's other migrations (see
  [Upgrade and rollback](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md#version-notes-v0134)). Nodes have the locked launch such
  runs need (node protocol 1.22): Claude Code 2.1.317 or 2.1.358 without built-in tools, with fixed settings, its own
  folders and an exact environment. They also have the tools with which such a run lists, reads and searches a space's
  allowed repositories: at one commit, fetched before its program starts, within the level and the denied paths, with
  likely secrets masked and every read recorded by central first. None of it was tried with a real account.
- **A space can be asked read-only questions from outside (security-relevant, ADR-0130).** A token narrowed to
  `inquiry:ask` and `inquiry:read_own` asks with `POST /spaces/{space_id}/inquiries` (`Idempotency-Key` required) or
  `spaceman inquiry ask`, and gets back only what it asked. A run without a shell, file or network tool reads the
  repositories the space allows and answers with evidence, which means "this was read". Central limits questions, takes only answers
  without images, HTML and unlisted links, and blocks an account whose organisation has settings of its own.
  **Off by default:** only an installation administrator turns it on, per space, after confirming the account that pays for it;
  the check with a real account that this confirms has not been done by the project. **Answers leave the installation without
  a person looking at them,** unless they show a likely secret, address, internal name or path, or the space reviews every answer. That scan
  stops accidents, not someone who tries.
- **People review held answers (ADR-0130).** A held answer opens a human action without its text. It is read, and released or
  denied, only in a web session with `inquiry:review`. API tokens, agents, the
  SpaceMan MCP and Telegram can't. New permissions: `inquiry:ask`, `inquiry:read` and `inquiry:review` (operators and admins),
  `inquiry:read_own` (viewers too) and `inquiry:configure` (installation administrators). An operator token that isn't
  narrowed can therefore ask as soon as a space has inquiries turned on. The role name `inquiry` can't be given an
  account pool any more, unless the space has such a role. Migration 0095 adds a table, three columns and indexes.

### Changed

- **Migration 0088 prepares central's database for read-only inquiries from outside (ADR-0130).** It adds tables only,
  and like every migration it can't be undone without restoring the snapshot taken before it.
- **Central has an endpoint for GitLab webhooks (ADR-0129, security-relevant).**
  `POST /webhooks/gitlab/<id>` on the main host answers 404 unless the ID is an enabled webhook source's and the request
  verifies. The Mini App host always answers 404. New setting `webhooks.public_base_url` (environment
  `SPACEMAN_WEBHOOKS_PUBLIC_BASE_URL`), for a public address other than `public_url`, and new metric
  `spaceman_webhook_requests_total`. Your proxy must let that path, and only it, through without sign-in before GitLab
  can reach it.
- **Central delivers GitLab webhook events to subscriptions (ADR-0129, security-relevant).** A space gets an event only
  while a grant covers the event's project (or the source is its own), and confidential events only where the subscription
  includes them. Pulse subscriptions work as before.
- **Migrations 0086 and 0087 prepare central's database for GitLab webhooks (ADR-0129).** Existing event
  connections and subscriptions stay as they are; 0086 rebuilds the table of event connections. Central migrates at its
  first start and writes the usual snapshot before. **Both are forward-only:** v0.1.33 refuses the migrated database, so
  going back to it means restoring data from before the upgrade, not only swapping the program ([Upgrade and
  rollback](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md#version-notes-v0134)).

### Fixed

- **A relocation carries the changes of a sparse checkout.** An export left out changed and new files outside the
  checkout's patterns without a word, although the work was counted as carried. It also keeps a file that is staged
  although it is ignored, and an ignored file in a merge conflict. Upgrade the node agents.
- **A relocation names what it would leave behind silently.** Changes to files marked `assume-unchanged` or
  `skip-worktree` are counted, named and carried by an export. A commit that only a deleted worktree's detached `HEAD`
  has, changes that only its index has, and a folder of a repository or worktree
  that the node agent can't read, block the relocation by name. Git
  repositories inside ignored folders are listed one by one, and a node agent too old to look for nested repositories
  is said to be, both as notes that block nothing (`note` in an issue). Only when the source folder is to be deleted does
  the relocation block first: it says which repositories in ignored folders will be deleted, or that it could not look
  for all of them (also with an older node agent), and a retry confirms exactly that. A block for another reason
  confirms nothing. A retry names the version of the relocation it answers (`version`; the CLI takes `--version`) and is
  refused when that is out of date; a retry without it confirms no such question. With the source folder to be deleted,
  every retry goes back to the check and exports again, and a relocation whose check did not ask stops before it
  finalizes. A cancel discards the destination's copy whatever step a retry went back to, and only that
  copy: it used to delete an older folder of the space there, and the space's auto memory, when the destination had not
  prepared anything yet. An older node agent refuses the new discard and keeps the folder. Releasing a source
  folder never touches a space that has come back to that node, also when the space is archived or moving away: the node
  works on the folder in place only when its own record of leases shows that it is the copy this relocation left, and
  reports `kept` otherwise. The end of a retention touches only the copy under `retained/`. An older node agent can't tell
  and refuses, so its source folder stays where it is. A release that failed can be asked for again, also when later
  relocations exist (`relocation_id`; the CLI takes `--relocation`; the space page lists such folders). A retry after a block while
  finalizing no longer asks the destination for files that are gone, and a node whose `spaces` folder is on another
  filesystem can be a destination. A source folder that was kept is listed on the space page with its node, its path and
  what to do. After central was restored from a backup, releasing a source
  folder of an earlier relocation deletes only the retained copy, and the space page says to look into a kept folder
  before deleting it, because central may not know that the space came back. A move
  whose node agent restarted during a step no longer hangs: central sends the step again, and an export made again
  replaces the files of the first. Migrations 0097
  (rebuilds the table of relocations) and 0098 are forward-only: an older central refuses the migrated database. Node journal
  migration 0016 is forward-only too: going back to an older agent means restoring its journal snapshot. A worktree renamed by hand is
  no longer called a folder of a repository outside the space, and a repository's own worktrees stay its own when its
  status check fails. Upgrade the central server and the node agents.
- **A restore of central ends the relocations that were in progress in the backup.** Such a move went on after the restore: an
  old report of the destination finished it, the space was assigned to an old copy, and the source folder with newer work
  could be deleted. The relocation is now cancelled with the reason "ended by a restore", the space stays on its node, both
  nodes keep their folders, and a new relocation can start at once. The space page lists the folders to look into, and names
  the other nodes that had the space after the backup was taken (`newer_node_ids`; it needs the upgraded node agent). Every
  node's report is kept, so one wrong report does not hide another (migration 0101).
- **A refused worktree says what blocks it.** For a deleted worktree the reason names a leftover lock file, a split
  index, other unknown state, or the folder that keeps SpaceMan from being sure; the settings of a sparse checkout no
  longer block. A worktree folder with files but no `.git` file is said to be that, by the launch and by the removal. What
  a KB proposal check left behind when the node agent stopped during it is removed at the next start. Upgrade the node
  agent.
- **Documented: restoring the same backup twice.** The hint about newer work on another node stays empty for work done
  between the two restores (operator page on relocation).
- **The "Newer work is probably on …" alert can be dismissed** once the work is copied (space page, or
  `spaceman space relocate dismiss-newer-work`); no folder is touched.
- **The API text of `release-relocation`** no longer says that `relocation_id` is required for a move that a restore ended.
- **Hardening: the instance folder prune no longer goes by a live program's labels.** It reads the run from the command
  the node agent started the program with. While one of the agent's programs belongs to no run the journal knows, the
  node keeps every space's folders, not only those of one space.
- **The instance folder prune shares its hourly limit.** Folders to reduce no longer hold up folders to delete, or later
  spaces; a folder name that is not valid UTF-8 no longer keeps a whole instance folder, and its warnings name no file.
- **Dreams find the newest transcripts in a busy space.** The node looks by the journal's runs, newest first, instead of
  at 5,000 entries in random order.
- **Hardening: nothing of a launch that never started stays on the node.** When the node agent stops in the middle of a
  launch, ending the run afterwards also removes its secrets file and, for an inquiry, its folders.
- **A node agent reconnects when its connection to central dies silently.** After a cut network or a vanished proxy the
  agent counted itself as connected until TCP gave up, about 15 minutes, while the lease guard ended its runs after
  about three. It now pings a quiet connection and dials again when nothing has arrived for 60 seconds. Upgrade the node
  agents; every central answers the pings, and there is no migration or protocol change.
- **Runs of a node that never comes back after a central stop no longer stay "running".** When central stopped or
  crashed without recording a node's disconnect, its runs kept their last state until the stale-run sweep ended them, and
  for good where it can't. They are now marked unknown when the node has not connected within
  `nodes.offline_event_grace` of central's start, as after a disconnect. Upgrade central.
- **A central that lost recording data while nodes stayed connected** (restored from a backup) was not sent it again.
  After a reconnect the node agent now asks central what it holds of each recording, one at a time and before a running
  run's new output goes out, and re-ships what is missing from its local copy. Where central does not answer within
  10 seconds the output goes anyway, and a loss can then stay unnoticed. Central answers for an ended run without
  opening its recording or holding up other nodes. Upgrade central and the node agents.
- **The run-ended message of a run with more than one task** named only one of them. It now names each with its status.
- **A node revoked or disabled while it was connecting.** The connection was accepted and served until the periodic
  credential check, showing as connected in `spaceman_node_connected`. It is now refused as it registers.
- **An account failure on a node that is draining.** When the failure was reported before the drain parked the run,
  control was told the run "stays idle" and to relaunch it; it is now told that the run comes back by itself.
- **The input hold after a node agent restart.** Messages now arrive soon after the hold ends: central no longer counts
  its refusals as failed deliveries. When the hold ends because the screen could not be read, the run's audit trail says
  so. If the agent can't list its runs at start, each is still held until its screen was read. Upgrade central and the
  node agents.
- **Control keeps its conversation through outages during a long turn.** A conversation that was resumed twice without
  finishing a turn started afresh, also when the resumed runs were only cut off with their node. Resumes that ended as
  lost, by an agent restart, by a planned restart or by the lease guard no longer count towards that bound; the restart
  budgets still bound them, and kills still count.
- **Runs ended by a space's lease guard say so.** When a node stalls and the space's lease runs out, its lease guard ends
  the runs while the node agent lives on; they showed as "exited" with no explanation and the node logged nothing. The
  agent now logs a warning with the space and the guard's reason, and each run has the end reason `lease_expired` and an
  error saying why, which control's message carries. Upgrade the node agents; no protocol change.
- **Stopping or restarting the runner host's unit reaches a herdr-core that runs outside it.** systemd could send the
  unit's SIGTERM to the runner host's own `hc server stop` as well, so a core started by hand, and its programs, stayed
  running. The runner host now runs the command again. Upgrade `spaceman-agent` on the node; the unit files are
  unchanged, and the new code takes effect when the runner host next starts (restarting it ends every run, so drain
  first). That first restart is still carried out by the old process, so it can still miss a core outside the unit.
- **A mistyped `workflows` entry of a wait shows.** The wait's row and timeout message name the finished runs of the
  commit that match no entry, and a bare file name such as `ci.yml` is refused.
- **Inbox reads stay fast at many items.** A list or count filtered by correlation ID, and a token's own-item counts, no
  longer read the whole space (at 50,000 items: from about 350 ms to under 1 ms, and from about 390 ms to 50 ms).
  Migration 0094. `spaceman_inbox_list` also takes `correlation_id`.
- **An event the inbox refuses is quarantined at once.** A Pulse event that could never become an item, such as one
  whose rendered body is over the inbox's limit, was redelivered again and again and stored another copy of its payload
  each time.
- **A subscription moved to another template stays on it.** Publishing the first template no longer moves a subscription
  that follows the latest version back. Migration 0093 corrects stored rows; one already moved back looks right and has to
  be moved again by hand.
- **Control is no longer told "run ended" for a run that SpaceMan already carries on.** A run parked and resumed quickly
  (a usage limit with another account, an agent or planned restart, a node drain) could be announced as ended beside the
  message naming its new run. Upgrade the central server.
- **A restarted node agent no longer reports a run without its usage limit.** A report made just as the agent first
  connected to central could arrive after the agent's greeting without the limit, so central showed a limited run as not
  limited until the next report. Upgrade the node agent.
- **Headings and footnotes in one text no longer share a link target in rare cases.** A heading repeating another's
  numbered ID ("a", "a", "a-1") and footnotes named like "label", "ref-1" or "1-2" got duplicate IDs. Links to headings
  stay as they were; links to footnote references changed form. Comes with central.
- **Closing the image viewer no longer takes the focus from a field.** When the page changed under the open viewer and
  the new view focused a field of its own, the focus moved away a moment later. Comes with central.
- **Field errors are readable.** The small red text under a field was below the WCAG contrast minimum in both themes.
  Comes with central.
- **A node that vanished is no longer listed as connected.** When a node's host lost power or its network without closing
  the connection, central kept the node connected until TCP keepalive or a proxy ended it. Central now closes a
  connection from which nothing has arrived for six heartbeat intervals, and never less than 90 seconds
  (`nodes.heartbeat_interval`; see "When a node goes silent" in the nodes guide). Central only; node agents need no
  upgrade, and there is no migration.
- **Replacing a fleet-scope grant keeps who gave it first (ADR-0106).** Every `PUT` overwrote `granted_at` and
  `granted_by`; they now stay, and the new `updated_at` and `updated_by` say who wrote the grant last. Migration 0100 is
  forward-only. For a grant made before, the first time is gone: both pairs hold its last write.

## [0.1.33] - 2026-12-27

This release keeps control's conversation when it ends in its first turn, stops a relocation that would leave a nested Git
repository behind, reduces the folders that only a dream still holds to their transcripts, opens attached images in a
viewer, and hardens the Markdown and Mermaid rendering and the node's Git calls around submodules. **Upgrade central and
the node agents, central first:** the relocation, submodule, folder and worktree changes need the upgraded agents. There
is no database migration, neither in central nor in the node agent's journal, and no new node protocol minor (still 21,
as in v0.1.32). The steps, and what changes for repositories with submodules, are in
[Upgrade and rollback](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md#version-notes-v0133).

### Added

- **Attached images open large.** Clicking an image, in an attachment list or in a text, opens it in a viewer: fitted to
  the window or at actual size with scrolling, with previous and next, **Open in new tab** and **Download**. Until now
  only downloading it showed it at full size. In the Telegram Mini App the viewer has no **Open in new tab**. Comes with central; reload open browser tabs.

### Changed

- **An ended instance's folder that only a scheduled dream still holds keeps just its transcripts (ADR-0126).** A dream
  reads a limited amount per run, newest first, so in a busy space thousands of folders were kept whole for up to
  `journal_retention`, each with its own copy of the plugins. When the unread transcripts are the only reason to keep a
  folder, the hourly pass now deletes everything else in it: the `.jsonl` files under `claude/projects`, subagents'
  included, stay in place and unchanged, and the folder goes once the dream has read them. Every check of a full deletion
  applies first. At most 50 folders are deleted or reduced per pass, so a backlog clears over many hours. The log line
  `instance folders pruned` has two new fields, `reduced` and `reduced_bytes`. `instance_retention: 0` turns this off too.
  What dreams read does not change. Upgrade the node agent; no migration.

### Fixed

- **A control that ends in its first turn keeps its conversation (ADR-0056).** The supervisor's restart, the watchdog's restart and
  auto-start began anew unless the last run had finished a turn. They now resume a control that had started working. If
  the resumed run ends without starting to work, or a session was resumed twice without finishing a turn, control starts in a
  new session. After a restart that new session gets the original prompt and one note; auto-start uses its own prompt and the
  note. The supervisor's new session is not counted in the three restarts an hour, so a session that can't be resumed no longer
  keeps control down. A resume whose program never started, or that was cut off from outside before it worked (a lost node, a
  restart of the node agent), doesn't give the session up. Control's prompt says whether its conversation goes on. Works with central
  upgraded alone; no migration.
- **A finished rebase or a failed tag no longer blocks a deleted worktree's launch or removal.** A rebase whose last commit
  stopped at a conflict or an edit leaves `REBASE_HEAD` in git's entry of the worktree after it is continued or skipped to its
  end, and a tag that failed leaves `TAG_EDITMSG`; the check refused both as work in progress although nothing was in progress.
  Only these two names are newly allowed. A rebase still in progress (its `rebase-merge` or `rebase-apply` folder) and every
  other unknown name still refuse. The error for a kept entry also says that git's `worktree remove` refuses while an empty
  folder is left in place, so delete that folder first. Needs upgraded node agents.
- **A relocation no longer leaves a nested Git repository behind (security-relevant).** A repository cloned or created
  inside another repository or worktree of the space was exported as a commit pointer at most, without its files, and the
  check showed only an untracked entry. The check now names it (`nested_repository`) and blocks the relocation, and an
  export refuses it too. The same goes for a clone, or another repository's worktree, in the folder of a worktree that was
  deleted without `git worktree remove`: it was taken for that worktree. The reason has the command that moves a
  self-contained repository to a folder of its own. Where a move could cut a worktree off from its repository, there is no
  such command: the reason names the worktrees and repositories found and says how to save their work first, also commits
  on no branch and needed ignored files, and, when a folder holds more files than SpaceMan looks through, the limit. A
  worktree folder in the space that no repository lists is no longer said to belong to a repository outside it. The advice to
  run `git worktree repair` is now given only while every other worktree of the repository is at its folder, because git
  can otherwise take over another repository's worktree. The report and the dialog also no longer say that nothing would be lost: they say, before anything moves, that ignored
  files and Git repositories inside ignored folders are not checked and not carried. Upgrade the central server and the node
  agent.
  [Relocation](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/relocation.md).
- **Relocation restores a worktree inside its repository's folder.** With a worktree in a folder of the repository that is
  not ignored, preparing the destination failed with "the folder already exists". Upgrade the node agent.
- A node connection that ended while central was still setting it up could stay listed as connected until the node
  connected again or central restarted: the node's disconnect was not recorded and its runs were not marked unknown. Works with central
  upgraded alone.
- **A heading and a footnote in a rendered text no longer share an ID**, and a link to a footnote with a non-ASCII label
  scrolls to its note. Works with central upgraded alone.

### Security

- **Hardening of the node's Git calls around submodules (security-relevant).** The node no longer runs Git inside a
  submodule: not for a status or a comparison, and not for a checkout, reset or restore. It therefore can't say what a
  checked out submodule holds, and treats that as unknown, never as clean. A worktree that has one (or a submodule
  folder with files, or a submodule's repository still kept in its Git folder) is not removed (`untracked`), and a
  repository or worktree like that shows the reason in the repository report and blocks a relocation. So does a worktree
  whose folder is gone or taken by something else while git still keeps its submodule's repository; there the way on is to
  move the kept `modules` folder out of the space, which deletes nothing; where the worktree's folder is still there, the
  reason says to copy the submodules' files first, because git can't read them in that folder afterwards. A repository whose
  submodules were never checked out works as before. The reason says how to go on; see "Submodules" in the repositories guide. Upgrade the node agent.
- Hardening of the Markdown sanitizer: a rendered body keeps a narrower set of HTML elements and attributes. Classes, data
  attributes, IDs, keyboard focus and visually hidden text are kept only where the renderer itself writes them (for
  footnotes, code blocks, tables, diagrams and heading links). The `dialog` and `label` elements, the `download` and
  `name` attributes and popover attributes are not allowed. Comes with central.
- Hardening of Mermaid diagrams: labels keep their text formatting and inline colors, without images or media, and styles
  are plain CSS that refers only to the diagram itself. Image shapes, actor icons from an address and CSS functions that
  take an address are not supported. Blocks, groups, subgraphs, loops and composite states nest up to 10 levels, a block
  diagram holds up to 200 blocks and spaces, a packet diagram up to 512 rows, and a gantt chart with excluded dates makes
  at most 36,500 days be stepped through (its date format is at most 64 characters). Event modeling diagrams with HTML tags
  in their data (any `<`) aren't drawn. Diagrams can't set the label sanitizer, the C4 element colors or the Sankey link
  color from their own configuration. A diagram that isn't allowed or is over a limit shows its source and the reason.
  Comes with central.

## [0.1.32] - 2026-12-25

This release keeps the conversation of runs interrupted or parked in their first turn, lets finished worktrees of
squash-merged pull requests be removed, keeps an open terminal dialog across a restart of the node agent, guards worktrees
and instance folders better and hardens the node's Git calls. **Upgrade central and the node agents, central first:** many
fixes need the upgraded agents; the entries say which work with central upgraded alone. There are two central database
migrations, 0084 (`merged_pull_requests`) and 0085 (`runs.worked`), no journal migration and no new node protocol minor
(still 21, as in v0.1.31). The steps, and what to check in repositories' Git settings first, are in
[Upgrade and rollback](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md#version-notes-v0132).

### Added

- **A herdr-core outside the runner host's unit is reported (ADR-0127).** After `hc server restart` run by hand, the core
  runs outside the unit's sandbox and limits, and new runs can too, depending on which holder starts them. The runner host
  now logs a warning, and the **Nodes** page shows the node's runner in red. Nothing is stopped or moved. The holder that
  starts new runs is checked too, so one that the outside core started is still reported after a core inside the unit is
  back. The red runner needs an upgraded node agent only; the warning
  in the runner host's log starts when the runner host is restarted, which ends the node's runs, so it can wait.
  [Node operations](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/nodes.md#restarts) no longer
  calls `hc server restart` harmless there and says what to do instead.
- **A drain shows in a node's state.** The node in the API has `effective_state`: `draining` for an active node with a
  drain, otherwise the same as `state`. `spaceman node list` shows it in the STATE column. `state` and `drain` are
  unchanged. Works with central upgraded alone.

### Changed

- **Finished worktrees of squash-merged pull requests can be removed (ADR-0107 decision 10, security-relevant).** After a
  squash or rebase merge with the branch deleted, the worktree's commits are on no branch of the remote, so every cleanup
  refused it as `unpushed`. A worktree whose HEAD is exactly the head commit of a merged pull request of that repository now
  counts as pushed, for one removal and for the prune. It takes two proofs: a pull request event the space received says it
  was merged, and the repository's configured remote still names that commit as the pull request's head
  (`refs/pull/<number>/head`). The result says why it was allowed. Without both proofs, with a commit on top, or for a pull
  request closed without a merge, it still refuses, and so do all other checks. **Needs upgraded node agents**; older ones
  keep refusing. The space needs a subscription that delivers its pull requests' `closed` events. Merges from before the
  upgrade are known only for the last 72 hours; replay the subscription (without fresh items), after upgrading the node
  agents, to add those the event stream still holds. Central migration 0084 (`merged_pull_requests`, rows kept for a year); no new node protocol minor.

### Fixed

- **An open terminal dialog is kept across a restart of the node agent (ADR-0102, security-relevant).** A run that outlives
  the agent is reported as `blocked_on_dialog` again at once, after a reconnect too, and safe input does not go into the
  dialog. The node reads the screen of every run it finds running at start, and until it has, safe input to that run is
  refused as busy and sent later. The node lets input through again about 10 seconds after its start. A waiting message
  still arrives later than that: it can take a minute or more, and up to 5 minutes for a run in error, because central
  spaces its retries. A screen read has a time limit, and after repeated failed reads the hold ends. A person's input and a
  takeover work as before. Needs upgraded node agents.
- **A run interrupted in its first turn keeps its conversation when it comes back (ADR-0127).** A drain with `park` or a restart
  that interrupted a worker in the middle of its first turn brought it back in a new session with its original prompt: SpaceMan
  resumed a session only after a finished turn, and a worker does its whole task in one. Runs stopped by a drain or a restart, and
  worker and diagnostic runs stopped by a restart of the node agent, now resume their conversation. A control that SpaceMan's supervisor starts
  again (not through a drain or a planned restart) still resumes only after a finished turn. For Claude Code this works with central upgraded alone.
- **A run parked at a usage limit in its first turn keeps its conversation (ADR-0079).** Without an account switch, it came
  back in a new session with its original prompt. Two cases still do in the first turn: the fresh retry after a failed resume,
  and a run started fresh because its space had moved to another node. Each loses its conversation when it reaches a usage
  limit before finishing a turn. Control's message for a fresh session no longer says "it had no finished turn". Works with
  central upgraded alone.
- **A resumed run that crashes later is no longer taken for a failed resume (ADR-0079).** A worker that had worked for hours
  in its first turn and then exited was started again in a fresh session, and control was told that resuming failed. Now only a
  run that ends without ever having reported `working` gets that one fresh retry. Central records this from the upgrade
  on: for a run that is live during it, only a `working` status it has then or reports later counts. Central migration
  0085 (`runs.worked`); works with central upgraded alone.
- **A run resumed after a restart or drain is told that a running command was cut off**, and to check what it did before
  running it again. Works with central
  upgraded alone.
- **A run that comes back without its conversation is told so, and so is control.** Its prompt says that earlier work may be in
  its worktree, and control's message says that the conversation is gone and why. Central's log line "parked run resumed" said
  `fresh: false` for such a run; `fresh` is now right, and `relocated` says whether the space moved node. Works with central
  upgraded alone.
- **Codex runs can be resumed (ADR-0127).** The node never learned a Codex run's session ID, so a Codex run always came back
  in a new session. It now reads the ID from the session files Codex writes. Needs upgraded node agents, and only runs
  started or still working after the upgrade have one. Not yet tried with a real Codex.
- **A replacement control that never started no longer ends a parked control's wait (ADR-0079).** "Restart now" on a
  replacement that was still starting counted it as having run, so the parked session was lost if the relaunch failed
  too. A control that ran, was lost and then stopped now counts as having run. Works with central upgraded alone.
- **Control is no longer told that a refused run stays idle when a node drain or a restart brings it back (ADR-0111).**
  The message says the run restarts by itself, and no longer suggests relaunching it. Works with central upgraded alone.
- **A relaunch after a deleted worktree folder gets a checkout again.** The node reused git's entry for the folder
  without looking whether the folder was there, so the run started with nothing checked out. It now drops that one entry
  and checks the branch out again, also when the earlier bug left an empty folder there. A folder moved by hand looks
  deleted, so the entry stays and the launch fails with a reason when the entry is locked, has staged changes, a merge,
  rebase, cherry-pick, revert or bisect in progress or a commit on no branch or tag, or when SpaceMan can't be sure. A
  folder with files but without its `.git` file fails the launch too, where it was used as it was. Needs upgraded node
  agents.
- **A deleted worktree that still holds a branch no longer blocks it for good.** A launch on that branch now says which
  worktree it is, that its folder is gone and what to do. Removing that worktree through SpaceMan drops git's entry, by the
  same rules as above; before, the answer was `removed` while the entry stayed. Needs upgraded node agents.
- **Removing a worktree no longer runs `git worktree prune`.** The prune also dropped git's entry (index, detached
  commits) of another worktree that had been moved by hand. Stale entries of worktrees deleted by hand now stay until they
  are removed or git prunes them itself. The check of a knowledge base proposal no longer runs it either. Needs upgraded
  node agents.
- **Repeated `spaceman_worktrees_prune` calls no longer pick the same worktrees.** A worktree whose removal is still
  pending is left out, refused ones come after the others and take turns, and one whose folder is already gone counts as
  removed instead of answering `git_error` (not one that was moved, renamed or locked). Already-gone folders need upgraded node agents; the rest works with central
  upgraded alone.
- **The node agent also asks the runner before it deletes an ended instance's folder (ADR-0126).** Besides the node's
  journal and central, the node now goes by the runner: it keeps the folder of every run that the runner lists with a live program, and every folder while the runner
  or the journal can't answer. A live program of this agent that the journal ties to no instance keeps its space's
  folders. This is a second safeguard: the runner lists only the programs of the core the node is connected to (see the
  next entry for runs of another core). Upgrade the node agent.
- **The node agent keeps the folder of a run that was on another herdr-core (ADR-0126).** When a core with another ID
  takes over, for example after `runner.session` or `runner.socket` changed while the old core kept running, the old
  core's programs may run on although the new core doesn't list them: their runs are marked lost, and the deletion would
  then have taken their folders. A run of another core whose end that core never reported now keeps its instance's folder
  for as long as the node's journal keeps ended runs (`journal_retention`, 30 days by default), and the pass logs a
  warning. Stop any program still running on the old core. Upgrade the node agent.
- **A node agent's start no longer logs one info line per old run** that central will not store a recording of. It logs
  one line with their number; the line for each run is at debug level. Needs upgraded node agents.
- The node agent's log line "input not delivered" now has a `cause` when the refusal is `send failed`: a fixed name or
  herdr-core's error kind. Such a message notice was not lost before either: it is sent again.
- **Opening the custom terminal size dialog no longer bounces focus back to the size button.** A key pressed at that
  moment, such as Escape, went to the button and was lost. Works with central upgraded alone.
- `scripts/systemd-smoke.sh` with `SM_SMOKE_HC` stopped at its core-crash check, because the test container has no
  `kill` program. Its core-crash check now proves that the runner host brought the core back, which it did not before.
  CI runs both deploy smoke scripts with a real herdr-core nightly and on manual runs, and fails there without one. No
  change to the released binaries or units.

### Security

- **Credentials in URLs are hidden in refusals and Git errors,** and in the output of a knowledge base's check. A
  relocation leaves out a remote whose URL can't be shown, with a warning, and a clone with a repository's SpaceMan key
  keeps the configured URL. Needs upgraded node agents.
- **Hardening of the node's Git calls (security-relevant).** The node's fetches don't recurse into submodules, and a
  repository whose own `.git/config` has a setting that weakens TLS is refused until the setting is removed
  ([which settings](https://github.com/aurimasniekis/go-spaceman/blob/main/site/guide/repositories.md)). `http.proxy` and
  `http.extraHeader` stay allowed; a private CA belongs in the node's own Git configuration. A failed listing of a remote
  says that listings use only the node's own Git configuration. Needs upgraded node agents.
- **Hardening of the check for pushed work (ADR-0107, security-relevant).** When the node asks a repository's configured
  URL what the remote holds (worktree removal and prune, the merged pull request check and the repository report), only
  the node's own Git configuration applies, and the configuration check refuses more connection settings in a repository.
  A setting these requests need must be in the node's Git configuration: one kept only in a repository's `.git/config`,
  or under `includeIf "gitdir:…"`, does not apply to them. Needs upgraded node agents.

## [0.1.31] - 2026-12-23

This release continues runs stopped at an API error again, tells someone about runs that stay stopped (at an error or a
sign-in prompt), stops a control that was parked at a usage limit and then replaced from blocking control, and fixes the
run page on phones. **Upgrade central and the node agents, central first:** continuing a run stopped at an error needs the
upgraded agents; entries that say so work with central upgraded alone. There are no database or journal migrations and no
new node protocol minor (still 21, as in v0.1.30). **Upgrading a node from an agent of v0.1.29 or older ends the runs on
it**, so drain it with `park` first; the same applies to a v0.1.30 agent without a runner host. The steps are in
[Upgrade and rollback](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md#version-notes-v0131).

### Fixed

- **A run that stopped with a temporary API error is continued again (ADR-0128, security-relevant).** Claude Code waits at
  its prompt with the status `error` after such a turn, but the node refused all automated input there: the retry prompt
  never arrived, messages didn't wake the run, and nobody was told. The node now types both into a Claude Code run at
  `error`, and still never into a dialog. After three refused message notices, further ones go once an hour.
  **Typing into the run needs upgraded node agents**; the hourly pace of message notices works with central upgraded alone.
- **A retry prompt that the node refuses no longer counts as a retry.** It is sent again after
  `usage_limit_failure_retry_after_minutes`; after three refusals control is told. One that may or may not have been
  delivered stays counted and is not sent again, so a prompt that did arrive is not repeated. Works with central upgraded
  alone.
- **Control is told once when a run stays stopped at an error and SpaceMan won't continue it**, whatever the error, also
  when retries are off. Nothing is sent while a retry, a usage-limit wait, a restart or an account switch is pending. Works
  with central upgraded alone.
- **A run stopped by a 401 is no longer silent (ADR-0128).** Claude Code reports it as `blocked` at its sign-in prompt, not
  as `error`, so a run with no account to move (through a gateway, or with its failure class lost) was told to nobody.
  Control is now told once. Nothing is typed into the run, and a permission prompt, a question or a dialog is not
  announced. An account switch the 401 armed no longer waits up to 10 minutes: the run is parked at once, and so it is on a
  node drained with `park`. Works with central upgraded alone.
- **Operators are told when the control run stays stopped at an error (ADR-0128)** or at its sign-in prompt, once per
  stopped turn, as a message to operators. Works with central upgraded alone.
- **A control that was replaced while parked at a usage limit no longer blocks control.** If you launched another control
  while one waited for its limit to reset, SpaceMan didn't start control for new work once the new one stopped, and at the
  reset it resumed the old session. Once the new control is running, the old wait now ends as superseded; waits already
  left open this way no longer block or resume. A parked control that nobody replaced, or whose replacement failed to
  start, is brought back as before. Works with central upgraded alone.
- The logs of a refused input or interrupt show the node's reason (as `refusal`) instead of `[REDACTED]`, when it is one of
  its fixed texts. Central's log needs only central upgraded; the node's log needs the upgraded agent.
- A stopped run's page no longer scrolls sideways on a phone: the role, state and account in the run header wrap, and a
  long account name is shortened. Works with central upgraded alone.
- The usage table on a run page is no longer cut off on a phone; it scrolls sideways in its own box. Works with central
  upgraded alone.

## [0.1.30] - 2026-12-23

This release adds a runner host that keeps a node's runs through an agent restart, node drain, a restart of one run on purpose, a node worker capacity override from central, and deletion of ended agent instances' folders on the node. **Upgrade central and the node agents, central first.** The node protocol is minor 21 (v0.1.29 is 20). Central applies two forward-only migrations, 0082 and 0083, and the node journal applies 0012, so take a sealed backup first. The upgrade notes below say what changes for operators and API clients; the steps are in [Upgrade and rollback](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md#version-notes-v0130).

### Upgrade notes

- **Back up first, then upgrade central before the nodes.** Migrations are forward-only: central runs 0082 (a nullable column for the capacity override) and 0083 (three columns of node drain), and the node agent's journal runs 0012. An older binary refuses the migrated database, so going back means a restore.
- **`instance_retention` is on by default, at 24 hours.** Once an agent runs v0.1.30 and central runs too, it deletes the folders of agent instances whose last run ended more than 24 hours ago. To keep every folder, set `instance_retention: 0` in the agent's configuration after you stop the old agent and before you start the new one (the first pass runs 10 to 20 minutes after the start). Don't set it while v0.1.29 can still start: that agent refuses the unknown key and does not start. Remove it on a rollback.
- **The API field `capacity` now means the effective capacity:** the admin override when one is set, otherwise the value the agent reported. The reported value is `reported_capacity` and the override is `capacity_override`; a client that read `capacity` as the agent's own report should read `reported_capacity`.
- **Upgrading a node from v0.1.29 ends its runs**, because that agent runs herdr-core itself. Drain the node so that its runs are parked and resume afterwards:
  1. Upgrade central first.
  2. Drain the node with `park` (`spaceman node drain <node> --mode park`) and wait until it has no live run. `park` leaves some runs alone: wait for them or stop them.
  3. Upgrade the agent.
  4. Lift the drain (`spaceman node undrain <node>`): the parked runs resume.

  Only where the runs outlive the agent (for example, an agent run as a plain process) do they go on, and then their SpaceMan tool calls are refused (`unauthenticated run`) until each is restarted (**Restart** on the run page or `spaceman run restart <run>`).
- **`runner.mode` stays `embedded` unless you set it.** The upgrade does not move a node to a runner host; set `runner.mode: external` only as the upgrade guide describes.
- **Claude Code runs no longer copy the official plugin marketplace.** From the upgraded agent on, it sets `CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL=1` in every run. Existing copies stay until their instance folder is removed.

### Added

- **The node agent can restart without ending runs (ADR-0127, **security-relevant**).** The new `spaceman-agent runner-host` runs herdr-core, and so
  every run, in a unit or container of its own. With `runner.mode: external` the agent only connects to it: it waits while
  herdr-core is away and never starts one. The default stays `runner.mode: embedded`, where the agent runs herdr-core itself
  as before. **With `external`, stopping the agent no longer stops its runs at once:** they go on until the agent is back or
  the lease guard ends them, by default at most about 3 minutes later; stop the runner host to stop everything. A lock in
  `<data_dir>/hc` keeps two owners off one herdr-core. The node's capabilities report the mode, as an additional optional
  field, so the protocol version is unchanged. Node agent only; no migration.
- **A runner unit and a two-container node (ADR-0127).** The release has `systemd/spaceman-runner.service` and the drop-in
  `systemd/spaceman-agent.service.d/10-runner.conf`, and `deploy/examples/node/compose.yaml` runs a node as a runner and an
  agent container with separate image variables. With them an agent restart or upgrade keeps the runs, and stopping the
  runner stops everything on the node. Each agent start installs its helper as root first; when that fails, the agent
  still starts and refuses only new launches. **New installations get this
  split:** the install guide describes it and `examples/agent.example.yaml` now sets `runner.mode: external`. **Existing
  installations are unchanged** until you [switch them over](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md#switch-a-node-to-a-runner-host): the
  setting's default and the agent unit on its own still behave as before. The units and containers have not been run with a
  real herdr-core.
- **Versioned helper binaries (ADR-0127).** With `runner.mode: external`, runs and lease guards are launched with a
  copy of the agent's binary in a root-owned directory (`runner.helpers_dir`, default
  `/usr/local/lib/spaceman-agent/helpers`), so an upgrade does not change what a live run calls back into.
  `spaceman-agent install-helper`, run as root, adds the entry `<version>-<sha256>` of a binary. The agent refuses to
  launch without its own entry, or when it could write it, and `spaceman-agent check` verifies it. `embedded` nodes are
  unchanged. Node agent only; no migration, and the node protocol is unchanged.
- **`spaceman-agent check`** tells you, before you stop a node's agent, whether a new binary can take over: configuration,
  credential, who runs herdr-core, its protocol, and a trial journal migration on a copy.
- **A run says when a restart would change it (ADR-0127).** Run reads of the API, `spaceman run list` and the run page
  list `restart_needed` on a live run: `harness_version`, `model`, `settings`, `prompt`, `skills`, `mcp` or `account`
  (a rotated secret). It only informs; SpaceMan never restarts a run for it. An open run page refreshes it when a node
  reports a new harness version. Central only: no migration, and the node protocol and agents are unchanged.
- **Drain a node (ADR-0127).** An admin can empty a node on purpose, on the **Nodes** page, with `spaceman node drain <node>
  --mode wait|park|stop` or `POST /nodes/{node_id}/drain`. A draining node takes no new run. Its live runs go on until they
  end (`wait`), stop at their next idle point or after 10 minutes and resume when the drain is lifted (`park`), or are
  stopped for good (`stop`). Nodes show `live_runs` and `drain`, and the node page says when it is safe to restart the
  runner. No space can be relocated to a draining node; the control watchdog counts it as full and does not restart a
  control on it. `spaceman node undrain <node>` lifts the drain, and parked runs resume a few at a time. `park` leaves
  knowledge-base and dreamer runs, workers with a finished task, taken-over runs and runs of a relocating space alone. It needs
  `node:write` with step-up and is audited; agents have no tool for it. **Migration 0083** adds three columns to `nodes`; it is
  forward-only. The node protocol and agents are unchanged.
- **Restart one run on purpose.** **Restart** on the run page, `spaceman run restart <run>` and
  `POST /spaces/{space_id}/runs/{run_id}/restart` stop a live run and continue it as a new run of the same instance, with
  its session, worktree and task, so it picks up a new harness version, model, prompt or credential. By default the run is
  stopped at its next idle point, and interrupted after 10 minutes without one; `now` interrupts it at once. A waiting
  restart can be cancelled (`spaceman run cancel-restart <run>`), which is refused once the run is restarting, and it
  holds off while the space is paused or relocating, the node is away or the terminal is taken over. A run whose task is
  finished is refused, and one whose task finishes while its restart waits is left running and not restarted. It needs `run:control` and is audited. Knowledge-base and dreamer runs are refused, and
  agents have no tool for it. Limit waits have the new cause `planned_restart`. Central only: no migration, and the node
  protocol and agents are unchanged.
- **A node's worker capacity can be set from central.** Admins can override the capacity a node's agent reports, on the
  **Nodes** page or with `spaceman node set-capacity <node> <n>` and `clear-capacity` (1 to 256, audited). Admission,
  the control watchdog, the node list and the refusal messages use the override at once; a hello does not replace it,
  and clearing it restores the reported value. The CLI refuses a value outside 1 to 256 before it sends it. Lowering it stops no running work. The node list's `capacity` is now the
  effective value, next to the new `reported_capacity` and `capacity_override`. Migration 0082 adds a nullable column;
  the node protocol and agents are unchanged.
- **The node agent deletes the folders of ended agent instances (ADR-0126).** Every new instance leaves a folder with its
  harness configuration, caches and local transcripts on the node, and nothing removed it. **On by default:** once an
  instance's last run ended more than 24 hours ago, its folder is deleted. Set `instance_retention` in the node agent's
  configuration to change that (1 hour to 1 year), or to 0 to keep every folder (when upgrading from v0.1.29, after you stop
  the old agent, which refuses the key; see the upgrade notes). The first
  pass runs 10 to 20 minutes after the agent starts, then hourly. A
  pass deletes at most 50 folders, slowly and at idle I/O priority, so a backlog clears over several hours, and logs the
  folders and bytes removed. The node asks central first and keeps the folder on any doubt: instances that may run again,
  transcripts, recordings and role memory central does not hold in full, transcripts over 64 MiB, Codex sessions and
  transcripts a scheduled dream has not read are kept. A deleted instance's old conversation can't be resumed, and the
  transcripts of Claude Code's subagents, which are never uploaded, go with the folder. Node protocol minor 21: the
  deletion starts once both central and the node agent are upgraded. No migration.

### Changed

- **Claude Code runs no longer copy the official plugin marketplace into each instance.** Every new instance got its own
  `claude/plugins/marketplaces/claude-plugins-official`, about 23 MB, which adds up to gigabytes in a busy space. The
  node agent now sets `CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL=1` in every Claude Code run, and its launcher
  shim lets that one `CLAUDE_CODE_*` variable through. SpaceMan's skills are not affected, and a plugin a profile enables
  from that marketplace is still installed. Existing copies stay until their instance folder is removed. It takes effect
  once the **node agent** is upgraded. The [Claude Code operator guide](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/claude-code.md)
  says how to override the switch and how to enable a plugin, since installing one inside a fresh run fails.

### Fixed

- **A running program the node agent has no record of is stopped and its run resumed.** After a node's journal was restored
  from a snapshot, the programs of runs launched since then went on unseen: neither adopted nor stopped. The agent now stops
  them at its next start, and also a program that still runs although its run has ended. It reports a run central still
  counts as active as `stopped_by_restart`, so central resumes a worker's open task. It only stops a program it started itself
  (the command names its own data directory), so a second agent on the same core socket leaves the first one's runs alone.
  No migration and no protocol change.
- **A run that outlives a node agent restart keeps its SpaceMan tools.** The agent kept run tokens only in memory, so after
  a restart it refused every tool call, hook and status line of a run it had adopted (`unauthenticated run`). It also
  forgot each space's disconnect policy and grace until central granted the lease again, so with central away too, runs
  were stopped as soon as the lease expired, and always by interrupt. The node's journal now keeps all three. Of a token it
  stores only the SHA-256 hash, and drops that when the run ends. The agent also logs a journal that it can't read on a tool call, where it used to refuse the call silently. **When you upgrade a node:** the agent adds a journal
  migration (0012), and an older agent cannot open the journal afterwards, so a rollback needs the journal snapshot from
  before the upgrade ([Upgrade and rollback](https://github.com/aurimasniekis/go-spaceman/blob/main/site/operators/upgrade.md)).
  Upgrading from v0.1.29 or older ends the node's runs where that agent runs herdr-core itself (the shipped unit, a single
  container), so drain the node with `park` first (see the upgrade notes above). Runs that do outlive the old agent keep
  running, but their SpaceMan tool calls are refused until each is restarted, because the old agent stored no hash.
  Central has no migration, and the node protocol is unchanged.
- **The node agent survives a restart of herdr-core.** Its connection to herdr-core was opened once: when the core crashed
  or was restarted, the runs went on, but the agent could no longer see, stop, record or launch anything until it was
  restarted too. It now reconnects by itself, finds its runs by their labels and continues their recordings after a marked
  gap. A stop or launch that meets the outage waits for the core (a launch for at most 30 seconds per step), and a start
  whose answer was lost adopts the program instead of failing or starting it twice. That one step has no time limit: only
  the core can say whether the program runs, so the launch waits until it answers, and the space's other launches on the node
  wait with it. Input and interrupts sent during the outage are refused with the reason. The agent starts a core that stays
  away for 3 seconds again. An operator's open terminal takeover ends and can be taken again. First step of ADR-0127. Node
  agent only; no migration, no node protocol change.
- **A run never goes on without its lease guard.** The guard ends a space's runs when the node agent is dead and the lease
  ran out. herdr-core also starts a program under a guard that has already ended, and nothing would then stop that run. The
  agent now looks for the guard again right before every start, and stops a run it started or found whose guard is gone.
  Node agent only.
- **A restarted control follows its role's and profile's model and settings.** Control auto-start, the supervisor's
  restart and the resume after a usage limit named the model and harness settings the previous run had *resolved to*, so
  after a profile moved to another model, control kept the old one while new workers took the new one. They now carry only
  what a launch chose over the role and profile (recorded as `model_override` and `settings_override` in a run's
  `launch`), and resolve everything else afresh, also when they resume the session. Runs launched by an earlier version
  record no override: after the upgrade an already pinned control takes the current model at its next start, and a model
  or setting a person chose at such a launch has to be chosen again. Central only.
- **The control watchdog counts the node's shared capacity.** It worked out free worker slots from the space's own
  `max_concurrent_runs` only, so on a node filled by other spaces it kept reminding control of ready tasks that
  `worker_launch` then refused. Free slots are now the smaller of the space's and the node's. While the node is full,
  ready tasks wake nobody (`spaceman space watchdog` shows `node_full` when nothing else waits), and control is reminded
  from the first pass that finds room. A control that finished no turn since its last reminder keeps its reminder count
  while the node is full, so it is still escalated on a node that keeps filling and freeing. Central only.
- **A tool call made while the node agent restarts waits for it.** The run's MCP bridge retries for up to 60 seconds
  while the agent is away or has not reached central yet, then fails with a clear error. A call that was already sent is
  never repeated. Hooks and the status line do not wait.
- **A failed resume is tried again only while its task is still being worked on.** A resumed run that ended before its
  first turn got a new run in a fresh session even when its task had meanwhile been done, failed, cancelled, put back in
  the queue or taken from the run. For a task in review or blocked, control was told of a fresh start that never came.
  Such a run now gets no retry; an agent restart still retries a blocked task, and a planned restart one that is blocked
  or in review. Central only.

- **`install-helper` names the folder to fix.** Its refusal now says to use the real folder named by `runner.helpers_dir` (not a symbolic link), and to pass the same path to `--dir`, since the agent only looks in `runner.helpers_dir`. Node agent only; no migration.

### Security

- **Updated vite to 8.3.7 and DOMPurify to 3.5.2** for published advisories. The vite one
  ([GHSA-p4f5-76q4-ffq7](https://github.com/advisories/GHSA-p4f5-76q4-ffq7)) affects only the development server, not the
  built web UI. The DOMPurify ones are bypasses of `SAFE_FOR_TEMPLATES`, which SpaceMan does not use, so the shipped UI
  was not exposed.

## [0.1.29] - 2026-12-20

v0.1.28 was tagged but not published or deployed, so v0.1.29 carries everything in [0.1.28] below plus question prompts that render as Markdown. **Upgrade central and the node agents.** As in v0.1.28, central applies no new migrations (there are none since v0.1.27), so the schema is unchanged and no backup is needed for this upgrade. The node protocol is unchanged (protocol minor 20). The node agent changes from v0.1.28 (the usage-limit scan and batched worktree removals) reach a node only once its agent is upgraded.

### Added

- **Question prompts of a `questions` human action render as Markdown.** A prompt of several paragraphs, a list or a code
  block was shown as one run-on paragraph. The answer form (also in the *Needs you* drawer) and the answered view now render
  each prompt with the same sanitised Markdown as an action body, with no raw HTML. Option labels stay plain text. The
  server already kept line breaks and caps a prompt at 2,000 characters; `spaceman_human_ask` and the docs now say prompts
  take Markdown.

## [0.1.28] - 2026-12-20

This release makes the node agent find usage limits reliably and drain batched worktree removals quickly, adds a *Needs you* bell and side drawer to the web UI, and names the failing connection when an event wait times out. **Upgrade central and the node agents.** Central applies no new migrations: there are none since v0.1.27, so the schema is unchanged and no backup is needed for this upgrade. The node protocol is unchanged (protocol minor 20, as in v0.1.27), so a node and central keep negotiating as they did before. The node agent did change: the usage-limit scan reads a transcript to its end and runs before a run's ended report, and batched worktree removals share one fetch. Those fixes run on the node, so a node on v0.1.27 keeps the old behaviour until its agent is upgraded.

### Added

- **A Needs you bell in the web UI's top bar.** It shows how many human actions are waiting for a person, on every page, and
  updates live. Click it for the newest pending actions with their type, space and age and a link to the Needs you page.
  An item, whether clicked in the bell, in the Needs you list or on a desktop notification, now opens in a side drawer over
  the current page instead of leaving it, with the same detail and answer form as before. The drawer is deep-linkable
  through `?needs=<space id>:<action id>`; Esc closes it. The Mini App is unchanged.

### Fixed

- **A usage limit at the end of a long transcript is detected (ADR-0124).** The node's usage-limit scan read at most 64 MiB of a Claude Code transcript per scan, and a new run of a resumed session starts reading at the session's beginning. A run whose session transcript was hundreds of MiB, refused at its first request (a weekly limit) and killed at Claude Code's limit prompt, ended before any scan reached its limit record. Control auto-start then relaunched it into the same account again and again. A scan now reads on to the end of the file in passes of at most 64 MiB. Node agent only.

- **A run's limit is found before its end is reported, and relaunches skip the history (ADR-0124 follow-up).** The first ADR-0124 fix still left one wasted relaunch: the node sent the ended report before its final limit scan, so central relaunched a run killed at the limit prompt (a watchdog kill, a recovery) on the same account before the hold existed. The node now runs that scan first, waiting at most 5 seconds, and the ended report carries the limit. A resumed run's scan also starts at the transcript's size at launch, so a relaunch no longer reads the whole history, and a run flagged at a dialog is scanned for a limit at once, so its hold is placed while it is live. Node agent only.

- **Batched worktree removals drain quickly (ADR-0107 decision 9).** Each worktree removal ran a full fetch of the repository and a branch listing, one removal after another, so a large batch of removals drained at about 10 an hour while the disk filled. Removals of the same repository now share one fetch (one that started within the last 60 seconds counts), and the final `git worktree remove` runs one at a time per repository. Every safety check stays: each removal still asks the remote for its current branches, so unpushed work, a branch deleted on the remote and a commit the fetch could not bring are refused as before. Node agent only.

- **Merged cross-space lists keep a stable order.** `spaceman_xspace_list` with no direction merges the outgoing and incoming requests and sorts them newest first. Requests that shared a `created_at` came back in no defined order, so the row cut at the limit could change between calls. They now break the tie on id, descending, as the per-direction queries do.

### Changed

- **A timed-out or uncovered event wait names the failing connection.** When a covering subscription's event source is in error or stopped when the wait times out or is resolved as uncovered, the wait's result and its message say `Not delivering: subscription …, connection …, state …, last error …`. Only the subscription and connection names and a fixed category of the last error are shown (connection refused, DNS failure, timeout, TLS, authentication, permission denied, throttled or other); the error text itself, with any host, address or port, never reaches the agent. A running source that only carries a warning is not listed.
- **Archiving a space cancels its open event waits.** Each open wait of the archived space ends at once with the end reason `space_archived`, without a message, instead of staying open until it times out. Restoring the space does not bring them back; an agent that still needs its event waits must create them again. Other spaces' waits are not affected.

## [0.1.27] - 2026-12-15

This release adds agents that wait for events instead of polling (ADR-0123): `spaceman_wait_for` lets a run end its turn until a workflow run, check suite, pull request or other event arrives, with a timeout, and the human-action `questions` type puts several questions in one action. The agent tools and the admin SpaceMan MCP return compact, paged results by default. **Upgrade central.** The node agents need no upgrade: there is no agent or node-protocol change (protocol minor 20, as in v0.1.26), so a node and central keep negotiating as they did before. Central applies migrations 0078 to 0081 on start; they are forward-only (they add the event-wait and event-fact tables, the questions action and the `instance` message target), so take a backup first. The event-wait limits are new space limits with installation defaults under `limits:`.

### Changed

- **Agents wait for events instead of polling (ADR-0123, T6).** In a space with an enabled event subscription, SpaceMan's orientation tells every run to wait for CI, a check suite, a pull request or another event with `spaceman_wait_for`, end its turn, and not to poll with sleep loops or watch commands. The starter prompts for new installations (implementor, reviewer, planner, kb and control) say the same. Existing installations keep their own role prompts.

- **The admin SpaceMan MCP returns simple results by default.** The read tools of the SpaceMan MCP (`list_spaces`,
  `list_runs`, `get_task` and the rest) returned the API's whole objects, most of it noise for an agent looking up an
  id. Every read tool that answers with a list of objects or one object with an id now takes `view` (`simple` by
  default, `advanced` for the whole object as before) and `fields` (an allow-list of top-level fields). A simple space
  is exactly `id`, `slug`, `name`, `description`, `created_at` and `updated_at`; the other resources keep their ids,
  name or title, status, kind, dates and the parent ids a call needs. Lists the API returns whole also take `limit` (20 by
  default, at most 100) and `cursor`, with the same keyset paging as the agent tools; a list the API pages itself
  keeps its own cursor. **The result shapes changed:** a result is simple unless `view: "advanced"` is passed, and an
  advanced object no longer carries a `view` field. A list the API caps (`list_runs`, `list_human_actions`,
  `list_messages`, `list_xspace_requests` and a few more) is asked for the most the API gives (500 rows, or 200 for
  run dialogs and relocations), so the executor's `limit` replaces the API's one and `total_at_least` is a lower
  bound: `list_runs`, `list_messages` and cross-space requests reach the newest 500 rows; the human action lists read the
  first 5,500 rows of the space's rank order and return up to 500 of them.
  **Order:** every list keeps the API's order (by name, slug, queue position, a caller's `sort`, newest first for
  histories and so on). Only the newest-first lists on a key that never changes (runs, messages, cross-space requests,
  run dialogs, relocations and subscription deliveries) page by keyset, where a row that stays is returned once; the
  others page in the API's order by the last row's id and offset, so a reorder between pages may skip or repeat a row
  (the tool descriptions say so). See the MCP gateway guide.

- **The agent tools return compact, paged results.** The `spaceman_*` tools a run calls were overwhelming agents: a task
  list echoed every task's objective, acceptance criteria and result, `spaceman_worker_launch` and `spaceman_worker_stop`
  echoed the whole run, and the other changes echoed the whole object. Every list tool (`spaceman_inbox_list`,
  `spaceman_tasks_list`, `spaceman_human_list`, `spaceman_human_types`, `spaceman_runs_list`, `spaceman_roles_list`,
  `spaceman_worktrees_list`, `spaceman_repos_list`, `spaceman_kb_list`, `spaceman_messages`,
  `spaceman_message_scheduled`, `spaceman_xspace_discover`, `spaceman_xspace_list` and
  `spaceman_memory_conflict_list`) now takes `limit` (20 by default, at most 100) and `cursor` (a keyset position on a key that never changes for the row,
  so a row that stays in the list for the whole walk is returned exactly once, whatever moves, joins or leaves between pages;
  scoped to the space, tool and filters), returns `total` and a
  `next_cursor` while more rows remain (`spaceman_messages` has no cursor: it returns the first unacknowledged messages,
  marks only those delivered and reports `more`), and returns summary rows without the long text. `view: "full"` brings back every
  field and `fields` picks top-level fields (the `id` is kept; a name that is not a field of the object is refused with the available ones).
  `spaceman_tasks_list` also filters by `status` (unknown statuses are refused) and `role`, and lists tasks oldest first (each row's
  `position` is its place in the queue), and `spaceman_human_list` lists newest first (no longer open ones first), so that
  reordering the queue or answering an action between pages cannot skip a row. The get tools accept `fields`. The tools that change
  something (`spaceman_task_create`, `spaceman_task_set_status`, `spaceman_task_resume`, `spaceman_inbox_add`,
  `spaceman_inbox_set_status`, `spaceman_worker_launch`, `spaceman_worker_stop`, `spaceman_human_cancel`, the message
  and cross-space tools) acknowledge with the id, the new state and the key fields; `view: "full"` returns the whole
  object. **The result shapes changed:** `spaceman_tasks_list`, `spaceman_human_list`, `spaceman_xspace_list`,
  `spaceman_xspace_discover` and `spaceman_kb_list` returned a bare array and now return an object holding it. The REST
  API and the admin MCP are unchanged. See the Agent tools guide.
- **Custom human-action type slugs can no longer be a built-in type name** (`question`, `questions`, `approval`, `todo`,
  `message`, `custom`): creating one is refused, because type permissions and policies name the built-in types by those
  words and a custom type with the same slug would be unreachable there. A custom type created earlier with such a slug
  keeps working and nothing is migrated or refused at start-up; in type permissions that word now means the built-in
  type. To give the custom type its own permission, name it by its ID (type permissions accept an ID or a slug), so no new
  type is needed.
- **Questions action follow-ups.** The free-text boxes are named after their question for screen readers, an optional
  single-choice question can be cleared after a choice is picked, a free-text default is capped at 2000 characters, and a
  text reply to a questions card in Telegram gets a hint to use the app link instead of going to the space as a message.

### Added

- **Agents wait for events instead of polling (ADR-0123, T3).** `spaceman_wait_for` waits for a workflow run, a check suite, a pull request or review, or a generic `event` subject, and returns a wait ID. SpaceMan messages the agent instance when the wait matches, times out or can no longer be told. `spaceman_waits_list` lists the waits (an agent sees its own instance's, control the space's), and `spaceman_wait_cancel` cancels one (its input is `wait_id`, and it returns `id`). The tools exist for every run kind, and only in a space with an enabled event subscription. See the agent event waits guide.
- **Event waits in the web UI (ADR-0123, T5).** A run that waits for an event shows *waiting for an event* in the run list and the workbench, with what it awaits, its deadline and a cancel action. The Events page has a Waits tab.
- **Event wait API, CLI and limits (ADR-0123, T4).** `GET /spaces/{space_id}/event-waits` (filters `run_id` and `state`), `GET .../event-waits/{wait_id}` (`run:read`) and `POST .../event-waits/{wait_id}/cancel` (`run:control`, optional `If-Match`), and `spaceman event-waits list|get|cancel`. Three space limits: `event_wait_max_minutes` (default 1,440), `event_waits_per_instance` (10) and `event_waits_per_space` (100), with installation defaults under `limits:`. The `waits` summary on run reads is now shown on live runs only: an ended run of an instance no longer repeats the waits that belong to the run now serving it. Fixes the hand-back check's coverage of a reminded worker that answers by waiting for an event.
- **Watchdog guards and a `waits` field for event waits (ADR-0123, T2b).** A worker whose agent instance has an open event wait is
  not reminded or reported by the hand-back check, not flagged by the stuck check's idle-failure trigger, not reported by the
  finished-worker notice and not stopped by auto-stop after hand-back: the wait's timeout bounds it, and each clock starts over
  after the result's turn. Run reads (`GetRun`, `ListRuns`) carry a derived `waits` summary (`open`, `next_deadline`, `label`) for the run's
  instance.
- **`github-workflow-run-progress` template (ADR-0123, T8).** A built-in, facts-only template on `workflow_run.*`: its
  requested, in_progress and completed events are recorded as filtered deliveries ("facts only (event waits)") and as
  event facts, never as inbox items, so a re-run in progress is known to event waits. Definitions gain a `facts_only`
  field.
- **Human action type `questions`: several questions in one action.** `spaceman_human_ask` (and the API and CLI) accept
  `type: "questions"` with `request: {questions: [{id, prompt, options?, multi?, allow_text?, required?, default?}]}`,
  one to 50 questions; a question without options is a free-text question. The web form shows every question with radio
  buttons or checkboxes and an optional text field, and one **Send answers** button. The response is
  `{answers: {<id>: {choices?, text?}}}`, validated against the request (known IDs, choices from the options, one choice
  unless `multi`, text only where allowed, required questions answered). The answered view lists each question with its
  answer and `spaceman_human_get` returns the structured answers. Policies, type permissions and the Needs you filter know
  the new type. A Telegram card says to open it in the app. A migration rebuilds two small human-action tables to allow
  the new type; the existing types and rows are unchanged. `spaceman human respond` takes `--answers-file`.

- **Event facts, the groundwork for agent event waits (ADR-0123, T1a).** Migration `0078_event_waits` (forward-only) adds
  `event_facts` and `event_wait_coverage`. After an event's delivery is recorded, ingestion now notes what the event says
  about a GitHub workflow run, check suite, pull request or review inside the subscription's repository scope (also for
  events the template filters out, such as a successful CI completion), keeping the newest state per object. Facts are
  pruned after 72 hours and coverage after 30 days by the retention pass. A failing observation is retried by redelivery
  up to 5 times and then acknowledged; `spaceman_event_wait_observe_failures_total` counts the ones given up on. Nothing
  reads the facts yet, and no wait can be created.
- **Durable event waits, matched by ingestion (ADR-0123, T1b).** Migration `0079_event_waits_part2` (forward-only) adds
  `event_waits`. Central can now hold a wait for a GitHub workflow run, check suite, pull request or review, or for any
  accepted event on a subject, with a timeout. A wait is accepted only when an enabled subscription of the space covers
  its subject and repository. It is answered at once from the facts SpaceMan already holds when it names a commit, a run
  or a closed or merged pull request, and otherwise by the next matching event ingestion records. Every wait resolves
  exactly once: matched, timed out (on the shared deadline timer), uncovered (its subscription was disabled, deleted or
  narrowed, also by a template publish), cancelled, or error. Resolved waits are deleted after 30 days by the retention
  pass. No agent tool, API or message delivery yet (later tasks), so nothing creates waits in a running installation.
- **Event-wait results reach the agent instance (ADR-0123, T2a).** Migration `0081_messages_instance` (forward-only)
  rebuilds `messages`: `to_kind` accepts `instance`, and new `routed_from` and `route_reason` columns (also on the
  API's `Message`) say where SpaceMan had addressed a message before it routed it, and why. A resolved wait writes one
  result message from `event-wait` (only constrained fields, free text in code spans, GitHub links only) to its agent
  instance, read and noticed by whichever run of the instance is live, so a limit-wait resume, account switch,
  switch-back, watchdog restart or relocation moves nothing; control's waits answer to control, which auto-starts for
  them. When an instance has ended for good (no live run, no limit wait or account switch in progress, no relocation of
  the space in progress, not control's) its open waits are cancelled (end reason `ended`) and its unread results move
  to control with the route reason `instance_ended`. The check runs when a run ends, when a limit wait, account switch
  or relocation ends, and once at central start. An agent cannot address an instance.

### Fixed

- A space with more than 200 human actions no longer drops its newest answered actions from `spaceman_human_list`, the web list and the REST list: final actions now come newest first after the pending ones, and the tool reports `total_at_least` whenever its cap or its per-run read may have cut rows.

## [0.1.26] - 2026-12-12

This release merges the run's Claude account chip in the run header, the control switch-back fix for an instance that stays on a second account (ADR-0122), the answer to Claude Code's auto-mode environment dialog, and the Go 1.27.5 and golang.org/x/net v0.64.0 security build. **Upgrade central and the node agents: both need it.** There are no migrations and no new configuration keys. The node protocol is unchanged (minor 20, as in v0.1.25), so a node and central keep negotiating as they did before.

### Added

- **The run header shows the Claude account the run is on.** A chip with the account's display name (never its ID) sits
  next to the state in the run and terminal header. A run on an account that is not the space's default for its harness
  (a failover or switch stand-in) reads "name · stand-in", with a tooltip saying so. A switch or failover parks the run and
  starts a new run on the target account, so each run's chip shows the account that run is on: the new run shows the new
  account, and the switch notice links to it. The chip shows nothing for other harnesses, runs without a named account, or
  viewers who can't read the space's account names. No API change.

### Fixed

- **A control that SpaceMan kept on the second Claude account goes back to the default** (ADR-0122, amends ADR-0118).
  The control auto-start, the supervisor's relaunch and limit-wait resumes name the last run's account. ADR-0118 looked
  only at the instance's newest 25 runs. A control auto-started more often than that kept the stand-in for good, and so
  did its idle switch-back, even though the failover was recorded. Now the walk pages back (50 runs a page, at most
  2000). An instance whose every run, from its first, is SpaceMan's own launch on one account with no record has the
  space's default (or the role pool's best accounts) as its home. Changing the space's default or a pool's best tier
  therefore moves such an instance too. Central now logs each launch's account choice (`run account chosen`) and each
  switch-back.
- **Claude Code's "Teach auto mode about your environment?" dialog no longer stalls an unattended run.** The dialog
  (options "Yes", "Not now", "Don't show again"; strings of Claude Code 2.1.317) appears in auto mode after repeated
  denials. SpaceMan now seeds `autoModeEnvSetup.dismissed` in the run's `.claude.json`, and the dialog registry
  answers "Not now" as a safety net: never "Yes" (it starts an environment-scanning flow) or "Don't show again".

### Security

- **Built with Go 1.27.5 and golang.org/x/net v0.64.0**, which fix the govulncheck findings GO-2026-7037, GO-2026-7038,
  GO-2026-7039, GO-2026-7049, GO-2026-7051 and GO-2026-7052 (HTTP/2 and `net/http`, `encoding/json`, `mime/multipart`
  in the standard library; `ReverseProxy` trailers in `golang.org/x/net`). `govulncheck ./...` reports no
  vulnerabilities again. If you build from source, use Go 1.27.5 or later.
- **golang.org/x/crypto v0.60.0 no longer supports DSA (`ssh-dss`) keys.** The `ssh` package deprecated DSA keys and
  certificates in v0.58 and removes them in v0.60, so an operator-supplied DSA key (a deploy key or a pinned host key, say)
  no longer works. SpaceMan generates its repository keys as Ed25519, so nothing it creates is affected.

## [0.1.25] - 2026-12-05

This release merges the per-space and per-node disk usage measurement (ADR-0121), the worker auto-stop after hand-back (ADR-0120) and the notice fix for a working turn (ADR-0119). **Upgrade central and the node agents: both need it.** Central applies migration `0077_disk_usage` on start (forward-only; it adds the tables `disk_usage`, `disk_usage_scans` and `disk_usage_daily`, so take a backup first). Node protocol minor 20 carries `disk.usage`, and a node reports disk usage only to a central that negotiates it. The node agents have the new configuration keys `disk_usage.*` (`interval` is 1h by default; 0 turns the measurement off), and the new space limit `worker_stop_after_handback_minutes` (installation default 5; 0 turns it off) stops a finished worker run five minutes after its task leaves `running`.

### Fixed

- A repeated stop of a run is no longer dropped: every stop request, including each reconcile stop, gets its own
  idempotency key (central), and a stop of the same mode that is still undelivered is not queued again.
- **A long working turn gets a notice for each new batch of messages** (ADR-0119, amends ADR-0110). With
  `notice_while_working` on, the notifier held back every notice for the rest of a Claude Code turn after its first
  one: a notice the node refused (the program turned blocked between the checks, say) was never sent again in that
  turn, and messages that arrived after an accepted notice waited until the turn ended, unless the agent fetched its
  messages. Now the mark lasts only until the node answers: a refused notice is sent again, and each new batch gets its
  own notice, still at most one per run per minute, never while one is unanswered and never into a dialog or a blocked
  program.

### Added

- **Disk usage per space and node** (ADR-0121). Each node agent measures its data directory once per `disk_usage.interval` (1 hour by default; 0 turns it off), at idle I/O priority on Linux, and reports the allocated bytes of each space by category (repositories, worktrees, work, sessions, harness, attachments, memory, runs) and the node-level figures to central. The Usage page has a Disk view (`/usage?view=disk`), each space's Usage page a Disk card with a 90-day trend, and the read-only `list-disk-usage`, `get-space-disk-usage`, `get-space-disk-usage-history` and `get-node-disk-usage` operations have CLI commands. Figures are up to one interval old. A node sends its report only to a central that negotiates protocol minor 20 (this release); older pairs are unaffected. See [Disk usage](/operators/disk-usage).
- **Control hears about idle workers whose task is finished** (ADR-0119). A live worker run that sits idle for
  `worker_idle_watchdog_minutes` (10 by default) while its task is done, failed or cancelled gets control one
  notification asking it to stop the run (`spaceman_worker_stop`) or give it its next step, and one reminder when the
  run is still open as long again. Tasks in review are left out (they already wait on control). Nothing is typed into
  the worker.
- **Notice logging** (ADR-0119). Central logs each queued notice and each input the node refused (with the node's
  reason), and at debug level why a notice was held; the node agent logs each refused input with its reason. No text is
  logged.
- **Finished worker runs are stopped automatically.** A live worker run that sits idle at its prompt after its task was
  handed back (review, blocked, done, failed or cancelled) or is gone or reassigned is now stopped (interrupt, reason
  "auto-stop: task handed back") after the new space limit `worker_stop_after_handback_minutes` (installation default 5,
  `0` turns it off, at most 1,440; ADR-0120, amends ADR-0119). Workers whose task waits in review are stopped too
  (operator-approved). The idle-worker notice above now fires only for statuses auto-stop does not stop, or when the
  limit is 0, so every finished worker is stopped or reported; no stop while an account switch or limit wait moves the
  run. A run mid-turn, at a dialog or usage limit, waiting for a person, taken over, or blocked with an unanswered
  question to control is never stopped, and neither is one whose task runs again. Control gets one notification per pass
  naming the runs stopped.
  Upgrade note: the default is on, so after upgrading, idle handed-back workers are stopped five minutes after
  their task leaves `running`; set `limits.worker_stop_after_handback_minutes: 0` (or the space's limit) to keep the old
  behavior. A Terraform provider that lists the limits explicitly needs a follow-up to expose the new key.

## [0.1.24] - 2026-12-04

This release merges #487 (ADR-0118, amends ADR-0105): the control switch-back fix for a control that stayed on its
fallback account after the default had reset. It is a central-only change. **Upgrade central and take a backup first.**
Central has migration `0076_runs_instance_index` (forward-only). There is no protocol bump, no node agent change, no new
configuration key and no journal migration.

### Upgrade notes

- **Upgrade central and take a backup first.** Migration `0076_runs_instance_index` is forward-only: central applies it
  on start. It adds the index `ix_runs_instance` on `runs (space_id, instance_id, created_at DESC, id DESC)`, which the home
  account lookup reads. No data changes. To go back, restore the pre-migration snapshot.
- **Central only: no node agent change.** The change is in central's fleet and control code. The node agents need no
  upgrade and nothing on the node changes.
- **No protocol bump.** `internal/proto` is unchanged (`MaxMinor` stays 19) and no wire message changed.
- **No new configuration keys.** `usage_limit_switch_back` keeps its name and default, but its meaning widens (see the
  fix below): with failover and switch-back on, a run that failover started on a stand-in account goes back home too, and
  SpaceMan's own restarts start on home when it can take them.
- **No journal migration.** The node journal's schema is unchanged.

### Fixed

- **Control returns to the default account after its usage limit resets** (ADR-0118, amends ADR-0105). Control stayed on
  the fallback account after the default had reset, while new workers started on the default. Two causes: control's
  restarts (the supervisor's relaunch and the auto-start for waiting work) named the last run's account, so a control
  on the fallback kept it from session to session; and switching back only knew runs that a usage-limit switch had
  moved, not a control that failover put on the fallback when it was started. Now, with failover and
  `usage_limit_switch_back` on, an idle run on a stand-in account (moved by a switch, or given it by failover at its
  launch) goes back to its home account at an idle point once that has reset, and SpaceMan's own restarts and resumes
  start on the home account when it can take them (not held, through the headroom gate). When it can't, they stay on
  the stand-in, recorded as failover from home. Never mid-turn; an account a person or an agent chose is kept, including
  one a person named after a usage-limit switch to it. A home account that is unbound or disabled is never returned to
  (the restart stays on the stand-in). With switching back off, restarts record no evidence of a home account.

## [0.1.23] - 2026-12-04

This release merges #478, #479, #480, #481, #482, #483 and #484. It adds scoped API token grants and own-item reads (ADR-0117) to central, with the web token form that narrows a grant, and it stops Claude Code's LSP plugin recommendation dialog from stopping a run on the node agent. Terraform's guide gains the ADR-0116 section for API tokens (docs only). **Upgrade central and the node agents.** Central has migration `0075_scoped_grants` (forward-only: take a backup first). The node agents carry the harness change in #483 (the `lspRecommendationDisabled` seed and the dialog registry entry). There is no protocol bump: `internal/proto` has no new minor since v0.1.22 (`MaxMinor` stays 19), and no configuration key is added.

### Upgrade notes

- **Upgrade central and take a backup first.** Migration `0075_scoped_grants` is forward-only: central applies it on start.
  It adds `role_grants.permissions` and `inbox_items.source_token_id`. Existing grants stay whole roles, and existing inbox
  items are not any token's own items. Scoped token grants, own-item reads (`inbox:read_own`, `queue:read_own`) and the web
  token form's permission picker need central from this release. To go back, restore the pre-migration snapshot.
- **Upgrade the node agents** for the LSP plugin recommendation fix (#483). It needs only the new node agent, and no central change.
- **No node protocol bump.** The protocol minors are unchanged (the highest is still 19), and no wire message changed, so central
  and the node agents can be upgraded in either order.
- **No new configuration keys.** The node journal's schema is unchanged too: the only migration in this release is central's `0075`.

### Added

- **Terraform-managed API tokens are documented** (ADR-0116, docs only). The Terraform guide and ADR-0116 describe the
  `spaceman_api_token` resource in terraform-provider-spaceman, which issues a role-granted token for an external service and keeps
  its secret in the Terraform state. It reverses ADR-0035's "API tokens not managed"; SpaceMan's behaviour does not change.
- **Permission picker in the web token form.** Each grant of a new API token can be narrowed to some permissions in the
  **New token** dialog; it offers only what the grant's role holds, and global-only permissions only in all spaces.
- **Scoped API token grants and own-item reads** (ADR-0117, security-relevant). A token grant may list `permissions` to
  narrow its role to them, for example `{"role": "operator", "domain": "*", "permissions": ["inbox:write",
  "inbox:read_own", "queue:read_own"]}`. Unknown permissions, permissions the role does not hold, and global-only
  permissions in a space are refused. A narrowed grant counts as covered when its creator holds every listed permission
  there. The new permissions `inbox:read_own` and `queue:read_own` let a token read only the inbox items it filed
  itself (list, counts and get; any other item is not found) and only the tasks those items are linked to. Inbox items
  record the token they were filed with (`source_token_id`), so two tokens of one user are kept apart. The CLI takes
  `--grant ROLE[:SPACE]+PERMISSION...` on `spaceman token create`, and the web token list shows narrowed grants.
  Grants without `permissions` behave as before.

### Fixed

- **Claude Code runs no longer stop at the "LSP plugin recommendation" dialog.** Opening a file of a language with an LSP plugin (a `.rs` file, say) asked "Install this LSP plugin?" mid-session, which SpaceMan classified as an unknown dialog. SpaceMan now seeds `lspRecommendationDisabled: true` in the run's `.claude.json`, and the dialog registry knows the dialog (`claude.lsp_plugin_recommendation`, answering "Not now" / "No, not now" for either wording). The dialog check still withholds answers while Claude Code shows a status, so the seed is the fix and the entry only avoids a false `unknown`.

### Security

- **A token can no longer mint a token broader than itself.** `POST /tokens` checked the new token's grants against
  the user's grants only, so an API token could issue a token with its user's full grants. The grants are now also
  checked against the issuing token's own grants, as SpaceMan MCP server tokens already were, and against the user's
  grants as they are when the token is created (ADR-0117).
- **Linking an inbox item to a task needs `queue:read`** in the space (`set-inbox-status` with `linked_kind: task`), so
  a link cannot be used to read a task through `queue:read_own`.

## [0.1.22] - 2026-12-03

This release merges #472, #473, #474 and #475. It is agent-side plus the web UI: the node agent carries the relocation and launch fixes, and central's image carries a relocation card that lists the warnings a relocation reports. **Upgrade the node agents, and upgrade central for the relocation warnings in the UI.** There are no migrations. There is no protocol bump: `internal/proto` has no new minor since v0.1.21 (`MaxMinor` stays 19), and the only wire change is an optional, additive `warnings` list on a relocation's prepared repositories.

### Upgrade notes

- **Upgrade the node agents.** The relocation and launch fixes need only the new node agent.
- **Upgrade central for the relocation warnings in the UI.** The relocation card ships in central's web bundle, so central is
  optional: without it the agent's fixes still apply, but the warnings are not shown in the web UI.
- **No schema migrations.** Neither central nor the node agent's journal changes schema.
- **No node protocol bump.** The protocol minors are unchanged (the highest is still 19). A relocation's prepared repositories
  gain an optional `warnings` list, which is additive.

### Added

- **Relocation warnings are listed on the space's relocation card.** A problem the destination hit that did not stop Prepare,
  such as a Git LFS file that could not be downloaded and stays a pointer, is shown under the relocation with the repository's
  path and Git's own message. The prepared result carries it as the repository's `warnings` (see the Git LFS entry below).

### Fixed

- **Launches no longer queue behind repository syncs** (ADR-0115). A launch of a repository that is already cloned no
  longer waits for a sync of the space's repositories, and a launch that has to clone waits without blocking the space's
  other launches. A sync now refreshes the index of each worktree no run uses before its status, so a repository whose
  files were rewritten (after a relocation, and above all with Git LFS) is no longer hashed in full on every sync.
- **A launch says what it waits for.** The node agent logs `launch waiting` at Info, with the stage and, for the space's
  locks, what holds them, once a launch has waited 30 s (the Claude Code channel after 5 s, the Claude Code download
  when it begins), and `launch wait over` when that wait ends.
- **Relocation no longer fails Prepare on a repository that uses Git LFS.** Checkouts, worktrees and restores run with the
  LFS smudge filter off, so objects the destination cannot download no longer block the move. The destination then runs
  `git lfs pull` with the clone's own authentication (the repository's SpaceMan key, else the node's), pinned to the URL
  the repository was cloned from so a committed `.lfsconfig` cannot redirect credentials. A missing `git lfs` or a failed
  download is a warning in the prepared repository's `warnings` (new optional field), and the files stay pointers.
- **Relocation keeps the cause of a Git error.** Git's stderr was cut to its first 300 bytes; it now keeps up to 4 KB
  (the beginning and the end), credentials in URLs are removed, and the relocation's error text keeps its end when it is
  shortened to 2000 bytes.

### Security

- **Build dependencies pinned to patched versions.** `vite` and `esbuild` in the docs site, and `katex` in both the docs
  site and the web UI, are pinned through pnpm overrides to patched versions (#473).

## [0.1.21] - 2026-12-02

Agents can upload files and attach them to what they create. A node can answer Claude Code's managed-settings approval for settings its operator trusts, and a run whose account is refused moves to another eligible account. A run's final usage report is no longer lost with the connection, and recordings central will never store no longer stall live output after a reconnect. **Upgrade central first, then the node agents.** Migrations `0074_account_failure` (central) and `0011_usage_finals` (node journal) are forward-only, and node protocol minors 17 to 19 are new; mixed versions are safe.

### Upgrade notes

- **Upgrade central before the node agents.** Mixed versions are safe: each protocol minor below needs both sides, and with an
  older side its feature keeps the old behaviour (the upload tool says which side to upgrade).
- **Schema migrations are forward-only.** Central applies `0074_account_failure` on start, for the account failover
  of ADR-0111. The node agent's journal applies `0011_usage_finals` on its first start, for final usage reports that
  wait for central's acknowledgement. Take a backup before upgrading, as always.
- **Node protocol minor 17.** Agent uploads need both central and the node agent from this release. Mixed versions keep
  working otherwise: with an older node agent the upload tool answers that the node agent must be upgraded, and with an
  older central the node agent answers "upgrade central".
- **Node protocol minor 18 (`usage.ack`, ADR-0113).** Acknowledged final usage reports need both central and the node
  agent from this release. With either side older, final reports are sent once, as before.
- **Node protocol minor 19 (`recording.ack` with `gone`, ADR-0114).** Central's answer for a recording it will never
  store needs both central and the node agent from this release. With either side older, a node keeps asking about such
  a run, as before. The fix for the stalled live output (below) needs only the new node agent.
- **New optional node setting** `harness.claude.trusted_managed_settings` (ADR-0112): up to 20 managed settings, each one
  line of at most 500 characters, exactly as Claude Code's dialog shows them. The node answers "Yes, I trust these
  settings" only when every setting the dialog lists is on the list, so list only settings your organisation controls.
  Unset keeps the old behaviour: a run whose managed settings need approval still stops at `blocked_on_dialog`.
- **New space limits, on by default.** `notice_while_working` (set `0` to keep notices idle-gated, as before) and
  `usage_limit_failure_retry_after_minutes` (default 5; `0` never retries a temporary API error). Both need no action.

### Added

- **A node can answer Claude Code's managed-settings approval for settings its operator trusts.** With a
  `claude setup-token` login, an organisation's server-managed settings that can run code or redirect traffic (a
  telemetry collector, a marketplace's listed mods) stop every new run at "Managed settings require approval". List
  each setting, exactly as the dialog shows it, in the agent's `harness.claude.trusted_managed_settings`, and the node
  answers "Yes, I trust these settings" when every setting the dialog lists is on the list; any other setting still
  flags the run `blocked_on_dialog` (ADR-0112, **security-relevant**).
  The summary line must end in one of the two known closing sentences, every count must be 1 to 100, and any other
  prose between the list and the options rejects the dialog.
- **Operators are told when control stays at a usage limit past its reset.** The control watchdog ignores a limited
  control, so one that idled at an open limit 15 minutes after its known reset, with no park, wait or account switch
  scheduled, went unreported. The space's people now get one notice per limit window naming the space, the account and
  the limit kind.
- **Control is told when a worker run stays limited past its reset or idles with an account failure.** A live worker run
  with an open usage limit was skipped by every check, and one idle with a failed account (and no running task) too, so
  nobody heard of it. Now, with the hand-back check on (limit `worker_idle_watchdog_minutes`), control gets one message per
  episode when a run's usage limit has a known reset that passed that many minutes after the 10-minute park grace and is still open, or when a run
  has been idle that long with an account-level failure class (authentication, organisation, account hold, billing,
  cloud credentials, verification) and no running task. It names the run, its task, the limit kind or failure class and
  the time. A limit with no known reset, a transient failure class (overloaded, server error, output cap), a run
  already waiting for its limit or armed for an account switch, and a run whose task is running (the hand-back check
  handles it) are not flagged; the hand-back's second-stage message names the failure class. A restart of central does
  not repeat a message.
- **Notices reach a Claude Code run in the middle of a turn** (ADR-0110, **security-relevant**). A run busy with a
  background agent, subagent or workflow, or mid-turn, used to get no message notice until the work ended, and the
  control watchdog never reminded a control that was working or waiting on background shells. Now the one-line notice
  is typed anyway and Claude Code queues it, at most one per run until its turn advances or it reads its messages; the
  watchdog reminds such a control the same way. Dialogs, takeovers, usage-limit waits and other harnesses are never
  typed into. **Accepted risk:** a permission prompt that opens just as the notice is typed is approved by its Enter (a
  live check approved 6 of 33 timed sends). The new space limit `notice_while_working` (default on) turns it off.
- **Agents can attach files they produced.** The new agent tool `spaceman_attachment_upload` uploads a file from the
  run's working folder (its worktree) or its own instance folder, such as a screenshot, an image, a log or a report, as
  an attachment of the space, and returns its ID and `spaceman://attachment/<id>` reference (ADR-0109). The node agent
  reads the file without following links and never from an instance's harness configuration, and streams it to central
  over its own connection, so the bytes never pass through the model. The space's upload limit and quota apply, plus a
  per-run rate limit (30 uploads and 256 MiB per 10 minutes); the type is sniffed from the content, and the upload is
  audited as the run (**security-relevant**). Control, worker, KB and dreamer runs have the tool. An upload nothing
  references is removed after 24 hours, as from the web UI.
- **Agents can attach files to what they create.** `spaceman_human_ask`, `spaceman_message_send`, `spaceman_message_reply` and `spaceman_task_create` take an optional `attachment_ids` array (bare IDs or `spaceman://attachment/<id>`). It goes through the same checks as the REST API: at most 20, each an attachment of the agent's own space. The attachments are listed by `spaceman_human_get`, `spaceman_messages` and `spaceman_task_get` and show in the web UI like any other attachment. `spaceman_task_create` with `from_inbox_item` also copies the item's attachments. A response's attachments are hidden from runs unrelated to the action, like the response itself (fix: they were returned before).
- **A run whose account is refused moves to another account.** With usage-limit failover on, a run whose turn stops
  because Claude Code's account was refused (StopFailure `authentication_failed`, `oauth_org_not_allowed`,
  `account_on_hold` or `billing_error`, such as an expired OAuth token) now puts that account on hold, so no run starts
  or resumes on it in any space, and moves to another eligible account of its pool as at a usage limit (the role's pool,
  the daily switch budget, holds and the headroom gate apply). Control is told once, naming the problem; with no account
  to move to, the space's people get one notice too. The hold ends when an operator clears it, when the account's secret
  is rotated, when another run on the account shows it works (its next turn starts a while after a turn that stopped
  with no error), or after 6 hours at the latest; the run that was refused never ends it itself. Each of these ends,
  the expiry included, rechecks the pools the account is in, and a refused run waiting for an account resumes as soon
  as its pool gains one. With failover off, control is only told. Harbor Pilot runs are unaffected (ADR-0111, **security-relevant**).
- **A run stopped by a temporary API error is nudged to continue.** A run still idle 5 minutes after its turn stopped
  with `overloaded` or `server_error` gets one prompt asking it to continue, at most two per episode (a retry turn that
  fails again doesn't start a new one); after that, control is told once. New space limit `usage_limit_failure_retry_after_minutes` (default 5, 0: never). A run that
  stops with `verification_required` is reported to control once (ADR-0111).

### Fixed

- **Live terminal output no longer stalls for many minutes after an outage.** When central had deleted many runs'
  recordings, each one's first answer after a reconnect made the node agent hold back every live run's output until
  its catch-up pass had gone through all runs again. Now only the affected run is caught up again (ADR-0114). Runs
  central refuses (not this node's, or unknown to it) are answered as such from node protocol minor 19: the node stops
  asking about them every 2 s, its catch-up pass ends, and their local recordings can be pruned.
- **A run's final usage report is no longer lost with the connection.** The node agent journals it and sends it again
  until central has stored it (node protocol minor 18, ADR-0113): after every reconnect, and while connected every 1 to
  30 minutes, so the run's usage becomes final and its last growth is booked. A report central refuses for good (an
  unknown run, another node's run) is not sent again; one it never acknowledges is dropped after 30 days.
- **A usage report that changes nothing no longer makes open pages refetch the run.** An identical repeat writes no
  change entry and keeps the stored update time.
- **A task made from an inbox item no longer drops attachments past 20.** `from_inbox_item` (REST and `spaceman_task_create`) merges the item's attachments with the given ones; more than 20 in all is now refused as invalid instead of silently cutting the extra ones.
- **A run left idle at its usage limit after the reset is parked.** When Claude Code's own auto-continue did not
  restart a run, it sat idle until the 6-hour keep-alive ended. A live run whose known reset passed 10 minutes ago and
  whose limit is still open is now stopped and resumed through its limit wait (ADR-0079). Unknown resets keep the
  keep-alive.
- **Adding an account to a space at its usage limit now moves the waiting runs to it at once.** With usage-limit
  failover on, a run whose limit found no free account waited for its reset, or for the next probe (an hour or more)
  when the reset was unknown, even after an operator bound another account; a run kept alive at its limit was never
  moved. Now binding an account, enabling one, adding one to a role's pool, changing the pool's order or clearing an
  account's hold, or loosening a switch guard in the space's limits (turning failover on, for runs that hit their limit with it off; lowering or turning off the headroom gate; raising the daily switch budget; narrowing the near-reset window), re-checks the space right away: a parked run resumes on the new account within seconds, and a run kept
  alive at its limit moves to it at its idle point. Every guard of a switch still applies, to parked runs too (the
  role's pool, the daily switch budget, a reset within the wait window, holds, the headroom gate), nothing moves with failover off, and Harbor Pilot runs are unaffected. The
  change is audited (`account.pool_widened`) and control gets one message per re-check that moved something (ADR-0090
  amendment, **security-relevant**).
- **The node agent warns when Claude Code stops at a rate limit that the usage-limit scan doesn't recognise.** A
  StopFailure hook with `rate_limit` whose transcript scan finds no usage-limit record now logs a warning with the run
  ID and the harness version. Before, a field renamed by a newer Claude Code would have stopped limit detection
  silently, leaving runs idle at their limit without parking or switching. Claude Code 2.1.332's record format is
  checked and recorded in the harness contract: detection still matches it.
- **An interrupted first-time memory setup is now repaired on the next launch.** A launch that stopped after the checkout's setup began (an error, the deadline, a crash or a restart) left an empty checkout or a shared repository without `main`. The next launch fetches shared `main` into an unborn checkout that has no files of its own (a checkout with staged or untracked files is left for the checkpoint's merge, so nothing local is lost) or seeds it when missing, and a checkpoint creates `main` when the shared repository has none.
- **A cancelled memory flush no longer leaves `.git/index.lock` in an instance checkout.** Cancelling a flush (a
  shutdown or a dropped connection) signalled the git running in a checkout, and a git stopped while writing the index
  could leave its lock behind; every later checkpoint of that instance then failed with `index.lock: File exists` and
  its memory stayed uncheckpointed. A cancellation now lets the running git command finish and stops the work before
  the next one; this covers checkpoints, the fast-forward of idle checkouts, and the preparation and refresh of a
  checkout when a run launches. Only the operation's deadline still stops git itself. As a backstop for that case, a checkpoint
  removes an `index.lock` that is older than twice the checkpoint deadline, but only when the instance has no live run
  or is between turns, and never through a symlinked `.git`. The memory status report and the fast-forward checks no
  longer take `index.lock` (`GIT_OPTIONAL_LOCKS=0`), so they no longer make a concurrent checkpoint fail.
- **A human response that was already delivered is no longer typed into the terminal again.** A delivered one (accepted by the terminal or fetched by the run) is not typed again every 5 minutes until it is acknowledged. Only a pending one (neither accepted nor fetched yet) is re-noticed on the timer, a refused notice about a delivered response is retried, and a new run that started after it was delivered is noticed once.
- **A human response control has already fetched no longer keeps it from idle-stopping.** A waking response fetched
  before its notice was typed, or whose notice was rejected late, no longer counts as waiting for control; one inherited
  from an earlier run and never acknowledged still does.
- **An unresolvable checkout HEAD is logged.** When an instance checkout's `HEAD` cannot be resolved for a reason other than an unborn checkout, a warning naming the instance is logged, so the problem is visible.

### Security

- **A node can accept an organisation's managed settings on a run's behalf** (ADR-0112, security-relevant change).
  Only with `harness.claude.trusted_managed_settings` set, and only when every setting the dialog lists is on that
  list: Claude Code then applies those settings, which can run code or redirect telemetry. A setting or intro line with
  a word on ADR-0102's never-answer list still flags the dialog. Unset, nothing changes.
- **A run can no longer read, by ID, a file only a hidden human response refers to.** `spaceman_attachment_get` (and so `spaceman_attachment_save`) answers not found for an attachment whose every reference is a response or comment of a human action the run is not related to, the same rule that hides the response itself. A file with any other reference (an inbox item, task, message or the request) or none is unchanged, and `attachment_ids` (`spaceman_human_ask`, `spaceman_message_send`, `spaceman_message_reply`, `spaceman_task_create`) refuses such a hidden file with the error of an attachment not in the space, so a run cannot unhide it by attaching it. Operators and control are not restricted, and a file referenced elsewhere before this release stays readable.

## [0.1.20] - 2026-11-28

Node connection events and a per-node connected gauge. When an enrolled node's agent stays disconnected for longer than `nodes.offline_event_grace`, central publishes `fleet.node.disconnected`, and `fleet.node.connected` when it returns (ADR-0108), so subscriptions can alert on a node that is down. The per-node gauge `spaceman_node_connected{node=…}` shows each node's connection state at once, without the grace. This release also fixes the Spaces list, where a long description squeezed the other columns, and reduces a space-scoped `ingest_own` subscription to its own space in node events. **Upgrade central only:** no node agent or protocol change landed since v0.1.19, so node agents keep working unchanged. Migration `0073_node_offline_reported` is applied on start and is forward-only.

### Upgrade notes

- **Upgrade central only.** Nothing under `internal/agent` or `internal/proto` changed since v0.1.19, so the node agents
  need no upgrade and keep working as they are (node protocol minor unchanged).
- **Schema migration 0073_node_offline_reported** is applied on start and is forward-only. It adds one nullable column,
  `nodes.offline_reported_at`, which keeps each outage's report across a central restart. Take a backup before upgrading,
  as always.
- **New optional setting** `nodes.offline_event_grace` (default 2 minutes). Raise it to report only longer
  outages.
- **Space-scoped subscriptions see less of a node event.** A space-scoped subscription that ingests node events now gets
  only its own space in `data.spaces`. Fleet-scoped subscriptions keep the full list.

### Added

- **Node connection events.** A node whose agent stays disconnected for longer than `nodes.offline_event_grace`
  (default 2 minutes) now publishes `evt.spaceman.fleet.node.disconnected`, once per outage, and its return publishes
  `evt.spaceman.fleet.node.connected`. A reconnect within the grace, such as an agent upgrade, publishes nothing. The
  events name the node, its labels and the spaces pinned to it, and a subscription can ingest them with `ingest_own`
  (fleet scope for every node). After a restart, central gives each enrolled node the same grace before it reports it
  (ADR-0108). The first start after upgrading reports every active node that is already down, once its grace
  has passed.
- **Per-node connected metric.** `spaceman_node_connected{node="<node id>"}` is 1 while an enrolled node's agent is
  connected and 0 after it disconnects, at once (no grace); `spaceman_nodes_connected` stays the total. The series appears at a node's
  first connection since central started and is removed when the node is revoked.

### Changed

- **A space-scoped subscription sees only its own space in a node event.** `data.spaces` of an ingested node event
  is reduced to the subscription's own space; the other spaces pinned to the node are no longer listed. Fleet scope keeps
  the full list.

### Fixed

- **A long description no longer squeezes the other columns of the Spaces list.** The Name column took almost the whole
  table, so Slug and Node wrapped and the State badge was cut to "acti…". A name cell now has a maximum width and clamps
  its description to two lines (the full text is its tooltip), and Slug, State, Node and Updated stay on one line; on a
  phone the table scrolls inside its card. The same cell is used by the accounts, Git SSH keys, schedules and prompts
  lists.

## [0.1.19] - 2026-11-22

### Fixed

- **A parked run that was stopped, or whose task was handed back, is no longer resumed.** When a run parked at its usage
  limit was stopped, or its task was in review, done or blocked, the account switch (or the reset) still continued it as
  a new run. Stopping a parked run now gives up its limit wait (reason `run_stopped`), and a wait whose task isn't
  running is cancelled instead of resumed (reason `task_moved`). This also holds for a run parked after its task was
  already done, failed or cancelled: its wait is given up when the run is parked, and control gets no "will resume"
  message and the usage-limit hold doesn't count that task. A run that holds several tasks is parked with the one still
  being worked on (a running task before one in review, even when that was updated later), and control still hears when
  such a run ends if its wait was given up at park. A park that is given up this way no longer displaces another wait of
  the same instance that is still waiting, and when the run is stopped for it (an account switch, a switch back or the
  keep-alive limit) the stop message says its task is finished and that the run is not resumed, instead of promising
  that it continues or resumes. The keep-alive limit audits such a give-up that writes no wait
  (`limit_wait.park_given_up`), and a capped restart that writes no wait is audited as `limit_wait.restart_given_up`. A
  run stopped by an agent restart too often no longer displaces another wait of the same instance when its resume is
  given up: the task still goes back to the queue and control is told.
- **A stop that arrived just as a parked run was being resumed is no longer lost.** Stopping a parked run in the moment
  its resume had been claimed but not yet launched left the wait alone, and a new run started anyway. The stop now also
  gives up a wait that is being resumed, and the launch is rolled back.
- **A crashed backup no longer leaks its staging directory.** A backup is assembled in a hidden `.bkp_<id>.tmp-*`
  directory next to its destination. A hard kill, out-of-memory kill or reboot mid-backup left that directory
  behind, and retention never looked at it, so every crash cost a full backup's worth of disk. Central now removes
  such directories when it starts and before each backup. It only touches real directories with exactly that name
  that are at least an hour old, never follows symlinks, and logs and audits what it removed
  (`backup.staging_swept`). A directory that a running backup still holds (including one written by
  `spaceman backup create` in another process) is skipped, however old: each backup keeps a lock on its staging
  directory until it is stored. On S3 targets the same sweep also covers the leftovers of an upload that crashed.

## [0.1.18] - 2026-11-22

### Fixed

- **Worktree removal was refused on every 0.1.17 node.** The agent advertised protocol minor 15 although it implements
  16, so `spaceman_worktree_remove`, `spaceman_worktrees_prune` and automatic retention failed with "node speaks node
  protocol 1.15; removing a worktree needs 1.16". The agent now advertises 16, and a test fails when the protocol
  minor rises without the agent's advertised minor (or an explicit central-only entry).

## [0.1.17] - 2026-11-21

### Added

- **Remove finished worktrees safely: the `space.worktree.remove` node command (protocol minor 16).** Central can ask
  the space's node to remove one worktree of a configured repository. The node has a single removal path and no way to
  force it: it refuses, with a stable code (`invalid`, `outside`, `not_worktree`, `locked`, `no_remote`,
  `fetch_failed`, `live_run`, `dirty`, `untracked`, `unpushed`, `git_error`), anything that isn't a real linked
  worktree directly inside the space's `worktrees/` folder, a locked one, a failed fetch, a worktree a live or
  launching run uses, and any with staged, changed, untracked or unpushed work. It answers with a `worktree.removed`
  report, journaled so a repeated delivery never removes twice. A launch can no longer start a run inside a worktree
  claimed for removal, including through a symlink planted while the launch was recording its folder. ADR-0107.
- **Control tools to list, remove and prune worktrees.** Control-only agent tools: `spaceman_worktrees_list` joins the
  node's report with each worktree's owning run and task, the run's last activity and whether it is pushed as of the
  last fetch; `spaceman_worktree_remove` removes one (by repository and worktree, or by the `command_id` of an earlier
  removal that came back pending); `spaceman_worktrees_prune` lists finished work (tasks done or cancelled, run ended)
  and, with `apply`, removes up to `limit` of them (10 by default, at most 25); it does not read
  `worktree_retention_days`. A node below protocol minor 16, a relocating space and a worktree the last
  report doesn't list are refused, a worktree a live run holds is refused centrally, and the node's refusal codes are
  passed through. Each request and answer is an audit event of the target `worktree_removal`. ADR-0107.
- **Automatic pruning of finished-work worktrees: the space limit `worktree_retention_days`.** `0` (the default) means
  never, the range is 0 to 36,500, and it has an installation default (`limits.worktree_retention_days`) and a
  per-space override through the limits API, `spaceman limits` and the guide's limits page; changing it needs
  `retention:write` (space admins), like the other retention periods. For a space with a value
  above 0, the daily retention pass asks the node to remove worktrees SpaceMan created whose run has ended and whose
  tasks are all done or cancelled, once that many days have passed since the later of the run's end and the latest
  task finish. Oldest first, at most 10 per space and 50 per pass, with worktrees the node refused at their current
  HEAD going last; unowned worktrees, failed or open tasks and live runs are never touched, and the node's
  safe-removal checks run again for each. Removed worktrees count as `worktrees` in the pass. ADR-0107.
- **An opt-in weekly cleanup message to control: the space limit `worktree_cleanup_message_days`.** Default `0`
  (never), range 0 to 365; set it to 7 for weekly. Once per period the daily retention pass sends each space's control
  one system message asking it to tidy its repositories, with counts only (worktrees, finished, oldest age, unowned)
  and a pointer to `spaceman_worktrees_list` and `spaceman_worktrees_prune`. It is sent once per period even across a
  restart or a second central, is skipped when no finished worktree is left that the node hasn't refused, and removes
  nothing itself. The Repositories, Limits and Retention guide pages describe the worktree lifecycle and how to turn
  it on. ADR-0107.
- **Ingest the run dialog events of every space into one operations space: fleet scope for `ingest_own`.** A new
  subscription attribute `ingest_own_scope` (`space`, the default, or `fleet`; CLI `--ingest-own-scope`) lets one
  operations space turn the `dialog_detected` and `dialog_cleared` events of every space into inbox items. It needs
  `ingest_own` and an operator-level grant for the space, managed with `GET /event-fleet-scope-grants`, `GET
  /event-fleet-scope-grants/{space_id}` (`system:read`), and `PUT` and `DELETE /event-fleet-scope-grants/{space_id}`
  (step-up `system:write`, so a space's own roles, agents and chats can't grant; `DELETE` of a missing grant is 404)
  and `spaceman event fleet-scope list|get|grant|revoke`. A fleet-scoped subscription without the grant is refused
  (403, or 422 without `ingest_own`). It fails closed: after a revocation other spaces' events are filtered and the
  subscription can't be updated until its scope returns to `space`. Subjects stay exactly the two dialog subjects,
  depth stays 0, and only `space_id`, `run_id`, `dialog_id`, `dialog`, `signal`, `detected_at` and `cleared_at` are
  ingested. Grants and revocations are audited. Migration 0072 adds the grants table. ADR-0106, which amends ADR-0104.

### Changed

- **Repository reports spend a bounded effort on worktree status.** A report used to run `git status` in every linked
  worktree, a real fork and CPU cost at around a thousand worktrees. A worktree with no change for over 7 days now
  reuses an earlier status while nothing about it changed (judged from file modification times, with no git exec); at
  most 200 status calls run per report, recently changed worktrees first and then idle ones with no usable counts,
  then refreshes of old counts, the one attempted longest ago going first, and the allowance is shared across
  repositories. `WorktreeCheck.status` is `fresh`, `cached` (with `status_at`) or `unchecked`; an unchecked worktree,
  or cached counts older than 7 days, reports zero counts and an error saying the counts are unknown, so it is never
  read as clean. Worktree status runs with `GIT_OPTIONAL_LOCKS=0` so it doesn't rewrite the index. Relocation and
  export keep exact counts. The stamp can't see an edit deep inside an existing subfolder, which is why cached results
  are labelled. OpenAPI regenerated. ADR-0107.

### Fixed

- **A usage-limit hold with no known reset now always ends.** A hold whose reset was unknown (Claude Code's wrap-up
  path, or a status line that missed) stayed limited after its original run was gone, hours after the real reset. The
  limit-wait job now clears such holds once their window has passed since they were seen (5 hours for the five-hour
  kind, 7 days for weekly kinds, the 6-hour keep-alive for the `unknown` and `overage` kinds) with
  `cleared_by: expired`, ordered by expiry so the row cap never hides a due hold; if the account is still limited,
  the next launch opens a new hold. A status-line snapshot is not evidence that a limit is over, since its time is
  when the line was drawn, not when the data was read. ADR-0079 amended.
- **Account holds whose reset has passed are closed, and a switch can use an account whose probe is due.** The hold
  sweep now also closes open account holds whose known reset passed (plus the 2-minute grace) with `cleared_by:
  reset`, and publishes `usage_limit.cleared`. A hold with no reset whose probe time has passed no longer counts as
  held for failover: when every account is otherwise avoided, a switch falls back to it, and the resumed run is its
  probe, instead of ending `fell_back/no_eligible_account`. When a hold clears with its reset observed, the account's
  open `unknown`-kind holds with no reset seen no later than that reset clear with it (`cleared_by: evidence`). The
  `cleared_by` labels `reset`, `expired`, `quota_board` and `budget_status` no longer read as "an operator".
- **A run whose first turn ends in a usage-limit error now gets an account switch.** The run stayed in `error` with no
  limit wait and no switch row although another account had headroom. A fresh turn-0 run with a session is now
  resumable for a usage-limit switch, and the remaining silent cases (no session, no account) are recorded as
  `fell_back` with `no_session` or `no_account` (the web UI labels both). A run that was itself resumed fresh and
  limited at turn 0 is switched too, relaunched fresh when it has no session; a second turn-0 limit after a fresh
  retry still stops with `no_session`, so it can't loop.
- **After an account switch, the new run is no longer flagged with the old account's limit.** The switched run resumes
  the same Claude Code transcript, and its usage-limit scan read the previous run's `usage_limit_reached` record from
  the start, so it was reported at account A's reset and cleared about 30 seconds later. Limit records timestamped
  before the run's launch are now read past and not applied; a record without a readable timestamp behaves as before.
- **A large node's role memory flushes within its budget.** On a node with well over a thousand memory checkouts,
  `memory_flush` timed out for every space, because a cold cache costs about seven git processes per checkout, read
  one after another. Instance counts are now read on up to 8 workers bounded node-wide, with one reader per checkout
  shared by the status report and the flush. `memory.flush` has one budget from the request, flushes spaces side by
  side, most recently modified instances first, and reports unreached instances as stale; the turn wait, the
  relocation flush and checkpoints honour the same deadline. Waits back off from 200 ms to 2 s and re-check only
  unsettled spaces. A cold flush of 1,000 checkouts went from 24.3 s to 3.6 s (2,000: 47.3 s to 7.0 s).
- **Memory status fails closed when a checkout's git status can't be read.** A checkout the status guard refuses (a
  nested `.git`, a FIFO) was skipped as not a checkout, so an unpublished commit in it left the space reading clean
  and was never published. Only a folder without its own `.git` (or a stray non-directory entry) is skipped now; an
  unreadable checkout counts at least one change and one commit and is not cached.
- **Memory checkpoints no longer lose work in two cases.** A checkout that was unborn when it first got files
  committed a root unrelated to the shared history, so the merge failed with `unrelated histories` and the content
  survived only under `refs/conflicts/`; it now merges with `--allow-unrelated-histories` (add/add conflicts are still
  preserved), and the merge-base check treats only exit code 1 as unrelated, failing closed and retrying later on
  other errors. When a conflict is preserved, local changes that didn't conflict now reach shared main too, instead of
  only the `refs/conflicts/` copy.
- **Knowledge acceptance reports a merge that landed as accepted when the tips move afterwards.** If the target branch
  or the checkout's HEAD moves after the fast-forward landed, the proposal is reported as merged, with the merged
  commit and the tips observed, instead of failed; nothing is reset or rewritten. The limitations and the KB template
  now state the checkout rule: untracked files are allowed unless one sits at a path the merge adds, ignored files are
  never overwritten, and local changes to tracked files or an operation in progress refuse the acceptance.

## [0.1.16] - 2026-11-21

### Added

- **Account switch-back: a run a usage limit moved goes back to its original account after the reset.** Once the
  account a run was moved away from has reset, the run returns to it (in one move, even after several), only at an idle
  point and only while usage-limit failover is on. At most one switch-back per agent instance in 6 hours; it counts
  toward `usage_limit_switch_max_per_day`. The per-space limit `usage_limit_switch_back` (0 or 1, default 1) is
  readable and writable through the limits API (`GET`/`PUT /spaces/{id}/limits`), `spaceman limits` and the Accounts
  page's Account switching card. An account switch now reports `cause: switch_back` and an `origin_account_id` in the
  API and OpenAPI; a limit wait gains the cause `switch_back`. The web account switches list and a run's page show
  "Switched back", and `spaceman limits switches` has a `CAUSE` column. The guide's
  usage limits page explains when a run moves back and what never triggers it. ADR-0105.
- **Ingest your own run dialog events: `ingest_own` on a subscription.** A subscription can now turn this
  installation's own `evt.spaceman.fleet.run.dialog_detected` (or `dialog_cleared`) into inbox items, for example to
  raise an item when a run is stopped at a dialog. Set `ingest_own: true` on create or update (CLI `--ingest-own`).
  It is accepted only when the subscription's subject is exactly one of those two; any other subject, wildcards and
  everything ingestion can cause (inbox, task events) is refused with `validation_failed` (422). Own events are
  ingested only for the subscription's own space (its `data.space_id`) and at automation depth 0, so SpaceMan's events about an ingestion's items and tasks are never ingested, and `event_depth`, the rate
  limit and deduplication still apply. Other subscriptions keep filtering own events. Migration 0070 adds the column
  (off for existing subscriptions). ADR-0104.
- **A reworked Overview in the web UI.** From the top: the **top 5 items that need attention** (act before watch, each
  linking to where it is handled, with "See all (N)" to `/attention`; this replaces the "Needs attention" tile), a
  **Usage** summary (tokens today and over the last 7 days with the change against the 7 days before, a 14-day
  sparkline, and the top 5 spaces and models; tokens only, no cost), and an **Accounts** strip with each account's
  5-hour and 7-day window bars and any open limit (hidden when no account is bound). The Spaces table gains a
  "tokens 7 d" figure. The page adds three requests (`/usage/series` by space and by model, `/account-windows`);
  the Telegram Mini App home is unchanged. "Open Usage" links to `/usage`.
- **The Attention page lists items.** `/attention` now shows the itemised rows from `GET /attention` grouped **Act now**
  and **Watch**, each with what, where, since when and a link to the run, task, queue, usage page or cross-space page
  that handles it, with filters by space and kind. Pending human actions collapse into one row that opens Needs you.
  The installation cards (nodes, outbound events, backups, storage) stay below. The space overview's attention card also
  counts parked runs, account limits, failed account switches and incoming cross-space requests. The Mini App keeps its
  `/attention` page, with the web-only targets unlinked. `spaces[]` in the response now also lists a space whose only
  rows are parked runs, account limits or switches, or cross-space requests (its `total` stays 0).
- **`GET /attention` names what needs a person and covers four more categories.** The response gains `items[]`
  (kind, severity, space, title, since and a link target for blocked and failed tasks, quarantined events, unknown,
  failed and lost runs, budget notices and the new categories; at most 20 per kind, with the full numbers in
  `item_counts`) and per-space counts for runs parked at a usage limit, open account limits, account switches that
  failed in the last 24 hours and incoming cross-space requests. Each needs its existing read permission, so a user
  never sees another space's items. Human actions stay counted only. Existing fields and `total` keep their meaning: the
  new categories are not part of `total` (they are mostly information that clears by itself), and clients can sum
  `item_counts` to include them. Harbor Pilot budget state is not included yet. The counts come from the items queries,
  so a request makes twelve queries at most.
- **A Usage page in the web UI (`/usage`, in the sidebar's Work group).** Token usage across every space you can read,
  over 24 hours, 7, 30 or 90 days (90 days in daily buckets), grouped by space, account, model, role or harness. Select an
  account, model or harness in the table to filter by it; the range, grouping and filters are in the URL, so a view can
  be linked to and survives a reload. Names come from the response's labels, and a space row opens that space's Usage
  page. A note lists the runs whose usage isn't counted (Codex, and runs with only Harbor Pilot figures) per harness, so
  a missing figure isn't read as zero. An Accounts section shows each account's 5-hour and 7-day window and its open
  usage limits (`GET /account-windows`). A space's own Usage page now offers the 90-day range as well.
- **Usage across every space you can read: `GET /usage/series` (`get-usage-series`) and `spaceman usage all`.** Ledger
  tokens per hour or day, grouped by space, account, model, role or harness, with filters on each (at most 50 values
  per filter). Rows, totals, `labels` (space and account names) and `not_counted` cover only the spaces where you have
  `run:read`; an account is named only when it is bound to one of them, directly or through a role pool. `not_counted`
  gives, per harness, the runs in the range whose usage the ledger doesn't hold (Codex, and runs with only Harbor
  Pilot figures), so a missing figure isn't read as zero. A 90-day daily range works as before. The sums run in SQL,
  and migration 0069 replaces the ledger's time index with a covering one so they read the index alone (30 days of
  200k rows by space: about 50 ms). See ADR-0103. `GET /account-windows` (and `spaceman usage windows`) returns each
  subscription account bound, directly or through a role pool, to a space you can read (`run:read`), once, with its
  name, harness, latest 5-hour and 7-day windows and open usage limits. An account bound only to spaces you can't read
  is not listed and its name isn't disclosed. It reads stored state only and fetches nothing from a provider.
- **One list of the messages addressed to operators, across all spaces, and a Messages tab under Needs you.** `GET
  /messages` (`list-operator-messages`) returns the messages to operators from every space you hold `message:read` in,
  newest first, with the space's slug and name on each item so a client can act through the per-space ack, reply and
  resolve operations. By default only open messages (not yet acknowledged or resolved); `state=all`, `space` and
  `kind` filter, and `cursor` and `limit` (at most 200) page it. `unread_count` is the open count over all readable
  spaces, for a badge. Messages to control, roles and runs, and other spaces' messages, never appear. CLI: `spaceman
  message inbox` (`--all` follows every page). `/human?tab=messages` lists the messages addressed to operators from
  every space you can read, using `GET /messages`. Each row shows the space (linked), kind, sender, subject, age and
  state; you can acknowledge inline, or open one to reply, acknowledge or resolve through the per-space operations.
  Filter by unread or all, space and kind. The tab shows the unread count and refreshes live from the change feed. The
  per-space Messages page is unchanged.
- **Settings hubs in the web UI.** The sidebar's 18 settings pages are grouped into three entries, **Configuration**
  (Prompts, Roles & profiles, Skills, Approval policies, Action types, Cross-space, Nodes), **Integrations** (Events,
  MCP servers, Accounts, Git SSH keys, Harbor Pilot) and **Access** (Users, Sign-in providers, API tokens, Audit log,
  Backups, System). Each page shows its hub's tabs under its header as plain links (the current one has
  `aria-current`). An entry shows only if one of its tabs is visible to you. Every existing URL still loads directly,
  and `/configuration`, `/integrations` and `/access` open the first tab you may see. Account is only in the user
  menu now, and Attention is off the sidebar (`/attention` stays).

### Fixed

- **The node agent no longer floods the node with `git` processes when it reports memory status.** Each checkpoint,
  acknowledgement, failed sync and reconnect made the agent check every role-memory instance folder on the node with
  git, ended instances included. That is about seven git processes per folder per event, so the rate grew with the
  number of folders times the number of live runs. Status reports are now coalesced: at most one every 30 s, holding
  only the collections that changed (every collection after a reconnect), and never sent inline on an event. An
  instance's counts are cached under a fingerprint of its files and refs, so an unchanged checkout costs no git. In a
  test with 600 instance folders across 4 collections, a reconnect used to run about 26,800 git processes and every
  acknowledgement another 4,200 to 5,600. Now the first reports after a reconnect check every folder once (about 8,400
  processes, while git refreshes the indexes), and 40 acknowledgements after that run 88: their own head check, plus
  one report. The uncheckpointed-file and local-commit counts (SM-MEM-004) can be up to one interval old. The fingerprint
  also covers each file's inode and change time, so a same-size rewrite that keeps the modification time (`cp -p`,
  `rsync -a`) is seen, and cached entries of renamed or removed collections and instances are dropped. An instance
  whose unpublished commits cannot be counted (it diverged and lacks the new shared head's objects) is now never
  reported clean and never cached: before, the count failed as 0, the backup flush skipped the instance and a backup or
  relocation could go ahead without its commits. It is now checkpointed, and until then it counts as having
  unacknowledged commits. An instance folder that was only initialised (no commit yet) counts 0 commits, but only on
  positive evidence: git ran, said HEAD does not resolve, and HEAD's branch is neither a loose nor a packed ref. A count
  cut short by a stopped connection or agent, or any other git failure, counts as unpublished and is never cached.
- **A shutdown during a backup no longer logs a checkpoint warning for every role-memory instance.** Each backup's
  memory flush walked every instance of a space and kept going after the connection or the agent stopped, so each
  remaining instance failed at once with `context canceled`, logged a warning and recorded the error. Overlapping
  flushes (each backup sends its own) multiplied that. Flushes of a space now take turns, stop quietly when their context
  ends, and skip instances with nothing to checkpoint, so an ended instance's checkout costs no git. In a test with 8
  overlapping flushes of 40 instances, a cancellation used to log 320 warnings; now it logs none.
- **Accepting a KB proposal no longer fails because the knowledge branch is checked out in the KB repository's own
  checkout.** A repository cloned the normal way has its default branch checked out, so every acceptance was refused.
  SpaceMan now fast-forwards that checkout together with the branch (files and index match the new tip), after the
  KB's check passed and only if the checkout has no modified or staged tracked files, no merge, cherry-pick or revert
  in progress, and is still at the commit the proposal was checked against. Untracked files alone do not block, but
  a local file (untracked or ignored) that the new tip would overwrite is never replaced: the proposal fails naming
  the checkout and the branch does not move. A rebase of the target in any worktree refuses the acceptance;
  `merge.verifySignatures` no longer breaks it; a target that moved is reported as before; conflicts are still
  conflicts. A target held by a linked worktree is still refused.
- **A body with several diagrams no longer freezes the page for over 2 s.** Queued diagram renders ran back to back as one
  long task; they now yield to the page between two renders (diagrams since v0.1.5).
- **Two concurrent observes of a run no longer report out of order.** An observe sent the report it had built before
  it waited for the send lock, so of two concurrent observes the one that sent last could send the older state. The
  report is now read from the journal under the send lock, as the other report paths do.
- **A dialog flag raised again after it cleared is read again after the quiet period.** A flag that cleared through
  the run's observed working status kept its re-read backoff, so a flag raised again with no output was only re-read
  up to five minutes later instead of after the first quiet period. The backoff now ends with the flag.
- **The Messages drawer shows a reply's result, and a late re-read no longer reopens or replaces it.** A reply
  resolves the request on the server, but the open drawer kept the request's old state (and its Acknowledge and
  Resolve buttons) until the list refetched, which under the Unread filter never brought it back. The drawer now
  re-reads the request after the reply. The re-read after a reply, acknowledge or resolve could land after you had
  closed the drawer or opened another message, and it reopened the closed one or replaced the new one. It now updates
  only the message still open.
- **The Attention page's summary line matches its rows.** It said "N items need a person" from the server's total, which
  leaves out failed account switches and cross-space requests that are listed under Act now, so it could read 0 above
  rows. It now counts the Act now rows (human actions included) and the Watch rows.
- **Usage page follow-ups.** The page keeps the last figures on screen (dimmed, busy) while a new range, grouping or
  filter loads instead of blanking. With an account filter on, the Accounts table shows "—" for accounts outside it and
  marks the column "(filtered)". Grouped by harness, the chart legend uses the display name ("Claude Code"), as the table
  does. A selected row's toggle is named "Remove filter X". The "not counted" note links to the run pages.
- **The agent no longer stalls on a dead connection while reporting a dialog.** The messages about a run waiting at a dialog
  are now sent outside the run's dialog lock, in order, so a `cleared` can't overtake a `blocked` that is still waiting
  for a reconnect, and a stalled write no longer keeps the run's dialog lock (so a launch or a flag for that run no
  longer waits on it). The observation that clears a flag still reports and drains inline, so it can still wait for the
  write. A report for a dialog change is now built from the run's row as read under the send lock, so an older state
  never follows a newer one.
- **The divider beside the Terminals space list runs the full height of the workspace.** It stopped short of the footer
  and of the window's top and bottom edges, so it did not line up with the navigation's divider. The footer now belongs to
  the terminal column, and the divider runs from the header rule to the bottom edge of the window.
- **A busy node can no longer stall a backup in `memory_flush` or make it fail.** Central queued the memory-flush
  request on each node's connection one after another, with no bound, and started its wait only afterwards. A node
  whose outbound queue stayed full held the flush far past its one-minute wait, and when the stall watchdog fired the
  backup failed with `backup stopped in stage memory_flush: … context canceled`. The flush is now bounded end to end by
  its wait plus a short grace: requests are queued concurrently and give up at the deadline, and a node that cannot be
  reached in time is reported as `timed_out`. The flush runs under its own bounded context, outside the watchdog, so it
  never fails the backup: the backup goes on and names the spaces whose memory is possibly stale. Each node's outcome is
  logged and counts as progress on the backup status; a flush hook that outlives its bound can no longer report progress in
  a later stage and hide a real stall, and nodes are never told to wait longer than the flush has left. See the ADR-0091 amendment.
- **A run's exit code and reason are no longer lost when a repeated launch adopts its program after the run ended.** The
  agent recorded the found program's terminal on the ended run from a row it had read before waiting for the kill, without
  the lock that run-ending writes share, so a finished event observed meanwhile had its exit code and reason overwritten
  (the run stayed ended). The write now re-reads the row under that lock.

## [0.1.15] - 2026-11-20

### Added

- **A run blocked on a dialog says so in the web UI.** The run header and the space overview show a "blocked on dialog"
  badge, in place of the generic "waiting for input", for a run whose status is `blocked` with kind `dialog`. It links
  to the space's messages, where the notice explains the signal and shows the screen when the node sent one. A test now
  covers the notice text for an unknown dialog, a withheld answer and a dialog without a screen excerpt.
- **Interactive dialogs on a run's terminal no longer stall it silently.** The node now reads a run's screen when its
  output goes quiet and the program isn't working. It answers a few known startup dialogs from a registry (Claude Code's
  theme picker, "Adding a new directory" for a folder SpaceMan provisioned for the run, and the Code Mode opt-in, turned
  on only when the profile sets it), once and with named keys. It never answers permission, tool-approval or login
  dialogs. Any other dialog shows the run as `blocked_on_dialog` (in `spaceman_runs_list` too, instead of idle). The
  operators and control get a notice with the screen (secrets masked), and `evt.spaceman.fleet.run.dialog_detected` is
  published. Every answer is logged on the run. Node protocol minor 15. See ADR-0102.

### Fixed

- **The backup's memory flush no longer loses a node's answer when the call's deadline is short.** The wait a node was
  told to use was capped at the deadline without leaving room for the grace its answer needs, so a node that used its
  whole wait answered after the deadline and its spaces were reported as timed out. The wait now leaves the grace
  inside the deadline, and the "no answer within" detail names the bound actually applied.
- **A run's terminal dialog no longer outlives the run, and its history has an API.** A run that ends with a
  `blocked_on_dialog` flag open (it was lost, its launch failed, or the agent restarted over it) now has the flag closed:
  the node sends `cleared` on every path that ends a run, and central closes whatever is still open when it records the
  end, publishing `evt.spaceman.fleet.run.dialog_cleared` once. A clear from the observe path can no longer overtake the
  `blocked` it ends and leave the occurrence open on central. `GET /spaces/{space_id}/runs/{run_id}/dialogs`
  (`list-run-dialogs`, `spaceman run dialogs`) lists a run's recognised dialogs, newest first, without their screen text.
  The watchdog does not treat a control or a worker blocked on a dialog as stalled and does not type a reminder into it.
  The node-side part takes effect once the agent is upgraded.
- **A comment on a human action shows without a page reload.** The action's detail view was keyed by the listed version
  and neither a post nor the change feed refreshed it. Posting now updates it at once, and a `human_action` change (an
  agent's reply, another person's comment) refetches the open action through the existing change feed.
- **A run no longer shows "at usage limit" after the limit has reset and it carries on working.** The node looked for
  the end of a limit only when a turn ended, so a run that continued at the reset and then worked for a long turn kept
  its limit until that turn was over. The node now also scans the transcript when a run with an open limit starts
  working (or is adopted already working after an agent restart), and every 30 seconds while it keeps working. This is a change to the node agent: it takes effect on a node
  once the agent is upgraded.
- **A person's comment on a human action now reaches the agent that asked.** Only **Ask the requester** used to
  notify it, so a "done" written with plain **Comment** went unseen until someone asked for clarification. A comment
  on a pending action an agent asked now becomes a `comment` notice, routed and woken like a clarification (the
  action stays pending and nothing needs an answer). The requester's own comments don't echo back, and comments on
  final actions notify nobody. Migration 0067 allows the new notice kind.
- **A run whose profile turns on Claude Code's Code Mode no longer stops at its opt-in dialog.** With
  `CLAUDE_CODE_EXPERIMENTAL_CODE_MODE` set in the profile's settings env, every new session first asked "Code Mode
  (experimental)" in the terminal, and the unattended run waited there at turn 0. SpaceMan now records the Code Mode
  caveats as accepted in the run's `.claude.json` when, and only when, the profile sets that env.
- **A Telegram message no longer links to a URL it would itself refuse.** A link whose URL fit the 2048-byte limit as written
  but grew past it once normalised (each `#` in a fragment becomes `%23`) was emitted as a link entity, although the
  same check refuses the normalised URL. The limit is now checked on the URL that is emitted, so such a link is shown as text.
  Found by the nightly `FuzzRender` run.
- **Codex runs can now write their role memory (workspace-write), and dream runs the role memories they link.** The Codex sandbox
  only let a run write its workspace, so a run on Codex could not write the memory folders outside it. The run now
  gets write access to exactly those folders, and nothing else.
- **Dream runs can now write the role memories they link.** The `memory/<role>` links in a dream's workspace point
  at memory folders outside it, which Claude Code refused to write through. The run now gets write access to exactly
  those folders of its own space, and nothing else.
- **A parked run resumes as soon as its node's lease is renewed after a lapse.** When the usage-limit job looked
  at a due resume while the node's lease had lapsed, it put the resume off for 15 minutes, and only a new hello from
  the node brought it forward; a heartbeat that renewed the lapsed lease did not. The renewal now brings it forward too.
- **A parked run's resume refused for a reason other than its node is no longer shown as `node_offline`.** A launch
  refused as unavailable while the node's lease was valid (Harbor Pilot's budget status with `on_budget_status_unavailable: refuse`) was
  recorded on the usage-limit wait as `node_offline`, and retried after 15 minutes (or at the node's next hello). Such a wait
  now shows `upstream_unavailable` and is tried again after 5 minutes; a node hello leaves it alone.

## [0.1.14] - 2026-11-19

### Added

- **`harness.env_passthrough` in the agent configuration** names extra environment variables the agent copies from
  its own environment into Claude Code and Codex runs (default: none), for example `CLAUDE_CODE_TMPDIR`. Only exact
  names are accepted; patterns and empty entries are refused. These are refused: the variables the agent sets or
  reserves itself (`SPACEMAN_*`, `HC_*`, `HALLPASS_*`, `XDG_*`, `CLAUDE_CONFIG_*`, `HOME`, `PATH`, `TERM`, `COLORTERM`,
  `PWD`, `USER`, `LOGNAME`, `SHELL`, `CLAUDECODE`, `CLAUDE_PID`, `CLAUDE_EFFORT`, `DISABLE_AUTOUPDATER`,
  `DISABLE_UPDATES`); the agent's own and the harness's credential variables (`ANTHROPIC_*`, `CLAUDE_CODE_OAUTH_TOKEN`,
  `HARBOR_PILOT_TOKEN`, and every `CLAUDE_CODE_*` outside a short safe list); model-provider credentials and endpoints
  (`AWS_*`, `GOOGLE_*`, `CLOUD_ML_*`, `VERTEX_*`, `AZURE_*`, `OPENAI_*`, `CODEX_*`); proxy and TLS variables
  (`HTTPS_PROXY`, `NODE_OPTIONS`, `SSL_CERT_FILE`, `SSL_CERT_DIR`, …); and loader hooks (`LD_*`, `BASH_ENV`, `ENV`).
  The agent's own value always wins. The operator remains responsible for any other names
  they list. A profile's `claude_settings.env` stays the per-profile way to set Claude Code variables.

- **The watchdog reminds workers that forget to hand back their task.** A live worker whose turn ended while its task
  is still `running`, and that neither set the task to review or blocked nor messaged control, gets one reminder in
  its terminal after `worker_idle_watchdog_minutes` (default 10; 0 turns it off). If the reminder's turn leaves the task
  running, control gets one notification naming the run and the task as long again later. A worker waiting for a
  person, at a usage limit or taken over is left alone; one whose message to control is still open is waiting for
  control, so control is told instead. Each reminder is audited (`worker.watchdog_nudged`).

- **The watchdog flags worker runs whose program never connected to SpaceMan.** A running worker run whose program
  has not loaded its SpaceMan tools (the MCP bridge fetches them when the program starts) and made no SpaceMan tool
  call `worker_start_watchdog_minutes` (default 10; 0 turns it off) after it started gets control one notification
  naming the run and its task, once per run. It asks control to check the run's terminal rather than stop it. A long
  first turn, a run that waited at a usage limit and a run that started before central's last restart are never
  flagged. `spaceman_runs_list` shows each run's `turn`.

- **A sweep removes leftover recordings of deleted runs.** A recording folder left on the local backend, and S3
  objects of a run with no spool folder, were never removed after the run's recording was deleted or the run was
  gone. Central now sweeps the recordings directory and the bucket at start and every
  `artifacts.recording_reconcile_interval` (default 24h, `0s` turns it off). It removes only recordings of runs with
  `recording_deleted_at` set, plus, with `artifacts.recording_reconcile_absent: true` (off by default, because a
  restored older backup or a second central on the same bucket also looks like "absent"), runs the database confirms
  absent whose recording has been untouched for 24h. A database or listing error skips the run, a run that exists is
  never touched, and each pass is bounded (200 runs, continuing where the last stopped) and paced.

- **A gateway run's profile may set `CLAUDE_CODE_TMPDIR`.** It moves Claude Code's temp directory off `/tmp`, so a
  profile's `claude_settings.env` can use it. It is on the gateway allowlist of output and UI switches: it carries no
  credential or endpoint, and every other `CLAUDE_CODE_*` variable is still refused.

### Changed

- **The recording sweep finds leftovers with one query.** Instead of a database lookup per stored run, central asks
  once per batch of 500 stored run IDs which of them have `recording_deleted_at` set (by primary key, so no new
  index or migration is needed), so all leftovers are found in one pass and removed within ceil(leftovers/200)
  passes, instead of up to ceil(N/200) passes for N stored runs. The 200 limit now bounds removals per pass. A
  database error ends the pass with nothing deleted, and the opt-in
  `recording_reconcile_absent` mode still uses the per-run check unchanged.
- **The recording sweep lists one folder per run on S3.** With `artifacts.recording_reconcile_absent` off, the sweep
  no longer lists every segment object (memory grew with history); it lists the run folders with a `/` delimiter.
  Object ages are still read when absent mode is on. The reference now says that a removal also sets central's
  in-memory deleted mark for the run, and that with absent mode on a leftover can wait up to ceil(N/200) sweeps when
  N runs are stored.
  A space purge whose recording delete fails still leaves a leftover only the opt-in absent mode removes; this is
  documented in the code.

### Fixed

- **Pausing, disabling or reconfiguring an event subscription no longer delays an event by 30 seconds.** The ingestion
  manager stopped a durable subscription immediately, so an event the server delivered during the stop stayed
  unacknowledged, and the consumer started next (after the space resumed, or with the new configuration) received it
  only once the 30-second acknowledgement timeout expired. Subscriptions are now drained: events already delivered are
  handled and acknowledged first, for at most 5 seconds. The go-pulse SDK is updated to v0.1.7 for this
  (it also moves go-jose from 4.1.4 to 4.1.6). Events already delivered when a `while_paused=stop` space pauses are
  ingested during the drain. If the drain times out, the events still buffered no longer set the subscription back to
  `running` or count as rate limited.

- **Messages and notifications now reach a control (or worker) that waits at its prompt while background tasks run.**
  After a turn, Claude Code reports `working` ("1 shell still running") instead of `done` while background shells or
  monitors it started are still running. SpaceMan took that for a turn in progress, so no terminal notice
  was typed until the background work ended or the agent read its messages on its own. Workers' messages and
  task-review notifications to control could wait for most of an hour. The node now reports such a run with the
  status kind `background`. It takes idle-gated notices like a `done` run and is noticed as soon as it starts
  waiting, while control's idle stop, account switches and the watchdog still treat it as working (ADR-0100).

- **Turning the worker start check back on no longer flags long-running runs.** While `worker_start_watchdog_minutes`
  is 0 the watchdog now keeps the start records of running runs, so a run that began long ago is not reported as
  never started after the check is re-enabled.

- **A close record numbered while the local disk failed is no longer sent twice.** The close reached central but not the
  disk, so a later recorder for the run (started from a stale snapshot) read an open recording and ended the run again.
  The agent now remembers, per run and in memory, that it numbered the close, and a later recorder does not add another. The mark does not survive an agent restart, so a close that is on central but
  not on disk, followed by a restart, can still be sent twice; closing that case needs central to report its last record.
- **The agent's catch-up pass and capability reports are joined at shutdown.** `Run` started the recording catch-up
  pass, the capability loop and the report after hello as untracked goroutines, so one could still be running after
  `Run` returned (and, in tests, read package settings the caller restored next, a data race). They are tracked now and
  `Run` waits for them, bounded, like its other background work.
- **A capabilities report is written only on the connection it was checked against.** The agent now reads what it has
  sent, the protocol and the connection in one step and sends on that exact connection, so a reconnect in between makes
  the write fail instead of putting an older inventory on the new session.
- **A launch that fails before its program starts ends the run under the observe lock too.** Its failed write now takes
  the observe lock after the run's lock, like a stop, and the end work runs after the locks are released. A stop for a
  run this node had no record of takes it too, so every write that ends a run takes the observe lock.
- **An older capabilities inventory no longer overwrites a newer one at central.** The agent now remembers the newest
  capabilities generation it sent (a hello counts) and skips any report at or below it, with the check and the send
  as one step. Before, the report sent after a hello could read the cache, lose a race with the periodic/change
  report of a newer generation, and land last, leaving central stale until the next change or the 30-minute report.
  It also drops the duplicate identical reports.
- **Live terminal output is no longer held through the recording catch-up's backoff.** While central left one run
  unanswered the catch-up pass slept (1 s up to 30 s) with every run marked not caught up by a new request, so live
  output waited for the sleep to end. A new request or the first answer for a run now wakes it.
- **A stop can no longer be overwritten by a launch** (#272 and follow-ups). The managed Claude Code launch's `starting`
  write, and now also a pre-start failure (download, build, credentials, secrets), check that the run was not stopped
  and write under one lock, so a stop landing in between is kept. A launch re-delivered after a crash between starting
  the program and journaling it re-checks the run under that lock before adopting the program: when the run was stopped
  meanwhile, it stops the found program instead of recording it as running.
- **A run stopped before it had a program now gets its end-of-run work** (follow-up to #273). The run-end work (forget
  hook data, memory flush, final usage, deferred role renames, retiring the idle lease guard, removing saved
  attachments) is one helper. It now also runs when a stop ends a run before start (the guard the launch may have
  started is retired) and when a launch adopts a program of a run already stopped, which no longer leaks an idle guard
  or the run's attachments. The wait for that program to go after its kill has tests, and `TestGatewayRevokedOnPurge`
  no longer runs in parallel with the package's other tests, where it could pass the 500 ms write-lock limit.
- **The run-end work runs exactly once, and an abandoned launch retires its guard** (follow-up to #276). A launch that
  is abandoned after it started the space's lease guard retires it (a stop may have retired the guard before it was
  started). The runner reconcile re-checks a pending or lost run under the run's lock before it ends it, so a
  re-delivered launch or an observe is not overwritten and the end work does not run twice. Reading a run's previous row
  and writing the new one in `observe` is one locked step, so two concurrent observes (the monitor and a stop) cannot
  both see the run end.
- **A deleted recording stays deleted** (#262, #263, #264). Late chunks that arrive after the recordings were closed, or
  for a deleted recording, are dropped instead of recreating it; the deleted state is durable across restarts and
  against an S3 archive racing a delete; and central stops serving a deleted recording (`410 Gone`) and cleans up
  its leftovers at startup.
- **The terminal treats a deleted recording as final** (#266). The web terminal handles a `410` for a recording as the
  end of that recording, not as an error to retry.
- **A recording ends with its close record when the program ended before the recorder attached.** A program that
  exits between the agent adopting it (after a restart) and its recorder attaching, or between two attachments, can no
  longer be attached; the recorder used to stop without a record, so neither the local recording nor central's copy
  said the program had ended. It now records a gap (`finished`) and the program's close record, numbered above
  central's sequence like any other. A second recorder started for a run whose close is already recorded writes
  nothing more.
- **Test flakes** (#262, #267). The recording-retention test and the control watchdog test wait for the event they
  check instead of passing early.

## [0.1.13] - 2026-11-18

The `v0.1.11` and `v0.1.12` tags were created but never released (their release runs stopped at the gates, so no
images, archives or releases exist for them). This release ships everything planned for 0.1.11, plus the fix below for
a run stopped before its launch reached the node. The Terraform provider 0.1.11 works with it.

### Upgrade notes

- **Upgrade central first, then the node agents.** v0.1.13 speaks node protocol **minor 14** (v0.1.10: 13). Older
  node agents keep working but miss the node-side fixes (memory guard, harness-config filter, fast-forward, recording)
  and cannot take a role rename (see the last note).
- **Schema migrations 0061–0065** are applied on start, need no action and are forward-only: `0061_space_role_renames`,
  `0062_role_rename_failed`, `0063_role_rename_abandoned` (role rename, ADR-0093), `0064_limit_wait_cause` (a read-only
  `cause` on limit waits, ADR-0098) and `0065_space_role_description` (a space role's own description, ADR-0095).
  Take a backup before upgrading, as always. The node agent's journal gets migration `0010_role_renames`.
- **New settings, all optional.** Three space limits, `control_watchdog_minutes` (default 15, 0 turns the watchdog
  off), `control_watchdog_nudges` (default 3) and `control_watchdog_restart` (default off); and the node agent key
  `memory.fast_forward` (default on). The watchdog is therefore **on by default** in every space with a control.
  See the control guide.
- **Memory checkouts are stricter.** The node agent now refuses to run git in a memory checkout whose `.git` is not a
  real directory of its own, whose git configuration redirects or hooks git, or that holds links inside `.git`, a nested
  repository or a FIFO. The first time the node guards an existing checkout after the upgrade (its next run start or
  checkpoint), it removes the harness files git tracks there from the working tree; harness files written later stay in
  that checkout, unshared. Normal checkouts need nothing. A checkout the guard refuses (for example `.git` as a file or
  symlink, `objects/info/alternates`, a nested `.git` or a FIFO in the work tree, a gitlink, or `.git/config` setting
  `core.worktree`, hooks or a non-boolean `pager.*`) is not repaired: its runs start without memory and the node logs
  `role memory unavailable for this run`. Fix what the reason names, or delete that instance's checkout under
  `<data dir>/memory/<space>/<role>/instances/<instance>` (unpublished changes in it are lost, the shared history is
  kept). See troubleshooting, "Memory checkout refused". It never stages or materialises harness configuration
  (`.claude/`, `.codex/`, `.agents/`, a top-level `.mcp.json`) from role memory. Memory notes stay as they
  are; only such files stop travelling.
- **Renaming a role needs nodes on node protocol minor 14.** The rename moves the role's memory folder on the space's
  node (`memory.rename`), so a space whose node last connected with an older agent, or never connected, is refused
  (`409 node_too_old`) until the node agent is upgraded and has connected. Upgrade central first.

### Added

- **Rename a space role in place** (ADR-0093). `POST /spaces/{space_id}/roles/{name}/rename`,
  `spaceman role rename NAME --to NEW` and the administrator MCP tool `rename_space_role` (classified dangerous) rename a role and every
  live reference to it in one transaction: MCP grants, knowledge-base and dream configuration, schedules, the human policy
  successor, human type permissions, the account pool, memory, open tasks, unacknowledged messages, open knowledge-base
  requests and pending notifications. History keeps the name it was written with. A busy role is refused (`409 role_busy`,
  listing what to stop), as is a name already used by a role or a memory collection (`409 name_taken`); an invalid name is
  `422 validation_failed` and a stale `If-Match` is `409 precondition_failed`. `GET /spaces/{space_id}/role-renames` and `spaceman role renames` list the renames and the state of each
  memory move. Telegram does not offer them. See the roles guide.
  The role's memory moves with it: central renames its repository right after the commit (after a backup that is
  bundling memory, if one is) and finishes an interrupted move on the next access or at start, and the space's node gets
  a durable `memory.rename` command (node protocol minor 14) and reports `memory.renamed`. The rename's `node_state` is
  `pending` until then, `failed` with the node's reason if it could not move the folder, and `done` once it has; until it
  is done, launches of the role and dream runs in the space are held, the space cannot be relocated, and central refuses
  memory under the old name, and under the new one until the node has moved (`role renamed`), without creating a collection for it.
  The node agent speaks minor 14: it checkpoints the role's instance checkouts, sets a folder already under the new name
  aside under `.retained/`, renames the role folder with its checkouts and preserved conflict folders, moves the sync
  state, and reports `ok` (or `deferred` while a run of either name or a dream run is still active on it, moving when it
  ends; or `error`, tried again at its next start) until central acknowledges it; then it syncs the role under the new
  name, from where the old name stopped. Node journal migration `0010_role_renames` (applied on start, forward-only).

- **Control watchdog** (ADR-0099, SM-CTRL-008). A live, idle control that leaves work waiting (unacknowledged
  messages, reviews whose worker finished, ended runs, free worker slots while tasks are ready) for longer than
  `control_watchdog_minutes` gets a one-line reminder typed into its terminal, naming only counts. Reminders back off
  (5, 10, 20, 40 minutes, up to an hour). After `control_watchdog_nudges` unanswered reminders the space's people get a
  human action, and with `control_watchdog_restart` control is also restarted, resuming its session. A working,
  blocked, taken-over or usage-limited control, and a paused space, are left alone. Read-only state:
  `GET /spaces/{space_id}/watchdog` (`get-space-watchdog`), `spaceman space watchdog <space>` and a badge on the
  control row of the space overview.
- **Runs an agent restart stopped are resumed** (ADR-0098). A worker or diagnostic run that holds a task and ends because the node agent
  restarted (`stopped_by_restart`) is resumed by the limit-wait machinery: a new run of the same instance, the same
  worktree and account, `--resume` of its session, after 15, 30 and 60 seconds. At most 3 automatic resumes per chain
  (a resumed run that lived 30 minutes starts the count again); then the task goes back to `ready` and control is told.
  A task already in review, a run somebody asked to stop and control runs are not resumed. Limit waits carry a
  read-only `cause` (`agent_restart`) in the API.
- **A space role has its own description, and control can list roles** (ADR-0095). `spaceman role set --description`,
  `description` on the role API and a field on the web role form; empty falls back to the template's description. The
  role preview shows the effective description with its origin. Control runs get a read-only `spaceman_roles_list`
  tool (SM-CTRL-007): the space's roles with kind, description, template, harness and model, and no prompt text,
  settings, skills or accounts. The description is routing guidance only: it is not in the run's prompt or manifest.
- **Edit a prompt's or skill's name and description in place** (ADR-0095). `PATCH /prompts/{prompt_id}`
  (`update-prompt`) and `PATCH /skills/{skill_id}` (`update-skill`), `spaceman prompt update` and
  `spaceman skill update`, and an **Edit details** dialog on the prompt page. `If-Match` is required. No new prompt or
  skill version is made, so runs see no change in their instructions; the slug and kind stay fixed.
- **Retry or close a stuck role rename** (ADR-0093 addendum). `spaceman role retry-rename` and
  `spaceman role close-rename` (administrators; `--forget-node` gives up delivering a move to a node that is away),
  and `POST /spaces/{space_id}/role-renames/{rename_id}/retry` and `/close`. A closed rename is `abandoned` and leaves
  the node's old folder as an orphan; it is never deleted. A move the node cannot do ends `failed` with its reason.
- **Idle memory checkouts follow the role's shared memory** (ADR-0094). The node fast-forwards the checkout of a live
  run that is between turns, and refreshes a checkout at run start under the same checks, so an instance that waited
  between turns no longer writes on an old base and produces needless `conflicts/` folders. Only an idle, clean
  checkout whose history is an ancestor of the shared head is touched, never with a reset or a merge commit.
  `memory.fast_forward: false` turns it off.

### Changed

- `spaceman role set --skill` accepts a slug, `slug@number` or an ID. `role set` still replaces the role's whole
  configuration; its help now says only the space role's own skills are cleared, not the template's.

### Fixed

_The first entry below was added after the v0.1.13 release._

- **A role rename that races a memory sync no longer leaves a second memory collection under the old name** (#274).
  Central re-checks the rename inside the transaction that creates the collection, so a sync that passed the check
  before the rename committed is answered `role renamed` instead of stranding a new collection under the old name.

- **A run stopped before its launch reached the node no longer stays `pending` for ever** (#270). The node reports it ended
  ("stopped before start") so central closes it through the normal end path, and a launch that arrives after the stop
  does not start it. Stopping a run that has already exited or failed is now a no-op.

- **A recording is acknowledged only once central has stored it** (#242, ADR-0010 addendum). Central acknowledged the highest
  sequence it had accepted, so a failed write could let the node delete the only copy of records central never stored.
  Central now acknowledges what it synced to disk, closes and reopens a failed writer so the node ships the gap again,
  backs off 5 seconds before reopening a recording that failed, cuts a failed segment back to its last sync (removing
  it if nothing was synced) and never ages out a resync mark on a live connection. Reclaiming old recording directories
  that have no journal row remains a design (ADR-0096, not implemented): those directories are still kept.
- **Live terminals stayed empty after an agent restart, and a full disk froze them** (ADR-0097). A restarted agent
  re-shipped the whole recording of every journaled run, ended runs included, one at a time in run-ID order, and held
  back the live output of the runs it had not reached; and the recording writer latched its first write error, dropping
  all later output also for central's copy. Now live runs are caught up first and a waiting run is served between the
  batches of another, ended runs' history is paced at 8 MiB/s, the node persists what central acknowledged
  (`recording-acked` in the run's folder, so a restart re-ships only the rest (the first restart after upgrading
  re-ships everything once, paced)), learns central's sequence before it numbers an adopted run's new output, and a
  full disk no longer stops recording: output keeps flowing to central and the live view, the local recording resumes
  in a new segment after a 5 second backoff (up to a minute), and there is no `disk` `trunc` record any more. The node
  agent needs the update for the full-disk and catch-up behaviour, and central for acknowledging only stored records,
  which the node's saved acknowledgement relies on: upgrade central first, as above.
- **Memory git guard** (security-relevant, ADR-0025 and ADR-0094). The node refuses a memory checkout whose git dir is
  redirected (a symlink, a `gitdir` file, `commondir`, `core.worktree`, a bare checkout), that holds config-based hooks,
  links inside `.git`, gitlinks, a nested `.git` or a FIFO in its work tree, or that lacks its own
  `.git` directory. The checks run first and with timeouts, and cancellation sends SIGTERM first. `memory preserve`
  refuses a symlinked conflicts path.
- **Harness configuration never travels through role memory** (security-relevant, ADR-0025 addendum). Because Claude
  Code loads `.claude/skills` and `.claude/commands` from a directory passed with `--add-dir`, a skill one instance
  wrote into shared memory became active in every instance of the role. The node now excludes and sparse-checks-out
  `.claude/`, `.codex/`, `.agents/` and a top-level `.mcp.json`, also from history an older agent pushed, and hardens
  this against symlinks and hard links. Central keeps history it was already given.
- **A resumed run is told where its memory is after a role rename**, restating the memory folder (also for Codex) with
  a rename line, only for sessions older than the rename.
- **Role rename follow-ups:** a closed rename keeps its move command queued and orders later renames of either name
  behind it; launches wait for a pending rename; a rename onto a name clears the orphan marker; a relocation with an
  unavailable source closes the space's open renames, and a node that prepares a relocated space drops its stale role
  renames (the rename delete is taken under the rename lock, closed rows included).
- **Roles with no profile or a broken profile** are listed by `spaceman_roles_list` instead of dropped, and a role's
  description stays out of run manifests.
- **Starter roles are shared** (documentation): editing a starter template changes it for every space; a space role
  overrides per space.

## [0.1.10] - 2026-11-17

Patch release on top of v0.1.9. **Only the node agents need it**; central can stay on v0.1.9. It has no migrations, no
node protocol change (minor 13) and no configuration change. It fixes Claude Code runs stopping at Claude Code 2.1.326's
new "Adding a new directory" trust prompt before their first turn.

### Upgrade notes

- Upgrade the node agents. Runs already waiting at the prompt stay there: answer it, or stop and relaunch them after the
  upgrade.

### Fixed

- **Claude Code runs stopped at "Adding a new directory".** From Claude Code 2.1.326, a directory passed with `--add-dir`
  must be trusted like the working directory, or the session asks "This session hasn't worked here before. Is this a
  directory you created or one you trust?" and an unattended run waits there forever. The run's memory folder is passed
  that way, so every Claude Code run with memory on 2.1.326 or later stopped before its first turn. The node agent now
  trusts the memory folder too, exactly that folder, in the run's own `.claude.json` (ADR-0021). Only the node agent
  needs the update.

## [0.1.9] - 2026-11-16

**v0.1.8 was tagged but never released** (its release build produced no images), so its changes ship in v0.1.9.

Release on top of v0.1.7. **Central and the node agents both need it**, central first. The main changes are account
switching on usage limits (ADR-0090: a run that reaches its limit moves to another account of its pool, off unless
`usage_limit_failover` is on), Telegram chat threads per space with actionable cards (ADR-0089), the backup hang fix
(ADR-0091: a backup or verification that stops making progress now fails instead of holding `busy` until a restart),
the notifier no longer losing notifications around restarts, text replies to cards, and mobile dialogs (pinch-zoom,
wide tables, 16 px inputs). Memory conflicts now close when reconciled (ADR-0092), and queue policy changes reach control. It brings node protocol
minor 13 (v0.1.7 speaks up to minor 12), schema migrations 0054 to 0060, agent migration 0009 and the configuration keys listed below.

### Upgrade notes

- **Schema migrations 0054 to 0060 are forward-only: take a backup first.** `0054_account_pools` to
  `0058_pool_exhausted_notices` (ADR-0090) add account pools, account switches, a run's failure class, the usage ledger
  and the pool-exhausted notices. `0059_telegram_message_thread` adds the nullable `telegram_messages.message_thread_id`,
  the topic a card was sent in; a card row from before it has no topic recorded and is edited in place as before.
  `0060_memory_conflict_folder` adds `memory_conflicts.folder` (ADR-0092), and the node agent's journal gets its own
  migration `0009`. They are applied on start and need no other action.
- **Node protocol minor 13 (v0.1.7 speaks up to minor 12).** Upgrade central first, then the node agents. An older agent
  keeps working, and its runs still switch on a limit it reports, but only an agent of this release reports the status
  line's usage windows, the cost estimate and the `StopFailure` failure class, so the usage windows, the headroom gate's
  figures and a wrap-up limit's missing reset need the agent upgrade.
- **New configuration keys**, with their defaults (the usage-limit keys are also space limits, set with
  `spaceman limits set --space <space> --set <key>=<value>`, without the `limits.` prefix):
  - `backups.stall_timeout`: `10m`. A backup or verification with no progress for this long fails (1 m to 24 h, ADR-0091).
  - `backups.max_duration`: `1h`. A backup or verification running longer than this in total fails (10 m to 72 h, ADR-0091).
  - `limits.usage_limit_wait_if_reset_within`: `15` (minutes). A run whose account resets this soon waits for the reset
    instead of switching (0 to 1440, ADR-0090).
  - `limits.usage_limit_switch_max_per_day`: `6`. How many times one instance may switch account in 24 hours before it
    waits as ADR-0079 does; `0` never switches (0 to 50).
  - `limits.usage_limit_min_headroom_percent`: `0` (off). A new run does not start on an account whose known window usage
    leaves less than this percentage free (0 to 100). Running agents are never moved because of it.
  - `notification_defaults.threads` (Telegram administrator setting, not the config file): `auto`. See **Chat layout**.
- **Live account switching stays off unless `usage_limit_failover` is on.** That is the existing switch (default off).
  An installation that leaves it off keeps ADR-0079's wait, whatever the keys above say.
- **Chat layout.** Links start on `notification_defaults.threads = auto`, so a bot with topics enabled in BotFather moves each
  chat to a topic per space at its next space message, with one announcement in the chat without a topic. To keep one chat,
  set `threads` to `off`, per link or in the administrator defaults. **Topics the bot creates stay in users' chats**
  whatever you set later: Telegram deletes a topic only together with its messages.

### Added

- **Memory conflicts close when reconciled** (ADR-0092). Control and the dreamer get `spaceman_memory_conflict_list` and
  `spaceman_memory_conflict_resolve` (control: any role of its space; a dreamer: the roles of its dream), audited as the
  run. A conflict also resolves by itself, as the system actor `memory-reconcile`, when an accepted checkpoint removes
  its `conflicts/<name>/` folder; the preserved ref stays. Schema migration `0060_memory_conflict_folder` (applied on
  start, forward-only; the node journal gets `0009`); the node reports each preserved conflict's folder, so the tie is exact; a
  git read error resolves nothing; conflicts recorded before it close through the tool, the CLI or the web UI.
- **Queue policy changes reach control.** When a queue policy write changes `max_active` or an incident setting, control
  gets one system message with each changed field's old and new value (`max_active 2 → 4`) and the audit event; a write
  that changes nothing sends none.
- **Account switching** (ADR-0090, security-relevant). With `usage_limit_failover` on, a Claude Code run that reaches
  its usage limit moves to another account of its pool: at its next idle point it is parked and resumed at once with its
  session (`--resume`) under the next eligible account. Nothing is sent to the running process and no credential is
  written to the instance folder. Control gets one message per switch. A switch's resume re-checks the target and takes
  the pool's next account, or falls back to ADR-0079's wait, when it is no longer usable.
- **Pools:** a space's accounts for a harness form its pool, ordered by priority; an optional role pool replaces it for
  one role. A launch takes the space's default account first when it is eligible; otherwise, and for a role pool,
  accounts are taken by priority, then the fewest live runs, then binding order. A switch ignores the default and takes
  the pool order. Account usage does not rank the pool.
- **Wait if the reset is near:** a run whose account resets within `usage_limit_wait_if_reset_within` waits for it
  instead of switching; beyond `usage_limit_switch_max_per_day` switches an instance waits too.
- **Launch headroom gate:** with `usage_limit_min_headroom_percent` above 0, a launch or resume does not start on an
  account whose known window usage leaves less than that percentage free. Running agents are never moved because of it.
- **Pool exhausted:** when every account of a pool is at its limit, the parked run resumes at the pool's earliest reset,
  and the people get one informational human action per space, harness, role and window (and so a Telegram card). The
  notice is stored with the park, so a crash or a space at its open-action cap delays it but does not lose it.
- **Usage ledger:** tokens and the list-price cost estimate per space, account, role, harness and model, hourly (90 days)
  and daily (730 days), and each account's latest 5-hour and weekly windows. API: `GET /spaces/{id}/usage/series`,
  `GET /accounts/{id}/usage`, `GET /accounts/{id}/windows`, `GET /spaces/{id}/account-windows`, the account pools
  (`GET /spaces/{id}/account-pools`, `PUT /spaces/{id}/account-pools/{role}`) and `GET /spaces/{id}/account-switches`.
  CLI: `spaceman usage space|account`, `spaceman account windows|space-windows|pool`, `spaceman limits switches`.
- **Web:** per-space **Accounts** (pool order, role pools, failover and switch settings) and **Usage** (tokens first, the
  cost only as an estimate, a chart with a table of the same numbers) pages; a run links to the switch away from it and
  the one into it.
- **Evidence:** account switching is tested with simulated harnesses only. It has not yet been verified with two real
  claude.ai accounts (open item K-17).
- Telegram cards are actionable and edited in place (ADR-0089): a question's options, Approve and Deny, Mark completed,
  Acknowledge and Dismiss sit on the card, **More…** turns it into the full form and **Back** returns, and a resolved card
  becomes one line with no buttons. Reminders, escalations and assignments are replies to the card. A card of a space you can
  no longer see is edited to "No longer available here". A card outside its space's topic names the space.
- Telegram home: `/needs` lists every readable space with its total, and a **Needs you** summary is pinned in the chat without a
  topic and edited in place (at most once every 30 seconds). It counts only the spaces and action types the link may view.
  **Known limit:** a `/needs` row opens a form; it doesn't link to the item's card yet.
- A relink of the same chat by the same user reuses the topics of the revoked link, and a space's rename renames its topic.
- The backup status shows where a running backup or verification is (`current`: stage, stage start, files done, last
  progress; `stage` on the running item), and central logs every stage's start and end at Info.

### Changed

- Telegram guide: the section "Topics mode" is now "Chat layout" (the old anchor `#topics-mode` is gone). It no longer
  says a bound group gets notifier cards (it gets none: its replies and taps only), describes `/needs` as cross-space,
  and the setup page has the BotFather steps for topics.
- Telegram: the chat layout is chosen per link (ADR-0089). The new `notification_defaults.threads` setting (`auto`, `on`, `off`; default `auto`, which is on when the bot has topics enabled in BotFather) and a link's own override put every message about a space, needs-you cards included, in that space's topic; the digest and the "many changes" notice stay in the chat without a topic. The shared "Needs you" topic is no longer used: the bot posts a note in it once. The per-space `topics` flag and `topics_mode_default` are deprecated and have no effect. **Topics the bot creates stay in users' chats** when the layout is turned off again: Telegram can only delete a topic together with its messages.

### Fixed

- **The race gate running its runner out of memory.** CI's and the release workflow's `go race tests` died about 15
  minutes in with exit 143 (on v0.1.8 too): `internal/app`'s race test binary peaked at 13-15 GB on a 16 GB runner. The
  `testing` package keeps a finished parallel test, and the cleanup closures it already ran, reachable until every
  parallel test is done, so each test's whole central stayed in memory. The test harnesses now release what their cleanups
  hold (`cleanupReleased`): the binary peaks under 2 GB (live heap about 200 MB instead of 5.3 GB at the end).
  `scripts/race.sh` prints internal/app's peak RSS in its summary, and when it is interrupted it prints the last memory
  sample and the end of internal/app's output into the log, since a runner that goes down skips the artifact upload.
- **Run reports around a node agent's reconnect.** A run report issued between the agent's hello and its welcome went out
  before the protocol minor was negotiated, so a usage limit it carried was stripped; a run report issued between the hello
  snapshot and the connection being set went nowhere, and a run end that had only gone out live was never re-sent. Such
  reports are now held and re-sent after the welcome, and a limit change scanned in that window is held too. A hello that
  fails clears the hold.
- Input the node refuses (a busy or blocked program, a takeover, a run that ended) is no longer lost silently: the run
  page shows a "Message not delivered" toast and the audit log records the reason. Operator input containing control
  characters (C0, DEL and C1, other than tab and newline: escape sequences, carriage returns) is refused with a 400; `\r\n` is read as
  `\n`. A restored space starts control as soon as its lease is granted instead of at the next sweep.
- **Agent journal pruning.** A pruned run's recording directory is now removed with it, once its recording is fully
  acknowledged, and the journal is pruned every hour instead of only after a reconnect, so a long-lived connection no
  longer keeps ended runs and their recordings forever. The same pass removes recording directories that earlier
  releases left behind, but only those with no segments, a well-formed run ID, no journal row and nothing modified for
  24 hours. A recording that has segments and no journal row is kept (a lost journal makes every run look orphaned);
  reclaiming those needs central's confirmation and is not done.
- A Telegram text reply to a notifier card is now about that card. Replying to a question's card answers it (an option's
  letter, number or label, or free text; the same API call, version check and authorisation as its buttons, and a
  closed action says so); an approval is never decided from text; a reply that is not an answer goes to the card's own
  space instead of the chat's current one. A lone letter or number is matched against both an option's position and the
  start of every label ("C" with `Continue`, `Deploy`; "1" with `30 minutes`, `1 hour`): when they name different
  options the bot asks "Which option?" and answers nothing. Any reply to a free-text question is taken as its answer.
- Telegram notifications are no longer lost for changes made while central starts or while it is restarting: the
  notifier reads its start position before the listener starts, and resumes from a saved position (up to 5 minutes
  old) after a restart (ADR-0089 follow-up).
- **Web, phones: pinch-zoom while a dialog is open, wide editor tables, input zoom.** Mantine's scroll lock cancelled
  every two-finger touch while a modal or drawer was open, so the page could not be zoomed (or zoomed back out); pinches
  now pass (`allowPinchZoom`) and one-finger scrolling stays locked. A table in the editor that was wider than its dialog
  was cut off by the dialog's `overflow-x: hidden`; it now scrolls in its own box. Inputs are 16 px on touch screens, so
  iOS no longer zooms the page in when one takes focus. `ui-overflow.spec.ts` opens every dialog in phone emulation.
- The Telegram notifier has a `Ready` channel that closes once it is subscribed and has its start position. The e2e chat
  harness waits for it, because a change made before that is history the notifier doesn't replay: on a loaded runner a
  late-starting goroutine lost the first card and `TestTelegramTopicsModeRoutesCardsAndReplies` timed out.
- A backup or verification that stops making progress no longer hangs with `busy` set until central restarts. A watchdog
  fails it after 10 minutes without progress or 1 hour in total (new keys `backups.stall_timeout` and
  `backups.max_duration`), records it as failed with an error naming the stage,
  and the next backup can start. HTTP/2 connections to object storage now send health pings, so a silently dead
  connection no longer blocks a transfer forever.
- The CI and release race jobs no longer run until the hosted runner is lost. Every `go test -race` invocation has a
  timeout (25 minutes for `internal/app`, 15 for the other packages; CI uses 35 minutes for `internal/app`) and
  `GOTRACEBACK=all`, so a hung test ends as a panic with a dump of every goroutine; the job has a time limit, and its
  test output and a memory log are uploaded as the `race-output` artifact (CI) or `race-output-release` (release) when
  it fails. `internal/app`'s race cap in CI is now 2 (was 4), because its test binary reached 10-12 GB resident and
  exhausted 16 GB runners; the job takes about 14 minutes at the lower cap, measured on a hosted runner.
- Test flakes under heavy node load (test-only; no behavior change). The 100 ms write-lock guard (HP-DB-004) now stretches
  by `1 + load/CPUs` (at most 8x) when more threads are runnable than CPUs, for the default and for
  `SM_TEST_TX_MAX`; an idle machine and `SM_TEST_TX_STRICT=1` are unchanged, and every CI and release job that runs the guard sets `SM_TEST_TX_STRICT=1` (ADR-0062, update 2026-11-16). The S3 trickle test
  uses a 600 ms stall window. The large-recording catch-up test waits
  for progress instead of a fixed 20 s, the StopFailure scan test waits 30 s instead of 5 s for an event-driven report,
  the notifier budget test allows one more timed mapping write per elapsed second, the hello-reapply test applies 120
  journal runs instead of 400, and the fleet e2e cleanup retries emptying the agent directory.
- The node agent's runner reconcile (the monitor's first "snapshot" event, a restarted or missed-events notice) no longer
  marks a run whose launch is still in flight as lost or failed: it leaves those alone and re-checks the runner for the
  others before judging them. Before, a reconcile that landed between the journal's run and the process start ended the
  run, so its bridge calls answered "run is not active".
- The node agent now waits (up to 10 s) for its runner monitor to stop when it shuts down, so the monitor cannot still
  be reading agent state after shutdown returns.

## [0.1.7] - 2026-11-16

Release on top of v0.1.6. It is a central-only release: the node agent is unchanged, so agents can stay on v0.1.6. It has
no migrations, no node protocol change and no configuration change. It fixes the web terminal's reset and "load earlier"
behavior and the Telegram sender and topics, and it polishes the Mini App home and the links on Telegram cards.

### Added

- A Telegram card for a human action whose body is cut at the message cap now has an **Open in app** button, which opens that
  action's page in the Mini App. Cards of other kinds still have no button.

### Changed

- The Mini App home's **Needs you** list is compact: its rows only open, so it shows no selection boxes and no bulk bar.
  The full human-action list keeps its bulk actions.

### Fixed

- After a terminal reset (a seek, or **load earlier**), the web terminal no longer shows the old screen in rows the new output
  has not drawn yet. The new terminal is erased out to the largest size the old one had, so a later resize shows nothing old.
- **Load earlier** puts the viewer's lines back only once the catch-up has reached the record the screen ended on, so they no
  longer end up at the bottom of the scrollback.
- A live terminal whose stream ends or is refused while **load earlier** waits for its records no longer stays "reloading":
  the button comes back.
- Telegram's urgent sends (callback answers) are no longer starved by long cards. A quarter of the sender's worker slots (two
  by default) are kept for Interactive messages, so a multi-message send waiting in the rate limits cannot hold every slot.
- Creating a Telegram topic is now charged to the sender's rate limits like any other Bot API call. The wait for that budget
  no longer holds the link's topics lock, so the link's other topic messages do not queue behind it.
- A human action with a priority the Mini App does not know yet sorts as normal in the **Needs you** list. Before, it had no
  rank in the sort.

## [0.1.6] - 2026-11-15

### Added

- `telegram.webhook_base_url` (environment `SPACEMAN_TELEGRAM_WEBHOOK_BASE_URL`): the public https base URL the Telegram
  webhook is registered under, for a deployment whose `public_url` is not reachable from the internet. Empty keeps the
  webhook under `public_url`. The webhook path and secret-token check are unchanged.
  A path prefix is for the reverse proxy, which must strip it before forwarding (central serves only
  `/telegram/webhook/<id>`). The host must differ from `telegram.miniapp_host`.
- The Telegram Mini App home leads with a cross-space **Needs you** list: the total number of pending human actions, the five most urgent (then oldest) with their space names, and a See all link to the full list. A `startapp=needs` deep link opens it. No new API.

### Changed

- Telegram cards now show a message body as formatting (bold, code, lists, links) instead of raw Markdown, and send the whole body instead of cutting it at 600 characters: what doesn't fit in the card goes in numbered reply messages ("(2/3)"), up to four messages, and the rest is left to the app. The continuation messages are edited, added or deleted when the card changes, each call within the sender's rate limits, and a deleted one is not remembered after a restart. A message card says "Unread" or "Read" instead of the internal state "stored". At content level `summary` a card still never shows a body.
- Control can close a task that never had a worker run (control did the work itself) as **done** straight from backlog or ready with `spaceman_task_set_status`, a result required; the audit event is marked `direct`. The task must have no unmet dependency and no open `blocks_task` human action. No other transition changes, and operators and workers cannot use it.
- Developer tooling: `make e2e-up`, `make e2e-spec SPEC=… GREP=…` and `make e2e-down` run one e2e spec against a stack that stays up; `make e2e` and `make screenshots` stop their stack on failure and Ctrl-C; the dev stack picks free ports when the defaults are taken and drops `SPACEMAN_*` variables; `ui-overflow.spec.ts` checks its three widths in parallel (12.3 to 5.1 minutes).

### Fixed

- Telegram Mini App writes (POST, PUT, PATCH, DELETE) are no longer refused when `public_url` is plain http or has a port. The one allowed origin is now `https://<miniapp_host>`, the URL the bot's menu button opens, instead of one built from `public_url`'s scheme and port. The check is still exact: one origin, no wildcard. Mini App buttons and download links now use `https://<miniapp_host>` too.
- Attaching a file or image in the Telegram Mini App (new inbox item, human-action responses, messages, tasks) no longer fails with "authentication required". The upload sent a cookie and CSRF token, which the Mini App never has; it now sends the Mini App's `Authorization: Telegram` session like every other call. An inline image is previewed in the composer and stored as an attachment reference.
- A Mini App live stream that is refused with `mfa_required` now shows the finish-MFA message instead of the generic reopen screen.
- The Telegram Mini App settings page no longer says topics mode is "Not available yet". It shows, read-only, which of your spaces use topics and what to do in BotFather if Telegram refused a topic in your chat. `get-my-telegram-link-prefs` reports `topics.spaces` and `topics.refused`, and `topics.available` is true while the bot runs.
- The restore banner now goes away when an administrator dismisses it. Before, the Dismiss button only hid itself and the banner stayed while any space was paused, even on purpose. A new restore shows it again. The `acknowledge-restore` operation is now also an admin MCP tool (a dangerous one, so it needs approval).
- The human-action lists sort before they truncate, so a top-N view (the Mini App home) shows the most urgent pending action even when more than a page is pending; before, a newer urgent item was cut off and the oldest were kept.
- Admin MCP tools whose operation requires `If-Match` (`set_space_state`, `update_space`, and the other versioned writes) list `if_match` as a required argument and say so in the description, so an approved call is not refused with a 428 and approved again. Operations where it is optional (a missing version means create or overwrite, e.g. `move_task`, `set_space_limits`, the draft saves) keep it optional and make no 428 promise.
- `save-harness-profile` and `save-role-template` document `If-Match` as optional: creating one does not read it. Updates still require it (428 without).
- A question request refused with `unknown field "allow_text"` was a request of another type (approval, to-do, message), where `allow_text` is not a field. The refusal now names the type and the fields it takes, and the `spaceman_human_ask` request description says `allow_text` is for questions only.
- After a restore or reconnect, a node agent no longer reports ended runs twice or in a burst: the reconcile's inline report skips runs the connection's paced follow-up has yet to send, and runs it already sends.
- Central's shutdown waits for in-flight run relocation steps, so one can no longer run against a closing store. A relocation kicked after shutdown began resumes from the database at the next start.
- On phones the run message box matches the height of its Send and inbox buttons (16px font, so iOS Safari doesn't zoom on focus), and the run message bar controls line up.

### Security

- The response write bound (`http.write_idle_timeout`) skips only the node WebSocket route. A download or event stream
  that carried WebSocket upgrade headers used to be exempt from it.

## [0.1.5] - 2026-11-15

Release on top of v0.1.4. It adds the Telegram integration (ADR-0083): a bot you chat with, a Mini App that opens inside
Telegram, topics and group mode. All of it is built and tested against a fake Telegram server and none of it is verified
against a real bot yet, so the release makes no production-readiness claim. It also adds usage-limit handling for Claude
Code runs (ADR-0079). **Central and the node agent both need upgrading**, central first: central adds migrations 0050
to 0053, and the node agent adds its journal migration 0008 and node protocol 1.12. Telegram needs one new setting,
`telegram.miniapp_host`.

**Upgrade notes:**
- **Upgrade central first and check that it starts** before any node agent. Central's migrations since v0.1.4 are 0050
  (usage limits), 0051 (every Telegram table; it rebuilds `role_grants` with its rows kept), 0052 (link-code confirmation)
  and 0053 (the leaked-code signal). They are forward-only in production: take a backup first, and to go back restore a
  snapshot taken before them.
- **Upgrade the node agents after central.** The agent's journal gets migration 0008 (a run's reported limit), and the node
  protocol goes from 1.11 to 1.12, whose run reports may carry the usage limit a node detected. A node agent below 1.12
  keeps working as before, without usage-limit detection. The journal now deletes ended runs after `journal_retention`
  (default `720h`).
- **Restarting a node agent ends its runs**, as before: let them finish or pause the node's spaces first.
- **New configuration:** `telegram.miniapp_host` (a lower-case DNS name, the host the Mini App is served on; with no host
  set, the Mini App fails closed). Also new are `telegram.api_base_url`, `http.stream_heartbeat`,
  `usage_limit_max_wait_hours` and `journal_retention`, each with a default.
- **Telegram stays off until it is set up:** an administrator configures the bot, and someone with `space_config:write`
  turns on each space (`enabled`). Nothing changes for a deployment that doesn't do either.

### Added
- Telegram Mini App watch-only terminal (ADR-0083, TG-10-3; the bot isn't usable yet): off by default. A space's admin turns on
  `terminal_watch` in its Telegram settings, and a run page in the Mini App then shows the live terminal of that space's
  runs to links that may watch terminals (operator and up). It is read-only: no keys, paste, size or takeover, and no replay.
  The stream comes straight from central over the Mini App host, never through Telegram; the server refuses it again
  unless the space opted in and the link holds `terminal:watch`, and a stream already open ends (`forbidden`) at the next
  re-check once the setting is turned off. New `get-telegram-space-features` tells the Mini App
  whether to show it.
- Mini App: your Telegram settings page is editable (notification categories, quiet hours, digest, muted spaces and your
  time zone, which is per user; topics are shown read-only). Saves send `If-Match`; a stale save reloads the form with a
  conflict notice. The queue page shows the read-only "Next" card (never `record=true`).
- `move-task`, `ack-message` and `resolve-message` accept an optional `If-Match` with the resource version; a stale version is a
  409 `precondition_failed` and changes nothing, and requests without it behave as before. The Telegram chat sends the card's
  version with them, so a change between its check and the call is a conflict, not a stale action.
- Telegram topics mode (ADR-0083, TG-11; the bot isn't usable yet): a space whose Telegram settings turn `topics` on gets a
  topic of its own in each linked private chat, and its open actions go to a "Needs you" topic. The bot creates a topic on
  first use and remembers its thread per link. Chat replies go to the topic the user wrote in. A topic that was deleted
  or closed is created again once; if that fails, or the chat has topics off for the bot, the message goes to the main
  chat. Topics only choose where a message appears; who may receive it is unchanged.
- Telegram group binding (ADR-0083, TG-13-2): `put-space-telegram` takes `group_chat_id` to bind a forum supergroup to a
  space (`0` unbinds; left out keeps it), for space admins only (`telegram_group:write`). The bot must be a member of a
  supergroup with topics (422), a group serves one space (409), and `spaceman telegram` gets `--group-chat-id`. In a
  group, refusals and answers to button taps are alerts only the tapper sees, a refused command gets one short reply
  that shows nothing, forms link to the Mini App with a `t.me` direct link (Telegram refuses app buttons in groups), and
  posts to a group take the `send_limits.group_per_minute` limit. The bot stays in a forum supergroup until it is bound
  (it still leaves chats that can never be bound) and leaves a group that loses its binding.
- Telegram group mode authorization (ADR-0083, TG-13-1): in a forum supergroup
  bound to a space, every button tap and command acts as the tapping person's own linked account and grants, never the
  binder's or the group's. Members without a link, or whose account can't use the space, are refused; nothing outside the
  bound space is reachable; forms and confirmations belong to whoever opened them; enforced approvals are never decided
  in a group. Only summaries are ever posted to a group, whatever the space's content level, and files never are.
- **Telegram bot and Mini App (ADR-0083), documentation.** A guide (the site's Telegram page) covers linking an
  account, the bot chat (spaces, inbox capture, queue, runs, messages, control), needs-you forms and approvals (including
  the per-space opt-in for enforced approvals), the Mini App, topics mode, group mode, notifications with quiet hours and
  the digest, and the administration settings. An operator page (Telegram setup) covers
  `telegram.miniapp_host` (it must match the bot's host, and it fails closed without it), webhook versus polling, the
  trusted proxy, and that the planned Terraform `spaceman_telegram_bot` needs central's `miniapp_host` set first. LIMITATIONS lists what
  Telegram can't do (web only, no `web_app` buttons in groups, an opt-in watch-only terminal, summary-only groups), and
  SECURITY and the threat model cover the link principal, limited links for pending MFA, single-use bound confirmations,
  opt-in enforced approvals, fail-closed Mini App hosts and the stream heartbeat. **The bot and Mini App are tested against a fake
  Telegram server only; nothing is verified against a real bot yet.** The guide also covers topics mode, group mode
  (binding by an administrator, summary-only, alerts only the tapper sees, silent on foreign commands, when the bot
  leaves), the watch-only terminal, the editable Mini App settings and the command menu (`/needs`, `/help`, `/settings`;
  there is no `/new` or `/digest`).
- Telegram link preferences (ADR-0083 amendment TG-10-4; the Mini App page that edits them comes separately): two Mini
  App operations read and save the notification preferences of your own Telegram link (categories, quiet hours, digest,
  muted spaces) and your time zone. The link is always the session's own; nothing else can be changed there. The Mini App
  may also read what the queue picks next (`queue-next`), without recording the decision.
- Telegram needs-you common actions (ADR-0083, TG-7-3, not usable until the bot ships): every pending card can be
  claimed or released, commented on, answered with a question to the requester (a clarification, which never answers the
  request), and withdrawn after a confirmation tied to that card's version. A photo or file sent as the reply to a comment
  prompt becomes an attachment of the comment, and the card's attachments come back to the chat with forwarding and saving
  off, where the space shows content. A card that went stale gets a conflict and is redrawn, never overwritten.
  Approvals still can't be withdrawn from Telegram.
- `http.stream_heartbeat` (default 15 s, 1 s to 45 s) sets the heartbeat interval of the change feed and the terminal stream, so a
  proxy that drops idle connections (about 100 s) never sees them idle.
- Telegram queue, runs and messages (ADR-0083, TG-8b; the bot isn't usable yet): `/queue` shows what runs, what is ready
  and what waits, with status changes, placement (top, up, down, bottom) and incident decisions after a confirmation;
  `/runs` shows the live runs and stops one after a confirmation (the API requires `run:control`); `/messages` lists what
  agents sent to the operators, to reply to, acknowledge or resolve. `/control` turns plain text into drafts you send to
  the space's control run; its replies come back to the chat. There is no task creation or run launch in chat.
- Telegram needs-you forms (ADR-0083, TG-7-1, not usable until the bot ships): `/needsyou` lists what waits for you; questions
  (options and free text), todos (steps), messages and custom types with a simple response schema (a step-by-step wizard)
  are answered in chat as you, with the same checks as the web. Approvals stay in the app.
- Telegram approvals (ADR-0083, TG-7-2, not usable until the bot ships): an advisory approval is decided in chat with
  Approve → Confirm, and a denial asks for a note. An enforced approval stays in the browser unless its space sets
  `enforced_approvals = confirm`; then it takes a second confirmation in chat, checked by the server. Withdrawing an
  approval from Telegram stays refused.
- Telegram inbox capture (ADR-0083, TG-8a-2; the bot isn't usable yet): a message to the bot becomes an inbox item in
  the chosen space. Text or a caption is the body, photos and files become attachments (up to 20 MB, through the API's
  upload checks), a forward adds a "Forwarded from" line to the body, and an album becomes one item. Every capture is
  answered with an ack. A webhook update is acknowledged before it is handled, so an update in flight when central
  restarts is lost together with its ack; send it again. Reading an item in chat also sends its first attachments,
  with forwarding and saving off.
- Telegram notifications (ADR-0083, TG-6-2, not usable until the bot ships): quiet hours send silently, reminders, escalations
  and assignments to you arrive as their own messages, a daily digest is sent at each user's own local time, and the bot's
  message mappings are pruned after 30 days.
- Configuration: `telegram.api_base_url` (default `https://api.telegram.org`), the Bot API endpoint for the planned
  Telegram bot (ADR-0083). It is settable only in central's configuration, never through the API. Nothing uses it yet.
- Telegram groundwork (ADR-0083, not usable yet): migration 0051 with every Telegram table, and the inbound side of the
  bot: a hardened webhook route `POST /telegram/webhook/<hook id>` outside the API (secret token checked in constant
  time before the body is read, a refusal before the body closes the connection, a 10 s real-clock read deadline,
  256 KiB limit, `update_id` dedupe, a bounded queue that answers 503 when full), a long-polling mode, and a dispatcher that serves private chats only and tells unlinked users how to link, at most
  once an hour. The route answers 404 until bot configuration ships. New metrics `spaceman_telegram_webhook_requests_total`,
  `spaceman_telegram_updates_total`, `spaceman_telegram_updates_queued` and `spaceman_telegram_poll_errors_total`.
  **Migration 0051 must follow 0050** (the usage-limit work): it is released only after it.
- Telegram bot configuration (ADR-0083, not usable yet): `get-telegram-bot`, `put-telegram-bot` and
  `delete-telegram-bot` (`/api/v1/telegram/bot`, CLI `spaceman telegram bot get|set|delete`; system:read to read,
  system:write with a step-up to change). The bot token is write-only: checked with Telegram's getMe, sealed, and never
  returned, logged or audited (reads show `has_token` and `token_version`); the webhook secret is generated and rotates
  with each token. Settings: `enabled`, `mode` (webhook, which needs an https `public_url`, or polling),
  `miniapp_host` (a lower-case DNS name, not an IP address or the public URL's host) and `webhook_ip_allowlist`
  (canonical CIDRs). Central brings the bot up at start and on every change (commands, menu button, then `setWebhook`
  or polling) and retries a failed start. Configuring a different bot revokes every Telegram link. The System page and
  `get-system` show the bot's health from `getWebhookInfo`.
- Telegram settings (ADR-0083, TG-3c; the bot itself is not usable yet): `get/put/delete-telegram-settings` for the link
  policy, link-code and Mini App lifetimes, send and inbound limits, notification defaults and the topics-mode default,
  and `get/put/delete-space-telegram` plus `list-space-telegram` for each space's opt-in, content level, enforced
  approvals, topics and terminal watch. Every write needs `If-Match` and a step-up and is audited; a field left out
  takes its built-in default and only what was set is stored. Changes apply without a restart. Spaces stay invisible to
  Telegram until enabled. Linked users over the inbound action limit get one "slow down" answer (new outcome
  `throttled` on `spaceman_telegram_updates_total`).
- Notification preferences: an optional `timezone` (IANA name) on the Account page. The planned Telegram digest and
  quiet hours use it and stay off until you set one; there is no server-wide fallback.
- Metrics: `spaceman_telegram_*` for the outbound queue of the planned Telegram bot (sends, drops, 429s, overflow
  notices, queue depth and wait; ADR-0083). Nothing sends through it yet, so they stay at 0.
- Telegram security core (ADR-0083, not usable yet): the Telegram principal acts as its link's capped subject
  intersected with the user's current grants, never with step-up, own-account operations or a token. Every API
  operation, raw route and the change feed has a reviewed Telegram class (a new one is unreachable from Telegram until
  classified). The main host answers `Authorization: Telegram …` with 401 before any cookie is read; the Mini App's
  Telegram mode of the API accepts only that scheme, drops cookies and never sets one. Approvals can't be decided
  from Telegram. Migration 0051 also rebuilds
  `role_grants` (rows kept) to allow link grants.
- Telegram linking, protocol core (ADR-0083 decision 2, not usable yet: no chat surfaces): the Account page's
  operations `create-telegram-link-code`, `get-telegram-link-code`, `cancel-telegram-link-code` and
  `confirm-telegram-link` (`/api/v1/me/telegram/link-codes`). A browser session with a recent re-authentication (never
  an API token) creates a single-use code (only its SHA-256 stored, `link_code_ttl_seconds`); `/start <code>` in a
  private chat with the bot binds it to that Telegram account and asks it to confirm, naming the server's host and the
  account's display name and masked e-mail ("This wasn't me" cancels and is audited); only then, and only from the
  session that created the code (a re-authentication carries it, a logout or new sign-in doesn't), does the web
  confirmation make the link. Its grants are the user's grants at that moment capped by the link policy
  (`link_default_max_role` as a ceiling, admin only with `link_allow_admin_cap`, SSO grants only from an SSO session
  with `link_sso_grants`). Migration 0052 adds `tg_confirmed_at` and `created_session_id` to link codes. New outcome
  `link` on `spaceman_telegram_updates_total`.
- Telegram Mini App page and downloads (ADR-0083, not usable yet): the Mini App host serves `tg.html` and the build's
  assets with their own headers (`script-src` pinned to Telegram's loader by its exact URL, `frame-ancestors
  https://web.telegram.org`, no `X-Frame-Options`); the main host never serves `tg.html` and its headers are
  unchanged. `create-telegram-download-link` (`POST /api/v1/telegram/download-links`) mints a link to one attachment for
  the caller's Telegram link, and `GET /tg-dl/<id>` on the Mini App host serves it: random ID kept by hash, valid 60
  seconds and 3 requests, the link's permissions checked on every use, `Cache-Control: no-store`, `Referrer-Policy:
  no-referrer`, the one CORS header (`https://web.telegram.org`) of the host, and `/tg-dl/<redacted>` in logs.
- **Runs survive Claude usage limits** (ADR-0079, Accepted; SM-RUN-004..006). When a Claude Code run reaches its
  subscription's 5-hour or weekly limit, or a Harbor Pilot gateway runs out of accounts or budget, SpaceMan holds the
  account until the reset, keeps a short wait alive, parks a long one with its session and task, resumes it at the
  reset with `--resume`, and tells control and (for waits over 12 hours) the space's people once. The entries below
  give the details. New guide page "When an account runs out", and a "Usage limits" section in Known limitations.
  Read it before you rely on this: no live subscription limit has been observed on a SpaceMan run, so the tests are
  simulated (scripted node, fake transcript records, fake clock, fake Harbor Pilot; the gateway side also ran against a
  real Harbor Pilot demo, still with a scripted node); a gateway reset is an estimate from Harbor Pilot's quota board;
  and Codex runs are not covered.
- Usage limits, groundwork (ADR-0079): central migration 0050 (a run's reported limit, the `usage_limits` and
  `limit_waits` tables), the agent's journal migration 0008, and node protocol 1.12, whose run reports may carry the
  limit a node detected. Both migrations are forward-only in production: take a backup first. Upgrade central first,
  then the node agents; a node agent below 1.12 keeps working as before.
- Usage-limit detection on the node (ADR-0079): when a Claude Code run's turn ends, and when it ends, the
  node agent reads the typed usage-limit fields of the run's transcript (from where it stopped last time) and reports
  the limit (kind, reset time, since) or its clear with the run, once per change. No transcript text is logged or
  sent.
- Usage limits are visible (ADR-0079): central stores the limit a node reports for a run (`limit` on runs, and in
  control's `spaceman_runs_list`). It opens a hold on the run's account, or on the Harbor Pilot connection or project,
  and clears the hold when a run on that account reports the limit over. A run that ends at a limit ends with
  `usage_limit`. New reads: `GET /spaces/{id}/usage-limits` (including other spaces' holds on the same accounts),
  `GET /spaces/{id}/limit-waits` and `GET /accounts/{id}/usage-limits`, also available as `spaceman limits holds`,
  `spaceman limits waits` and `spaceman account holds`. New events: `fleet.usage_limit.reached` and
  `fleet.usage_limit.cleared`.
- Runs waiting for a usage limit to reset are kept alive and protected (ADR-0079 decision 3): a worker or diagnostic run
  at its limit no longer counts against the space's concurrency limit (it still counts against the node's capacity),
  gets no terminal notices until the limit clears (its messages wait, then are noticed), and control's idle stop is not
  armed while control itself is at its limit. Control gets exactly one message when a run reaches its limit and one when
  the limit clears, written with the change that causes it, never once per report.
- Usage-limit holds block launches (ADR-0079): a launch or resume on an account (or Harbor Pilot connection or project)
  that any space holds at a usage limit is refused (429) with the reset time in UTC, or with the next re-check time when
  the reset is unknown; a refusal writes nothing. When a hold with an unknown reset is due for its re-check, exactly one
  launch goes through as the probe; the next re-check backs off from 1 h, doubling, up to the keep-alive maximum. A
  control run that ends at a usage limit is no longer restarted, counted against the restart budget or reported to
  people, and control auto-start waits for the reset. Two new space limits: `usage_limit_failover` (off by default)
  lets a launch use another bound account of the same harness without a hold (never a direct account for a space routed
  through Harbor Pilot), and `usage_limit_keep_alive_max_minutes` (default 360). "Clear now":
  `POST /spaces/{id}/usage-limits/{limit_id}/clear` (`spaceman limits clear`, run:control) clears only that space's
  hold and says when other spaces still hold the account; `POST /accounts/{id}/usage-limits/clear`
  (`spaceman account clear-holds`, account:write) clears every space's holds on the account. Both are audited, and
  each cleared space's control is told once.
- Runs at a usage limit are parked and resumed at the reset (ADR-0079 decisions 4–6). A run whose reset is further away
  than the keep-alive is stopped at once, one still limited after the keep-alive is stopped then, and one that ends, is
  lost or is swept while at its limit is parked too (control, worker and diagnostic runs). At the reset, SpaceMan
  resumes it as a new run of the same instance with `--resume` of its session (a fresh session with its original
  prompt when the space moved node), and its task points at the new run. Control resumes first, then the oldest, at
  most five every 10 seconds. A wait that can't resume yet (node away, space paused or full, account still held) keeps
  waiting, and the node's hello or the space's resume brings it forward. After `usage_limit_max_wait_hours` (new
  space limit, default 168) a worker's task goes back to the queue, ready and unassigned; control is never given up
  on. Control gets one message per park, resume and release, in place of the run-ended notice, and a parked control
  isn't auto-started. A task that is finished, cancelled or reassigned ends its run's wait. New endpoints
  `POST /spaces/{id}/limit-waits/{wait_id}/resume` and `.../release` (`spaceman limits resume|release`, run:control),
  audited. A hold that clears lets the runs parked under it resume on the next round. A resume whose `--resume` fails
  before the first turn starts once more in a fresh session. A released task in review stays in review, with only its
  assignee cleared.
- Harbor Pilot runs waiting on an exhausted gateway now know roughly when to come back (ADR-0079 decision 9). Central
  estimates a gateway hold's reset from Harbor Pilot. For a quota exhaustion it takes the earliest reset among the
  quota board's exhausted accounts (`GET /api/v1/quota/board`, which the service-principal token's `usage.read`
  already allows). For a blocking budget it takes the budget's period end. It reads Harbor Pilot again every 15
  minutes, or at once when a subscription on the Harbor Pilot quota template receives `quota.window.recovered`. When
  the accounts recover or the budget no longer blocks, the hold clears and the parked runs resume. Launches refused
  meanwhile name the estimate. The board covers every account of the Harbor Pilot installation, not only the ones the
  space's plan uses, so the time is an estimate: a run may resume early, hit the limit again and be parked again.
- People are told about long usage-limit waits (ADR-0079 Q5): when an account (or the Harbor Pilot gateway) is held
  until a reset more than 12 hours away, the space gets one informational human action naming the account, the reset
  and what waits on it, once per space and limit window. New space limit `usage_limit_notify_after_hours` (0–720,
  default 12; 0 turns it off). The `usage_limit_*` limits are validated like every limit, and the limits API now lists
  `hours` among the units.
- Usage limits in the web UI (ADR-0079): a run at its usage limit shows the limit and its reset time (and "at usage
  limit" as its state), and a run parked at one says so. The Limits page lists the accounts and gateway references held
  at a usage limit (other spaces' holds on the same account as "shared", without their details) and the runs waiting
  for a reset, each with until when, plus "Resume now", "Release" and "Clear" for operators and "Clear in every space"
  for account admins. Times are shown in the viewer's time zone, with UTC in the tooltip. The usage-limit maximum wait
  now reads in days and hours on the Limits page.
- Rich Markdown in every rendered body (inbox items, tasks, human actions, messages and the rest): footnotes, heading
  anchors, highlighted code blocks with a copy button, and Mermaid diagrams in the app's light and dark theme. The
  highlighter and mermaid load only when a body needs them (ADR-0082).
- Web: a space's overview has a **New inbox item** action next to **Launch run**, for users who may add inbox items
  (operators and admins of the space). It opens the Inbox page's dialog, and a toast confirms the new item with a link
  to it. On a phone the action is an icon. An unsent draft now survives closing and reopening the dialog.
- Web: a run's terminal view (the run page and the Terminals views) has **New inbox item** next to **Take over**, and
  **Send as inbox item** next to the message box's **Send**. The latter opens the same dialog prefilled with the text
  and a link to the run, sends nothing to the terminal and clears the message box once the item is added. Both use the
  same permission as the Inbox page and need no takeover; on a phone they are icons.

### Fixed
- The Telegram Mini App host fails closed (ADR-0083): new configuration `telegram.miniapp_host`
  (`SPACEMAN_TELEGRAM_MINIAPP_HOST`). A request for that host, or for the bot's stored `miniapp_host`, is served only
  by the Mini App and answers 404 for everything while no bot runs or it is disabled; it never reaches the main API,
  sign-in or web UI. When the configuration and the bot's `miniapp_host` differ, the configuration wins and the System
  page shows the difference.
- The client address behind a trusted proxy (`http.trusted_proxies`) now reads every `X-Forwarded-For` header
  line, not only the first, so a proxy that appends its own line can't be skipped over (audit source addresses and the
  sign-in rate limit).
- **Flaky write-lock guard under `go test -race`.** `TestGatewayRevoked*` (and others) failed with write locks held
  100-300 ms against the 100 ms limit when run directly under the race detector on a busy machine. Not a long
  transaction: purging a space, for one, spends about 60 ms in the cascade over its ~40 child tables with the detector
  on, and tens of ms without it. A store opened by `storetest.Open` in a race-built binary now defaults to the 500 ms
  that `make race` already used; `SM_TEST_TX_MAX` still overrides it, and runs without the race detector keep 100 ms.
- A run could show `starting` with no terminal while its program was running. A repeated launch made the node report an
  older copy of the run, which could reach central after the `running` report and replace it. Central now ignores a run
  report that is behind the state it already has (ADR-0086).
- A terminal you are only watching (live, replay or someone else's takeover) no longer focuses its input: touching it on
  a phone does not open the on-screen keyboard, and key presses are not captured or swallowed. Scrolling, selecting
  and copying still work. Taking a terminal over puts it in input mode, and ending the takeover takes it out again.
- Stopping the node agent now waits for the run launches and stops it already accepted. Before, a launch could still
  be writing the run's files and its journal after the agent had stopped, while the next agent process started.
- Central's shutdown now waits for node connections and the work they started (memory syncs into the role-memory
  repositories, usage, transcripts, tool calls, relocation transfers) before it closes its database. Before, that work
  could still write after the database was closed. The wait shares the 5 s gateway mints already had, so a stop still
  takes at most 43 s (30 s `shutdown.timeout`, 5 s, 8 s for the database), inside the units' `TimeoutStopSec=45s`.
  Central also refuses new node connections once shutdown has begun; a memory sync still queued when its connection
  ends is dropped (the node sends it again) and a tool call ends with its connection.
- **A message typed into "Message the agent" (for example to control) while the agent was busy was lost.** The box sent
  safe, idle-gated input; the node refused it while the program worked, and nothing tried again. The text is now typed
  into the running session at once (the fake runner queues typed input; real Claude Code and Codex are not yet verified to). The placeholder
  and the guides say so (ADR-0084). Messages from the Messages page and agents are unchanged: stored, then announced
  by the terminal notice when the program is idle.
- Resuming a paused space now starts control when work was waiting. The resume did not wake the control notifier, so
  work that arrived while the space was paused started control only at the next slow sweep. Resuming kicks the
  notifier; auto-start settings, limits and dedupe apply as before.
- The "Restored from a backup" banner no longer comes back when an operator pauses a space later: only spaces the
  restore paused and that have not been resumed since count as still paused (the notice now records `resumed_spaces`).

### Changed

- The node agent's hello carries only live and adoptable runs and the unacknowledged ended runs that are under 24 hours
  old, instead of every run the node ever had (a node with 2500 ended runs sent a 1.1 MB hello on every connect). Older
  unacknowledged ended runs follow the welcome in slices. An ended run that central's reconcile still lists as active
  (a restored backup, a report lost with the connection) is reported again at once. No protocol change.
- The node journal deletes ended runs after `journal_retention` (default `720h`, 30 days to 1 year), once central
  acknowledged their final state, their recording is fully shipped and their transcript upload is finished. Live and
  adoptable runs, and the runs that Claude Code cache GC's pins come from, are kept. See ADR-0078.
- A run's terminal opens on its newest output. The live view and replay load only the last 1 MiB of a run's recording
  first, with the terminal size and modes in effect there, instead of the whole recording (tens of MB for a long
  session). **Load earlier output** at the top of the scrollback fetches more on demand. Replay seeks draw at most 1 MiB
  before their position. Central streams catch-ups and recording pages instead of reading whole recordings into memory
  for each viewer. The API adds optional `tail` parameters to the terminal stream and the recording endpoint; older
  clients and servers keep working (ADR-0081).
- Central reads at most `http.catch_up_concurrency` stored recordings at once (new setting, default 8). A terminal
  catch-up or recording page waits up to `http.catch_up_wait` (default 5 s) for a slot, then gets 503 with
  `Retry-After`; the web UI retries. A recording page's `gaps` now cover the records up to the end of the page.

### Security

- **Reserved dedup namespaces** (ADR-0087). The dedup keys SpaceMan's own services use for human actions
  (`approval:`, `usage-limit-human:`, `control-failing:`, `control-autostart-*:`) and tasks (`xspace:`, `schedule:`)
  are refused from the API and agent tools with `validation_failed`. Before, a caller could create a row under such a
  key first and the service would reuse it: an enforced approval's action could show text the approvals service never
  wrote. An enforced approval also refuses an existing action under its key that it didn't write, revokes itself, and
  is asked again under a new ID.
- Central's public listener no longer lets a client hold a connection by declaring a request body and not sending it.
  A handler that refused such a request without reading the body (a 401, a POST to a UI path) made the server wait,
  with no deadline, for up to 256 KiB that never came, and a handler reading a body the client stopped sending waited
  forever. Every read of a request body must now bring data within **`http.read_idle_timeout`** (new, default `30s`,
  1s to 10m): a large upload that keeps moving is never cut off. A response sent before the body was read to its end
  closes the connection instead of draining the body. A body must also arrive within its operation's own bound
  (5 s for JSON operations, 10 minutes for attachment uploads). Requests without a body (event streams) and real
  WebSocket handshakes are unaffected; `Upgrade` headers on a request with a body exempt nothing (ADR-0085).
- A kept-alive connection waiting for its next request is closed after **`http.idle_timeout`** (new, default `2m`, 1s
  to 1h); before, it could wait forever.
- The Markdown sanitizer is stricter: images render only from attachments, and buttons, form fields other than task
  checkboxes, `<link>`, `<meta>`, `<base>`, frames and `srcset` are removed. Rendering a deeply nested or
  delimiter-heavy body is bounded to a few seconds. Mermaid renders in strict mode, its SVG is sanitized again (images
  in labels removed) and a diagram can't change its theme. Diagrams are bounded too: a large one renders only after a
  "Render diagram" click, and one over 500 statements, or past 25,000 characters of diagrams in one body, shows its
  source (ADR-0082).

## [0.1.4] - 2026-11-14

Patch release on top of v0.1.3. It makes no production-readiness claim (docs/RELEASE_READINESS.md §18). It contains:
- recordings: a burst of terminal output over the protocol message limit, or output sent just before a node lost its
  connection, no longer goes missing from central's copy of a run's recording (#56);
- the web terminal keeps at least 10,000 rows of scrollback, instead of about 300 at 160 columns (ADR-0080, #53);
- central and the node agent refuse to start on a database that is missing a lower-numbered migration, instead of
  skipping it silently and failing the next upgrade (#51).

**Upgrade notes:**
- **From v0.1.3:** no new migration, no protocol change (node protocol stays 1.11) and no new setting.
- **Upgrade central first and check that it starts** before upgrading any node. Central and every node agent now check
  their database at startup: one that already ran a higher migration than a lower one in the binary refuses to start
  with `database is missing migrations lower than its schema version` and names each missing migration. A database
  that has only ever run released versions has no such gap; one that ran a development build might. The fix is to
  restore a backup or pre-migration snapshot taken below the lowest missing version (Troubleshooting in the operator
  docs); never insert the version row by hand. A node's journal gets the same check when its agent restarts.
- **Restarting a node agent ends its runs**, as before: let them finish or pause the node's spaces first.
- **From v0.1.1 or v0.1.2:** the v0.1.3 upgrade notes below apply as well.

### Fixed

- Central and the node agent's journal now refuse to open a database that is missing a migration lower than its
  schema version, with `database is missing migrations lower than its schema version` naming each one. Before, a
  migration that arrived after a higher one had already run (branches merged out of number order) was skipped
  silently and the next upgrade failed with goose's "missing (out-of-order) migration". Migrations still run in
  number order only. A database restored from an older backup has no such gap and migrates forward as before.
- The web terminal keeps at least 10,000 rows of scrollback at 160 columns (about 11,000-12,000). ghostty-web's
  `scrollback` option is a byte limit, not a line count, so the old setting of 10,000 kept only about 300 rows at 160
  columns. It is now 24 MiB: a terminal with a full scrollback of plain text holds about 30 MiB of WebAssembly memory
  (ADR-0080).
- A burst of terminal output larger than the protocol message limit (4 MiB, e.g. megabytes printed within a second)
  no longer goes missing from central's copy of a recording. The node sent it as one message, central closed the
  connection, and the records in it were never sent again; the reconnect catch-up's batches could do the same. The node
  now splits recording shipments into messages of at most 1 MiB.
- Records sent just before a node lost its connection could still go missing from central's copy, because central
  keeps only records above the last one it stored and the node's next output could arrive first. After a reconnect
  the node now re-sends everything central has not acknowledged before any newer output of that run, one catch-up at
  a time, and stops at the first failed send. Output that waits for the catch-up is kept back (up to 1 MiB per run in
  memory, then read again from the node's recording); a run's exit record is kept even when the node's disk failed.

## [0.1.3] - 2026-11-13

Patch release on top of v0.1.2. It makes no production-readiness claim (docs/RELEASE_READINESS.md §17). It contains:
- an incident fix: a node reconnect could trigger a refetch storm in open browser tabs that exhausted server memory,
  which made nodes lose their connection over and over (ADR-0078);
- lean run lists, a live start for the change feed, and a bound on how long a response may wait for its client;
- a security fix: a concurrent login could undo a password change or reset;
- steadier write-transaction-guard tests on slow or busy machines.

**Upgrade notes:**
- **From v0.1.1** (v0.1.2 was withdrawn): everything in the v0.1.2 upgrade notes below applies. In short:
  - Take a backup first. Central migrations 0048/0049 and the agent's journal migrations 0006/0007 are
    forward-only.
  - Node protocol 1.11: upgrade central first, then every node agent.
  - Claude Code's self-update is off on every node: a node whose `claude` stayed current only through it stays on its
    version until `harness.claude.manage: true` is set, or you update it yourself.
- **From v0.1.2:** no new migration and no protocol change; upgrade central and the agents in any order.
- **API changes:**
  - Run lists (`GET /api/v1/spaces/{space_id}/runs`, `spaceman run list`) no longer return `manifest`,
    `launch.prompt` or `launch.system`; pass `include=manifest`, `include=prompt` or both (`--include` in the CLI).
    A single run's GET is unchanged.
  - `GET /api/v1/watch?live=1` starts the change feed at the newest change. Without it the feed still replays from
    the start.
  - A run's `observed_at` is when its node last reported a change to it; a report that changes nothing no longer
    moves it.
- **New setting `http.write_idle_timeout`** (central, default `1m`, from 1s to 10m): each 32 KiB of a response must
  reach the client within it, or the connection is closed. It bounds progress, not the whole response, so slow
  downloads, exports and streams that keep moving are unaffected. WebSocket connections keep their own timeouts.
- **Security:** a password change or reset could be undone by a concurrent login that upgraded the old password's
  hash; that upgrade now applies only while the password is unchanged.

### Added

- Telegram renderer (ADR-0083, TG-5; not usable until the bot ships): `internal/telegram/render` turns Markdown into
  Telegram message entities (UTF-16 offsets, links limited to an allowlist, 4096/1024-character splitting with at most
  four parts) and turns inbound entities back into Markdown. It isn't wired to a sender yet.
- `GET /api/v1/watch?live=1` starts the change feed at the newest change, without replaying the retained history, and
  sends a first `position` event with that change's ID.

### Changed

- **API:** run lists (`GET /api/v1/spaces/{space_id}/runs`, `spaceman run list`) no longer return each run's
  `manifest`, `launch.prompt` or `launch.system`. Those hold the run's resolved prompts, which made a list of 200 runs
  megabytes, and the web UI refetches lists whenever a run changes. Ask for them with `include=manifest`,
  `include=prompt` or both (`--include` in the CLI). Getting a single run still returns everything.
- **API:** a run's `observed_at` is now when its node last reported a *change* to it. A report that changes nothing,
  such as every hello re-reporting the node's runs, no longer moves it.

### Security

- A password change or reset could be undone by a concurrent login that upgraded the old password's hash. The upgrade
  now applies only while the password is unchanged, and a login whose password changed after it was checked fails
  without opening a session.

### Fixed

- Nodes could lose their connection to central every 15 s, while central's memory grew to gigabytes, after central
  restarted with a web UI tab open. Every reconnect re-reports every run in the node's journal. Central stored each
  report as a run change even when nothing had changed, and each change made every open tab refetch that space's runs
  list. Superseded requests were never aborted, so a tab could hold hundreds of them open without reading them. Central
  kept every response, and the memory pressure starved the nodes' connections, which reconnected and started over.
  - A run report that changes nothing now writes nothing and emits no change. A node of 2500 runs reconnects in under
    a second instead of 9 s, with no change entries instead of 2500.
  - The web UI applies change-feed refetches at most once per 250 ms per query, keeps a fetch in flight instead of
    restarting it, and aborts requests nobody waits for any more.
  - Central disconnects a client that stops reading its response: each 32 KiB of a response must reach the client
    within `http.write_idle_timeout` (default 1m). Slow transfers that keep moving are unaffected.
  - Central stops applying a hello once that connection has ended.
- Opening a web UI tab replayed the whole retained change feed and refetched the affected queries once per change:
  with 60 space and 60 human-action changes in the history, opening the inbox made 318 API requests. It now makes 21.
  - A new tab opens the change feed live (`GET /api/v1/watch?live=1`): from the newest change, with a first `position`
    event, instead of replaying the history. It refreshes its open queries once.
  - Cached data is fresh for 60 s instead of 5 s, since the change feed invalidates what changes. Every request the
    UI makes for a query can be aborted.
- Central no longer logs `superfluous response.WriteHeader call` when a handler writes an error after the client
  aborted the response.
- Break-glass recovery with a new administrator, and a login that replaces a password hash made with older
  parameters, no longer run Argon2id while holding the database write lock. They hash first and only store the
  result in the transaction.
- Store-backed tests hold the write lock for much less time on slow or busy machines, so the write-transaction guard
  (ADR-0062 update 2026-11-13, hold analysis) trips less. The guard's limits are unchanged. A seeded test database is flushed to disk before the
  store opens, so its first commit (`keyring.load`) no longer flushes it. Test stores open 2 reader connections
  instead of `max(4, GOMAXPROCS)`. `make race` builds modernc.org's SQLite without `checkptr` instrumentation.

## [0.1.2] - 2026-11-13

Patch release on top of v0.1.1. It makes no production-readiness claim (docs/RELEASE_READINESS.md §16). It contains:
- node-managed Claude Code versions (ADR-0077): a verified per-version cache, launches by absolute path, per-profile
  version pins, per-run versions and the current versions on each node;
- Claude Code's self-update turned off in every run;
- web terminal fixes: no tab freeze on a fresh cache, and no stale glyphs from older output (ADR-0076);
- the New inbox item dialog's scrollbar with writing-assistant extensions;
- Go 1.27.4 (GO-2026-6859);
- steadier CI on hosted runners (ADR-0062 updates).

**Upgrade notes** (from v0.1.1):
- **Take a backup first.** Migrations 0048 (a profile's Claude Code version pin and each run's version) and 0049
  (when a node last reported its capabilities) are forward-only, and so are the node agent's journal migrations 0006
  (each run's Claude Code version and path) and 0007 (an index for the cache's GC). Central also writes a
  pre-migration snapshot; going back means restoring it.
- **Node protocol 1.11.** Upgrade central first, then every node agent. Older agents keep working, but they never get
  a pinned launch (such a run fails as `node_too_old`), and they report their harness versions only when they
  connect.
- **Claude Code's self-update is now off on every node.** Every Claude Code run gets `DISABLE_AUTOUPDATER=1` and
  `DISABLE_UPDATES=1`, managed or not. A node whose `claude` stayed current only through Claude Code's own
  self-update (the copy in `~/.local/bin/claude`) **stays on its current version** until you set
  `harness.claude.manage: true`, or update it with your own tooling. (`harness.claude.self_update: true` restores the
  old behaviour on an unmanaged node.)
- **Managed mode** (`harness.claude.manage: true`, off by default) is configured with the node agent's
  `harness.claude.*` settings: `channel` (`latest`, `stable` or an exact version), `base_url`, `cache_keep` (the newest
  versions kept, default 3), `cache_keep_pinned` (pinned versions kept, default 5), `refresh` and `download_timeout`.
  The cache lives under the agent's data directory and takes about 340 MB per version, so about 1 GB with the
  defaults plus any pinned versions; size the disk for it. A harness profile's `harness_version` pin is honoured: a
  managed node downloads an exact pin when it's missing and never falls back to another version, and an unmanaged
  node runs a pin only when it equals its installed version.
- **The web terminal's WebAssembly module comes from a pinned ghostty-web prerelease** (0.4.0-next.21), which fixes
  stale cells upstream; the JavaScript stays on ghostty-web 0.4.0 until an upstream release has the fix (ADR-0076).
- **Built with Go 1.27.4**, which fixes GO-2026-6859 in `net/http`. If you build from source, use Go 1.27.4 or later.

### Added

- Current harness versions on nodes (SM-HARN-008, ADR-0077, node protocol 1.11, migration 0049). A connected node
  sends its capabilities again (`node.capabilities`) when its Claude Code cache changes or a channel resolves to
  another version, and at least every 30 minutes, detecting every harness again each time, so an unmanaged `claude`
  updated by hand is reported too. Central stores the report from the node's current connection only, and the node
  API gains `capabilities_updated_at`. A harness entry's `version` and `path` mean what a new run would get now. The
  Nodes page opens a node's detail: per harness, managed or detected, the channel, the resolved `latest` and
  `stable` with when they were resolved, the cached versions and the cache size, and when the node last reported,
  with a stale badge when a connected node's report is over an hour old (an offline node is shown as offline).
  Central cleans a bad harness entry in hello or the report (an invalid version is dropped from that entry, with a
  warning) instead of refusing the whole report. Older node agents keep reporting only when they connect. Operator guide:
  "Versions on nodes".
- Per-profile Claude Code version pins and per-run versions (ADR-0077, node protocol 1.11, migration 0048). A
  claude-code harness profile can set **Claude Code version** (`harness_version`): empty follows the node's channel,
  and `latest`, `stable` or an exact `X.Y.Z` override it. On a managed node an exact pin is downloaded when missing and
  never falls back to another version, and the cache keeps pinned versions. On an unmanaged node a pin runs only when
  it equals the installed version (by that absolute path); otherwise the launch fails with "this node does not manage
  Claude Code versions". A node agent below protocol 1.11 never gets a pin: the run fails as `node_too_old` ("node X
  doesn't support pinned Claude Code versions; upgrade it"). An API update that leaves `harness_version` out keeps
  the pin.

  Run reports carry the version a run launched, what it requested and the fallback reason. Central stores them on
  the run (`harness_version`, `harness_requested`, `harness_fallback`), and the API and the run page show them. The
  manifest's `dependencies["claude-code"]` becomes `{requested, node_default}` for protocol 1.11 nodes that manage
  Claude Code; other nodes and other harnesses keep the version string. Report values that aren't a valid request or a
  known fallback reason are dropped. GC keeps at most `harness.claude.cache_keep_pinned` (default 5) pinned versions
  launched in the last 30 days, besides versions in use. A managed node's capabilities add `managed`, `channel`, `resolved`, `cached` and
  `cache_bytes`. Operator guide: "Pinning a version per profile".
- Node-managed Claude Code launches (`harness.claude.manage: true`, ADR-0077): a Claude Code run launches the verified
  cached binary by absolute path, so the herdr-core core's `PATH` no longer decides which `claude` runs. With nothing
  usable cached the run waits in starting for the download, bounded by `download_timeout`. The agent's journal records
  each run's version, path, requested channel and fallback reason (migration 0006), and the cache's GC keeps the
  versions of live and adoptable runs. A launch holds its version against GC from the decision until the journal
  records it. At start the agent cleans interrupted downloads, re-hashes the versions it will use and collects garbage.
  The prefetch loop and periodic GC run in the background. A launch re-hashes a cached binary whose stat fingerprint
  (device, inode, size, mode, ctime) changed since it was last hashed, and reinstalls it on a mismatch. Operator guide:
  "Managed Claude Code".
- Node-managed Claude Code, groundwork (not used by launches yet): the `internal/harness/dist` package resolves
  `latest`, `stable` or an exact version from the release server, downloads it into an immutable per-version cache
  under the agent's data directory after checking the manifest's version, size and SHA-256 (checksum only, no
  signature check yet), keeps the newest few plus pinned and in-use versions, and prefetches channel targets. Cached
  versions are read-only and looked up without following links; a damaged one is reinstalled; a channel never falls
  back to a version newer than its target; redirects stay on the release host; musl is detected from `/bin/sh`. New node
  settings `harness.claude.{manage, channel, base_url, cache_keep, refresh, download_timeout, self_update}`;
  `manage` defaults to off. The cache itself changes nothing on upgrade, but the updater change below does (see the
  upgrade note under "Changed").

### Changed

- **Upgrade note (protocol 1.11, migration 0048):** upgrade central before the node agents. Central accepts older
  agents, but it sends a pinned launch only to a 1.11 agent. Migration 0048 is forward-only (restore the pre-upgrade
  backup to go back).
- Every Claude Code run now gets `DISABLE_AUTOUPDATER=1` and `DISABLE_UPDATES=1`, on unmanaged nodes too, so runs no
  longer update themselves into the agent's `HOME`. `harness.claude.self_update: true` restores self-updates on an
  unmanaged node; it is refused together with `manage: true`. The node warns about a profile's updater settings only
  when it turns the updater off.

  **Upgrade note:** a node whose `claude` stayed current only through Claude Code's own self-update (the copy in
  `~/.local/bin/claude`) now **stays on its current version**. Nothing updates it any more until you do one of these:
  set `harness.claude.manage: true`, update it with your own tooling, or set `harness.claude.self_update: true`.

- CI's and the release workflow's coverage step uses a 1 s write-transaction guard on GitHub's hosted runners, the
  same as the race tests, instead of 250 ms (ADR-0062 update). Shared runners held the lock 260–750 ms in packages a
  pull request didn't touch. Local runs keep 100 ms and `SM_TEST_TX_MAX=500ms make check` keeps 500 ms.
- CI's and the release workflow's login-timing and fuzz jobs use a 250 ms write-transaction guard on GitHub's hosted
  runners, instead of the 100 ms default (ADR-0062). The login-timing job failed on it
  while its timing check passed. Local runs keep 100 ms.

### Fixed

- Managed Claude Code launches: a stop (or a fenced lease) while a launch waits for the download is no longer undone
  when the download completes; the run stays stopped and never starts. The version is held after the clone,
  worktree and memory preparation, right before the launch is built. That hold takes it from the cache only and never
  waits under the space's lock: when the version waited for is gone by then, the launch waits again (at most three
  times, within `download_timeout`), so a download never blocks the space's other launches. A startup or launch check interrupted by a
  cancelled or expired context no longer removes a good cached version.

- Web UI: the New inbox item dialog (and any other dialog with the Markdown editor) no longer shows a vertical scrollbar
  when a writing-assistant browser extension such as Grammarly is active. The extension's overlays, absolutely
  positioned next to the editor, made the dialog scroll by however far they reached below it. The editor now contains
  them (`contain: layout`). Long dialogs still scroll.

- Web terminals no longer show older output through new lines (in Claude Code runs, characters of earlier lines
  appeared between the words of new ones; ADR-0076 update). ghostty-web 0.4.0's WebAssembly module left old
  cells in rows that scrolled in after a style reset (upstream ghostty-web #180). The terminal now loads the module
  of ghostty-web 0.4.0-next.21, which has the fix, and keeps 0.4.0's JavaScript until an upstream release with the
  fix is adopted. `web/e2e/terminal-stale.spec.ts` covers it.
- Opening Terminals or Spaces no longer freezes the tab, which took about a minute on a desktop and minutes on a
  phone (ADR-0076). Tracing a fresh-cache load with CPU throttling showed where the time went:
  - A terminal applied its run's stored output record by record, and a replay applied all of it in one go. Both now
    apply it in short slices, showing "Loading output…" and drawing once the terminal has caught up.
  - ghostty-web 0.4.0 parsed the whole screen once for every row it drew, and drew every blank cell. Both are now
    worked around on our side.

  With 5 MB of output at 4× throttling, the longest task while a terminal loads is now 0.13 s (was 0.9 s live and
  1.5 s replayed). The terminal's WebAssembly module is a cacheable asset compiled once per page, so the CSP's
  `connect-src` no longer allows `data:` (ADR-0020 update). Every terminal still runs in an instance and memory of its
  own. `web/e2e/terminal-load.spec.ts` covers it. ghostty-web's unused inlined copy of the module is stripped from
  the build, so the terminal's chunk drops from 687 kB to 122 kB. The workarounds apply only to ghostty-web 0.4.0,
  the version they were checked against. Seeking a replay while it plays no longer lets a pending playback step write
  into the freshly reset screen.

### Security

- Build with Go 1.27.4, which fixes GO-2026-6859 (an HTTP/1 server crash caused by a `MaxBytesReader` header race
  in `net/http`). `go.mod`, `tools/go.mod` and the `golang` build image in `Dockerfile` and `Dockerfile.agent` now pin
  1.27.4.

## [0.1.1] - 2026-11-09

Patch release on top of v0.1.0. It makes no production-readiness claim (docs/RELEASE_READINESS.md §15). It contains:
- concurrency limits that count live runs only, and a stale-run sweeper that ends runs whose process is gone
  (ADR-0074);
- a configurable terminal size per run (ADR-0075);
- attachments of any size reaching agents (ADR-0073);
- `github-pull-request` version 2, which ignores your own agent's pushes and edits (ADR-0072);
- Harbor Pilot 0.1.4 support;
- web fixes: switching terminals, scrollbars, and pages that failed to load after an upgrade;
- faster and steadier gates and CI (ADR-0069 to ADR-0071).

The real Claude Code suites last ran against 2.1.317 (v0.1.0). This release's new live attachment test ran against
2.1.319.

**Upgrade notes** (from v0.1.0):
- **Take a backup first.** Migrations 0046 (the disconnect grace stored on each lease) and 0047 (a run's terminal
  size) are forward-only. Central also writes a pre-migration snapshot; going back means restoring it.
- **Node protocol 1.10.** Upgrade central first, then every node agent. Older agents keep working, but their runs
  can't be resized: the web disables the size menu and the API answers 409.
- **`nodes.lease_ttl` must now be at most 10m.** Central refuses to start with a longer value, so check your
  configuration (and `SPACEMAN_NODES_LEASE_TTL`) before upgrading. The default, 45s, is unaffected.
- **The first deploy sweeps historic stale runs.** Once the nodes have reconnected and the grace has passed (or 15
  minutes after a lost lease), the stale-run sweeper ends every old run that central still counted as `running` or
  `unknown` but whose process is gone. Each one is moved to `lost`, has its credentials and gateway tokens revoked and
  its desired state set to `stopped`, and is reported as ended. For a worker run, this tells the space's control that
  the run ended and names its task, so **control may re-queue or relaunch old tasks**. After the upgrade, look at the
  `run.reconciled_stale` audit events and close the tasks you no longer want. Runs that had already ended but kept
  `desired = running` stop counting against limits at once, so spaces that were refused may admit new workers right
  away.
- For contributors: `make e2e` takes about 13 minutes longer, because the new UI overflow guard
  (`e2e/ui-overflow.spec.ts`) opens every page, modal and drawer at three widths in both themes.

### Added

- `make check-fast`, the inner-loop gate (ADR-0069): vet, the custom analyzers, golangci-lint, traceability, the
  analyzer tests and every Go test without the race detector, from go test's cache. With nothing changed it takes
  seconds. `sqlc-check` and `api-check` run only when their inputs changed since the merge base
  (`scripts/changed.sh`). AGENTS.md has a new "Gates" section on which check to run when.
- **`github-pull-request` version 2** (ADR-0072): `exclude_author` ignores events the space's own agent account caused,
  and `ignore_updates=true` ignores pushes (`synchronize`) and edits (`edited`), which were most of the pull request
  items that woke control. `repository` is optional and `owner` is new, as in the ADR-0061 templates, and the pull
  request title moves from the item title to the body. The site guide (Events) has the steps for switching a
  subscription, and a custom template that does the same on v0.1.0.
- Built-in event templates can gain new versions on existing installations: central publishes a built-in's missing
  versions at start, never over an administrator's own version of it. Subscriptions that follow the latest version
  move to the new one as on Publish; pinned subscriptions and version 1 are untouched.
- Harbor Pilot 0.1.4 support (recommended; 0.1.3 stays the minimum). The connection page shows the gateway's version
  (`get-harbor-pilot-gateway`, `GET /api/v1/harbor-pilot/gateway`, `spaceman harbor-pilot version`), read from Harbor
  Pilot's `GET /api/v1/system` with the service-principal token; an older gateway shows as "older than 0.1.4". On
  0.1.4 or later, budget status is read for the space's project and client binding only
  (`budgets/status?project_id=…&binding_id=…`), and Harbor Pilot resolves the project's workspace, so SpaceMan no
  longer reads every budget nor looks projects up. Older gateways keep the previous path, and so does a filtered read
  that answers 404 (the project or binding is gone in Harbor Pilot) or that holds budgets a 0.1.4 filter never returns
  (a gateway downgraded while its version was cached): such an answer drops the cached version. A launch's budget
  check waits at most 15 s for Harbor Pilot in all, not 15 s per read.
- The Limits card shows one-time budgets (Harbor Pilot 0.1.4 `period: once`): "one time", **Never** or when the window
  ends, **Scheduled** and **Ended** badges, and what is left of each budget.
- Web: the size of a run's terminal is configurable (ADR-0075, SM-UI-007).
  - A size menu on the live terminal offers Fit to window, 80×24, 120×40, 160×50, 200×60, a custom size (40–400
    columns, 10–200 rows) and Node default. The node resizes the program's terminal, so the agent redraws for it.
  - The size belongs to the run: every viewer sees it, scaled to their window. Resizing needs `terminal:takeover`;
    while the terminal is taken over, only the holder can resize it.
  - Each change is audited (`run.terminal_resized`).
  - The browser remembers your choice but never applies it on its own.
  - Recordings note every size change, so replays redraw at the right size.
  - API: `PUT` and `DELETE /api/v1/spaces/{space}/runs/{run}/terminal-size`; CLI: `spaceman run terminal-size set|clear`.
- Space limits `terminal_cols` and `terminal_rows` set the terminal size new runs start at (0, the default, keeps the
  node's `runner.terminal_size`). Changing them needs `terminal:takeover`, like resizing a running run.

### Changed

- The wall-clock comparison of failed logins for known and unknown accounts (Hallpass HP-AUTH-005) moved out of
  `make test`, `race`, `coverage` and `check` into `make test-login-timing`, which CI runs as its own job and the
  release workflow as a gate before building binaries and images (ADR-0071).
  Under load the Argon2id check's own run time varied by more than the 25% band, so the comparison failed on
  unchanged code. The deterministic check (one verification against a same-parameter dummy hash) still runs in every
  suite.
- Faster `make check` (ADR-0069):
  - the coverage floor tests its packages in one `go test -cover` run instead of one run per package (about 150 s
    down to under 30 s on a 32-core machine); a failing test, a package below the floor and a package with no
    coverage line still fail. `COVERAGE_PARALLEL` sets how many packages test at once (default: a quarter of the
    CPUs, 1 to 8; CI uses 1, as before, so the write-transaction guard keeps its calibration);
  - `make check` runs its steps fail-fast: vet, custom vet, lint, traceability, analyzer tests, the coverage floor,
    then the race tests.
- CI no longer downloads sqlc or golangci-lint from GitHub release assets on a cache hit (ADR-0069). `bin/sqlc` is
  cached under the hash of `scripts/install-sqlc.sh` (pinned version and checksums), and its download retries
  transient errors. golangci-lint is built with `go install` through the Go module proxy and cached per version and Go
  toolchain.
- Local `make race` (and so `make check`) uses go test's cache and reruns only what changed (ADR-0070). CI and the
  release workflow run `make race RACE_COUNT=1`, so every test still runs there.
- `make race` runs `internal/app`, its critical path, as its own `go test -race` invocation alongside the other
  packages, with its own `-parallel` cap `RACE_APP_PARALLEL` (default `min(16, nproc/2)`, at least 4; CI keeps 4)
  (ADR-0069, `scripts/race.sh`). On 16 or more CPUs its serial tests run in a second process at the same time
  (`RACE_APP_SPLIT`).
- The Makefile's browser targets take `SM_CHROMIUM_ARGS` from the environment (nothing when it is unset, as in CI), and
  the site targets add `--single-process` to a non-empty value.
- `make lint` waits for another golangci-lint run on the machine (`--allow-serial-runners`) instead of failing with
  "parallel golangci-lint is running", so `make check` runs started together in different worktrees both get through.
- The heavy gates (`race`, `coverage`, `site-a11y`, `e2e`, `e2e-browsers`, `screenshots`) take a slot of a node-wide
  `flock` semaphore first, so several runs on one machine take turns instead of contending (ADR-0069,
  `scripts/gate-slot.sh`). `SM_GATE_SLOTS` (default 2 on 16 or more CPUs, otherwise 1; `0` disables it, and it is off
  when `CI=true`) and `SM_GATE_LOCK_DIR` configure it; `make check` holds one slot for coverage and race together.
- The site's axe audit runs in parallel shards (`SM_A11Y_SHARDS`, by default a quarter of the CPUs, at most 8) and
  waits for VitePress to be ready instead of for network idle: about 1.5 minutes instead of nearly 10 on a 32-core
  machine. A local `make site-check` skips the audit when nothing the site is built from changed
  (`scripts/site-affected.sh`, the rule CI already used; `SM_SITE_A11Y=1` forces it).

### Fixed

- A failed login for an unknown account now does the same two database reads as one for a known account (the
  credential lookup runs with an ID no user has), so the work before the password check no longer depends on whether
  the account exists (Hallpass HP-AUTH-005, ADR-0071). `TestLoginReadsSameForUnknownAccounts` checks that both
  paths run the same reads, using the new test-only `storetest.WithReadObserver`.
- The test guard for short write transactions (Hallpass HP-DB-004) measures how long a transaction holds the write
  lock, no longer the time it waited for the writer or retried a busy database (ADR-0070). Under load, short
  transactions that queued behind another writer failed tests on unchanged code. It takes the longest hold of a
  transaction's attempts, so an attempt that held the lock for long before a busy rollback still counts, and it now
  checks failed transactions too (not those whose context ended). The guard's limits are unchanged;
  `spaceman_store_tx_duration_seconds` still reports the end-to-end duration.
- **A launch whose delivery failed once is delivered again on its own.** When central could not prepare a command for
  a node for a transient reason (a failed read, the run's secrets not resolved), the command waited until something else
  woke the node's dispatch, which might never happen, and the run stayed pending. The dispatch now retries with a
  backoff (250 ms up to 30 s). A run's command whose stored payload doesn't decode, which no retry can fix, fails the
  run as `invalid_command` instead.
- **A response held for an agent instance goes to the instance's next run when it launches.** Before, it was pinned
  only when the deadline loop happened to run after the launch (the run reporting idle, another response, the hold
  ending up to an hour later).
- **Human-action deadlines retry after a failed round, with a backoff.** A round in which a job failed (routing a
  stranded response, an expiry) is tried again after a second, backing off to a minute, instead of at the next
  deadline, which could be an hour away. A job that kept failing while its deadline was due made the loop run rounds
  back to back; it now waits for the backoff (other deadlines wait for it too, or for a change that wakes the loop).
- **Role memory's git housekeeping finishes inside the call.** An automatic `git gc` or `git maintenance` started by a
  memory fetch or commit ran detached and kept writing into the repository after the call returned.
- Tests: `eventually` in the end-to-end tests prints the runs, leases, node commands, human notifications and
  terminals when a wait times out.
- Attachments over 512 KiB (screenshots, for example) now reach agents whole (ADR-0073):
  - The new `spaceman_attachment_save` tool, served by the node's MCP bridge, saves an attachment of any size as a
    file in the run's own folder, with its size and SHA-256 checked. The agent then opens it with its own file tools:
    Claude Code's Read tool shows images, with no permission dialog.
  - The file name is sanitized, the file is `0600`, one save is at most 50 MiB, and the folder is removed when the
    run ends.
  - `spaceman_attachment_get` no longer cuts a file silently. Every result says `truncated`, `offset`,
    `returned_bytes` and `next_offset`. A large binary file is no longer returned as partial base64, and a large text
    file comes in chunks. New `offset`/`length` arguments read a range.
  - The node never resolves a folder the run can write by path on the way to the attachments folder, so a run that
    swaps a folder for a link can't redirect a save or a cleanup (security review M1). Saved files of runs found lost
    after a node restart are removed too, a save that outlives its run leaves no file, and a ranged read of text
    always returns bytes before the end of the file (`next_offset` is present whenever `truncated` is).
  - Takes a node agent on this release for the save tool. Central and agent can be upgraded in any order; there is no
    protocol change.
- Harbor Pilot 0.1.4 budget status: a one-time budget without an end (`period_end: null`) no longer shows a reset
  date in year 1 on the Limits card or in a launch refusal; a used-up one-time budget's refusal says it never resets
  (or when its window ends). Scheduled, expired, disabled and unknown budget states never refuse a launch (they
  didn't before either) and no longer show as raw states. The project usage window ignores budgets that aren't
  counting yet or any more.
- The space concurrency limit and the node capacity count only live runs, the same runs `spaceman_runs_list` shows.
  Runs that exited, failed or were lost (for example after a node agent restart) no longer hold their slot until an
  operator stops them. **On upgrade**, runs that already ended but still had `desired = running` stop counting at
  once. The refusal names the counted runs (ID, kind, role, state) and says which runs don't count: control, KB
  support and dreamer runs (ADR-0074).
- A stale-run sweeper moves runs that central still counted as live but whose process is gone to `lost`, freeing
  their slots. These are runs that were live when a node reconnected and that its hello did not report
  (`stale_not_on_node`, two minutes after the connection, measured on a monotonic clock), and runs of a node that stayed
  disconnected past its lease, the larger of the old and current disconnect grace, and a 15-minute margin
  (`stale_lease_lost`). It never sweeps a pending launch, a run with an unacknowledged launch command, a run no node has
  reported, or any run of a connection whose hello reports did not all apply, and it re-checks its signal in each run's
  end transaction. A swept run's undelivered commands are cancelled and its desired state becomes `stopped`. It
  records an audit event `run.reconciled_stale` and the metric `spaceman_runs_reconciled_stale_total{reason}`
  (ADR-0074). Migration 0046 stores the disconnect grace on each lease.
  - **A false positive is killed.** The sweeper sends no stop itself, but a swept run's later "running" report is
    fenced with a `stop kill`. The lease rule assumes synchronised clocks: run NTP on central and the nodes.
  - **On the first deploy**, the sweeper ends every historic run left `running` or `unknown` that meets the rules, at
    once: each publishes `run_ended`, has its credentials revoked and notifies the space's control, which may re-queue
    or relaunch the run's old task. Review the `run.reconciled_stale` audit events and close tasks that are no longer
    wanted. A swept control run is not restarted automatically.
- A run that ended on its own (it keeps `desired = running`) no longer blocks archiving its space or relocating it
  without `stop_runs`, and isn't counted among the space's "active runs" (ADR-0074).
- When a node reconnected while its old connection was still open, the old connection's end recorded a disconnect and
  marked the node's runs `unknown` although the node was connected again. A replaced connection's end now records
  nothing.
- The stale-run sweeper doesn't use a revoked lease for `stale_lease_lost`, since the node may hold it up to
  `nodes.lease_ttl` longer than central records. `nodes.lease_ttl` must now be at most 10 minutes (ADR-0074).
- Web: switching between run terminals no longer shows lines of a terminal viewed earlier inside the new one, and no
  longer grows the page's memory until the tab freezes on "Connecting…" and crashes. ghostty-web 0.4.0 ran every
  terminal in one shared WebAssembly memory that a freed terminal leaves uncleared; each terminal now runs in an
  instance of its own, released with it. The first terminal of a page also waits briefly for its font.
- Terminal stream: a viewer that fell behind once no longer re-reads the whole recording from storage for every later
  record; it catches up once and then streams live again. This also fixes a data race on the viewer's lagged flag.
- Web UI: no unwanted scrollbars. Dialogs scroll vertically only and wrap long IDs, keys and URLs, so they no longer
  show a horizontal scrollbar (and with it a vertical one) for a few stray pixels. The space sections row no longer
  shows a vertical scrollbar and fits 1280 px screens. On phones, the inbox, an inbox item and the human actions list
  no longer scroll sideways, and message subjects and human action titles keep a readable width. Wide tables in the
  role configuration and type permissions dialogs scroll in their own box. A new end-to-end check
  (`e2e/ui-overflow.spec.ts`) opens every page, modal and drawer at 390, 1280 and 1920 px in both themes with real
  scrollbars.
- Web: opening a page (Spaces, Terminals, Needs you, …) in a tab that was open across an upgrade, or after a dropped
  connection, no longer ends in "Something went wrong!" until a manual refresh. A part of the app that fails to
  download (`import()` or Vite's stylesheet preload) reloads the page once to pick up the current build, guarded
  against a reload loop; until the reload lands only a loader shows (no error screen flashes first), and if it still
  fails the page says "SpaceMan was updated" with a Reload button. A chunk that downloaded but threw while it ran is
  shown as the error it is, not reloaded. Other route errors show their message with Reload and Try again. A missing `/assets/*` file is a 404 with
  `Cache-Control: no-store` (it carried the one-year `immutable` header before), and an `/assets/` directory is no
  longer listed.

### Notes

- After upgrading Harbor Pilot to 0.1.4, budgets that already warned or were used up in the current period send their
  `budget.threshold.*` event once more (Harbor Pilot's upgrade note), and raising a limit re-arms them. Each is a new
  event, so the `harbor-pilot-budget` template makes one more inbox item, in the same correlation as the first; a
  redelivered event is still a duplicate. Nothing else repeats.

## [0.1.0] - 2026-11-08

First release. It is ready for evaluation by trusted teams; it makes no production-readiness claim
(docs/RELEASE_READINESS.md §14 lists what was verified, the known issues it ships with and the accepted risks).
Since v0.1.0-rc.9: the Harbor Pilot gateway (ADR-0060); the SpaceMan admin MCP for control and worker runs and the
external `/api/v1/mcp` endpoint for your own MCP client (ADR-0063); the System page (ADR-0067); scheduled reminders
for control (ADR-0065); no terminal questions or plan mode in Claude Code runs (ADR-0066); a deny-only hook in place
of permission dialogs, with every space's instance files protected and auto memory moved out of the space folder
(ADR-0068); Claude Code's classic renderer so watchers can scroll back (ADR-0064); and fixes, among them opening and
closing the database under a brief lock. Tested with Claude Code 2.1.317.

**Upgrade notes** (from v0.1.0-rc.9):
- **Take a backup first.** Migrations 0040, 0041, 0043, 0044 and 0045 are forward-only (0042 is retired and never
  used). Central also writes a pre-migration snapshot; going back means restoring it.
- **Node protocol 1.9.** Upgrade central first, then every node agent. Older agents keep working, but the node-side
  changes below need agents on this release, and a Harbor Pilot gateway launch to an older agent fails as
  `agent_too_old`.
- **New node behaviour in Claude Code runs:**
  - each instance's auto memory moves to `<data_dir>/automemory/<space>/<instance>/…`; the memory an instance kept in
    its config dir is copied there at its first launch on this release (the old copy stays);
  - deny rules protect every space's instance files (settings, instructions, plugins, hooks, auto memory and
    transcripts) from a run's file tools;
  - a `PermissionRequest` hook denies every permission dialog, so an `ask` rule now works like a deny;
  - a profile's own `autoMemoryDirectory` is ignored (the node logs a warning);
  - stopping central drains for at most 8 s for the database, inside the units' `TimeoutStopSec=45s`.
- **Check your profiles:** remove any `additionalDirectories` entry that grants the node's whole `spaces/` folder, and
  any dialog-denying hook script. This release adds the run's own space folder and the hook automatically.
- `/api/v1/mcp` is on for every user API token; leave it out of your reverse proxy if you don't want it.
- **Codex users:** if a node ran Codex with an API-key account on an earlier release, rotate that key (see Fixed).

### Added
- **System page and API** (ADR-0067; SM-OBS-006). Administrators see this instance's status on a new **System** page
  (under Access), with `GET /api/v1/system` (`get-system`, `system:read`) and `spaceman system status`: readiness,
  whether the database accepts writes, version, commit and build date, a boot ID that changes at every start, start
  time and uptime, the database schema version, the node protocol range, the database and data-disk sizes, and counts
  of spaces, connected nodes, running runs, open human actions and live streams. It names no key material, key path
  or token. The version alone stays public (`get-system-info`) and is now shown in the account menu. The admin MCP
  offers `get-system` as a read. A counts or node-state source that fails shows as `unavailable` (`counts.error`,
  `counts.nodes_error`) instead of failing the response; build, uptime and storage are still returned. Central logs the
  boot ID in its `spaceman serving` line. **Migration 0045** (forward-only) adds a partial index over live runs, so
  the running-runs count doesn't scan every run ever recorded. No node protocol change.
- **SpaceMan admin MCP** (ADR-0063, Accepted; SM-MCP-005…009; AM-1 to AM-10). SpaceMan's own API as MCP tools: for
  a space's control and worker runs through a `spaceman` gateway server, and for your own MCP client through the
  external endpoint. An agent in an "infra" space can then administer SpaceMan with an administrator's authority, short
  of hard exclusions, and with dangerous calls approved by a person. **Upgrade notes:**
  - **Migration 0044** (forward-only) adds `mcp_servers.kind`, `api_token_id` and `spaceman_json`, and
    `api_tokens.purpose`. Existing servers become kind `http`; nothing else changes until you add a SpaceMan server.
  - **New operations:** `create-spaceman-mcp` (`POST /mcp-servers/spaceman`), `update-spaceman-mcp`
    (`PUT /mcp-servers/{id}/spaceman`) and `reissue-spaceman-mcp` (`POST /mcp-servers/{id}/reissue`), all
    `mcp:write` with a step-up; `list-spaceman-mcp-tools` (`GET /mcp-servers/spaceman/tools`) previews a preset's
    tools. MCP servers and a run manifest's `mcp_servers` entries now carry `kind`. CLI: `spaceman mcp spaceman
    create`, `update`, `reissue` and `tools`.
  - **External endpoint:** `/api/v1/mcp` is new and on by default for every user API token, with no setting to turn
    it off (see below). If your reverse proxy forwards all of `/api/v1/`, it is reachable wherever the API is; leave
    `/api/v1/mcp` out of the proxy if you don't want it.
  - **Terraform:** the `spaceman_admin_mcp_server` resource is in terraform-provider-spaceman PR #12 (not yet
    released); grant it with the existing `spaceman_mcp_grant`.
  - No node protocol change: agents need no update.
  - **Approvers:** the root token may approve the external endpoint's dangerous calls (the path for a
    single-administrator installation). An in-run call's approval is decided in the run's own space, also when the
    call acts on another space.

  **Identity:** each SpaceMan server has an internal API token, minted with it, owned by its creator, scoped like any
  API token (covered by the owner's grants, and by the creating token's, whose expiry it never outlives), and without
  a secret: it is never accepted as a bearer token and nothing reaches nodes, runs, manifests or Terraform state.
  Re-issue revokes it and mints a new one in one step (grants, owner, expiry); deleting the server revokes it.
  Revoking the token, disabling the owner or the server, or revoking the grant stops the tools on the next call, with
  the reason. Calls are audited as the owner, `via spaceman_mcp:<token>`, with the agent run.

  **Tools:** one tool per API operation, run in process through the API's own handler chain (authorization,
  validation, idempotency, audit). Every operation has a reviewed class (read, write, dangerous, sensitive-read,
  excluded), enforced by a test. Presets: `admin` (the default, "infra": read, write and dangerous tools on every
  space), `operate`, `read` and `custom`. Hard exclusions: sign-in and step-up operations, tokens, approvals and
  human-action answers, takeover and terminal input, one-time secrets, sign-in providers, SpaceMan MCP management and
  restore acknowledgement. Retried creates are idempotent, API problems are tool errors and results are capped. Only
  control and worker runs see the tools.

  **Approvals:** dangerous tools always need a person's approval (operation `mcp.<slug>.<class>.<tool>`, one use for
  the exact arguments unless a stored policy says otherwise); `approval: writes` gates writes too. The API checks a
  launch's kind as resolved, so a space role of diagnostic kind can't bypass the gate, and saving a space role is
  dangerous; launching a run is a write, also with a permission mode (up to the ceiling) or account override. An agent can't manage SpaceMan MCP servers, answer human actions or decide approvals through the tools.

  **Web:** **Add SpaceMan MCP** on the MCP servers page and on a space's new **MCP servers** card. The dialog defaults
  to the slug `spaceman-admin` (`spaceman` is reserved), the control role, "Administer everything (infra)" and no
  expiry; scopes beyond your own grants are disabled; tools come from a preset or a custom pick grouped by area, with
  dangerous tools flagged. The server's drawer shows the owner, the token and the effective tools, and confirms
  Re-issue, Disable and Delete. The API tokens page labels internal tokens.

  **External endpoint** (SM-MCP-009): `/api/v1/mcp` serves the same tools over streamable HTTP to your own MCP client,
  with your API token as a bearer and exactly that token's grants. Browser requests, session cookies, the root token
  and internal tokens are refused, and each token is rate limited; each request carries one JSON-RPC message (batches
  and protocol versions before 2025-06-18 are refused). Dangerous calls and diagnostic launches need an approval from
  someone other than the token's user, who may only deny or cancel their own client's request; the root token may
  approve them. Calls are audited via
  the token on the `mcp_endpoint` channel. See the guide's "Your own MCP client" page.

  Verified end to end in process (`TestSpacemanMCPOverBridge`: a control run's harness MCP client over the real
  `mcp-bridge`, node connection and gateway; `TestMCPEndpoint` over real HTTP). Not yet verified with a real harness
  driving the tools.
- **Harbor Pilot gateway** (ADR-0060, Accepted; SM-GW-001…010). A space can route its runs' model traffic through a
  self-hosted [Harbor Pilot](https://aurimasniekis.github.io/go-harbor-pilot/) gateway. Each run gets its own
  short-lived Harbor Pilot token instead of an account, and the token is revoked when the run ends. Harbor Pilot's hard
  budgets refuse launches early and show on the Limits page, and its events become inbox items. **Upgrade notes:**
  - Needs **Harbor Pilot 0.1.3** or later.
  - Migrations 0040 and 0043 are forward-only (0042 is not used).
  - **Node protocol minor 9:** update every node of a space before opting the space in. A gateway launch to an older
    agent fails as `agent_too_old` before a token is minted. Spaces that don't opt in need no agent update.
  - Terraform support is in terraform-provider-spaceman's next release.
  - There is **no fallback to a direct account** (Q1): while Harbor Pilot is down, a space's routed harnesses can't
    run. Revoking the parent token in Harbor Pilot is the emergency stop for every gateway run at once.
  - Verified against `harbor-pilot serve --demo` 0.1.3 with synthetic upstreams only, with real Claude Code 2.1.317
    and codex-cli 0.166.0 runs through SpaceMan. Not yet verified with a real model provider (evidence map:
    RELEASE_READINESS §13).

  **Connection** (Integrations → Harbor Pilot, `/api/v1/harbor-pilot/connection`, account:write; a change or removal
  needs a step-up):
  - An administrator enters a gateway URL, an optional URL runs use, a parent token with `tokens:mint` and an optional
    service-principal token (`usage.read`, `config.read`).
  - Both tokens are sealed and write-only. Answers, the audit log and the change feed show only whether each is set,
    with a version counter.
  - Stored tokens go only to the address they were entered for. Changing either URL, or newly allowing plain HTTP,
    needs the tokens again in the same request (422 before any call).
  - Central's client needs https except on loopback and follows no redirects. It uses no proxy, and it never dials
    link-local (cloud metadata included), "this network", unspecified, multicast or broadcast addresses, also not
    through NAT64 or 6to4.
  - Every save is checked with Harbor Pilot: a probe token is minted and revoked at once ("parent token lacks
    tokens:mint" otherwise). The check finds the client binding and the parent's expiry. A gateway older than 0.1.3 is
    refused.
  - The connection can't be removed while a space uses it or tokens are live or waiting to be revoked.

  **Space settings** (the space overview, `/api/v1/spaces/{id}/harbor-pilot`, space_config:write):
  - The Harbor Pilot project, checked with Harbor Pilot. Setting or changing it needs account:write, since it decides
    who pays.
  - The harnesses routed through it: any harness, Claude Code and Codex by default.
  - The run-token lifetime: 24 h by default, from 15 minutes to 7 days.
  - Optional allowed models.
  - What a launch does when budget status can't be read: proceed (the default) or refuse.

  **Run tokens:**
  - A routed harness uses no account. A launch that names one is refused, and so is a model outside the allowed list.
    The run's manifest records the gateway and the project.
  - Each run gets its own child token when its launch is dispatched. It can invoke and list models only, and it is
    bound to the space, run, instance, session, project and task. For a fresh Claude Code run, central chooses the
    session ID. A re-sent launch reuses the token, and a token that expires within 5 minutes is replaced.
  - A mint Harbor Pilot refuses fails the run as `gateway_unavailable` with the reason. Network errors, 5xx and 429
    are retried three times first.
  - A slow mint holds up a node's other commands for at most 5 s per new gateway launch: the dispatch pass that
    starts the mint waits up to `GatewayMintWait` (5 s), then the mint goes on in the background and later passes
    don't wait for it.
  - Every end path queues the token's revocation in its own transaction: a reported end, an undispatched launch, a
    stop or pause, a relocation, a purge, and runs a node left unknown past its lease. Central revokes them on its
    deadline timer, retrying until the token expires, and the queue survives a restart.
  - Replacing the parent first revokes the old parent's live run tokens. A revocation Harbor Pilot doesn't confirm
    from the minting parent is recorded as failed, audited, shown on the connection, and counted in the new
    `spaceman_gateway_revocations_failed` gauge.

  **Delivery to the harness** (the node):
  - The token reaches the harness only through the launcher's secrets file, never the terminal's saved state, the
    node's records or argv, and no other credential comes with it.
  - The node checks the run-facing address itself: https unless plain HTTP is allowed, no loopback exemption, a host
    and a valid port.
  - Claude Code gets `ANTHROPIC_BASE_URL` and `ANTHROPIC_AUTH_TOKEN`. A gateway run fails with a reason when its
    profile's Claude Code settings would add a credential, an endpoint, a proxy or a TLS override: `apiKeyHelper`,
    `proxyAuthHelper`, cloud credential helpers, `forceLoginMethod`, or `env` entries such as `ANTHROPIC_*`, every
    `CLAUDE_CODE_*` outside a short list of output and UI switches, `HTTP(S)_PROXY`, `ALL_PROXY`,
    `NODE_TLS_REJECT_UNAUTHORIZED`, `NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE`, `SSL_CERT_DIR` and `NODE_OPTIONS`. Set the
    model on the role. Claude Code's default model works through the gateway: Harbor Pilot accepts its `system`-role
    messages since 0.1.2.
  - Codex gets a `harbor-pilot` model provider pointed at the gateway's Responses API, with the token in
    `HARBOR_PILOT_TOKEN`. It needs a model the Harbor Pilot plan routes, so set the role's model.
  - A stored Claude login and any Codex `auth.json` in the instance are removed before the run starts.

  **Budgets and usage** (needs the service-principal token):
  - A space's Limits page gets a **Harbor Pilot budgets** card. It lists the budgets that cover the space (its
    project, the project's workspace, the client binding, global), each labelled as a hard limit or warn only, with
    its spend, state and reset time.
  - The card is in one of four states: within budgets, warning, budget used up, or status unavailable. It shows an
    error when status can't be loaded. It also shows the project's usage in the current period, labelled **all
    clients**.
  - The API is `GET /spaces/{id}/harbor-pilot/status`, and the CLI is `spaceman harbor-pilot status`.
  - A launch is refused at once when a covering hard-limit budget is used up, naming the budget, its spend and its
    reset time. Control's automatic start raises "Control could not start" with that reason. Warn-only budgets never
    refuse.
  - When status can't be read, the space's setting decides. That includes SpaceMan's own failures, which are logged
    and shown with a fixed reason. The mint also asks Harbor Pilot to check budgets (`check_budget`).
  - After a gateway run ends, central reads back what Harbor Pilot recorded for it, about 15 s, 2 min and 10 min
    after the end. The figures are shown as gateway-observed. They become the run's usage (source `harbor-pilot`)
    only when the harness reported none, as for Codex.
  - Usage is never written as zero, not even for an empty read: the run stays unknown.

  **Events:**
  - New built-in templates: `harbor-pilot-budget` (a project's budgets to its space), `harbor-pilot-quota` and
    `harbor-pilot-access-blocked` (`budget_only` keeps budget refusals only).
  - Titles and correlation keys hold only Harbor Pilot's ids, names, enums and amounts, checked by each template's
    input schema. Free text appears only in the body and the raw payload.
  - Events without a project are routed nowhere automatically: a space gets them only by subscribing (Q4 is open).
- Control can schedule a reminder to itself (ADR-0065). `spaceman_message_send` to `control` takes `deliver_at` (RFC
  3339) or `delay` (e.g. `6h`), from 1 minute to 30 days ahead.
  - The message stays hidden and doesn't count as work until it's due. Then it wakes control, or starts it within the
    `control_autostart` limits, and a control started later is told about it once.
  - Pending reminders: up to 50 per space, and a `dedup_key` returns the pending one.
  - Control lists them with `spaceman_message_scheduled` and cancels with `spaceman_message_cancel`. Operators use
    the Messages page's **Scheduled** view, `GET …/messages?scheduled=true` and `POST …/messages/{id}/cancel`, or
    `spaceman message list --scheduled` and `spaceman message cancel`.
  - Scheduling and cancelling are audited. Migration 0041 adds `messages.deliver_at`.

### Changed
- **No more permission dialogs in Claude Code runs** (ADR-0068, security-relevant). Every run SpaceMan launches, of
  every kind, gets a `PermissionRequest` hook (`spaceman-agent hook permission-request`, part of the node agent) that
  denies every permission dialog Claude Code would show and tells the model to ask through `spaceman_human_ask`
  instead. Even in auto mode, Claude Code shows a dialog for `ask` rules, for reads outside the working directories,
  and when its classifier falls back after repeated blocks, and nobody answers it in an unattended run.
  `skipAutoPermissionPrompt` doesn't prevent these dialogs: it only skips the notice shown when auto mode starts. The
  hook can only deny, never allow, so an `ask` rule now works like a deny. Each run also gets its own space folder
  (`<data_dir>/spaces/<space>`, only that one) in `permissions.additionalDirectories`, with `Read` and `Edit` denied
  for the instances' login files in it. Its file tools can't edit:
  - other instances' folders (up to 50 other instances; beyond that, only the next items apply);
  - anything in any instance's config dir that Claude Code loads, runs or restores at a later launch, however many
    instances there are: settings, `.claude.json`, the cached `remote-settings.json` and `policy-limits.json`,
    instructions (`CLAUDE.md`, `rules/`, agents, commands, skills, output styles), plugins, hooks, shell snapshots,
    auto memory and transcripts (`projects/`), Codex's config dir;
  - another instance's auto memory, which its next run would load: each instance's Claude Code auto memory now lives
    outside the space folder, in `<data_dir>/automemory/<space-id>/<instance>` (set as `autoMemoryDirectory`). The
    memory an instance kept in its config dir is copied there at its first launch on this release; the old copy
    stays in place. A relocation retains or deletes it with the space folder. A profile's own
    `autoMemoryDirectory` is now ignored (the node logs a warning).

  These rules cover every space's instances on the node, also when a profile adds the node's whole `spaces/` folder
  as a directory.

  At every launch the node removes dangerous keys from the instance's `settings.json` unless the profile or SpaceMan
  set them: `disableAllHooks`, `hooks`, `env`, `*Helper`, `statusLine`, `autoMode`, `permissions`, plugin keys and
  similar. The removed key names are logged. Keep such keys in the profile; edits made to an instance's file by hand
  are removed. The hook fails closed: if the agent binary is missing or fails, its command still prints a deny.

  Both are merged with the profile's settings: its hooks (any `PermissionRequest`
  hook or `PreToolUse` guard), deny rules and directories are kept, and nothing is repeated. If your profiles carry a
  workaround (a dialog-denying hook script, or the whole `spaces/` folder as an additional directory), you can remove
  it. The node adds both, so they take nodes on this release or later.
- **Agents no longer ask in the terminal** (ADR-0066). Claude Code runs get `AskUserQuestion` and `EnterPlanMode` in
  the run's `permissions.deny`, so the model never sees the terminal question picker or plan mode (which ends in a
  plan-approval dialog): both left an unattended run waiting silently for an answer typed into its terminal. They are
  appended to the profile's own deny rules (duplicates dropped; its other permission keys kept). SpaceMan's orientation
  and the starter role prompts say to ask through `spaceman_human_ask` instead. A profile that lists one of the tools in
  its own `permissions.allow` keeps it.
  The node adds the deny, so it takes nodes on this release or later. Starter prompts already added to an installation
  are not rewritten; the orientation reaches every run.
- KB support sessions and dreams refuse a space role that no longer runs as kind kb or dreamer before launching,
  instead of launching a run and killing it.
- Claude Code runs start with its classic renderer (`"tui": "default"` in the run's settings) unless the profile's
  Claude Code settings set `tui`. Its full-screen renderer, which Claude Code otherwise often picks itself, keeps earlier output
  out of the terminal, so a watcher could not scroll back. Set `"tui": "fullscreen"` in a profile to keep it (ADR-0064).
  The node applies this default, so it takes nodes on this release or later; runs on older nodes keep Claude Code's
  own choice, and the profile's resolved settings in the API don't show it.
- Tests: most tests run in parallel; `make race` caps per-package parallelism with `RACE_PARALLEL` (default 4).

### Fixed
- The MCP servers page's inline guide link (also behind the server drawer) is underlined, not told apart by colour
  alone (axe `link-in-text-block`, WCAG 1.4.1). The SpaceMan MCP browser test now runs axe on the list and the drawer.
- **Opening the database waits out a brief lock instead of failing.** The SQLite busy timeout now applies from a
  connection's first statement. Before, the writer ran its first statement without one, so opening the data directory
  failed at once with `storage busy: open database: database is locked (SQLITE_BUSY)` whenever another connection held
  the file for a moment, for example the last connection of a store that had just closed, while it checkpointed the WAL.
  Closing the store now also waits until the connections still in use by unfinished requests have closed, and only
  then releases the data directory's lock. The checkpoint and that wait share one 8 s deadline, so a stop stays inside
  the units' `TimeoutStopSec=45s` (30 s `shutdown.timeout`, 5 s for gateway mints, 8 s for the database). Past the
  deadline the lock is released anyway, and central logs `closing central failed`; offline commands log it too. Seen as
  a flaky central restart in tests.
- Codex runs no longer leave their environment in the instance's `CODEX_HOME/shell_snapshots`: SpaceMan now turns off
  Codex's shell snapshot (`features.shell_snapshot=false`), and every Codex launch removes the `shell_snapshots` folder
  an earlier run left (without following links; the launch fails if it is still there). Found with codex-cli 0.166.0.
  **Rotate keys:** a Codex run on an earlier release kept its environment there, the run's SpaceMan token and, for a
  direct account with an API key, that account's `OPENAI_API_KEY`/`CODEX_API_KEY`. Run tokens are revoked when their
  run ends, but an account's API key is not: if a node ran Codex with an API-key account on an earlier release,
  rotate that key at the provider.
- With the `next_launch` policy, a person's response to a control that had stopped waited for the whole hold before
  control was started for it. A response held for control's agent instance now counts as work for control, so control
  is started on that instance (within the `control_autostart` limits) and the response is delivered to it. A response
  held for a worker's instance still waits for that worker.
- A relocation whose source was unavailable marked the source's runs lost without ending them: no `run_ended` event,
  no end count, and nothing that reacts to a run's end (recordings, KB sessions, control) learnt of it. They now
  end like runs a node reports ended.
- Run terminals scroll back without a takeover (operator request). The wheel, and a drag on a phone, scroll through
  earlier output in the live view without sending anything to the run. While you read, new output no longer pulls you
  to the bottom, and **Jump to live** returns.
- During a takeover, the wheel no longer types arrow keys into a full-screen program, which made Claude Code show
  "Scroll wheel is sending arrow keys". It sends mouse-wheel reports when the program asks for mouse input (ghostty-web
  0.4.0 turned every wheel step in an alternate screen into arrow keys).
- The run terminal no longer flickers between two font sizes on some window widths (the font fit now measures the
  canvas instead of predicting it).
- Tests: `internal/app` TestFleetLifecycle no longer fails at random with "timed out waiting for runs running after
  central restart". Reopening the store checks every reader connection, one per CPU by default, and under the race
  detector on a 32-CPU host that took 5-7 s, longer than the 5 s lease plus 1 s grace the test then had. The agent then
  stopped the runs, as it should without central (SM-NODE-007), so they never returned to running. The fleet test
  central now uses 4 readers (new test-only `app.Options.StoreReaders`), which brings a restart to about 1 s; restart
  tests also get a 30 s lease as a margin under load, and the test fails at once, with the cause, if a restart takes
  5 s or more. Product behaviour is unchanged.
- A person's response to a human action whose requester had ended (for example control's own question, answered after
  control stopped) became undeliverable when no control was running: control was not auto-started for it, and a
  control started later was not told about it. With control auto-start on, it now goes to control, starts control,
  and the control (or one launched by hand later) is told once about each unacknowledged response (ADR-0056 note).
- The "New inbox item" dialog focuses the item text when it opens, instead of the title.

## [0.1.0-rc.9] - 2026-11-07

Ninth release candidate (pre-release; not production-ready, see docs/RELEASE_READINESS.md): Claude Code settings on
harness profiles (ADR-0059) with their review fixes; faster CI and `make check`, with the release workflow gated on
vet, race tests, coverage, fuzz smoke and the full site check (ADR-0062); a fix for the queue page crashing on
duplicate task titles; more built-in GitHub event templates and optional template filters (ADR-0061); live updates
that reconnect after central restarts; terminal and mobile UI fixes, with form descriptions under their fields;
relocation of spaces whose repositories use SpaceMan SSH keys; and the Harbor Pilot gateway contract with ADR-0060
(Proposed; documents and an opt-in test harness, no product behaviour). Upgrade central and the node agents. The
relocation fix needs both: an older agent keeps working, but relocating a space with keyed repositories to it still
fails. The relocation fix changes no node protocol, but Claude settings on profiles move it to 1.8: a run of a profile
with `claude_settings` on an older agent fails as `node_too_old`. One migration, 0039 (`claude_settings_json` on
harness profiles), which is forward-only and cannot be reversed: take a backup before upgrading (central also writes a
pre-migration snapshot; going back means restoring it). The new event templates are seeded at central's start, not by
a migration.

### Added
- More built-in GitHub event templates (ADR-0061), seeded at central's start on new and existing installations:
  - `github-pr-comment` and `github-issue-comment`: new comments on pull requests and on issues;
  - `github-pr-review`: submitted reviews (approved, changes requested, commented);
  - `github-pr-review-comment`: new inline comments on a pull request's diff;
  - `github-workflow-run` and `github-check-suite`: completed GitHub Actions runs and check suites, by default only
    failed, timed out, cancelled or startup failures (`include_successes` takes every conclusion).

  Each takes the account and optional `repository`, `owner` and `exclude_author` (for a space's own agent account).
  Comment and review templates ignore bots unless `include_bots` is set; CI templates can drop them with
  `exclude_bots`. Comments and reviews correlate with their pull request or issue, CI with its commit. Item titles
  hold no free text from the event: titles, comments and workflow names are only in the body and the payload. A
  built-in whose slug one of your templates already uses is not seeded; central logs a warning naming the slug.
- Template filters can be optional: `if_set` applies a filter only when a variable has a value, `unless_set` only
  when it has none. A new operator `absent` matches a missing or null field.
- Claude Code settings on harness profiles (ADR-0059, security-relevant): a claude-code profile's `claude_settings` are
  settings.json keys, any keys (permissions, auto mode rules, env, hooks, …). They are set in each run's own
  `settings.json` at launch, and keys taken out of the profile are removed at the next launch. The profile form edits
  permissions, auto mode rules (with a switch to keep or replace Claude Code's defaults) and environment variables,
  and other keys as JSON. `permissions.defaultMode` is held to the permission mode ceiling. Nodes need this release
  (protocol minor 8); a run of such a profile on an older node fails as `node_too_old` instead of starting without
  them. Migration 0039.
- Groundwork for routing run model traffic through a Harbor Pilot gateway (no product behaviour yet):
  - a contract pinned to Harbor Pilot v0.1.1 (`docs/contracts/harbor-pilot.md`);
  - ADR-0060, **Proposed** and security-relevant, with the operator's answers to its design questions recorded (one, routing of unscoped events, still open);
  - requirements SM-GW-001…010;
  - an opt-in test harness that runs a real `harbor-pilot serve --demo` (`make test-harbor-pilot`, `SPACEMAN_HARBOR_PILOT=1`); the gateway stops with the test binary even when its cleanup never runs, and a cached binary is reinstalled unless it is the pinned build;
  - a recorded spike: Claude Code 2.1.317 and interactive codex-cli 0.166.0 both reach the gateway with only a
    per-run token in their secret environment. Codex needs no login seeding.
- `SM_CHROMIUM_ARGS`: extra Chromium launch arguments (space-separated) for `make e2e`, `make screenshots` and
  `make site-check`, for hosts whose sandbox stops Chromium from starting (for example
  `--no-sandbox --disable-gpu --no-zygote` in a container). Unset by default and in CI.

### Changed
- Form field descriptions are shown under the field instead of between the label and the field, so fields in one row
  line up whether or not they have a description. The validation error comes after the description. One theme
  default (`inputWrapperOrder`) applies it to every form.
- On a phone the app bar shows only the logo, not the "SpaceMan" name, so it no longer stacks over a page header with
  the same name.
- Faster CI and `make check`:
  - test stores and test centrals start from a database that was migrated once per test binary, instead of applying
    every migration again for each test (about 10 s per store under the race detector);
  - CI runs lint and vet, race tests and the coverage floor as parallel jobs, each with its own Go cache;
  - `make fuzz-smoke` lists fuzz targets only in packages that declare one, and fails when listing them fails or
    finds none.
- CI scope (ADR-0062):
  - the coverage step allows 250 ms per write transaction on GitHub's hosted runners; locally it stays 100 ms;
  - on pull requests the site's accessibility audit runs only when site, docs, web, API or changelog files change;
    the site build, links, Mermaid and reference drift still run every time (`make site-verify`);
  - fuzzing runs nightly and in the release workflow, not on pull requests.
- The release workflow builds nothing until vet, race tests, the coverage floor, fuzz smoke and the full site check
  with its accessibility audit pass.

### Fixed
- Relocating a space whose repositories use SpaceMan SSH keys no longer fails in Prepare with "Host key verification
  failed" on a destination without Git credentials of its own. The destination clones such a repository from its
  configured URL with its key and pinned host keys, as a normal clone does. Central matches each relocated repository
  to the configured one (by folder, else by remote URL) and puts the key only on the message to the destination
  agent: stored commands, logs, the journal and the audit never hold it. Repositories without a key clone with the
  node's own Git authentication as before. An older destination agent ignores the key (no protocol change). A
  relocation also no longer drops the user name of an `ssh://git@host/…` remote URL.
- Terminals: the agent tab strip no longer scrolls vertically or shows scrollbars, and a tab's first line (status
  dot and name) no longer scrolls out of view on a phone. Tabs keep their content's size; when there are more than fit,
  the strip scrolls sideways (touch, trackpad or mouse wheel), snapping to tabs, and keeps the selected tab in view.
- Run header: the turn number and the state no longer get clipped ("#." / "working ·…"); the role name truncates
  first and the actions wrap to a second row when there is no room. On a phone the header is two rows: who (status,
  role, turn, state) and the actions (Live/Replay, then Take over, Stop and the details toggle as icon buttons).
- Terminals on a phone: the page no longer scrolls sideways (a terminal wider than the screen scrolls inside its own
  box), the run inspector goes under the terminal instead of beside it, the replay controls wrap, and the Terminals
  workspace's space and agent list is a drawer opened from the space name (a long name ends in an ellipsis).
- Live updates no longer stay "offline" after central restarts. A change feed that the browser gave up on (a 502
  while central restarts, a 401) or that the server ended is reopened with backoff (1 s doubling to 30 s, with jitter,
  reset once it opens): each try re-checks the session first, sending the browser to sign-in when the session is gone,
  and resumes from the last change seen. A stream the server ends as unauthenticated while the session is still valid
  reconnects at once the first time; when fresh streams keep ending that way, each further reconnect waits for the
  next backoff step. The header shows "offline" while waiting and "connecting" while trying. The
  tab holding the stream retries at once when the window comes back online, when it becomes visible again, and when
  another tab opens or reloads, so a stale background tab can't keep every tab offline. The tabs' lock and channel are
  now `spaceman-watch.v2`, so tabs still running an older build don't hold the new ones offline.
- The queue page no longer crashes ("Duplicate options are not supported") when two tasks share a title. Task pickers
  (a task's dependencies, a new task's parent and dependencies) use task IDs as values; a title shared by several
  tasks shows each task's status and the end of its ID. The run launcher's "another role" choice no longer collides
  with a space role named `custom`. The queue route has its own error boundary, and its task drawer and dialogs are
  contained separately, so a failing part shows an alert with a retry instead of blanking the page.
- Saving a harness profile without `claude_settings` keeps the stored settings, read in the save's own transaction; a
  failed read before the save could clear them.
- Changes to a profile's `claude_settings` are audited on `profile.created` and `profile.updated` with the changed
  top-level keys and a sha256 of the new settings, never the values.
- The node records the settings.json keys it owns before writing settings.json. When that record is corrupt, it moves
  `settings.json` and the record aside (`.corrupt-<unix nanoseconds>`), logs a warning naming both, and starts from fresh
  settings: no key an earlier profile set survives, and the instance recovers without a fix on the node.
- A run that can't be dispatched (`node_too_old`, `account_unavailable`) is now failed and its launch cancelled; ending
  it used to fail on a database constraint (a NULL session ID), which left the run pending. Its end is handled like a
  reported one: counted in `spaceman_runs_ended_total` (reason `launch_failed`), published once as run_ended, and a
  draining relocation of its space goes on. Failing an already-ended run only cancels its commands.
- Tests: `internal/events` TestReplayIsExplicitAndDistinctFromRetry, TestDurableIngestMetrics and other ingestion tests
  no longer read deliveries or metrics once right after waiting for the inbox item. The item is committed before its
  delivery is recorded and the metric after that, so the read could come too early (seen in CI as an index out of
  range panic and "durable created = 0"). Failure messages no longer index possibly empty lists.
- Tests: `internal/keyring` TestLoadKEKSources and `internal/cli` TestTokenSources pass under a restrictive umask (such
  as 077). They now chmod their deliberately world-readable files instead of relying on the mode given to WriteFile,
  which the umask narrows. Product code is unchanged.

### Security
- Profile settings may set endpoint and credential `env` variables, helpers and hooks: recorded as an accepted risk
  (ADR-0059, THREAT_MODEL T-32).

## [0.1.0-rc.8] - 2026-11-06

Eighth release candidate (pre-release; not production-ready, see docs/RELEASE_READINESS.md): shared Git SSH keys, so one
key on a Git account clones many private repositories, and a clearer host-key error for repositories without a key.
Shared keys work with node agents from 0.1.0-rc.6 on (node protocol 1.7). The clearer error needs this release's agent.

### Added
- Shared Git SSH keys (ADR-0058, security-relevant). An administrator generates one key, adds its public half to a Git
  account (preferably a read-only machine user), and picks the spaces that may use it. Those spaces' repositories
  choose it instead of their own deploy key.
  - API: `/api/v1/git-ssh-keys`, and `/spaces/{id}/git-ssh-keys`.
  - CLI: `spaceman git-key`, and `spaceman repo update --git-key`.
  - UI: a Git SSH keys page, and a Shared Git SSH key choice on each repository.
  - Migration 0038.

### Fixed
- A host-key failure on a repository without a SpaceMan SSH key no longer talks about pinned known_hosts. Those pins
  apply only to keyed repositories. The message now says the node's own SSH setup does not know the host, and how to
  fix it: an `https://` URL for a public repository, a SpaceMan SSH key, or the node user's known_hosts.

## [0.1.0-rc.7] - 2026-11-06

Seventh release candidate (pre-release; not production-ready, see docs/RELEASE_READINESS.md): the first pass of the UX
review (Terminals views, one space layout, dark-theme status colours) and a security update of klauspost/compress. Only
central changes; node agents from 0.1.0-rc.6 keep working.

### Security
- `github.com/klauspost/compress` 1.20.2 fixes GO-2026-6865, which govulncheck reports as reachable through the zstd
  encoder used for terminal recordings.

### Added
- Watching agents (UX review §4):
  - A space's **Terminals** tab shows every running agent as a tab: a status dot, `role #turn` and its state in words.
    The selected agent's terminal is below. Runs that ended in the last day are under **Ended**.
  - The **Terminals** workspace (sidebar) lists every space with its agents next to the selected space's tabs, with a
    status bar of running agents and those waiting for input. Space and agent are in the URL.
  - `[` and `]` switch between agents.

### Changed
- Every space page, its run pages, inbox items and subscriptions share one layout. The space's header (name, state, node,
  Launch run, Pause, and a ⋯ menu for edit, export, relocate and the lifecycle) and its section tabs stay put, and a
  section has a one-line title. The run page is in the layout, with a "Terminals / control #4" breadcrumb, so you can go
  from a terminal to any section of its space.
- A run's page has a one-line header (status dot, role, kind and harness, turn, state, Live/Replay, Take over, Stop) and
  an inspector beside the terminal:
  - Now: state, turn, duration, human actions it waits on;
  - Task;
  - Usage: tokens and estimate;
  - Placement: node, account, worktree;
  - Launch and configuration, and Identifiers, both collapsed.
  The nine identifier cards are gone, an ended run shows a one-line summary, and the takeover toast is gone.
- The space overview leads with its running agents (with links to their terminals) and puts the run history at the
  bottom. The lease card is gone, and an invalid lease shows as an alert.
- In the dark theme, dimmed text is slightly lighter, so it stays readable on hovered and selected rows.
- UX review (docs/UX_REVIEW.md), first pass:
  - In the dark theme, status badges and alerts get their colour back: Ready, Waiting, Pending and Open had all looked
    the same grey, and so had warnings such as "not encrypted".
  - Badges are in sentence case, and dialog and drawer titles are bold.
  - The type scale is one step larger: help text was 11 px.
  - Row actions are 28 px targets, and monospace inputs keep normal labels.
  - Queue rows show one state ("Waiting" or "Blocked · n" instead of READY plus WAITING), and running tasks link to the
    run working on them. "Next" is one line, with the reasons a task waits in a tooltip.
  - Messages shows people and agents by default, with SpaceMan's own notifications under a System filter.
  - Attention shows "Never backed up" instead of OK when no backup has run.

## [0.1.0-rc.6] - 2026-11-05

Sixth release candidate (pre-release; not production-ready, see docs/RELEASE_READINESS.md): private repositories cloned
with SSH keys SpaceMan holds. Central and the node agent both need this release (node protocol 1.7).

### Added
- Repository SSH keys held by SpaceMan (ADR-0057, security-relevant). A repository with an SSH URL can have an Ed25519
  key that central generates and keeps sealed; only the public key is shown, to add as a read-only deploy key. The node
  clones and fetches with it over SSH, against pinned host keys (GitHub built in, `known_hosts` per repository for
  others), and agents never receive it.
  - API: `POST`/`DELETE /spaces/{id}/repositories/{id}/ssh-key`.
  - CLI: `spaceman repo ssh-key` and `spaceman repo ssh-key-remove`.
  - UI: the repository's SSH key card.
  - The node protocol goes to 1.7.

### Fixed
- Repository clone and fetch errors caused by SSH host keys are now one line that says what to fix, instead of ssh's
  warning banner.

## [0.1.0-rc.5] - 2026-11-04

Fifth release candidate (pre-release; not production-ready, see docs/RELEASE_READINESS.md): control starts for waiting
work and stops when idle, nodes can be edited (and provisioned with Terraform), and the step-up prompt asks for the
authenticator code.

### Added
- Control starts and stops on its own (ADR-0056). When work waits for control (an inbox item, a task to decide on, a
  worker that ended, a message) and no control run is live, SpaceMan launches the space's control role, resuming the
  last control's session. It skips this while the space is paused or its node is away. When the launch is refused it
  raises a human action, and it stops after six starts an hour. A control idle for 30 minutes is stopped, and the next
  work starts it again. These are two new space limits, `control_autostart` (on by default) and
  `control_idle_stop_minutes` (30; 0: never), on the Limits page as **Start control on new work** and **Stop idle
  control**.
- `PUT /api/v1/nodes/{id}` and `spaceman node update` edit a node's name, description and labels (with `If-Match`). The
  Terraform provider's new `spaceman_node` resource uses them to register nodes and hand out enrollment tokens.

### Fixed
- The "Confirm it's you" step-up prompt opens above the dialog that triggered it, not underneath it. For an account with
  an authenticator it asks for the code together with the password. Before, it asked for the password only and then
  showed "multi-factor authentication required".
- A restarted control resumes its session only when the session finished a turn. Resuming a session that was never
  saved fails, so such a restart now starts a fresh session on the same instance.

## [0.1.0-rc.4] - 2026-11-04

Fourth release candidate (pre-release; not production-ready, see docs/RELEASE_READINESS.md), with a fix found on the
first deployment.

### Fixed
- A new run is told about messages an earlier run of the same addressee saw but never acknowledged. Before, a control
  launched after one that ended without handling its notice (for example because its account was refused) was never
  told about the waiting inbox item.

## [0.1.0-rc.3] - 2026-11-04

Third release candidate (pre-release; not production-ready, see docs/RELEASE_READINESS.md): the first with images on
Docker Hub.

### Added
- Release images on Docker Hub (ADR-0055): `docker.io/aurimasniekis/spaceman` and `docker.io/aurimasniekis/spaceman-agent`
  for linux/amd64 and linux/arm64, pushed by the release workflow for every `v*` tag, with SBOMs and provenance
  attestations.

## [0.1.0-rc.2] - 2026-11-04

Second release candidate (pre-release; not production-ready, see docs/RELEASE_READINESS.md). Replaces 0.1.0-rc.1, whose
unpublished drafts were withdrawn: Codex runs with an OpenAI API key did not start there.

### Fixed
- Codex runs with an OpenAI API key start working instead of stopping at Codex's sign-in screen: interactive Codex
  0.166.0 ignores `OPENAI_API_KEY`, so the node now also stores the key as an API-key login in the instance's
  `CODEX_HOME` (ADR-0054). Found by a dry run of the new real Codex suite.

### Added
- `make test-real-codex` (a real Codex turn through SpaceMan) and `make test-real-s3-external` (the artifact store and
  backups against your own S3 or R2 bucket), with a checklist for verifying a release on another server
  (docs/TEST_STRATEGY.md).

## [0.1.0-rc.1] - 2026-11-04

First release candidate (pre-release; not production-ready, see docs/RELEASE_READINESS.md).

### Fixed
- Terminal notices reach agents after their first turn. herdr-core's idle gate refuses a program that reports `done`,
  which Claude Code does after every turn, so new inbox items and messages were never announced; a refused notice now
  also retries at the next idle report instead of 5 minutes later (ADR-0052).
- Leaving a run page and coming back no longer hangs the browser tab when the run is a full-screen program such as
  Claude Code (a ghostty-web 0.4.0 problem with disposed terminals, avoided by resetting the terminal first).
- Control is told about tasks someone else adds to the queue (like new inbox items) and about tasks someone else makes
  ready, for example from the backlog, so an operator's task no longer waits until control happens to look at the
  queue (SM-CTRL-002).
- The run terminal follows the cursor and scrolls with the mouse wheel, so the bottom of a tall terminal is reachable.
- Several SpaceMan tabs no longer exhaust the browser's connections over plain HTTP: tabs share one change-feed stream,
  and hidden tabs release their live terminal.

### Changed
- **Security:** a diagnostic run's launch needs `run:diagnose` on top of `run:control` (SM-CTRL-004, ADR-0050).
  Operators now hold `run:diagnose`, so operators and admins keep launching diagnostics; viewers never could.
- **Security:** an incident task from a source the queue policy does not trust no longer jumps the queue or preempts
  work; by default it becomes a proposal (ADR-0050).
- Purging a space deletes its runs' recordings and transcripts from the artifact store after the purge commits; they
  were left in the data directory before (ADR-0048).
- The Terraform provider moved to its own repository, `terraform-provider-spaceman` (module
  `github.com/aurimasniekis/terraform-provider-spaceman`), with its history (ADR-0047). This repository no longer contains
  it, and `make check`, CI and the Makefile no longer refer to it: its unit and acceptance tests run there, and the
  acceptance tests build central from a SpaceMan checkout (`SPACEMAN_SRC`, or `../spaceman`).

### Added
- Codex ChatGPT logins (SM-ACCT-002, ADR-0053, migration 0036): the account kind `codex_chatgpt_login` takes the
  `auth.json` that `codex login` writes. The node keeps one live copy per account, which every Codex instance there
  links to, so Codex's own refreshes survive later launches; a rotation replaces it. Use one login on one node.
- Codex runs get their skills in `$CODEX_HOME/skills` (SM-MCP-004; loading verified with codex-cli 0.166.0).
- Starter roles (SM-PROMPT-005, ADR-0051): a new installation gets example harness profiles, prompts and role templates
  for control, planner, implementor, reviewer, kb and dreamer, added once and editable or deletable. A space gets
  ready-to-launch roles from them with **Add starter roles**, `spaceman role add-starters`, `POST
  /spaces/{id}/starter-roles`, or `starter_roles` when it is created (ticked by default in the UI).
- `scripts/dev-stack.sh restart DIR`: rebuild and restart central on a dev stack's existing data.
- Agent setting `runner.terminal_size` (default `160x48`): the size programs start at, instead of herdr-core's 200×120.
- Role templates and harness profiles can be deleted (`DELETE /role-templates/{id}`, `DELETE /harness-profiles/{id}`,
  `spaceman role template delete`, `spaceman profile delete`, the Roles page) while nothing uses them.
- Incident policy (ADR-0050, SM-QUEUE-009, migration 0034): a space's queue policy names the **trusted triggers** that
  may raise incidents (`operator`, `control`, `subscription:<id>`, `template:<id or slug>`; default operator and
  control); an incident from any other source — including one control relays from a worker's, schedule's or another
  space's inbox item — is **proposed** (an ordinary task an operator confirms or dismisses, `POST
  /spaces/{id}/tasks/{task}/incident`, `spaceman task incident`) or **refused**, as the policy says. Preempted tasks'
  workers **finish** (told to wrap up), are **paused** (their turn interrupted with the existing `run.interrupt`
  command) or are **interrupted** (stopped, session resumable), recorded per run in a preemption log and audited;
  **incident capacity** adds top-level slots for incidents; **resumption** is manual (control is told) or automatic
  when the incident ends, and `POST .../resume`, `spaceman task resume` and the control tool `spaceman_task_resume`
  resume one task. Control gets a notification for each step. Queue policy dialog, task drawer (confirm, dismiss,
  resume, preemption log) and Terraform `spaceman_space_queue_policy` fields.
- Human-action type permissions (ADR-0050, SM-HUI-008): per space and type, who sees, asks with and responds to it
  (weakest role) and which agent roles may ask; enforced in the lists, counts, reads, responses and creation; managed
  by space admins (`human_type_permission:write`) under `/spaces/{id}/human-type-permissions`, in the space's human
  actions page, `spaceman human permission` and Terraform `spaceman_human_action_type_permission`.
- User profile edits (ADR-0050, SM-API-004): `PUT /users/{id}/profile` (global admin, step-up, If-Match, audited)
  changes a user's email, display name and administrator MFA setting; the users API returns `mfa_required_set` beside
  the effective `mfa_required`. **Edit** on the Users page, `spaceman user update`, and Terraform `spaceman_user` now
  updates these fields in place instead of refusing them.
- S3 artifact store (ADR-0048, SM-STORE-002): `artifacts.backend: s3` keeps attachment content, central's copies of
  recordings and run transcripts in an S3-compatible bucket (`artifacts.s3`, keys from files, TLS always verified) under
  the same keys as the local layout. Uploads are spooled and sent as single PUTs whose SHA-256 the service checks;
  downloads stream, answer range requests with range GETs, and fail at the end when attachment or transcript content is
  damaged. Recordings are spooled while a node ships them and archived when they close or their run ends; transcripts
  are uploaded once received and checked; an upload the bucket refuses stays on the local disk, is served from there and
  is retried at the next start. Retention, purge and garbage collection delete the objects; quotas are unchanged.
  Backups copy every S3 artifact into the sealed backup and record the store in the manifest (`artifact_store`). The new
  offline command `spaceman artifacts migrate --to s3|local [--remove-source] [--dry-run]` moves stored artifacts, and
  `spaceman backup restore` names it when the installation uses S3. Configuration validation refuses an
  `artifacts.s3.prefix` that overlaps `backups.s3.prefix` in the same bucket. Operators' page: Artifact storage.
- Go interfaces for the remaining adapter kinds (SM-ARCH-003, ADR-0048): `artifacts.Store` (local and S3),
  `events.Source` (Pulse durable consumers and core NATS, picked by delivery mode) and `gateway.Transport` (streamable
  HTTP). The implementations are unchanged; tests drive each through a fake.
- Paused-space event policies (ADR-0049, SM-EVT-014): each subscription's `while_paused` is `defer` (default: keep
  ingesting, tell control about new items when the space resumes), `wake` (tell control at once) or `stop` (stop until
  the resume; durable events wait in the stream). Deferred notices go out on resume and at central's start, without
  polling. Subscribe dialog and subscription page, `while_paused` in the API, `--while-paused` in the CLI; inbox items
  show **control told on resume**; subscriptions report the state `paused` (also in `spaceman_ingest_subscriptions`).
- Bounded automation across installations (ADR-0049, SM-EVT-016): outbound events carry the SpaceMan header
  `spaceman-depth` (how many SpaceMan ingestions led to the change); inbox items and tasks created from them record
  their `automation_depth`; an inbound event at or over the space's new limit `event_depth` (default 8, 1–64), or with
  an unreadable depth, is quarantined with the reason. Reprocessing it ingests it one level deeper.
- Routed human responses as inbox items (ADR-0049, SM-INBOX-001): the human-action policy field `response_inbox`
  (`off` by default, `routed`, `always`) makes answers also inbox items with the source `human_response`. The item
  names the action and its routing, never the response, which stays on the action. Policy dialog, API,
  `--response-inbox` in the CLI.
- Migration 0033 (`while_paused`, `notice_deferred`, depth columns, `response_inbox`).
- Space repositories (ADR-0044, SM-REPO-001/003, SM-SPACE-001, SM-UI-002, SM-API-004): a central list per space (name,
  folder, clone URL without credentials, default branch, role code or kb, clone policy auto, on_demand or manual) with
  API CRUD under `/spaces/{id}/repositories` (If-Match, audited), a sync endpoint, the node protocol command
  `space.repos.sync` (protocol minor 4) that clones, fetches and reports with the node's own Git authentication, a space
  **Repositories** page with the node's report (remote, default branch, last fetch, changes, unpushed commits, worktrees
  and their runs), worktree links on runs and tasks, the read-only agent tool `spaceman_repos_list`, `spaceman repo`
  commands and the Terraform resource `spaceman_space_repository`. Workers' worktrees and first launches clone configured
  repositories; relocation clones configured repositories on the destination. Migration 0029 lists every knowledge
  base's folder as a repository (role kb, manual); knowledge bases are unchanged.
- Retention (ADR-0045, SM-REC-003, SM-HUI-007, SM-ATT-006, SM-SPACE-001): retention periods for recordings, transcripts,
  attachments of finished items and finished human actions are limits (`limits.retention_*_days`, overridable per space
  on the Limits page, API, CLI and Terraform `spaceman_space_limits`; 0 keeps, the default), and audit retention is
  installation-wide (`retention.audit_days`). One daily pass on the shared deadline timer deletes what is older, never
  what an open item uses and never before a restore is acknowledged; every deletion is audited and in the change feed.
  Status and a manual pass: Backups page **Retention** card, `GET /retention`, `POST /retention/run`,
  `spaceman system retention status|run`. Changing a retention period needs the new `retention:write` (admins).
- Space export (ADR-0045): `GET /spaces/{id}/export` streams a ZIP of the space's inbox items, tasks, human actions with
  responses and comments, messages and attachments (JSON Lines plus files, with a checksummed manifest), from one
  consistent snapshot; `GET /spaces/{id}/export/summary`, `spaceman space export summary|download`, an **Export** dialog
  on the space overview. Admins only (`space:export`), audited, bounded by the space's `export_max_bytes` (default
  2 GiB). The archive is **not encrypted**, and says so everywhere it is offered.
- Configurable recording size: the space limit `recording_quota_bytes` (default 512 MiB, 1 MiB–64 GiB) is sent to the
  node with each launch (SM-REC-003).
- Durable forward audit cursor (SM-OBS-003): `GET /audit?after=<seq>` lists events oldest first with `next_after` to
  resume from, and a `gap` when retention pruned events past the position; `spaceman audit list --after`. The audit page
  shows when older events were pruned.
- Backups flush role memory first: central asks connected nodes to checkpoint and sync (node protocol minor 5,
  `memory.flush`), waits at most a minute, and the manifest, the Backups page and the `backup.finished` audit event name
  spaces whose memory is possibly stale (disconnected or older nodes, timeouts, unacknowledged history) (SM-MEM-005).
- SSO-only sign-in (password sign-in off for the installation), with a lockout precondition and guards, as in Hallpass:
  Sign-in providers page, `PATCH /api/v1/oidc/settings`, `spaceman oidc settings set --sso-only` (SM-AUTH-001).
- Direct sign-in through one provider (`/login?password=1` shows every method).
- RP-initiated logout per provider (`end_session_enabled`, API, UI, CLI `--end-session`, Terraform
  `spaceman_oidc_provider.end_session_enabled`): signing out of an SSO session offers sign-out at the provider.
- Attention summary (SM-UI-003): an **Attention** page, `GET /api/v1/attention` and `spaceman system attention` gather
  what needs a person: pending, overdue and escalated human actions, blocked and failed tasks, quarantined events,
  unknown and recently failed runs, budget notices, attachment storage near its quota, spaces whose node is not
  connected, and, with `system:read`, disconnected nodes, outbound dead letters, failing backups and central's storage
  health (readiness checks, database state, data-disk free space against its reserve). Each category is filtered by the
  caller's permissions; one grouped query per category, refreshed from the change feed. Each space overview shows its
  counters.
- Terminal takeover (SM-UI-004, ADR-0046, **security-relevant**): an admin holding `terminal:takeover` can take over a
  running terminal from the run page (and `spaceman run takeover`). Keystrokes go through herdr-core's interactive
  attach (contract S-5), are bounded and never stored or logged; every automated input (Message the agent, message and
  human-response notices, queued node input) waits until the takeover ends; every viewer sees who holds it; it is
  audited and ends on release, expiry (30 s without renewal), run end or node failure. Node protocol 1.6.
- Human actions (SM-HUM-006, SM-HUI-001, SM-HUI-006): server-side search (`q`) over title and text, filters for status,
  assignee (`me`, `unassigned`), priority, requester, due date and space, and display sorts, on both lists and the
  CLI; **Ask the requester** clarification requests (`POST …/clarify`, a durable `clarification` notice routed like a
  response) and the agent tool `spaceman_human_reply`; links from task blockers and actions to the requester run, task,
  inbox item and follow-up; per-user notification preferences (`/auth/me/notification-preferences`, Account →
  Notifications, `spaceman notifications`) for in-app and desktop notifications.
- Attachments beyond the inbox (SM-ATT-001/002): tasks, human-action requests, responses and comments, and messages and
  replies reference attachments (`attachment_ids`), written in the TipTap composer with paste, drop and attach.
- Space archive, restore and purge in the web UI (SM-SPACE-002), with confirmation dialogs; purge asks for the slug and
  a recent sign-in with MFA. Spaces lists archived spaces on request.
- Task reassignment in the task drawer and `spaceman task update --run` (SM-CTRL-004); the audit record of a task
  update names the previous and new assignee, and a run of another space is refused.
- Custom-definition subscriptions in the subscribe dialog (SM-EVT-017): a JSON editor with validation as you type and a
  sample-event preview through the preview API; a custom subscription shows its definition.
- TanStack Table (sortable, filterable shared table on the attention and nodes pages) and TanStack Store (per-browser
  view preferences) are now used (SM-UI-001); every form uses TanStack Form, including the schema-driven human-action
  fields (SM-ATT-007).
- Migration 0031: clarification notices and comment kinds, notification preferences, terminal takeovers.
- Release readiness report (`docs/RELEASE_READINESS.md`, site: Development → Release readiness): what is implemented,
  tested and verified for real, what is not, and what a production release still needs. It makes no production-readiness
  claim.
- Documentation site completed (SM-DOCS-001…005): new **Architecture**, **Deployment overview** (topology, install paths
  and a recovery map), **Troubleshooting** (startup errors, readiness codes, node connection, leases, recordings,
  sign-in) and **Publishing the site** pages; a **Configuration reference** generated from `internal/config`'s types,
  doc comments and defaults (`make config-docs`, drift test `TestConfigReferenceUpToDate` in `make check`, also checked
  by `make site-check`); a glossary of coordination terms on Concepts; space archive, restore and purge in the first-space
  guide; a `kb-sessions` screenshot of a knowledge base's support sessions. `check-mermaid.mjs` now also fails on
  unquoted flowchart labels, and `check-shots.mjs` on an inventoried screenshot that no page shows. The site is **not
  published**: the Pages workflow has never run.
- Complete remote CLI coverage (SM-API-003, ADR-0040 amendment): commands for 239 of the 248 API operations (was 132).
  New groups `kb`, `memory`, `message`, `dream`, `approval`, `attachment` (upload, download), `oidc` (providers, group
  mappings), `identity`, `session`, `mfa`, `password` and `watch` (the change feed, JSON Lines with `-o json`); new
  commands for task blockers, dependencies, escalation, decisions and the queue policy, run input, usage, recordings and
  transcripts (download to a file, delete with `--yes`), human-action creation, assignment, comments, types and policies,
  a space's accounts and MCP servers, prompt diff, fork, rollback and draft discard, skill creation from a directory,
  event template preview, subscription quarantine (reprocess, discard), user reset tokens, link invitations and
  identities, and the outbox, restore, break-glass and root-token notices of `system`. One-time secrets of the new
  commands are shown only on request (`--secret-file` or `--show-secret`); downloads go only to `--out` (new `0600`
  file, `--force` to replace, never a terminal). The nine operations left out are browser sign-in flows, listed with
  their reasons in the CLI guide and reference; `TestEveryOperationHasACommand` fails when a new operation has neither a
  command nor a recorded exclusion.
- Core NATS event subscriptions (SM-EVT-011, ADR-0042): `delivery: core` on a subscription (API, subscribe dialog, CLI
  `--delivery`, Terraform `delivery`) subscribes with plain NATS on the Pulse connection, for sources that publish
  without JetStream. Same filters, schema, quarantine and inbox items; deduplicated by `Nats-Msg-Id` or, without one, a
  content hash. Clearly labelled **non-durable** (API schema, a badge and explanation in the UI, the events guide): no
  replay, no redelivery, no cursor, and messages are lost while disconnected. Replay and start-now are refused; a missing
  `subscribe:<subject>` grant is reported on the subscription. Migration 0028.
- Ingestion metrics on the management listener's `/metrics` (SM-EVT-013, SM-OBS-002): `spaceman_ingest_deliveries_total`
  (delivery mode, origin, result: created, duplicate, filtered, quarantined, error, rate_limited),
  `spaceman_ingest_processing_duration_seconds`, `spaceman_ingest_consumer_pending` and `_ack_pending` (JetStream
  consumer lag), `spaceman_ingest_core_dropped_total`, `spaceman_ingest_subscriptions` and `spaceman_ingest_connections`
  by state, `spaceman_ingest_quarantine_open` and `spaceman_ingest_replays_total`. Labels are fixed enums only. New
  operators' page **Observability** with the full metric catalog and suggested alerts.
- Scripted end-to-end demonstration (SM-VER-003): `make demo` (`scripts/demo.sh`, driver `test/demo` behind the
  `demo` build tag, browser steps `web/e2e/demo.spec.ts`) runs the thirty steps of the demonstration in order against a
  real central with the embedded UI, two real agents with their own herdr-core cores, devpulse and devmcp, through the
  browser, the API and the CLI, and writes one evidence line per step (outside the repository) plus a summary table. Stub
  harness by default; `SPACEMAN_DEMO_REAL=1` with `SPACEMAN_DEMO_CLAUDE_TOKEN` makes the Claude Code worker a real,
  budget-bounded run. Guide: `docs/DEMO.md`, site page Development → End-to-end demonstration.
- Stub harness (development only): it now finds the SpaceMan MCP server when it stands in for Codex (`-c mcp_servers.…`
  overrides), and understands `/await-human [n]`, `/kb-delay <seconds>` and `/dream`; KB answers cite the working
  tree's revision.
- Real-dependency suites (SM-VER-002), opt-in behind the `real` build tag and a variable each, each removing only what
  it created: `make test-real-porch` (SpaceMan signs in through a real go-porch built from the sibling checkout:
  `porch.groups` mapping, group JIT, replay refusal, step-up), `make test-real-pulse` (real pulsed, nats-server and the
  go-pulse-github service with its own fixtures: fan-out to two spaces, dedup, replay, quarantine, loop guard, outbound
  publication), `make test-real-s3` (a throwaway MinIO container pinned by digest: backups, list, verify, tamper
  detection, offline restore), `make test-real-systemd` (`scripts/systemd-smoke.sh`: the linux release archive under
  systemd in a Debian 13 container, both units), and `make e2e-browsers` (the browser journey in Firefox and WebKit).
  Results from 2026-11-03 are in `docs/TRACEABILITY.md` and `docs/TEST_STRATEGY.md`. Codex, AWS S3 and a physical Linux
  host remain unverified (`docs/LIMITATIONS.md`).
- Remote command line (SM-API-003, ADR-0040): `spaceman` is now also a client for a running central's API
  (`--server`/`SPACEMAN_SERVER`, an API token from `--token-file`, `SPACEMAN_TOKEN_FILE` or `SPACEMAN_TOKEN`,
  `-o table|json|yaml`). Commands for nodes, spaces (including `space relocate precheck|start|status|retry|cancel|release`
  and the unavailable-source flow with an explicit acknowledgement), runs, inbox, tasks, human actions, schedules,
  limits, accounts, prompts, skills, harness profiles, roles and role templates, event connections, templates and
  subscriptions (with replays), MCP servers and grants, approval policies, cross-space peers, requests and settings,
  users, API tokens, audit and backups (`system backup`). Updates send `If-Match` with the version read (or
  `--if-match`), creates send an `Idempotency-Key`, `--all` follows cursors, problems are printed with their code,
  fields and request ID, and exit codes are documented (0 ok, 1 usage, 2 API error, 3 conflict, 4 not found, 5 auth).
  Generated reference in `site/reference/cli/` (`make cli-docs`, drift-checked), guide in `site/operators/cli.md`.
- API: read operations for objects that only had a list: `GET /event-connections/{id}`, `/harness-profiles/{id}`,
  `/role-templates/{id}` (ID or slug), `/spaces/{id}/roles/{name}`, `/approval-policies/{id}` and
  `/spaces/{id}/xspace/peers/{peer_id}`. The API reference now also describes the attachment-content and transcript
  downloads.
- Space relocation (SM-INV-003, SM-SPACE-005…008, ADR-0037): an operator moves a stopped space to another node from the
  space page (**Relocate**), the API (`/spaces/{id}/relocation`, with precheck, retry, cancel and release) or Terraform.
  The source syncs role memory and uploads, and its repositories are checked; unpushed, changed, untracked and stashed
  work is refused unless explicitly exported through central. The destination is prepared and verified, then the
  assignment and the execution lease move in one step with a new generation that fences the source; the space stays
  paused and the source folder is retained (or deleted). An unavailable source can be replaced from central's copies with
  an audited acknowledgement of possible loss. Runs on the destination start fresh native sessions (project continuity
  only). Node protocol minor 3; migration 0026.
- Terraform: a change of `spaceman_space.node_id` now relocates the space in place (`relocation_dirty_state`,
  `relocation_stop_runs`, `relocation_recovery`, `relocation_retain_days`, `relocation_timeout`) instead of being refused.
- Terraform provider phase 2 (SM-API-004, SM-HUI-008, ADR-0041): `spaceman_space_limits` (owns only the configured
  overrides; removing one clears it, destroy clears the owned ones), `spaceman_space_queue_policy` (top-level task
  limit), `spaceman_schedule`, `spaceman_space_xspace_settings`, `spaceman_xspace_peer` (one side of a cross-space grant,
  owned whole), `spaceman_human_action_policy` (installation defaults and space overrides), `spaceman_user` (disabled on
  destroy), `spaceman_user_grants` (the whole manual grant set) and `spaceman_user_identity`; data sources
  `spaceman_space_limits` (effective values and sources) and `spaceman_user`. Creating a peer configuration or a
  human-action policy that already exists fails instead of overwriting it. Passwords, reset tokens, link invitations and
  MFA enrollment are never managed.

### Security
- Retention, space export and SSO-only sign-in are security-relevant changes (ADR-0045): shortening a retention period
  (admins, `retention:write`) deletes data at the next pass; exports are plaintext and admin-only; SSO-only is guarded
  against an administrator lockout.
- Security review (M4-08, `docs/SECURITY_REVIEW.md`, ADR-0039). The fixes:
  - **Login and MFA throttles hold under parallel attempts.** Attempts on one account or second factor are serialized,
    so a burst can no longer try many TOTP codes in one throttle window.
  - **The node daemon no longer runs code from repositories agents can write.** Writer worktrees are prepared with
    hooks and fsmonitor disabled. Git refuses to run in a repository whose own configuration defines a program, such as
    a filter, merge or diff driver, SSH or proxy command, credential helper, include or URL rewrite. This covers memory
    checkouts, KB and writer worktrees, and relocation.
  - **Relocation keeps everything inside the destination's space folder.** Worktree paths are validated centrally and
    on the destination and may not pass through a symlink. Chained symlinks in the loose-file archive and a symlink in
    place of `instances/` are refused.
  - **Purging a space now forgets its grants immediately.** The authorization engine used to keep them in memory until
    its next reload.
  - **Concurrent requests with one `Idempotency-Key` create the resource once.**
  - **Agent tools:** only a recipient may reply to a message, and so resolve it.
  - **API:** deleting a transcript needs re-authentication with MFA, like deleting a recording. Recording a queue
    decision (`GET …/queue/next?record=true`) needs `queue:write`.
  - **Event templates:** instructions may only use the template's variables (`vars.*` placeholders) and never contain event text.
  - **Documentation:** the threat model and the Security page now state every SM-SEC-001 boundary, and
    `make traceability` checks that they keep doing so.
- Cross-space requests (SM-XSPACE-001…003, ADR-0038): a space's control can ask another space a question, delegate
  work to it or ask one of its knowledge bases, only as far as both spaces allow. Each space sets, per peer, what it
  accepts (discovery, questions, delegation, knowledge per KB, what its replies disclose, quotas) and what its own control
  may send; everything is off by default. Questions and delegation land in the destination's inbox for its control,
  which accepts (optionally creating its own task), declines or replies; knowledge requests go to a support session of
  the destination's KB. Replies are reduced to the destination's disclosure level before they are stored. Requests carry
  correlation, deadlines, cancellation, depth and the spaces their chain visited (loops and over-deep chains are
  refused) and are bounded per pair and per source. Only control runs have the eight `spaceman_xspace_*` tools. New
  **Cross-space** section per space (requests and access per peer) and a global **Cross-space** page; `xspace:read` /
  `xspace:write` permissions; events `xspace.request.created` and `xspace.request.state_changed` (metadata only).
- Revocation reaches open streams at once (SM-AUTH-007, ADR-0033): signing out, revoking a session or API token,
  rotating the root token, disabling a user, resetting a password or changing grants ends affected live terminals and
  change-feed streams as soon as the change commits. A removed space grant hides that space's changes immediately and
  ends its terminals with "Access lost". Expiry, idle timeout and changes made while central was stopped are caught by
  a periodic re-check (`auth.stream_revalidate`, default 30 s), which now also re-checks node connections' credentials.
  The web UI returns to sign-in when its session is gone and reconnects when it was only rotated.

### Changed
- `POST /api/v1/auth/logout` returns 200 with `{provider_logout_url}` instead of 204.
- Deleting central's copy of a recording (`DELETE /spaces/{id}/runs/{run}/recording`) needs the run to have ended
  (409 otherwise) and is now audited (`recording.deleted`) and recorded in the change feed.
- Backup verification compares the audit chain's head sequence and hash with the manifest, not the event count, so
  backups taken after audit retention verify.
- `auth.stream_revalidate` accepts at most 60 s (was 5 min).
- Launches can now be refused with `rate_limited`: a space runs at most `limits.max_concurrent_runs` worker and diagnostic
  runs (default 8), and the node's reported `capacity` is enforced. Control, KB support and dreamer runs have their own pools.
- KB support sessions can no longer ask knowledge bases (support depth 1 by default), so support never starts more support.
- Event deliveries record their origin (live, redelivery, replay, reprocess) and attempt; replays are recorded in a replay
  history and items they create are marked.

### Fixed
- Relocation's flush could report success after its context was cancelled.
- A space's lease guard no longer outlives its runs (SM-ARCH-004, ADR-0043). The node agent kept one
  `spaceman-agent lease-guard` process per space that had ever run, reading the lease file once a second while the space
  sat idle. The guard now ends with the space's last live run, and the next launch starts a new one before its run.
  Enforcement for live runs is unchanged.
- The Architecture page no longer says recordings, attachments and transcripts can be kept in S3. They are stored on
  central's local disk; only backups have an S3 target.
- Central no longer refuses to start (or to run `spaceman backup`) when the command-line client's (`SPACEMAN_SERVER`,
  `SPACEMAN_TOKEN_FILE`, `SPACEMAN_OUTPUT`, `SPACEMAN_SPACE`, `SPACEMAN_ALLOW_INSECURE_HTTP`), enrollment's
  (`SPACEMAN_ENROLL_TOKEN`) or the Terraform provider's (`SPACEMAN_ENDPOINT`) variables are set; they were rejected as
  unknown configuration overrides. `SPACEMAN_ALLOW_NETWORK_FS=1` (development mode only) now takes effect for the same reason.
- Documentation brought in line with the code: harness accounts exist (try-locally), inbox item sources, the
  concurrent-runs and storage-limit names, what the dev stack starts, backups without `git` leave role memory out
  instead of failing, what `/readyz` checks, backup and restore commands run as the service user with the systemd
  configuration path, root-token recovery with `spaceman admin root-token rotate`, lease-guard evidence (macOS only),
  and the Launch run and Add dream form fields. Accepted-but-unused settings (`auth.local_login_disabled`,
  `nodes.command_timeout`, the agent's `management_listen` and `harness.git_binary`) and the unimplemented S3 artifact
  store are stated in the configuration reference and the known limitations.
- Stale texts: the `spaceman_human_ask` tool no longer calls approvals "advisory for now", the root-token output names
  the Account page, and the corrupt-database error points at the backup guide.
- Documentation: the Porch setup now says to add `groups` to the application's allowed scopes. Without it Porch drops
  the scope and SpaceMan sees no groups (found by the real Porch suite).
- Recordings on a full disk: the run continues as before. Central's copy now ends with a `trunc` record (`disk`) and
  the run's close record instead of stopping silently. A quota truncation also reaches central's copy, and a recording
  resumed after a local loss continues above central's sequence numbers.
- A stopped node agent ends its recorders. In-process restarts used to leave two recorders on one run.
- A storage-busy API error (503 `unavailable`) now carries `Retry-After`.
- `make test-pulse` ran a directory that did not exist. It now runs the Pulse/NATS integration tests. New
  `make test-fault` suite (`test/fault`).
- Two tests that failed under heavy machine load (`TestRunKickAndRetryTimer`, `TestLoginThrottlingAndEnumeration`) now
  wait for the right condition and check that the dummy hash runs, without weakening what they assert.
- Live updates: a browser whose change-feed position is ahead of the server (after a restore from backup) now gets a gap
  and reloads instead of silently skipping changes.
- A space's goals and standing instructions now reach every run's system prompt (the launch dialog already said so).
- Accessibility (WCAG 2.1 AA): contrast of dimmed text, accent colors and badges in both themes; named close buttons,
  account menu, replay slider and task-list checkboxes; space sections are navigation links; the docs site's search
  button, links and code colors.

### Added
- Limits and budgets (SM-LIMIT-001/002, ADR-0036): one limits model with installation defaults (`limits:`), per-space
  overrides and a single effective read with sources (API and the space's **Limits** page). Concurrency, tool calls per
  run, event ingestion per subscription, KB support sessions, pending human actions, storage, task deadlines and
  usage-based token and cost budgets. Lowering a limit never stops running work unless the space chooses `on_lower: stop`.
  Budgets warn and stop new runs; they are not a hard currency limit, because usage is reported late.
- Schedules (SM-LIMIT-003): inbox items or tasks at cron or interval occurrences in an IANA time zone, with skip, run-once
  or bounded catch-up for missed runs and per-occurrence deduplication, driven by the single deadline timer (the space's
  **Schedules** page and API).
- Explicit replay of a subscription with a reason (`POST …/subscriptions/{id}/replay`), its history, and an option to
  create fresh items (SM-EVT-015).
- `spaceman` central: SQLite storage with migrations, keyring, hash-chained audit log, metrics and health endpoints, and the
  administrative HTTP API (OpenAPI 3.1, RFC 9457 problems, `If-Match`, idempotency keys, cursor pagination, live change feed).
- Access control: root-token bootstrap, Argon2id passwords, mandatory TOTP for privileged accounts, recovery codes,
  step-up re-authentication, password reset tokens, break-glass recovery with an acknowledgement alert, sessions with CSRF
  protection, viewer/operator/admin roles per space or globally (Casbin), and scoped API tokens.
- Nodes: one-time enrollment, node credentials, an outbound WebSocket protocol (`spaceman.node/v1`) with capability
  inventory, execution leases with generation fencing, disconnect enforcement and a lease-guard terminal for dead daemons.
- `spaceman-agent`: herdr-core runner over the framed protocol, idempotent launch and adoption, restart reconciliation,
  Claude Code and Codex adapters with isolated configuration directories, a launcher shim that keeps secrets out of
  herdr-core state, run credentials and a minimal MCP bridge.
- Spaces pinned to a node with goals, standing instructions, pause modes (hold, interrupt, emergency) and archive.
- Terminal recording into zstd segments, shipped to central, with a live watch-only stream, replay and download.
- Web UI (Mantine, Night Owl and Light Owl themes): setup, sign-in, overview, spaces, runs with live and replayed
  terminals, nodes, users, API tokens, audit log and account pages.
- Attachments: files uploaded to a space with sniffed types, size and quota limits, safe serving and garbage collection.
- Inbox per space: operator items in Markdown or JSON with attachments, urgency, statuses (in progress, deferred, rejected,
  done), deduplication by source key, and a TipTap editor that accepts pasted, dropped or attached images and files.
- Pulse events: connections with encrypted credentials, a catalog of versioned event templates (built-in GitHub issue and
  pull request templates), space subscriptions with one durable consumer each, explicit cursors (start now, replay),
  delivery history, quarantine with reprocessing, and template testing with sample events.
- Execution queue per space: one explicit order (priority on arrival, operators after), incident policy, dependencies with
  cycle detection, explicit blockers, exclusive resources, an active-task limit, selection with recorded skip reasons, and
  drag or keyboard reordering. Inbox items can become tasks.
- Human actions: questions, approvals (advisory for now), to-dos and messages for people, separate from the inbox and the
  queue, with type-specific responses, claiming, comments, withdrawal, expiry and follow-ups. An action can block its
  task until someone responds. A "Needs you" page lists pending actions across the spaces you can read.
- Accounts: Claude subscription tokens, Anthropic and OpenAI API keys stored sealed and never shown again, allowed per
  space with a default per harness. Launches pick the account deterministically and refuse clearly when none fits;
  rotation applies to later launches.
- Agent tools: every run's SpaceMan MCP server now serves the tools its kind may use, over the node connection: reading
  and adding inbox items, reading and managing tasks, fetching attachments, and asking people through human actions.
- Messages: durable messages and requests between agents, control and operators, with delivery states SpaceMan tracks.
  Idle agents get a one-line notice in their terminal; content is read through their tools. Human responses reach the
  agent that asked the same way. Each space has a Messages tab.
- Control and workers: control starts and stops workers for eligible tasks through its tools, each writer in its own git
  worktree (never reset or deleted). Control is notified of new inbox items, tasks awaiting review and ended workers,
  and is restarted with its session resumed if it stops unexpectedly, at most three times an hour.
- Roles and prompts: versioned prompts (drafts, publish, extend, fork, diff, rollback), harness profiles, role templates
  and space roles. Launches resolve them in a documented order with a permission-mode ceiling, and each run records its
  configuration in a manifest.
- Usage and transcripts: runs report token usage read from the harness's own records (Claude Code transcripts), with
  the harness's cost estimate and its assumptions; unknown usage is shown as unknown. Ended runs upload their native
  transcript, which can be downloaded or deleted.
- Dreams: a dreamer agent consolidates role memory from new transcript segments on demand or on a schedule, within
  time and evidence budgets; it reports findings, and the evidence it read counts as done only after its memory
  changes are checkpointed. A built-in prompt describes the method.
- Knowledge bases: agents ask a space's KB repositories through their tools; each requester gets its own support
  session (queued at capacity, put to sleep when idle, recovered when it fails); answers cite evidence and say whether
  they rest on accepted knowledge; proposals are accepted on the node after the KB's check, never forced.
- Role memory: each role's notes are Git history on the node, shared by its instances, checkpointed at idle points and
  run ends, merged without overwriting (conflicts are preserved and reported) and preserved centrally by fast-forward
  only. Spaces have a Memory section.
- Enforced approvals: policies make built-in agent tools or gateway tools wait for a person's approval, bound to the
  exact arguments, the requesting run, an expiry and a number of uses; the decision and each execution are recorded
  separately, and the approver's authorization is checked again before execution.
- MCP gateway: administrators register external MCP servers with sealed headers and grant them to space roles. Runs
  see their tools as `<server>__<tool>`, each run with its own upstream session; calls are rechecked, bounded, audited
  and dialed only to addresses the egress policy allows.
- Skills: a central catalog of versioned skills (SKILL.md plus reference files), including a built-in HallPass skill,
  assigned through role templates and space roles and written into each Claude Code run's config folder.
- Custom human-action types: administrators define request and response schemas, outcomes and form hints; spaces enable
  them; people answer through generated forms (or JSON) and agents discover them through their tools.
- Single sign-on: OpenID Connect providers such as Porch, with PKCE (S256), validated ID tokens, sealed write-only
  client secrets and refused private-network providers unless allowed. Group mappings (including Porch's
  `porch.groups`) grant a role in every space or one space, re-applied at every sign-in and only to SSO sessions.
  Pre-provisioned or just-in-time users, identity linking from the Account page, by an administrator or with a link
  invitation, step-up at the provider (or with the SpaceMan TOTP code where allowed), test logins, and a Sign-in
  providers page.
- Publishing SpaceMan's own events to Pulse (off by default, `events.outbound`): run, task, inbox item, human action,
  approval, memory and knowledge-base lifecycle events with versioned, metadata-only payloads, written in the same
  transaction as the change and relayed after commit with stable IDs, retries with backoff, dead-lettering, retention,
  correlation, causation and origin headers. SpaceMan never re-ingests its own events. Publication status (connection,
  backlog, lag, failures) on the Events page for administrators, in the API and as Prometheus metrics.
- Backups and restore: sealed backups (every file encrypted under the KEK, which is never included) of the database,
  role memory (Git bundles), recordings, attachments, transcripts and the effective configuration, with a manifest
  stating what is included and excluded, per-file SHA-256 and a sealed copy of the manifest. Local or S3-compatible
  targets, a schedule with one timer, retention by count and age, verification that opens every file and checks the
  database copy and audit chain, a Backups page, `/api/v1/system/backups` and `spaceman backup create|list|verify|restore`.
  A restore comes up with every space paused and execution authority renewed (lease generations advanced, earlier runs
  fenced, commands cancelled, run credentials revoked), event subscriptions replaying from their oldest stored delivery,
  approvals with uses left revoked and pending ones kept, and a restore notice until the spaces are resumed.
- Human-action follow-up: policies per action type with space overrides (Needs you shows reminded and escalated
  actions; **Policies** on a space's Human actions tab, installation defaults on Action types) for reminders, escalation
  (raise the priority, assign someone; the order never changes), rate limits per agent run and per space, and what
  happens to a response when the requester's run has ended: rerouted at once to a running successor-role run, else to
  control, else shown as undeliverable to people (with a message to operators and **Send to control**), or kept for the
  next run of the same agent instance until a hold ends. Routing is durable across restarts and records the original
  run, the previous target and the reason; responses are never shown to unrelated runs. Expiry, reminders, escalation,
  holds and approval expiry share one timer for the earliest deadline (the once-a-minute expiry job is gone). New
  outbound events `human.action.reminded`, `escalated` and `rerouted`; API under `/api/v1/human-policies`,
  `/api/v1/spaces/{id}/human-policies` and `…/notifications/{id}/route`.
- Packaging (Linux):
  - Reproducible release archives for linux/amd64 and linux/arm64 (`make release-snapshot`). Each holds `spaceman` with
    the UI embedded, `spaceman-agent`, systemd units, example configs and the licence files. They come with SPDX SBOMs
    (when syft is installed) and `SHA256SUMS`.
  - A hardened `spaceman.service`, and a `spaceman-agent.service` whose relaxations for harnesses are explained in
    ADR-0034.
  - A central container image (Debian slim with git), a node agent base image that is labelled and documented as
    **not agent-ready** (no herdr-core, no harnesses), and an example for building an agent runtime image from
    operator-supplied binaries.
  - A central-only Compose file, a container smoke test (`make image-smoke`), and a tag-triggered release workflow
    that only drafts a GitHub release and pushes no images.
  - Installation, containers (with the image matrix) and upgrade pages.
- Terraform provider (now in its own repository, `terraform-provider-spaceman`; phase 1, not published): 20 resources for spaces, space roles and
  account bindings, accounts, harness profiles, role templates, prompts, skills, MCP servers and grants, event
  connections, templates and subscriptions, human-action types and their space enablement, approval policies, knowledge
  bases, dream configurations, OIDC providers and group mappings, plus node, space and event-template data sources.
  Credentials are write-only arguments with a version to rotate them; updates send `If-Match` with the version from
  private state; catalog changes publish exactly one immutable version; UI edits show as drift only for configured fields;
  a `node_id` change is refused until relocation exists. Acceptance tests run against a throwaway local central
  (`make acc` in the provider repository).
- Documentation site (VitePress with Mermaid), real screenshots captured by `make screenshots`, a local development stack
  (`scripts/dev-stack.sh`) and a browser end-to-end journey (`make e2e`).
- Product contract (`docs/GOAL.md`), architectural decisions, execution plan, requirement traceability matrix and verified dependency
  contracts for herdr-core, Pulse, go-pulse-github, Porch, Hallpass, Claude Code and Codex.

[Unreleased]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.35...HEAD
[0.1.35]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.34...v0.1.35
[0.1.34]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.33...v0.1.34
[0.1.33]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.32...v0.1.33
[0.1.32]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.31...v0.1.32
[0.1.31]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.30...v0.1.31
[0.1.30]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.29...v0.1.30
[0.1.29]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.28...v0.1.29
[0.1.28]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.27...v0.1.28
[0.1.27]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.26...v0.1.27
[0.1.26]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.25...v0.1.26
[0.1.25]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.24...v0.1.25
[0.1.24]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.23...v0.1.24
[0.1.23]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.22...v0.1.23
[0.1.22]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.21...v0.1.22
[0.1.21]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.20...v0.1.21
[0.1.20]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.19...v0.1.20
[0.1.19]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.18...v0.1.19
[0.1.18]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.17...v0.1.18
[0.1.17]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.16...v0.1.17
[0.1.16]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.15...v0.1.16
[0.1.15]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.14...v0.1.15
[0.1.14]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.13...v0.1.14
[0.1.13]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.10...v0.1.13
[0.1.10]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.9...v0.1.10
[0.1.9]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.7...v0.1.9
[0.1.7]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.6...v0.1.7
[0.1.6]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.5...v0.1.6
[0.1.5]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.4...v0.1.5
[0.1.4]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.3...v0.1.4
[0.1.3]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/aurimasniekis/go-spaceman/compare/v0.1.0-rc.9...v0.1.0
[0.1.0-rc.9]: https://github.com/aurimasniekis/go-spaceman/releases/tag/v0.1.0-rc.9
[0.1.0-rc.8]: https://github.com/aurimasniekis/go-spaceman/releases/tag/v0.1.0-rc.8
[0.1.0-rc.7]: https://github.com/aurimasniekis/go-spaceman/releases/tag/v0.1.0-rc.7
[0.1.0-rc.6]: https://github.com/aurimasniekis/go-spaceman/releases/tag/v0.1.0-rc.6
[0.1.0-rc.5]: https://github.com/aurimasniekis/go-spaceman/releases/tag/v0.1.0-rc.5
[0.1.0-rc.4]: https://github.com/aurimasniekis/go-spaceman/releases/tag/v0.1.0-rc.4
[0.1.0-rc.3]: https://github.com/aurimasniekis/go-spaceman/releases/tag/v0.1.0-rc.3
[0.1.0-rc.2]: https://github.com/aurimasniekis/go-spaceman/releases/tag/v0.1.0-rc.2
