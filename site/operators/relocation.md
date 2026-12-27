# Relocating a space

A space runs on exactly one node. SpaceMan never moves it on its own: not when the node is slow, offline or gone. An
operator moves a **stopped** space to another node explicitly, from the space page (**Relocate**), the API
(`POST /api/v1/spaces/{id}/relocation`) or Terraform (a change of `node_id`). The move checks that nothing is lost on the
way, prepares the destination, and then switches the space over in one step. The space stays paused on the new node until
you resume it.

## What moves and what does not

| Moves with the space | Stays on the source node |
|---|---|
| Repositories: cloned from their remotes at the source's commit, with local branches, upstreams and worktrees | Native Claude Code and Codex sessions (instance folders): runs on the destination start a **fresh session, project continuity only** |
| Unpushed, changed, untracked and stashed work, **only** when you choose to export it | The source folder itself, retained (default) or deleted as you choose |
| Role memory, as central acknowledged it (the source syncs it first) | Anything outside the space folder and the space's memory |
| Everything central holds: inbox, queue, human actions, messages, approvals, run history, recordings, transcripts | |

Resuming an earlier native session after a move is not possible: the session files live on the source. A launch that asks
to resume such a session starts a new one instead, and the run's manifest says so.

<Shot name="space-relocate" alt="The Relocate dialog: destination node, a node that is not available because it never connected, what to do with unpushed or changed work, whether to stop runs, and how long to keep the source folder" caption="Relocating a space" />

## How a clean relocation runs

```mermaid
stateDiagram-v2
  [*] --> draining: request (space paused)
  draining --> checking: no active runs
  checking --> blocked: refused or not synced
  blocked --> checking: retry (optionally with export)
  checking --> exporting: export chosen
  checking --> preparing_destination: clean
  exporting --> preparing_destination: files stored on central
  preparing_destination --> finalizing: destination verified
  finalizing --> done: assignment and lease moved
  draining --> cancelled
  blocked --> cancelled
  preparing_destination --> cancelled
```

1. **Request.** The space must be paused with no active runs, or tick **Pause the space and stop its runs** (`stop_runs`).
   From now on the space shows the destination as *desired* while the source stays the *effective* node, and launches are
   refused. The source's execution lease is revoked.
2. **Check.** The source flushes and syncs role memory, ships recordings and uploads transcripts, waits until central has
   acknowledged them, and inspects the space folder: every repository and worktree (changed and untracked files, branches
   with commits that are not on their upstream or on any remote, a detached HEAD, stashes, missing remotes) and any file
   outside a repository. A repository or worktree with a checked out submodule can't be inspected and blocks the
   relocation ([Submodules](../guide/repositories#submodules)).
   **Nested repositories.** A Git repository inside a repository or worktree (a clone or `git init` that is not a
   submodule) is not carried: Git records it as a commit pointer at most. The check names each one and it blocks the
   relocation, with either `dirty_state`. SpaceMan runs no Git inside it, so treat all of it as existing only on the
   source. The reason gives a command to move it to a folder of its own in the space folder, where it is checked and
   carried as a repository, only when all of this is certain: it has an ordinary `.git` folder, Git has no linked
   worktree for it, and there is no other repository or worktree anywhere inside it, ignored folders included. In every
   other case don't move the folder: that can cut a worktree off from its repository, and the next check would not notice.
   The reason then names what was found, at most five by name; look for the others first. In the folder and in each
   repository and worktree inside it or linked to it, commit and push the work, or copy it out of the space: commits,
   also those on no branch (give them a branch first), stashes, staged changes, uncommitted files, and ignored files you
   still need. A copy of a worktree's folder does not have its commits, stashes or staged changes. Then remove the
   worktrees with `git worktree remove`, without `--force`. Even without `--force`, this command drops commits on no
   branch and deletes ignored files without asking. Then delete what is left. SpaceMan looks through at most 200000 files and folders of such a
   repository; above that, the reason says so, and deleting folders that can be rebuilt, which hold no repository and no
   work of yours, and checking again may be enough. A worktree that was only renamed without git gets a
   `git worktree repair` command when every other worktree of
   its repository is at its folder. Run the check again afterwards. One that was added with
   `git add` is reported as a submodule.
   **Folders of old worktrees.** When a worktree's folder was deleted without `git worktree remove` and something else is
   there now, such as a clone, Git still lists the worktree. The check names the folder, says what to do, and blocks.
   **Hidden edits.** Changes to files marked `assume-unchanged` or `skip-worktree`, which `git status` does not show, are
   counted as changed files, named, and carried by an export.
   **Sparse checkouts.** An export carries the changed and new files also outside the checkout's patterns. The checkout's
   settings are not carried: the destination has a full checkout.
   **Deleted or moved worktrees.** When a worktree's folder is gone while git's entry still has a detached `HEAD` with
   commits on no branch, tag or remote, the check names the commit and blocks until a branch has it. Changes that are only staged in such an entry block too, with
   a command that brings the folder back.
   **Unreadable folders.** A folder of a repository or worktree that the node agent can't read blocks: what is in it
   would not be carried.
   **Ignored files.** Files that Git ignores are not checked or carried. Git repositories inside ignored folders are
   named one by one as notes, which block nothing, and are not carried either. All of it stays in the source folder and
   is deleted with it. The report and the dialog say so.
   **Confirmation before a delete.** When the source folder is to be **deleted** and holds such repositories, the
   relocation blocks and says which will be deleted; retrying that block is the confirmation. It names up to ten in the
   message and up to fifty per repository with the issues, and gives the number of the rest. It also asks when not all
   ignored folders could be looked through, and when the source's agent is too old to look there. A block for another
   reason confirms nothing, and a repository that appears after the question is asked about again. The retry names the
   version of the block it answers (`version`; the web page sends it, the CLI takes `--version`): an outdated one is refused,
   and a retry without one confirms nothing. With the source folder to be deleted, every retry goes back to the check,
   so the source has to be reachable, and a relocation whose check did not ask about everything stops before it
   finalizes.
   **Older agents.** A node agent before v0.1.33 does not look for nested repositories, and one up to v0.1.33 does not
   look inside ignored folders; the report has a note that says so.
3. **Decision.** Memory or uploads that did not sync block the relocation until you retry. Local-only Git state and loose
   files are **refused** by default (`dirty_state = refuse`): push or clean up and retry, or retry with **Export and
   continue** (`dirty_state = export`). Nothing is ever lost silently.
4. **Export** (only when chosen). The source writes, per repository, a Git bundle of every ref plus snapshot commits of
   uncommitted work and every stash, and an archive of loose files, and uploads them to central. It does not reset,
   commit to a branch, push or delete anything in the source folder.
5. **Prepare.** The destination clones pushed repositories and the space's configured `auto` repositories the source
   never cloned ([Repositories and worktrees](../guide/repositories)), restores exported ones, restores role memory from
   central, and reports what it has. A repository with a SpaceMan SSH key (its own or a shared one; matched to the
   space's configured repository by folder, else by remote URL) is cloned from its configured URL with that key and its
   pinned host keys, as a normal clone is, so the destination needs no Git credentials of its own for it. Central puts
   the key only on the message to the destination (agents of this release or later); it is never stored with the
   command, logged or audited. Other repositories are cloned with the destination's own Git authentication. Keyed
   repositories the source never cloned are cloned by the first repository sync after the move. Central compares every repository's commit and every
   memory head with what it sent. A folder of the same space already on the destination is moved aside, never deleted.
   **Git LFS.** Checkouts, worktrees and restores run with the LFS smudge filter off, so an LFS object the destination
   cannot download never blocks Prepare. When a repository (or one of its worktrees) has `filter=lfs` rules, the
   destination then runs `git lfs pull` (15 minutes at most per checkout) with the same authentication as the clone: the
   repository's SpaceMan SSH key when it has one, else the node's own Git authentication. The pull is pinned to the URL
   the repository was cloned from, so a committed `.lfsconfig` that names another endpoint cannot receive the key or
   the node's credentials; it is ignored and reported. If `git lfs` is missing or the download fails, the relocation
   still completes and the repository's entry in the relocation's *prepared* result carries a warning that names the
   repository and ends with Git LFS's own error; the files stay LFS pointers until you run `git lfs pull` there. The space's relocation card lists these warnings. Git
   errors in a relocation keep their beginning and their end (the cause), within about 4 KB.
6. **Finalize.** In one database transaction the space's node becomes the destination and its execution lease moves there
   with a higher generation. The source can no longer run, report or sync anything for the space: whatever it still has is
   fenced and stopped.
7. **Source folder.** The source moves its folder and the space's memory under `retained/` (default) or deletes them. A
   retained copy is kept for the days you chose, or until you delete it with **Delete the retained source folder**
   (`POST …/relocation/release`). Folders that earlier relocations left are listed below the relocation card, each with its own
   button (`relocation_id`).

   | Source folder | Meaning |
   |---|---|
   | `pending` | The source has not reported yet, for example because it is offline |
   | `retained` | Moved aside to `retained/` on the source, until the retention ends or you delete it |
   | `deleted` | Gone |
   | `unreachable` | The source could not do it, or its agent is before v0.1.34 and refuses: the folder or the retained copy is still there. You can ask again |
   | `kept` | The source left the folder in place: the space came back to that node, the node has no record that shows that the folder is the copy this relocation left, or central was restored from a backup since |

   A space can come back to a node while an earlier relocation's copy still waits there. The end of a retention deletes only
   the copy under `retained/`, never the space's own folder. A folder in place is moved or deleted only when the node's last lease of
   the space is from before the relocation and no other relocation has put anything there. So a space that came back is safe,
   also when it is archived or already moving away again. Asking again after it came back deletes only the copy under
   `retained/`, also when the node's journal was restored from an older snapshot. The audit log says why a folder was kept.

   After a restore of central a release deletes less: see
   [After central was restored from a backup](#after-central-was-restored-from-a-backup).

Use **Run precheck** in the dialog (or `precheck: true`) to see the inspection before deciding. A precheck changes
nothing.

A relocation is resumable. If central restarts, or a node disconnects in the middle, the relocation continues from where
the database says it is once the nodes reconnect; a step that a node was in when its agent restarted runs again there, from
the start. A step that failed (for example a clone the destination's Git
credentials cannot read) leaves the relocation **blocked** with the reason; fix it and **Retry**, or **Cancel**. A cancelled
relocation leaves the space on its source, paused, and the destination discards what it prepared for this relocation, and
nothing else: an older folder of the space stays. A node agent before v0.1.34 can't tell the two apart, so it refuses and
keeps the folder; the next move there puts it aside, or delete it by hand. Don't change anything in the source folder
while a relocation runs: work added after the check may not be carried, and is deleted with the folder when you chose to
delete it.

## After central was restored from a backup

Central doesn't know what happened after the backup was taken: a space may have moved on, or come back, since.

- **A relocation that was in progress in the backup is ended** by the restore: it is `cancelled` with the reason "ended by a
  restore". The space stays on the node it has in the backup, paused. Reports that the nodes still send for the move count for
  nothing, and nothing is deleted on either node, whichever recovery you had chosen. You can start a new relocation at once.
- The space page lists that relocation with the folders on **both** nodes. Look into them before you delete anything: either may
  hold the newest work. **I looked into them: clear this entry** (`POST …/relocation/release` with its `relocation_id`) only
  removes the entry.
- **Newer work is probably on …** on the space page (`newer_node_ids` in the API) names the other nodes that had the space after
  the backup was taken, the one that reports having had it last first. Push or copy what you need from the folder there before
  you resume the space. A relocation to that node
  doesn't use the folder: it puts it aside under `retained/`. Central knows this from what the nodes report when they connect,
  so not while that node is offline or has an agent before v0.1.34.
- **The note ends** when a relocation carried that folder or put it aside, when the folder is gone and the node connects
  again, or when you dismiss it after copying what you need: **I have what I need: dismiss** on the space page
  (`spaceman space relocate dismiss-newer-work <space> --node-id <node>`). Dismissing touches no folder; it fails with `not_found` when none of the named nodes has a note (name them by ID). A node that
  reports a later lease of the space is named again.
- **After a second restore of the same backup** the page names no node for work done between the two restores: the second
  restore can't know of the first, so it takes that work for work granted after itself. Nothing is deleted. Look for it on the
  nodes the space moved to after the first restore.
- **For a relocation that was started before the restore and is finished**, a release asks only for the copy under `retained/`. A
  folder that was never moved aside stays and is reported as `kept`: look into it on the node, because it may hold newer work,
  before you delete anything. Then **Ask the node again** clears the entry.

## When the source node is unavailable

If the source is offline, disabled or revoked it cannot be checked, so a clean relocation is refused. The dialog switches
to the unavailable-source flow (`source_unavailable: true`), which:

- requires ticking that local state may be lost **and** an acknowledgement in your own words (`acknowledge_loss`,
  `acknowledgement`); both are recorded in the audit log (`relocation.loss_acknowledged`);
- shows what may be lost, from what central knows: role memory the source had not synced at its last report, runs that
  were active on it, the last inspection if there was one, and the kinds of state central cannot see;
- prepares the destination only from central's copies: role memory as acknowledged, the space's
  [configured repositories](../guide/repositories) that have a URL, and the repositories you list (folder, clone URL,
  branch; a folder you list overrides the configured repository at that folder);
- marks the source's runs lost. If the source comes back it gets no lease, its old runs are stopped, and its folder is
  retained or deleted as chosen.

## Permissions and audit

Relocation is global administration (`space:relocate`). Starting, retrying and releasing need a recent re-authentication
with MFA in the UI; API tokens (Terraform) are not asked. The audit log records `relocation.requested` (also when it is
refused, as *denied*), `relocation.checked`, `relocation.refused`, `relocation.blocked`, `relocation.exported`,
`relocation.retried`, `relocation.cancelled`, `relocation.failed`, `space.relocated`, `relocation.source_released` and
`relocation.destination_discarded` (what a cancelled relocation's destination did with its copy; *failed* when the copy is
still there).

## Limits

- Both nodes need an agent that speaks node protocol 1.3 or later.
- Exports are capped at 4 GiB per relocation. Ignored files (`.gitignore`) are not exported; staged and unstaged changes
  arrive as unstaged changes.
- Repository URLs with embedded credentials are reported without them; the destination uses its own Git authentication,
  or the repository's SpaceMan SSH key when it has one. An SSH URL keeps its user name (`ssh://git@host/…`).
- An older destination agent ignores a repository's SpaceMan SSH key and clones with its own Git authentication.
- For a repository with a SpaceMan SSH key, the destination receives the key at Prepare, before the lease moves: the
  destination of a cancelled or failed relocation has held the key in memory. Nothing is stored on that node.
- LFS objects are not part of an export: a changed LFS file's content, and LFS objects that exist only on the source, do not
  move (the export carries the pointers). Carrying `.git/lfs/objects` is a possible follow-up.
- See [Known limitations](/reference/limitations) for the rest.
