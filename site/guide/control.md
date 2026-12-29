# Control and workers

Each space has at most one **control** run: the agent that coordinates the space. Control reads the inbox, manages
the queue, starts and stops **workers** for tasks, and decides when work is done. People stay in charge: operators can
pause the space, reorder or cancel work, stop control, and launch it again.

## What control can do

Control has the tools every run has (see [Agent tools](./agent-tools)) plus the orchestration tools:

| Tool | What it does |
|---|---|
| `spaceman_worker_launch` | Start a worker for a **ready, eligible** task. The task becomes running and is assigned to the worker. |
| `spaceman_worker_stop` | Stop a worker (or a KB, dreamer or diagnostic run). Interrupt keeps the session resumable. |
| `spaceman_runs_list` | The space's active runs with their role, program status and task (every run may read it). |
| `spaceman_roles_list` | The space's roles, sorted by name: each one's kind, effective description (and whether it is the role's own or the template's), template, harness and model. Read only. |

Workers cannot launch runs at all, and no tool starts a control run, so a worker can never promote itself. Control
cannot stop itself or another control run; operators do that.

### Choosing a role

`spaceman_worker_launch` takes the role's name. Control finds the right one with `spaceman_roles_list`, one call that
returns every role of the space with what it is for. A role that can't be resolved is still listed, with an `error`
in place of its harness and model. It picks the role whose description fits the task, then launches it. Descriptions come from the space role, or the template when the space role has none, so an operator who changes a
role changes what control sees on its next call. Nothing is cached in control's instructions.

The list shows no prompt text, settings, skills or account references, and the descriptions grant nothing: a role
still runs only with what its configuration gives it. Write descriptions for routing, such as "small, well-specified
changes; cheap model" or "the final check before merge", and keep secrets out of them. The
[starter roles](./roles-and-prompts#starter-roles) explain where each role's description comes from.

A worker starts with the task as its first instruction (title, objective, acceptance criteria and anything control
adds), then reports with `spaceman_task_set_status` (**review**, or **blocked**). Nothing is accepted
automatically: control or an operator moves the task to done.

When control did the work itself and no worker ever ran on the task, control may set a **backlog** or **ready** task
straight to **done** with `spaceman_task_set_status`, giving a result. Only those two transitions are added, only
for an ordinary task that never started, was never preempted and has no assigned run; the audit event carries
`direct: true`. A task with unmet dependencies or an open human action that blocks it is refused. Anything else still goes through running and review.

## Separate worktrees for writers

When control starts a worker with a repository (`repo`), the worker gets its **own git worktree** of that repository
in the space folder, on its own branch (by default `spaceman/<task id>`, created from the repository's HEAD). Two
writers never share a working tree. Operators can do the same from **Launch run** with **Git worktree of**. `repo` is a
[configured repository](./repositories) (its name or folder) or another folder in the space; a configured repository
that is not cloned yet is cloned first when its clone policy allows it.

SpaceMan never resets, deletes, commits, pushes or merges anything:

- an existing worktree for the branch is reused as it is, with its uncommitted work;
- a folder that is in the way is left alone, and the launch fails with the reason;
- git runs with the node's own configuration and credentials; SpaceMan does not manage git credentials.

Agents open pull requests with the tools they have; the branching policy is the team's.

## Keeping control informed

Control does not poll. SpaceMan sends it a **notification** (a durable [message](./messages)) when something needs its
attention:

- a new inbox item it did not add itself;
- a new task someone else added to the queue (an operator in the UI, the API or the CLI);
- a task made ready (it can start), or moved to review, blocked or failed, by someone else;
- a worker run that ended, with its task's state;
- an incident that preempted running work (which tasks, and what happened to their workers), a source that only
  proposed an incident, and an incident that ended with the preempted tasks that wait or were resumed (see
  [Incidents](./queue#incidents)).

To talk to a running control at once, use the message box under its terminal: the text is typed into the session
immediately, and control acts on it when it can. When control's program is idle it is told that messages are waiting. A control run started later is told about them
too, including ones an earlier control was told about but never acknowledged.

When a run reaches its Claude usage limit and SpaceMan keeps it alive until the reset, control gets **one** message
saying which run, which limit and when it resets, and **one** more when the limit clears. Meanwhile that run gets no
notices (messages to it wait until the clear) and doesn't count against the space's concurrency limit. Control isn't
told about its own limit; it can't act on it before the reset.

When a run is **parked** at its usage limit instead (its wait is longer than the keep-alive, or it ended at its limit; see
[Long waits: parked](./usage-limits#long-waits-parked)), control gets one message saying when it resumes and when its task would be given
back, in place of the run-ended notice. It gets one more when the run resumes (saying when it started a fresh session
because the space moved node), or when SpaceMan gave up on it and its task is back in the queue. Don't relaunch or
reassign a parked run's task: its wait brings it back. A parked control is not started for new work either; its wait
brings it back, with its session, at the reset.

## Waiting for events

Control waits with [`spaceman_wait_for`](./event-waits) instead of scheduling checks: when CI finishes for a commit, or a
pull request is merged, SpaceMan messages control with the result. Control's idle stop is unchanged, and the result starts
it again with its session resumed. Control's waits are listed with `spaceman_waits_list` (the whole space's, or one
run's) and dropped with `spaceman_wait_cancel`.

## Waiting for a slot on a full node

The spaces of a full node get its worker slots [in turn](/operators/nodes#sharing-a-full-node), so control does not have
to watch for one.

- **Refused.** A launch that finds no slot for the space is refused with `node_full`. The space's place is recorded, once:
  the refusal says since when, how many spaces go before, and whether other spaces' reserved slots are in the way.
  Control should not ask again or wait in a loop. It goes on with other work or ends its turn.
- **Held.** When it is the space's turn, control gets the message "A worker slot is held for this space", with the time
  the hold ends, five minutes later. It launches the worker it wants with `spaceman_worker_launch`, which may be another
  task than the one refused. A stopped control is started by the message like by any other, while
  [control auto-start](#starting-and-stopping-on-its-own) is on.
- **More work.** A hold is for one launch. With more ready tasks, control launches the next one right away: if that is
  refused, the space has a new place. A launch that starts while other spaces wait says so.
- **Missed or expired.** A hold that is not used goes to the next space, and a place for which no slot came free in 24
  hours ends. Control is told in both cases and launches again if it still has work.
- **Own workers.** Stopping a worker gives no right to its slot: it goes to whoever's turn it is.

While it is parked or waiting at its usage limit, control gets no hold: the space keeps its place and is passed over. A
parked worker that was refused a slot waits the same way, and SpaceMan resumes it when a slot is held for it.

## Starting and stopping on its own

You do not have to keep control running. When work waits for control and no control run is live, SpaceMan **starts
control** itself. It does not need a new event: anything waiting for control that no control has seen yet counts, such
as a new inbox item, a task to decide on, a worker that ended, a message from an agent, or a person's response to a
[human action](./human-actions) whose requester has ended (for example control's own question, answered after control
was stopped). The control that starts, or one an operator launches later, is told once about each response it has
not acknowledged yet.

- It **resumes the last control run**: the same role, harness, instance and account, and the same session when the
  last run had started working. After a failed resume ([Recovery](#recovery)) it starts in a new session, with auto-start's
  own prompt and a note that the conversation is lost. A space that never had a control run gets its control role (the space role
  named `control`, or the first role whose template is of kind control).
- The **model and harness settings** are the ones the [role and its profile](./roles-and-prompts) say now, not the last
  run's, so a profile moved to another model moves control at its next start. Only what was chosen at a launch over the
  role and profile (`spaceman run launch --model`, for example) carries on to the next one.
- It does not start control while the space is paused, archived or relocating, or while its node is away. The work
  waits until then.
- When the launch is refused, for example because no account fits or a budget is spent, SpaceMan raises a human action,
  "Control could not start", once an hour with the reason. It also stops after six starts in an hour, so a control
  that keeps ending cannot loop.

A control run that has been **idle** (its turn finished) for 30 minutes is **stopped**. SpaceMan does not count this as
a failure and does not restart it. The next work starts control again, resuming its session. Control stays running
while it works, while an operator has [taken over its terminal](/operators/terminals#taking-over-a-terminal), while something waits for it that it has
not been told about yet, and while it waits for its usage limit to reset (its idle time starts once the limit clears).

Both behaviours are [limits](./limits) of the space. Turn **Start control on new work** (`control_autostart`) off to
start control only by hand. Set **Stop idle control** (`control_idle_stop_minutes`) to 0 to keep an idle control
running. Turning auto-start off never stops a control that is running.

## The control watchdog

A control that is alive and idle can still leave work waiting: a worker's message nobody acknowledged, a task in
review whose worker finished, a run that ended, or free worker slots while tasks are ready. The **watchdog** notices
this and reminds control.

A worker slot is free only when both the space (`max_concurrent_runs`) and its node have room: the node's [capacity](/operators/nodes#node-capacity)
is shared by every space on the node, and a slot held or reserved for another space is not room for this one ([sharing a full node](#waiting-for-a-slot-on-a-full-node)). While the node is full, ready tasks do not remind control; when nothing else
waits, the watchdog's state says `node_full`. It looks again every minute, so control is reminded soon after room
appears. A node that is [being drained](/operators/nodes#draining-a-node) counts as full, and the watchdog does not restart a
control on it. When only ready tasks wait and control has finished no turn since its last reminder, a full node does not
reset the reminder count, so an unresponsive control is still escalated. A worker that handed its task back, including
as failed or cancelled, holds its slot until it is stopped (`worker_stop_after_handback_minutes`).

- **When.** Work has waited longer than the space's **Control watchdog** limit (`control_watchdog_minutes`, 15 by
  default, 0 turns it off) and control has done nothing for that long: no tool call, no new turn.
- **The reminder.** One line typed into control's terminal, naming only counts ("3 unacknowledged messages, 1 failed
  run are waiting for you…"). It carries no message text, titles or identifiers; control reads those through its
  tools. The first reminder goes out at once; the next ones follow after 5 minutes, then 10, 20 and 40, up to an hour.
  Each reminder is audited.
- **Left alone.** The watchdog never reminds a control that is working (except a control waiting only on background
  shells or monitors, and, with `notice_while_working` on, a Claude Code control in the middle of a turn, which queues
  the reminder; message notices reach such a turn once per new batch, at most one a minute), waiting for a person, at a usage limit or
  taken over, nor in a space that is paused or archived.
- **A control stuck at its limit.** A limited control gets no reminder, but the space's people get one notice, "Control
  is still at its usage limit in …", when its limit's known reset passed 15 minutes ago (the 10-minute park grace and a
  5-minute margin) and nothing is scheduled to bring it back: no park, wait or account switch. It names the account and
  the limit kind, comes once per limit window (also across restarts of central), and waits 5 minutes after central
  starts so that a park on the first round is not reported. It does not depend on the nudge settings.
- **Reviews and ended runs.** A backlog made only of reviews and ended runs gets a single reminder and never
  escalates, and so does one found after central restarts. They count only if they arrived after control's last
  activity: control was told, and a review may rightly wait a long time.
- **Escalation.** When `control_watchdog_nudges` reminders in a row (3 by default, 0 never) leave the work waiting,
  the space's people get one human action, "Control is not responding in …", with the counts. If
  `control_watchdog_restart` is on (off by default), control is also stopped and started again, resuming its session,
  within the supervisor's restart budget.
- **Seeing it.** The Agents card on the space overview shows a **being nudged** or **not responding** badge on control
  while the watchdog is acting. `spaceman space watchdog <space>` and `GET /api/v1/spaces/{space_id}/watchdog` give the
  state as of the last pass (one a minute): why it holds back, how many reminders were sent, whether it escalated and
  what waits. It is read-only, needs the permission to read runs, and starts over when central restarts.

- **Workers that never connected.** A worker run on a connected node whose program has not connected to SpaceMan
  `worker_start_watchdog_minutes` after it started (10 by default, 0 off) gets control one notification, once per run.
  A program connects when it starts SpaceMan's MCP server, which loads the run's tools; a SpaceMan tool call counts
  too. A healthy worker in a long first turn has connected, so it is never flagged, nor is a run that waited at a usage
  limit. The notice asks control to check the run's terminal, not to stop the run. Runs that started before central's
  last restart are not checked, because whether they connected is unknown.

- **Runs without a status.** Claude Code normally tells SpaceMan whether it works or waits. Sometimes it never does; SpaceMan
  then learns it from Claude Code's hooks, about a minute after a turn ends, and types nothing in the middle of a turn. If
  a run (control or worker) that got its prompt still has no status after 10 minutes, control and the space's operators each get one
  message, once per run (not while somebody has taken the run over). Open the run's terminal: if it waits at its prompt, type a line to wake it, or stop the run
  and start it again. Its conversation continues, and the new run normally reports its status. Meanwhile it gets no
  message notices or reminders, and the watchdog's state for such a control says `no_status`. This check has no setting.

- **Workers that forget to hand back their task.** A live worker whose turn ended while its task is still `running`,
  and that neither set the task to review or blocked nor messaged control, gets one reminder typed into its terminal
  after `worker_idle_watchdog_minutes` (10 by default, 0 off). If the reminder's own turn leaves the task running too,
  control gets one notification naming the run and the task as long again after it. A new turn, a change of the task
  or a message from the worker starts over. A worker that is waiting for a person, at a usage limit or taken over is
  left alone, and one whose message to control is still open (not acknowledged, or a request not answered) is waiting
  for control: control is told instead of the worker being reminded. After central restarts, the clock starts again.
  A worker whose program reports that background work is still running (Claude Code's "turn finished, background
  shells or monitors running") is busy and not reminded. Where the program reports plain idle while background work
  runs, SpaceMan cannot tell, so such a worker can get a reminder (which says so) and control a notice; the worker
  answers by messaging control. After a restart, a message the worker sent control counts as its last act.

- **Finished workers are stopped.** A live worker run that sits idle at its prompt after its task was handed back (review,
  blocked, done, failed or cancelled) or is gone or reassigned is stopped (interrupt) after `worker_stop_after_handback_minutes` (5 by
  default, 0 never), audited as `worker-autostop` with the reason "auto-stop: task handed back". Control gets one
  notification per pass naming the runs stopped. A run in the middle of a turn, at a dialog or usage limit, waiting for a
  person or taken over is never stopped, and its clock starts over when its task runs again, its turn advances or the
  task changes. The worktree and session stay, so control can launch a worker for the task again. After central
  restarts, the clock starts again.

- **Workers left open after their task is finished.** A live worker run that has been idle for
  `worker_idle_watchdog_minutes` while its task is done, failed or cancelled gets control one notification naming the
  run and the task, asking it to stop the run with `spaceman_worker_stop` or give it its next step, and one reminder
  if the run is still open and idle as long again. Only while `worker_stop_after_handback_minutes` is 0: with it on, the run
  is stopped instead (done, failed and cancelled are among the statuses it stops, and so is review, on purpose). It comes once per task status; a worker whose task is in review is not reported (the review is already waiting for control), and nothing
  is typed into the worker.

- **Workers stuck at a limit or an account failure.** A live worker whose usage limit has a known reset that passed
  `worker_idle_watchdog_minutes` plus SpaceMan's own 10-minute park grace ago and is still open, or that sits idle that long with an account-level failure class
  (authentication, organisation, account hold, billing, cloud credentials, verification) and no running task, gets control
  one notification naming the run, its task and the class, once per episode and not again after central restarts. A
  limit with no known reset, a transient failure (overloaded, server error, output cap), a run already waiting for its
  limit or about to switch accounts, and a worker whose task is still running (the hand-back check above names the
  failure class in its notice) are not reported.

The five settings are [limits](./limits) of the space; lowering one applies from the watchdog's next pass.

## Recovery

If a control run ends while it was still wanted (it crashed or its harness exited), SpaceMan starts a new control run
on the same instance, **resuming its session** when the harness supports it, also when it ended in the middle of its first
turn. If resuming doesn't work, SpaceMan starts control in a **new session**, with its original prompt and a note that says
so. That is when the resumed run ends before it starts working, or when the session was resumed twice without finishing a turn,
also by auto-start or a person. A resumed run cut off from outside before it works, for example by a lost node or a
restart of the node agent, doesn't give the session up at once, and one whose program never started isn't counted. Recovery is
bounded: after three restarts within an hour, not counting that new session, SpaceMan stops and raises an urgent [human action](./human-actions), "Control keeps stopping", with the
steps to check. A control run that an operator stopped, or one in a paused space, is never restarted.

An operator **restarts control** by stopping its run (Runs, or `spaceman run stop`) and launching control again:
SpaceMan never restarts a run an operator stopped, and a second control run is refused while one is wanted. With
auto-start on, the next waiting work starts a stopped control again. Turn auto-start off to keep it stopped.

A restart takes the model and settings the same way as auto-start above: the role's and profile's current ones, except
what a launch chose over them. The same holds when a run resumes after a [usage limit](./usage-limits). If a profile
has no model, a resumed Claude session keeps its last model (`--resume` without `--model`).

A restart resumes the session only when the run had started working. Before that there is no conversation to resume.

## Diagnostics

A **diagnostic** run (kind `diagnostic`, or a space role of that kind) investigates a space without being a worker. Launching
one needs `run:diagnose` on top of `run:control`; operators and admins hold both, viewers neither. The launch is
audited with its kind like every launch. Control cannot launch diagnostics: its tool starts workers only.
