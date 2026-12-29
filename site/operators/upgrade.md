# Upgrade and rollback

Upgrading SpaceMan means swapping the binary or the image. Central migrates its database at startup.

::: warning Status
SpaceMan has the pieces an upgrade relies on: forward-only migrations, the automatic pre-migration snapshot, refusal of
a newer schema, sealed backups with an offline restore, and `/readyz`. Running central and nodes on different versions
has not been tested as a whole installation, and a new agent taking over running programs has not been verified with a
real herdr-core under systemd or in containers.
:::

## Rules

- **Migrations are forward-only.** There are no down migrations.
- **A pre-migration snapshot is automatic.** Before it applies migrations to an existing database, central writes a
  consistent `VACUUM INTO` copy to `<data_dir>/backups/pre-migrate-<from>-<to>-<UTC>.db` and keeps the newest three.
  If a migration fails, the database stays at the last successful version, the process exits and the error names the
  snapshot directory.
- **Migrations run in number order only.** A database that already ran a higher migration than one in the binary,
  without that lower one, refuses to start with `database is missing migrations lower than its schema version` and
  names it. This applies to central and to each node agent's journal. A database restored from an older backup has no
  such gap and migrates forward.
- **Central's migrations 0082 and 0083** (v0.1.30: the node capacity override, and node drain) add columns to `nodes`. They
  are forward-only like the others: an older central refuses the migrated database, so going back means a restore ([Rollback](#rollback)).
- **Central's migration 0089** copies the table of runs, before central serves. That takes about a second at the size most
  installations have; in tests with 100,000 runs it took 12 seconds on a normally loaded machine and 127 seconds on a
  heavily loaded one. It needs free disk space in the data directory for a copy of the table, written twice (first to the
  write-ahead log), on top of the pre-migration snapshot. With too little, central exits with
  `not enough free disk space for migration 0089` and nothing is changed: free some space and start it again. It is
  forward-only too.
- **Central's migrations 0090, 0095, 0096 and 0099 and the node journal's migration 0013** (columns, tables and indexes for inquiry
  runs and for sharing a full node's worker slots) are
  forward-only too. An older central refuses a database at 99, and an older agent refuses a journal at 13 and does not
  start, so this also applies when you roll back only a node. To go back, restore the snapshot written before the upgrade:
  central's `<data_dir>/backups/pre-migrate-*.db` ([Rollback](#rollback)), and on a node the journal snapshot in
  `<data_dir>/journal/backups/`. Runs launched after the snapshot are not in it.
- **Central's migrations 0097 and 0098** (rebuild the small table of relocations; a small table of what nodes report after a
  restore) are forward-only too: an older central refuses the migrated database.
- **Central's migrations 0102 and 0103** (v0.1.35: an index on the runs of a worktree folder; the files handed to a
  requester) are forward-only too: an older central refuses the migrated database, so going back means a restore
  ([Rollback](#rollback)).
- **The node journal's migration 0016** (at which lease generation the node last had each space) is forward-only: an agent
  from before it refuses a journal at 16 and does not start, so this also applies when you roll back only a node. To go back,
  stop the agent and restore the journal snapshot it wrote before the upgrade, in `<data_dir>/journal/backups/`. What the
  journal recorded after the snapshot is lost, runs launched since then among it.
- **Upgrade the node agents before you relocate a space.** An older agent refuses to move or delete the source folder after a
  relocation, because it can't tell it from a folder of a space that came back. The folder then stays under `spaces/` with the
  source state `unreachable`. The upgraded agent has no record of a space that left before the upgrade, so it keeps that folder too
  (`kept`): delete it by hand when you are sure that the space is not on that node.
- **Never run an older binary on a newer schema.** It refuses to start with `database schema is newer than this binary`.
  Do not work around this.
- **The KEK does not change during an upgrade.** Keep it available. Snapshots and backups are useless without it.
- **Upgrade central first, then the nodes.**

## Before upgrading

1. Read the release notes and the `CHANGELOG.md` entry, especially **Security** and any breaking changes.
2. Verify the new archive with `sha256sum --check SHA256SUMS` ([installation](/operators/install#release-archives)).
3. Take a sealed backup and verify it ([Backups and restore](/operators/backup)):
   ```sh
   sudo -u spaceman spaceman -c /etc/spaceman/spaceman.yaml backup create
   sudo -u spaceman spaceman -c /etc/spaceman/spaceman.yaml backup verify bkp_…
   ```
4. Confirm that you have an offline copy of the KEK whose ID matches the one in the backup manifest.

## Version notes (v0.1.35)

Do or know this first:

- **Take a sealed backup** ([Before upgrading](#before-upgrading)). Central applies migrations 0102 and 0103. Both are
  forward-only: v0.1.34 refuses the migrated database, and going back to v0.1.34 needs the snapshot made before the
  upgrade ([Going back](#going-back-to-v0-1-34)).
- **Upgrade central first, then the node agents.** The node agent's journal and the node protocol (minor 23) do not
  change.
- **Automatic worktree clean-up now recognises folders of older runs (at most 10 per space and pass).** A worktree whose
  run was older than the newest 1000 showed as made by hand and was never removed. Where
  `limits.worktree_retention_days` is set, the daily passes after the upgrade can now remove such finished worktrees.
  The node's checks before a removal are unchanged. To keep them all, set the limit to 0 before you upgrade.
- **A service that files inbox items and wants the handed-over files needs a new token with `attachment:write` and
  `attachment:read_own`** ([narrowed grants](/operators/access#narrowed-grants-and-own-item-reads)). The two come in addition to the permissions the token already has (`inbox:write`, `inbox:read_own`, `queue:read_own`). Existing narrowed
  tokens don't get the new permission. Own-only reads belong to the token that filed the item, so the old token should
  finish its open items: the new one does not see them.
- **A narrowed token without `attachment:read` can now refer only to files it uploaded itself or may read.** Uploads
  from before the upgrade count as nobody's own, so such a token has to upload a file again before it refers to it.
  Tokens with a whole role, and agents, are not affected.
- **Agents can hand files to the requester in every space.** There is no switch and no approval step: what an agent hands
  over can be seen outside the space ([Files for the requester](/guide/agent-tools#files-for-the-requester)). An agent session already running during the upgrade gets the new file tools only when its session next starts.
- **Creating a task from an inbox item** (`from_inbox_item`) now needs read access to the item. Only narrowed tokens can
  notice.

What else changes:

- **Central's migrations.** 0102 adds an index on the runs of a worktree folder. 0103 adds the table of handed-over
  files, an index on inbox items linked to tasks, and the column that records which token uploaded an attachment.
- **Upgrade the node agents too.** The fixes for usage limits, for refused recordings and for what a purged space leaves
  on a node need them.
- **The admin MCP's `list_runs`** now pages through every run. `limit` goes up to 500, and the answer no longer has
  `total` or `total_at_least`.
- **Reload open browser tabs** after upgrading central.
- **Coming from v0.1.33 or older,** read the [v0.1.34 notes](#version-notes-v0-1-34) as well.

### Going back to v0.1.34

- **Central.** v0.1.34 refuses the migrated database. Before it migrates, central writes a snapshot,
  `<data_dir>/backups/pre-migrate-0101-0103-<UTC>.db`. Once the new version has served nodes, restore the sealed backup
  taken before the upgrade instead of the snapshot ([Rollback](#rollback) says when each applies, and what is lost, the
  hand-overs made since among it).
- **Node agents.** Their journal does not change, so an agent can go back without a restore.

## Version notes (v0.1.34)

Do or know this first:

- **Take a sealed backup** ([Before upgrading](#before-upgrading)). Central applies migrations 0086 to 0101 and the node
  agent's journal migrations 0013 to 0016. All of them are forward-only: v0.1.33 refuses what v0.1.34 has migrated.
  [Going back](#going-back-to-v0-1-33) means restoring data, not only swapping the program.
- **Upgrade central first, then the node agents.** Older agents keep working with the new central, but they refuse the
  new steps that move aside, delete or discard a space's folders after a relocation. A source folder then stays where it
  is, and a cancelled relocation can leave the destination's copy behind. Upgrade the source and destination agents
  before you move a space.
- **A fix in the runner host needs a restart of its service, which ends the node's running agents.** With
  `runner.mode: external`, upgrading the agent alone keeps the runs, and the runner host keeps running the old code (it
  can't always stop a herdr-core started outside its unit). The fix takes effect when the runner host next starts, so plan
  a quiet moment and [drain the node](/operators/nodes#draining-a-node) first. Without a runner host
  (`runner.mode: embedded`, the default), upgrading the agent itself ends every run on the node: drain it first.
- **Unread dream transcripts are given up after 7 days, by default.** A transcript no dream has read within that time is
  skipped and no longer keeps its instance's folder, which the clean-up may then delete. The setting is
  `dream_unread_retention` in the node agent's configuration; `0` keeps the previous behaviour; set it after you stop the old agent and before you start the new one. The count starts with the
  first start of the upgraded agent. For dreams on a schedule the limit is never less than two intervals plus a day; that
  needs central upgraded too, so upgrade central first when a dream runs weekly or less often.
- **The node agent deletes old scratch files.** Claude Code's session folders under the temporary folder are removed
  once a run can't be resumed, beside the clean-up of ended instances' folders that agents already had. It needs central
  and the agent upgraded, and covers only sessions recorded from this release on. `instance_retention: 0` in the node
  agent's configuration turns off both, the scratch folders and the instance folders.
- **A full node's free slots are shared differently.** The next free slot goes to the waiting space with the fewest running
  workers on that node, then to the one that waited longest. Nothing changes while no node is full, and nothing running is
  stopped. Reserving slots for a space is off until an administrator sets a reservation.
- **Inquiries (read-only questions from outside) are off** in every space. Before an installation administrator turns
  them on, read [Before you turn it on](/operators/inquiries#before-you-turn-it-on) and do the checks with a real account
  described in step 5 of [Set a space up](/operators/inquiries#set-a-space-up); the project has not done them. They need upgraded node agents.
- **Restoring a backup with v0.1.34 ends the relocations that were in progress and turns inquiries off** in every space. It
  also disables every GitLab webhook source until an installation administrator enables it again.
- **The Terraform provider needs a newer release than v0.1.14** to manage the new settings for inquiries and GitLab
  webhook sources.

What else changes:

- **Central's migrations.** 0086 rebuilds `event_connections` (the existing connections and their subscriptions stay as
  they are) and 0087 adds the webhook tables, both for GitLab events by webhook. 0088, 0090 and 0095 add the tables and columns for inquiries, 0091 the tables for GitLab waits, and 0096 the table for sharing a full node's worker slots. 0089 rebuilds the table of runs, which needs free disk space for a copy and can take a while on a large installation. 0092 and 0094 add indexes, for the webhook notice and for the inbox's correlation IDs. 0093 corrects stored subscriptions: publishing an older template had moved a subscription that follows the latest version back to it. A subscription already moved back looks right and has to be moved again by hand. 0097 rebuilds the small table of relocations, 0098 adds a small table for what nodes report after a restore, 0099 adds an index on live runs, 0100 records who last wrote a fleet-scope grant and when, and 0101 gives each node's report after a restore its own row.
- **The node protocol is now minor 23.** The journal migrations add inquiry settings, scratch folders, dreams and the
  lease generation of each space.
- **Let the webhook path through your proxy** before GitLab can reach a source: `POST /webhooks/gitlab/<id>` on the main
  host, and only it, without sign-in ([GitLab webhooks](/operators/gitlab)). The endpoint answers 404 until an
  installation administrator adds a source.
- **Coming from v0.1.32 or older,** read the [v0.1.33 notes](#version-notes-v0-1-33) as well.

### Going back to v0.1.33

- **Central.** Before it migrates, central writes a snapshot, `<data_dir>/backups/pre-migrate-0085-0101-<UTC>.db`. Once
  the new version has served nodes, restore the sealed backup taken before the upgrade instead of the snapshot
  ([Rollback](#rollback) says when each applies, and what is lost).
- **Node agents.** An older agent does not start on the migrated journal, also when only the node is rolled back. Restore
  the snapshot the agent wrote before it migrated, in `<data_dir>/journal/backups/`.
- **Settings v0.1.33 refuses.** It refuses unknown keys and environment overrides, so it does not start with them set.
  Before you start it, remove the whole `webhooks` section from central's configuration and `SPACEMAN_WEBHOOKS_PUBLIC_BASE_URL`
  from its environment. On a node, remove `dream_unread_retention` from the agent's configuration and
  `SPACEMAN_AGENT_DREAM_UNREAD_RETENTION` from its environment. `instance_retention` is known to v0.1.33 and may stay.

## Version notes (v0.1.33)

Upgrade central first, then the node agents, with a sealed backup taken first ([Before upgrading](#before-upgrading)).

- **No migrations and no new node protocol minor** (still 21). Nothing in central's database schema or an agent's journal
  schema changes from v0.1.32.
- **Upgrade the node agents too.** The relocation check, the handling of submodules, the reduction of instance folders and
  the worktree fix need them; the `CHANGELOG.md` entry says which changes work with central upgraded alone.
- **Upgrading an agent can end the node's runs.** Without a runner host (`runner.mode: embedded`, the default),
  [drain the node](/operators/nodes#draining-a-node) with `park`, wait until no live run is left
  (`spaceman node get <node>` shows `live_runs`; `park` can take up to 10 minutes and leaves some runs alone), upgrade the
  agent and lift the drain. With a runner host the runs keep running ([Upgrade a node](#upgrade-a-node-systemd)).
- **Repositories with checked out submodules now show a reason.** The upgraded agent no longer runs Git inside a
  submodule. A main folder or worktree with a checked out submodule, or one that still keeps a submodule's repository, is
  not reported as clean: the repository report shows the reason, a worktree is not removed, and a relocation is blocked
  until it is dealt with ([Submodules](/guide/repositories#submodules)). A Git repository nested inside a repository or
  worktree blocks a relocation too ([Relocation](/operators/relocation)).
- **Folders that only a dream holds are reduced to their transcripts.** This starts by itself once a node agent is
  upgraded, and it can't be undone: what is deleted from a folder is gone. An hourly pass deletes or reduces at most 50
  folders in all, so a large backlog takes days to clear ([Retention](/guide/retention)). To turn it off, set
  `instance_retention: 0` in the node agent's configuration before you start the upgraded agent (the first pass runs 10
  to 20 minutes after the start). That turns off the deletion of ended instances' folders too.
- **After a rollback of an agent,** a folder named `.reduced-<id>` can be left over from an interrupted reduction. The older
  version ignores it; an upgraded agent finishes deleting it.
- **Reload open browser tabs** after upgrading central, to get the image viewer and the other changes of the web app.
- **Coming from v0.1.31 or older,** read the [v0.1.32 notes](#version-notes-v0-1-32) as well.

## Version notes (v0.1.32)

Upgrade central first, then the node agents, with a sealed backup taken first ([Before upgrading](#before-upgrading)).

- **Forward-only migrations in central.** It applies 0084 (the table `merged_pull_requests`) and 0085 (the column
  `runs.worked`). An older central refuses the migrated database, so going back means a restore ([Rollback](#rollback)).
  There is no journal migration and no new node protocol minor (still 21).
- **Check the repositories' Git settings before you upgrade an agent.** The upgraded agent refuses a repository whose own
  `.git/config` weakens TLS or sets a connection on a remote whose name is a URL (`remote.<url>.url`, `.pushurl`, `.proxy`, `.proxyAuthMethod`), and it asks a configured URL what the remote holds with the node's own Git configuration
  only. Move a private CA, a proxy, a header or another setting these requests need into the node's Git configuration
  ([Repositories](/guide/repositories)).
- **Upgrade the node agents too.** Many fixes need them; the `CHANGELOG.md` entry says which work with central upgraded
  alone.
- **Upgrading an agent with a runner host** (`runner.mode: external`) keeps the runs: follow
  [Upgrade a node](#upgrade-a-node-systemd), or [in containers](#upgrade-a-node-in-containers). The runner host keeps its
  old binary until it is restarted, and only then does it log the new warning about a herdr-core outside its unit. That
  restart ends the node's runs, so it can wait; drain the node with `park` first. The upgraded agent alone already
  shows such a core on the **Nodes** page, where it can tell ([Restarts](/operators/nodes#restarts)).
- **Upgrading an agent without a runner host** (`runner.mode: embedded`, the default) ends every run on the node:
  [drain the node](/operators/nodes#draining-a-node) with `park`, wait until no live run is left (`spaceman node get <node>` shows `live_runs`; `park` can take up to 10 minutes and leaves some runs alone), upgrade the agent and lift the drain. With central
  already upgraded, a parked Claude Code run keeps its conversation, also in its first turn. A Codex run parked before its
  agent was upgraded starts a new session.
- **Squash-merged pull requests.** To let finished worktrees of merged pull requests be removed, the space needs a
  subscription that delivers their `closed` events. Upgrade the node agents before you replay it for earlier merges
  ([Squash-merged pull requests](/guide/repositories#squash-merged-pull-requests)).
- **Coming from v0.1.30 or older,** read the [v0.1.31](#version-notes-v0-1-31) and
  [v0.1.30](#version-notes-v0-1-30) notes as well.

## Version notes (v0.1.31)

Upgrade central first, then the node agents, with a sealed backup taken first ([Before upgrading](#before-upgrading)).

- **No migrations and no new node protocol minor** (still 21). Nothing in central's database or an agent's journal changes
  from v0.1.30.
- **Upgrade the node agents too.** Only an upgraded agent types the retry prompt and messages into a Claude Code run that
  stopped at an API error. The `CHANGELOG.md` entry says which fixes work with central upgraded alone.
- **Restarting an agent can end the node's runs.** An agent of v0.1.29 or older, and a v0.1.30 agent without a runner host
  (`runner.mode: embedded`, the default), run herdr-core themselves: [drain the node](/operators/nodes#draining-a-node)
  with `park`, upgrade the agent and lift the drain. With a runner host the runs keep running
  ([Upgrade a node](#upgrade-a-node-systemd)).
- **Coming from v0.1.29 or older,** read the [v0.1.30 notes](#version-notes-v0-1-30) as well.

## Version notes (v0.1.30)

Upgrade central first, then the nodes, with a sealed backup taken first ([Before upgrading](#before-upgrading)).

- **Forward-only migrations.** Central applies 0082 (a nullable column for the node capacity override) and 0083 (three
  columns of node drain). The node agent's journal applies 0012. An older binary refuses the migrated database, so going
  back means restoring the backup or the journal snapshot ([Rollback](#rollback)).
- **`instance_retention` is on by default (24 hours).** An agent on v0.1.30 deletes the folders of ended agent instances
  once central runs v0.1.30 too (protocol minor 21). To keep every folder, set `instance_retention: 0` in
  `/etc/spaceman-agent/agent.yaml` after you stop the old agent and before you start the new one
  ([why](#instance-retention-key)).
- **The API's `capacity` is the effective capacity.** A node's `capacity` is the admin override (`capacity_override`) when
  one is set, and otherwise the value its agent reported (`reported_capacity`). A client that read `capacity` as the agent's
  own report should read `reported_capacity` now.
- **Upgrading a node from v0.1.29 ends its runs**, because that agent runs herdr-core itself. Do it in this order:
  1. Upgrade central first.
  2. Drain the node with `park` (`spaceman node drain <node> --mode park`) and wait until no live run is left.
     [`park` leaves some runs alone](/operators/nodes#draining-a-node): wait for them or stop them.
  3. Upgrade the agent ([Upgrade a node](#upgrade-a-node-systemd), "Without a runner host").
  4. Lift the drain (`spaceman node undrain <node>`): the parked runs resume.

  Only where the runs outlive the agent (for example, an agent run as a plain process) do they go on, and then their
  SpaceMan tool calls are [refused until each is restarted](#runs-from-v0-1-29).
- **`runner.mode` stays `embedded` unless you set it.** Upgrading does not move a node to a runner host; see
  [Switch a node to a runner host](#switch-a-node-to-a-runner-host) for that.
- **The marketplace switch.** From the upgraded agent on, every Claude Code run gets
  `CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL=1`, so no instance copies the official plugin marketplace (about 23 MB
  each). Existing copies stay until their instance folder is removed, and a plugin a profile enables from that marketplace is
  still installed.

## Upgrade central (systemd)

```sh
sudo systemctl stop spaceman                       # SIGTERM; graceful shutdown up to shutdown.timeout
sudo install -m 0755 -o root -g root spaceman_NEW_linux_amd64/spaceman /usr/local/bin/spaceman.new
sudo mv /usr/local/bin/spaceman /usr/local/bin/spaceman.prev   # keep the previous binary for rollback
sudo mv /usr/local/bin/spaceman.new /usr/local/bin/spaceman
sudo install -m 0644 spaceman_NEW_linux_amd64/systemd/spaceman.service /etc/systemd/system/   # if it changed
sudo systemctl daemon-reload
sudo systemctl start spaceman
journalctl -u spaceman -o cat | grep -E 'migration|snapshot|serving|error'
curl -fsS http://127.0.0.1:9090/readyz
```

**Shutdown budget.** On SIGTERM central stops in three steps, one after the other: requests and background work get
up to `shutdown.timeout` (30 s by default), background gateway token mints and the work node connections started (memory
syncs, usage, transcripts, tool calls) share 5 s, and the database gets 8 s for its final checkpoint and for connections still in use. That is at most 43 s, inside the unit's `TimeoutStopSec=45s` (and the
compose file's `stop_grace_period: 45s`). If a database connection is still in use after its 8 s, central releases the
data-directory lock anyway and logs `closing central failed` with the number of connections; the next start is not
affected. If you raise `shutdown.timeout`, raise `TimeoutStopSec` by the same amount.

While central is down, nodes keep their runs going for the lease plus `nodes.disconnect_grace`, then apply each space's
disconnect policy ([Nodes and leases](/operators/nodes)). Keep the downtime shorter than that, or pause spaces first.

## Upgrade a node (systemd)

With a [runner host](/operators/install#node-agent-with-systemd) (`runner.mode: external`), an agent upgrade keeps the
runs: no drain and no pause. Do the slow steps first, because the agent has to be back within the
[lease](/operators/nodes#execution-leases): about 165 seconds with the default settings, or the runs end.

```sh
new=/usr/local/lib/spaceman-agent/releases/<new version>
sudo install -d -m 0755 $new
sudo install -m 0755 -o root -g root spaceman_NEW_linux_amd64/spaceman-agent $new/
sudo $new/spaceman-agent -c /etc/spaceman-agent/agent.yaml install-helper
sudo -u spaceman-agent HOME=/var/lib/spaceman-agent $new/spaceman-agent -c /etc/spaceman-agent/agent.yaml check
```

Only when [`check`](/operators/nodes#check-before-a-restart) passes:

```sh
sudo ln -sfn $new/spaceman-agent /usr/local/bin/spaceman-agent
sudo install -m 0644 spaceman_NEW_linux_amd64/systemd/spaceman-agent.service /etc/systemd/system/   # if it changed
sudo systemctl daemon-reload
sudo systemctl restart spaceman-agent
spaceman node get <node>                           # connected, with the same number of live runs
```

The runner host keeps running the binary it was started with. **Restarting `spaceman-runner` ends every run**, so do it
only for a change that needs it (its unit, its environment, herdr-core, or a release note that says so), after a
[drain](/operators/nodes#draining-a-node) with `park`. Keep old releases' helper folders while runs started with them live.

**Without a runner host** (`embedded`), restarting `spaceman-agent.service` ends every run on the node.
[Drain the node](/operators/nodes#draining-a-node) first: with `park` its runs stop at an idle point and resume when you lift
the drain after the upgrade. When no live run is left, run `check` as above, then:

```sh
sudo systemctl stop spaceman-agent
sudo ln -sfn $new/spaceman-agent /usr/local/bin/spaceman-agent   # or install the binary there, as before
sudo install -m 0644 spaceman_NEW_linux_amd64/systemd/spaceman-agent.service /etc/systemd/system/   # if it changed
sudo systemctl daemon-reload
sudo systemctl start spaceman-agent
```

The agent migrates its own journal (`<data_dir>/journal/spaceman.db`) at startup and first writes a snapshot to
`<data_dir>/journal/backups/`, as central does for its database. An older agent refuses a migrated journal, so rolling an
agent back past a journal migration means restoring that snapshot. Runs launched after the snapshot are not in it. From
v0.1.30 on, the agent stops the programs of such runs at its start, and central resumes the workers among them that have an
open task. The `CHANGELOG.md` entry says when a release has a journal migration.

<a id="runs-from-v0-1-29"></a>

::: warning Upgrading from v0.1.29 or older ends the node's runs
Such an agent runs herdr-core itself, so with the shipped unit or a single container, stopping it ends every run on the
node. Upgrade central first, [drain the node](/operators/nodes#draining-a-node) with `park`, upgrade the agent and lift the
drain. A run that does outlive the old agent (for example, one of an agent run as a plain process) keeps running, but its
SpaceMan tool calls are refused (`unauthenticated run`), because that agent did not store what the new one needs to
recognise them. Restart each such run with **Restart** on the run page or `spaceman run restart <run>`.
:::

<a id="instance-retention-key"></a>

::: warning Ended instances' folders are deleted
A node agent with [`instance_retention`](/guide/retention#ended-instances-folders-on-the-node) support deletes the folders of
ended agent instances, **on by default**. The first pass runs 10 to 20 minutes after the agent starts. To keep every folder,
set `instance_retention: 0` in the agent's configuration after you stop the old agent and before you start the new one.
v0.1.29 and older do not know the key and refuse an unknown one, so an old agent that starts with it set does not start.
Remove it if you roll back.
:::

Upgrade herdr-core and the harnesses separately, on your own schedule. The node reports their versions to central in
its capability inventory. Adoption of running programs across two herdr-core versions is not verified: drain the node and
restart the runner host for a herdr-core upgrade.

### Switch a node to a runner host

A node that runs the agent unit alone keeps working after an upgrade. To switch it over, once: **this ends the node's runs
one last time**, because running programs can't move to another unit.

1. Upgrade the node to a release with `spaceman-runner.service`.
2. [Drain the node](/operators/nodes#draining-a-node) with `park` and wait until no live run is left.
3. `sudo systemctl stop spaceman-agent`.
4. Set `runner.mode: external` in `/etc/spaceman-agent/agent.yaml`. Move `PATH`, limits and other settings for runs from
   your changes to the agent unit to the runner unit.
5. Install `spaceman-runner.service` and the drop-in `spaceman-agent.service.d/10-runner.conf` from the release
   ([installation](/operators/install#node-agent-with-systemd)), then `sudo systemctl daemon-reload`.
6. `sudo systemctl enable --now spaceman-runner spaceman-agent`, and lift the drain.

To go back: drain, stop both units, set `runner.mode: embedded`, remove the drop-in, `daemon-reload`, disable
`spaceman-runner` and start the agent. The data directory is the same.

## Upgrade with containers

```sh
docker compose stop spaceman                       # stop_grace_period 45 s covers the shutdown budget below
SM_VERSION=NEW docker compose up -d
docker compose logs -f spaceman
```

Tag images by version (or reference them by digest), never by `latest`, so that a restart cannot upgrade implicitly.

## Upgrade a node in containers

With the [two-container example](/operators/containers#node-agent-in-containers-operator-built), change only
`SM_AGENT_IMAGE` and name the services, with `--no-deps`, so that Compose leaves the runner alone:

```sh
docker compose pull agent                                   # or build the new image first
docker compose run --rm --no-deps install-helper
docker compose run --rm --no-deps agent check
docker compose up -d --no-deps agent
```

A new `SM_RUNNER_IMAGE` recreates the runner and **ends every run**: drain the node first.

## Rollback

A rollback restores state from before the upgrade. Anything written after that point is lost: runs, inbox items,
messages, approvals, audit entries, users, tokens and node enrollments.

- **Preferred: restore the backup from "Before upgrading"** with the previous binary:
  `sudo -u spaceman spaceman -c /etc/spaceman/spaceman.yaml backup restore --force bkp_…` ([Backups and restore](/operators/backup)). The restore comes up **paused,
  with new execution authority**. Every space is held and every lease generation is advanced, so no node keeps running
  on authority from the newer installation. Resume each space by hand.
- **Only when the new version never served:** for example, when a migration failed at startup. In that case you can
  put the pre-migration snapshot back with the service stopped:
  1. Move `spaceman.db`, `spaceman.db-wal` and `spaceman.db-shm` aside **together**. A stale WAL must never be applied
     to a different database file.
  2. Copy the snapshot to `<data_dir>/spaceman.db`, owned by the service user, mode `0600`.
  3. Reinstall `/usr/local/bin/spaceman.prev`.

  Do not do this after the new version has served nodes. Unlike a backup restore, a snapshot does not advance lease
  generations.

Keep the moved-aside newer data until you are sure you no longer need it, then delete it.
