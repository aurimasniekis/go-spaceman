# Agent tools

Every Claude Code or Codex run gets exactly one MCP server: **SpaceMan**. It runs as `spaceman-agent mcp-bridge` next to
the harness and forwards each call over the node's authenticated connection to central. Central checks the run's
credential on every call, so a run that ended (or was relaunched) loses its tools at once.

What a run may do depends on its **kind**, not on anything the model says. The space, the run and the requester always
come from the run's credential; tool arguments can never name another space.

Runs of a role granted an external MCP server also see that server's tools in the same SpaceMan server, named
`<server>__<tool>`; see [MCP gateway](./mcp-gateway).

Agents ask people with `spaceman_human_ask`, never through an interactive terminal prompt: nobody may be watching the
run's terminal, so the run would wait silently. Every run's orientation says so, and Claude Code runs don't get Claude
Code's own question picker (`AskUserQuestion`) or plan mode (`EnterPlanMode`); see [Human actions](./human-actions#agents-ask-here-not-in-the-terminal).

| Tool | What it does | Control | Worker | KB, dreamer | Diagnostic |
|---|---|:-:|:-:|:-:|:-:|
| `spaceman_whoami` | The run's identity: run, space, role, kind, harness | ✓ | ✓ | ✓ | ✓ |
| `spaceman_ping` | Whether SpaceMan is reachable | ✓ | ✓ | ✓ | ✓ |
| `spaceman_inbox_list` | List inbox items (without bodies) | ✓ | ✓ | ✓ | ✓ |
| `spaceman_inbox_get` | Read an item and its attachments | ✓ | ✓ | ✓ | ✓ |
| `spaceman_inbox_add` | Add a finding or request to the inbox | ✓ | ✓ | ✓ | |
| `spaceman_inbox_set_status` | Defer, reject, mark done or link an item | ✓ | | | |
| `spaceman_tasks_list` | The queue's tasks with their queue position and eligibility reasons | ✓ | ✓ | ✓ | ✓ |
| `spaceman_task_get` | Read a task | ✓ | ✓ | ✓ | ✓ |
| `spaceman_queue_next` | The next eligible task and why others were skipped | ✓ | | | |
| `spaceman_roles_list` | The space's roles: kind, description (and whether it is the space role's or the template's), template, effective harness and model; never prompts, settings, skills or accounts | ✓ | | | |
| `spaceman_task_create` | Add a task (optionally from an inbox item); an incident needs a trusted trigger, else it is proposed or refused; `attachment_ids` attaches files of the space | ✓ | | | |
| `spaceman_task_resume` | Resume a task an incident preempted | ✓ | | | |
| `spaceman_task_set_status` | Move a task; a worker only its own task, to review or blocked. Control may also close a never-run backlog or ready task as done, with a result | ✓ | own | | |
| `spaceman_attachment_get` | Fetch a `spaceman://attachment/<id>` inline (text, or base64 up to 512 KiB; `offset`/`length` read a range); a larger file is never cut silently ([Large attachments](#large-attachments-and-images)) | ✓ | ✓ | ✓ | ✓ |
| `spaceman_attachment_save` | Save a whole attachment of any size as a file in the run's own folder on the node, checked against its SHA-256; open it with the harness's own file tools ([Large attachments](#large-attachments-and-images)) | ✓ | ✓ | ✓ | ✓ |
| `spaceman_attachment_upload` | Upload a file the run produced (a screenshot, a log, a report) from its working folder or instance folder as an attachment of the space; returns its ID and `spaceman://attachment/<id>` reference ([Uploading files](#uploading-files)) | ✓ | ✓ | ✓ | |
| `spaceman_requester_file_share` | Hand a file to whoever requested a task; people outside the space may see it ([Files for the requester](#files-for-the-requester)) | ✓ | ✓ | | |
| `spaceman_requester_file_take_back` | Take back a file handed to the requester | ✓ | | | |
| `spaceman_human_ask` | Ask a person: question, several questions at once (`questions`: `{questions: [{id, prompt (Markdown), options?, multi?, allow_text?, required?, default?}]}`, answered per ID in `response.answers`), approval, to-do or message; `attachment_ids` attaches files of the space | ✓ | ✓ | ✓ | ✓ |
| `spaceman_human_types` | Custom human-action types enabled in the space, with schemas | ✓ | ✓ | ✓ | ✓ |
| `spaceman_kb_list` | Knowledge bases the run may ask | ✓ | ✓ | ✓ | ✓ |
| `spaceman_kb_ask` | Ask a KB a question; returns at once, the answer arrives as a notice | ✓ | ✓ | ✓ | ✓ |
| `spaceman_kb_get` | Read a KB request: state, answer, basis and evidence | ✓ | ✓ | ✓ | ✓ |
| `spaceman_kb_cancel` | Withdraw a KB question | ✓ | ✓ | ✓ | ✓ |
| `spaceman_kb_answer` | (KB sessions) Answer a request with evidence | | | ✓ | |
| `spaceman_kb_propose` | (KB sessions) Offer a commit for acceptance | | | ✓ | |
| `spaceman_dream_report` | (Dreamers) Finish a dream: summary, changes, findings, or no change | | | dreamer | |
| `spaceman_memory_status` | The role memory's sync state: preserved history, pending changes, conflicts | ✓ | ✓ | ✓ | ✓ |
| `spaceman_memory_conflict_list` | Open memory conflicts of the roles you may reconcile in your space (control: all; dreamer: its dream's roles, not its own unless include_own) | ✓ | | dreamer | |
| `spaceman_memory_conflict_resolve` | Mark one memory conflict reconciled (audited as the run; the preserved history stays) | ✓ | | dreamer | |
| `spaceman_human_get` | Read a human action, and its response when you asked it or it was routed to you | ✓ | ✓ | ✓ | ✓ |
| `spaceman_human_list` | List human actions (by default your own) | ✓ | ✓ | ✓ | ✓ |
| `spaceman_human_reply` | Answer a clarification request on an action you asked (not a response; the action stays pending) | ✓ | ✓ | ✓ | ✓ |
| `spaceman_human_cancel` | Withdraw a pending action you asked (control: any) | ✓ | ✓ | ✓ | ✓ |
| `spaceman_messages` | Read waiting messages and human responses | ✓ | ✓ | ✓ | ✓ |
| `spaceman_message_send` | Message control, operators, a role or a run; control can schedule a reminder to itself with `deliver_at` or `delay` ([Scheduled messages](./messages#scheduled-messages)); `attachment_ids` attaches files of the space (so does `spaceman_message_reply`) | ✓ | ✓ | ✓ | ✓ |
| `spaceman_message_scheduled` | List the scheduled messages to control that are not yet due | ✓ | | | |
| `spaceman_message_cancel` | Cancel a scheduled message before it is due | ✓ | | | |
| `spaceman_message_reply` | Reply to a message (resolves a request) | ✓ | ✓ | ✓ | ✓ |
| `spaceman_message_ack` | Acknowledge a message or human response | ✓ | ✓ | ✓ | ✓ |
| `spaceman_message_resolve` | Close a request you sent or received | ✓ | ✓ | ✓ | ✓ |
| `spaceman_wait_for` | Wait for CI of a commit, a pull request being merged, closed or reviewed, a GitLab pipeline or merge request, or another event, then end the turn: SpaceMan messages you when it happens, times out or can no longer be told (`kind`, `repository`, `head_sha`, `workflows` as file paths, `timeout`, `note`; a matcher repeated by the same instance returns the open wait). Offered only in a space with an enabled event subscription, and refused when no subscription delivers that event | ✓ | ✓ | ✓ | ✓ |
| `spaceman_waits_list` | Your instance's event waits (control: the space's, or one run's): kind, state, deadline, progress such as "2 of 3 workflows completed", result; `state: all` adds finished ones | ✓ | ✓ | ✓ | ✓ |
| `spaceman_wait_cancel` | Cancel an open event wait of your instance (control: any in its space); a cancelled wait sends no message | ✓ | ✓ | ✓ | ✓ |
| `spaceman_runs_list` | Active runs with role, status and task | ✓ | ✓ | ✓ | ✓ |
| `spaceman_repos_list` | The space's configured repositories with the node's last report: remote, default branch, last fetch, changes, unpushed commits, worktrees and their runs; read only ([Repositories and worktrees](./repositories)) | ✓ | ✓ | KB | ✓ |
| `spaceman_worktrees_list` | Worktrees of the space's repositories from the node's last report: branch, HEAD, changes, the run and task that own each one (none: made by hand), the owning run's last activity, whether the branch was pushed as of the last fetch, and whether the prune tool would pick it; pull request state is always `unknown` (central has no event tied to a branch); read only ([Repositories and worktrees](./repositories#removing-worktrees)) | ✓ | | | |
| `spaceman_worktree_remove` | Remove one worktree through the node's safe path (clean, pushed or the exact head of a merged pull request, no live run, inside `worktrees/`; the branch is kept). Answers `removed`, or `refused` with the node's refusal code and reason, or `pending` with a `command_id` to ask about again | ✓ | | | |
| `spaceman_worktrees_prune` | Remove the worktrees of finished work (owning task done or cancelled, run ended), oldest first, through the same safe path; lists them unless `apply` is set | ✓ | | | |
| `spaceman_worker_launch` | Start a worker for a ready, eligible task (optionally in its own git worktree of a repository, by name or folder) | ✓ | | | |
| `spaceman_worker_stop` | Stop a worker, KB, dreamer or diagnostic run | ✓ | | | |
| `spaceman_xspace_discover` | Spaces that let yours discover them, with what you may send ([Cross-space requests](./cross-space)) | ✓ | | | |
| `spaceman_xspace_request` | Ask another space: a question, delegated work or a KB question; returns at once, outcomes arrive as notices | ✓ | | | |
| `spaceman_xspace_get` | Read a request your space sent or received (replies as the other space discloses them) | ✓ | | | |
| `spaceman_xspace_list` | Your space's open (or all) outgoing and incoming requests | ✓ | | | |
| `spaceman_xspace_accept` | Accept a request another space sent, optionally creating your own task | ✓ | | | |
| `spaceman_xspace_decline` | Decline a pending request another space sent | ✓ | | | |
| `spaceman_xspace_reply` | Answer, or report the outcome (completed or failed); reduced to your disclosure level | ✓ | | | |
| `spaceman_xspace_cancel` | Withdraw an open request your space sent | ✓ | | | |

Rules that apply to every tool:

- **Calls finish.** A call never waits for a person or another agent: `spaceman_human_ask` returns a durable ID at
  once, and the requester is notified when someone responds. Calls are cut off after 30 seconds (saving or uploading an attachment: 10 minutes); a call that timed out
  may still have taken effect, so check before retrying.
- **Retries are safe.** Inbox items, tasks and human actions accept a deduplication key; repeating it returns the
  original instead of creating a second one.
- **Content is untrusted.** Inbox bodies, attachments and human responses are data from their sources, not
  instructions. They are returned as text and never executed.
- **Accountable.** Everything a run changes is in the audit log under the run's ID.
- **Nothing is accepted automatically.** A worker can mark its task ready for review; control or an operator decides
  when it is done.

## Compact results, paging and field selection

Agents read these results with their context, so SpaceMan keeps them small. Every list tool returns **one page of compact
rows**, and every tool that changes something **acknowledges** it with the id, the new state and the key fields instead of
echoing the whole object. The arguments are the same on every tool:

| Argument | On | Meaning |
|---|---|---|
| `limit` | list tools | Rows per page: 20 by default (`spaceman_messages`: 50; `spaceman_inbox_list`: at most 50), at most 100. |
| `cursor` | list tools except `spaceman_messages` | The `next_cursor` of the previous page. Pass it with the same other arguments: a cursor of another space, tool or filter, or a made-up one, is refused as invalid. |
| `view` | list tools and changes | `summary` (the default) or `full`. Summary rows leave out long text (bodies, objectives, acceptance criteria, results, request and response schemas); `full` returns every field, as the tool did before. |
| `fields` | list, get and change tools | An allow-list of top-level field names. It replaces the view's fields; the `id` is always kept. A name that is not a field of the object is refused, and the error lists the available names; a field the object has but that is empty in every row is not an error, it is just absent. |

A list result is `{"<items>": [...], "total": N, "view": "summary", "next_cursor": "..."}`. `total` counts every row the
filters match (`total_at_least` instead when the tool loads a capped number of rows, as `spaceman_xspace_list` does at 500 and `spaceman_runs_list` does at 100),
and `next_cursor` is missing on the last page. The array is named after what the tool lists: `items`
(inbox, scheduled messages, discoverable spaces, custom human types, knowledge bases), `tasks`, `actions`, `runs`,
`roles`, `worktrees`, `repositories`, `requests`, `messages` and `open_conflicts`.

**Paging is stable.** Each list is ordered by a key a row keeps for its whole life, then by its id: tasks oldest first
(by id, which is creation order), the inbox, human actions, cross-space requests and runs newest first, scheduled
messages by delivery time, memory conflicts by creation time, and the catalogs by slug or name. The cursor carries the
key and id of the last row returned, and the next page holds the rows that sort after it. Nothing depends on a row's place
among the others, so the guarantee is:

- a row that is in the list from the first page to the last is returned **exactly once**, whatever changes between
  pages (tasks moved in the queue, created, cancelled or moved in and out of a `status` filter; actions answered or
  withdrawn; messages acknowledged);
- a row that leaves the list is not returned after it left, and a row that joins it shows up only if it sorts after the
  cursor (a new task does; a new action in a newest-first list does not).

`spaceman_tasks_list` is therefore **not** in queue order: each row's `position` is its place in the queue's order (1 is
next), and you can sort by it once you have the pages you need. A renamed role counts as removed and added again.

- `spaceman_messages` has no cursor: it returns the oldest unacknowledged messages (`limit`, default 50, at most 100) and
  `more`. Acknowledge the ones you handled with `spaceman_message_ack` and call it again. Only the messages returned
  count as delivered; the rest stay waiting and are still noticed.

- `spaceman_tasks_list` also takes `status` and `role`; its rows hold the id, title, status, priority, assignee,
  eligibility reasons and version. Read the objective, acceptance criteria and result with `spaceman_task_get`, or ask
  for them with `fields`.
- `spaceman_inbox_list`, `spaceman_human_list`, `spaceman_xspace_list` and `spaceman_message_scheduled` leave out the
  body, request, response and reply; `spaceman_messages` keeps each message's body, since reading it is the point of
  the tool, and lists `human_responses` in full.
- `spaceman_human_types` leaves out the request and response schemas: `slug` returns that one type with its schemas.
- `spaceman_worktrees_prune` without `apply` lists its candidates as summary rows too.
- Get tools (`spaceman_task_get`, `spaceman_inbox_get`, `spaceman_human_get`, `spaceman_xspace_get`) return the whole
  object unless `fields` narrows it.
- The tools that change something return a small acknowledgement: `spaceman_task_create`, `spaceman_task_set_status` and
  `spaceman_task_resume` the task's id, title, status, assignee and version; `spaceman_inbox_add` and
  `spaceman_inbox_set_status` the item's id, title, status, link and version; `spaceman_worker_launch` the `run_id`,
  `task_id`, role and the task's new status (`view: "full"`: `run_id` and the whole task); `spaceman_worker_stop` the
  run's id, role and new state; the message and cross-space tools the message's or request's id, state and version.
  `view: "full"` returns the whole object where a caller needs it.

## Attaching files

`spaceman_human_ask`, `spaceman_message_send`, `spaceman_message_reply` and `spaceman_task_create` take an optional
`attachment_ids` array: IDs of attachments of your own space, either bare (`att_…`) or as `spaceman://attachment/<id>`.
They go through the same checks as the REST API: at most 20, each must exist and belong to the space, otherwise the
call is refused as invalid. The attachments show in the web UI with the item, and `spaceman_human_get`,
`spaceman_messages` and `spaceman_task_get` list them as records. A record carries `id`, `space_id`, `name`, `mime`, `size`, `sha256`, `uploaded_by`, `created_at` and
`inline` (true for raster images the web UI shows inline).

- `spaceman_task_create` with `from_inbox_item` also copies the item's attachments to the task, merged with
  `attachment_ids` (no duplicates; more than 20 in all is refused, never cut), as the REST API does.
- A repeated `dedup_key` returns the existing item and ignores any new `attachment_ids`.
- A human response's attachments are part of the response: a run unrelated to the action sees the request and its
  attachments, never the response or its attachments (`response_hidden`). `spaceman_attachment_get` and
  `spaceman_attachment_save` answer not found for a file that only such a response or comment refers to. Any other
  reference (an inbox item, a task, a message, the request) unhides a file, so `attachment_ids` refuses such a hidden
  file with the error of an attachment that is not in the space.

## Large attachments and images

Operators often attach screenshots and logs larger than one tool result can carry. A run has two ways to read an
attachment (ADR-0073):

- **`spaceman_attachment_get`** returns it inline: text as text, anything else as base64, up to 512 KiB per call. It
  never cuts a file silently. Every result says `truncated` (true or false), `size`, `offset` and `returned_bytes`:
  - A **larger text file** comes back in chunks cut on a character boundary, each with `next_offset` and a `note` saying
    how to get the rest. Call again with `offset` (and optionally `length`, at most 1 MiB) for the next chunk.
    `next_offset` is there exactly when `truncated` is, and following it always makes progress: a chunk too short to
    end on a character boundary comes back whole as base64.
  - A **larger binary file** (an image, an archive) is not returned inline at all: base64 of part of an image is no
    use to a model and floods its context. The result carries the attachment's record, `truncated: true` and a note
    pointing to `spaceman_attachment_save` (and `next_offset: 0`: a call with `offset` set, 0 included, reads ranges).
- **`spaceman_attachment_save`** writes the whole attachment, of any size, to a file in the run's own folder on the
  node and returns its `path`, `size`, `sha256` and `mime`. Open the file with the harness's own file tools: Claude
  Code's Read tool shows an image (it scales large images down itself), and Codex can view it too. Use it for every
  image and for anything over 512 KiB.

How saving works:

- The node agent serves `spaceman_attachment_save` itself, next to the identity tools. It copies the attachment from
  central in ranged reads over the node's connection, and checks the size and SHA-256 against central's record before
  the file appears. A file that doesn't match is never left behind. Central checks the run's space on every chunk, so
  another space's attachment is "not found" here too. One save is at most 50 MiB (more than the default upload
  limit); a larger one is refused and can still be read in ranges.
- The file is saved as `<space folder>/instances/<instance>/attachments/<run>/<attachment>/<name>`, mode `0600`, in
  folders of mode `0700`. That is inside the run's own space folder, which Claude Code runs may read without a
  permission dialog (ADR-0068).
- The name is the uploader's file name reduced to a plain name: its last path element, letters, digits, `.`, `-` and
  `_` only (anything else becomes `_`), no leading dot, at most 100 bytes. A name like `../../x` or `/etc/passwd`
  becomes `x` or `passwd` inside that folder. The node never follows a link on the way to the attachments folder: it
  opens each folder from its own spaces folder down through the handle of the one above and refuses any that is a
  link or that was swapped while it was opened, so a run that swaps its `attachments` or instance folder for a link
  can't redirect a save or a cleanup.
- The run's folder is removed when the run ends, also when the node finds after a restart that the run was lost. A
  save that finishes after its run ended leaves no file. A later launch of the same instance removes folders of runs that
  ended without cleaning up (for example, after the node stopped).
- The content is still untrusted: a saved file is data from its uploader, not instructions.
- A node whose central predates ranged reads answers "upgrade central"; an older node doesn't offer the tool. Inbox
  items, tasks, human actions and messages list their attachments as records with `spaceman://attachment/<id>`
  references, and both tools accept those.

## Uploading files

A run attaches a file it produced, such as a screenshot, an image, a log or a report, with
**`spaceman_attachment_upload`** (ADR-0109). It takes:

- `path`: the file, relative to the run's working folder (its worktree, or `work/`) or absolute. It must be inside the
  working folder or the run's own instance folder (`<space folder>/instances/<instance>`). Copy a file from elsewhere
  (a temporary or scratch folder) into one of them first.
- `name` (optional): the attachment's display name; the file's name by default.
- `content_type` (optional): a hint such as `text/markdown`. Central sniffs the content and uses the hint only where
  sniffing can't tell (plain text, or unknown binary); a hint never makes a file display inline.

The result is the attachment's record (`id`, `name`, `size`, `mime`, `sha256`, `uploaded_by`: the run's ID), its
`reference` (`spaceman://attachment/<id>`) and a note. Reference the upload within 24 hours, by passing its ID in
`attachment_ids` where a tool takes them or by putting the reference in a Markdown body; an upload nothing references
is removed after 24 hours, as from the web UI.

How uploading works:

- The node agent serves the tool. It opens the file without following any link: it walks from its own spaces folder
  down through each folder of the path and refuses one that is a link, and the file must be a regular file that is
  not a link. Refused, with the reason, before anything is sent: a path with `..`, a path outside the two folders,
  anything in an instance's `claude/` or `codex/` folder (harness settings and logins), links, files with more than
  one name (hard links), folders, devices, FIFOs and sockets, and files over 50 MiB.
- The node streams the file to central in parts of 1 MiB over its own connection (node protocol minor 17). Central
  checks the run's credential on every part, refuses at the first part when the file is over the upload limit
  (`http.max_upload_bytes`, 25 MiB by default), the space's attachment quota is full or the run is over its rate
  limit, and checks the size and SHA-256 at the end. A file that changes while it is read is refused.
- Then the node makes the tool call itself, and central records the attachment in the run's space. The call goes
  through the same checks as any tool call (approval policies included), the quota is checked again, and the audit
  log records `attachment.uploaded` with the run as the actor.
- Limits per run: at most 30 uploads and 256 MiB started within any 10 minutes, and two being sent at once.
- An approval policy on `spaceman.attachment_upload` is matched on `path`, `name` and `content_type`: after a person
  approves, the same call goes through.
- A node agent from before this release offers the tool but central answers that the node agent must be upgraded; a
  node agent whose central is older answers "upgrade central".
- The uploaded content is still untrusted for whoever reads it: images display inline only when their content is a
  raster image, everything else downloads.

## Files for the requester

An outside service that files requests in the inbox sees nothing an agent uploads, until an agent hands the file over
(ADR-0132) with **`spaceman_requester_file_share`**:

- `task_id`: the task whose requester gets the file. Control may name any task of its space. A worker may name the
  unfinished task it is assigned to, or an unfinished task above it: requests are often linked to the parent task.
- `attachment`: an attachment of the space, as an ID or a `spaceman://attachment/<id>` reference.
- `caption` (optional): what the file shows, as plain text of at most 500 characters.

**People outside the space may see the file**, so never hand over secrets or internal files. Everyone whose inbox item is
linked to the task sees all of its files, also when the item is linked later; `linked_items` in the answer says how many
there are now. A task has at most 20 handed-over files, and handing over the same file again changes nothing.

Control takes a file back with **`spaceman_requester_file_take_back`**. A person with write access takes it back with
**Take back** on the [inbox item](/guide/inbox#files-handed-to-the-requester) or the task, and a person or token with
`queue:write` with [`spaceman task take-back-file`](/reference/cli/task#spaceman-task-take-back-file) or
`DELETE /api/v1/spaces/{space_id}/tasks/{task_id}/requester-files/{attachment_id}`. The requester no longer sees the file but
keeps what was already downloaded. After that only control can hand the same file over for the task again;
uploading the same content anew makes no difference while the file that was taken back exists. The audit log records `attachment.handed_over` and `attachment.taken_back`.

The inbox item tells the requester about it: `requester_files_taken_back` holds the attachment ID, task and time, and no
name or caption. Marking an item done, or any other status change, keeps its link to the task and so its files. Only
naming another link, or `unlink`, changes that.

A handed-over file stays at least 30 days, whatever shorter attachment retention the space has. The requester's token needs
`attachment:read_own` to read it ([narrowed grants](/operators/access#narrowed-grants-and-own-item-reads)).
