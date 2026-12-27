# When an account runs out

A claude.ai subscription has a 5-hour window and a weekly window. When a Claude Code run uses one up, Claude Code ends
the turn and refuses new requests until the window resets. A Harbor Pilot gateway does the same when every account it
could route to is exhausted, or when a budget blocks. SpaceMan notices this and **holds the account**, so no new run is
started into the same limit. With usage-limit failover on, it first tries to **move the run to another account** of its
pool and continue the same session there ([moving a run](#moving-a-run-to-another-account)). Otherwise (no free account,
a reset within 15 minutes, no session to resume, or the daily move budget spent) it waits and does three things:

- It keeps a short wait **alive** and **parks** a long one, keeping the run's session and task.
- At the reset it **resumes** parked runs with their conversation.
- It **tells control and the people** of the space, once each.

The waiting design is recorded as ADR-0079 and the switching design as ADR-0090 in the [decision log](/security/decisions).
Before you rely on it, read [what isn't covered](#what-isn-t-covered): no real usage limit has been observed on a
SpaceMan run yet, and moving a run between two real accounts is not verified.

## What SpaceMan notices

The node agent watches each Claude Code run. When the run goes idle, reports an error or ends, the agent reads the new
records of the run's transcript. It reads only typed fields, never the screen and never message text, so a change in
Claude Code's wording can't mislead it.

- **A subscription limit** comes as a record that names the limit and, usually, its reset time and kind: the 5-hour
  window, the weekly window, the weekly Opus or Sonnet window, or overage. In more than half of the waits examined,
  Claude Code took another path that names neither a reset time nor a kind. SpaceMan then knows only that the run is at
  "a usage limit".
- **A gateway limit** comes as Harbor Pilot's refusal: "no eligible account is available" when the accounts are
  exhausted, or the name of a used-up budget. Neither names a reset time.
- **The limit clears** when Claude Code records the reset or continues by itself, or when a later reply uses tokens.

Only Claude Code runs are watched, and only by a node agent of this release or later (protocol minor 12). An older node
agent reports nothing, and its runs behave as before. Nothing from the transcript other than the kind and the times
reaches central or its logs.

A node agent at protocol minor 13 or later also reports the latest non-limit failure class Claude Code gave the run (for example `authentication_failed` or `billing_error`), which the run shows next to its state, and fills a missing reset time on a wrap-up limit from the status line's rate-limit window (bounded like any reset). A node below minor 13 sends neither.

## The account is held

A run at its limit opens a **hold** on the account it used (or on the Harbor Pilot connection, or on the project of a
used-up budget). While the hold is open:

- **Launches on that account are refused**, in every space bound to it, with `rate_limited` and the time the hold lets
  launches through again, in UTC. A weekly Opus or Sonnet limit holds the account for every model.
- **Control isn't restarted into the limit.** If control can't start because of a hold, starting it on new work waits
  until the reset.
- **Other spaces see a shared hold.** A space whose account another space found exhausted lists the hold as *shared*,
  without the other space's details.

The hold ends at the reset, when any run on the account makes progress again, when a node reports the limit cleared, or
when someone clears it. When the reset time is unknown, SpaceMan lets **one** launch through from time to time to see
whether the account works again: after an hour, then two, four and so on, at most every **usage-limit keep-alive**
(6 hours by default). A launch that hits the limit again moves the next try on; one that gets a reply clears the hold.

**Failover** is off by default. Turn on `usage_limit_failover` for a space, and a launch whose account is held uses
another account bound to the space for the same harness that isn't held. A space routed through Harbor Pilot never
falls back to a direct account.

## Accounts and pools

A space's **pool** for a harness is the set of accounts bound to the space for that harness. Each binding has a
**priority** (lower first, default 100) that orders the pool. Set bindings and priorities with
`spaceman account set-space --space <space> --account <id> --priority <id>=<n>`, or with the API.

**Pools apply while usage-limit failover or the [headroom gate](#launch-headroom-gate) is on.** With both off, a run
keeps the account it was launched on, and role pools are ignored. With either on:

- the space's pool is its bindings for the harness, in priority order;
- a **role pool** replaces that for one role: a run of that role uses only the pool's accounts, in priority order, and
  each of them must also be bound to the space. A role without a pool uses the space's bindings. A limit-wait resume
  or a relaunch SpaceMan makes itself never uses an account outside the role's pool. Set a role's pool with
  `spaceman account pool set --space <space> <role> --account <id> … --priority <id>=<n>`; setting it with no
  `--account` removes the pool, so the role uses the bindings again. A pool never widens for a limit-wait resume, a
  relaunch or a failover move: those never use an account outside it. An account a launch names is kept unless failover
  is on and it is held, or it fails the headroom gate.

An account is **eligible** for a launch, a resume or a switch when it is enabled, bound to the space, and of the run's
harness. With failover on, it must also have no open hold in any space; with the headroom gate on, it must pass the gate
for a new run (below). A launch with no role pool uses the space's default account when that is eligible. A space with
several accounts and no default still needs the launch to name one (or a role pool). Otherwise, and for a role pool,
eligible accounts are taken in priority order, then by the fewest live runs on the account, then by binding order. A
switch ignores the default and takes the pool order (priority, then the fewest live runs, then binding order). Account
utilisation is not part of that order yet. A switch never moves a run to an account that is held.

The latest 5-hour and 7-day windows of each account (from the status line) are shown on the usage API and in the CLI.
They decide which account a new run may start on only when the headroom gate is on; see [the headroom gate](#launch-headroom-gate).

## Moving a run to another account

With failover on, a run that reaches its usage limit also **moves to another account** of its pool (the space's
accounts for the harness, or the role's pool, in priority order) instead of waiting, and continues the **same
session** there:

- SpaceMan waits for the run's next idle point (at most 10 minutes; a run still busy then is interrupted), stops it,
  and at once starts a new run of the same instance on the next account that isn't held, with `--resume` of its
  session and a note that it was moved. The task follows the new run. Background shells and subagents of the old
  process end with it.
- It doesn't move when the account resets within **15 minutes** (`usage_limit_wait_if_reset_within`): it waits as
  described below. An unknown reset counts as further away.
- It doesn't move when no other account of the pool is free, when SpaceMan has no session of the run to resume, or when
  the instance has already moved **6 times** in 24 hours (`usage_limit_switch_max_per_day`). It waits instead.
- **Adding an account helps at once.** When you bind another account to the space, enable one, add one to the role's
  pool, change the pool's order, clear an account's hold, or turn failover on (runs that hit their limit while it was off
  have no move recorded), SpaceMan re-checks the space's runs at their limit right
  away: a parked run resumes on the newly usable account within seconds instead of at its reset, and a run kept alive
  at its limit moves to it at its idle point. The same rules apply as for any move (the role's pool, the daily budget,
  a reset that is within the wait window, holds, the headroom gate), and nothing moves with failover off. Control gets one message saying why.
- Control gets one message per move, naming both runs and both accounts, instead of the "parked" and "resumed"
  messages. Control itself is moved like any other run.
- If the new run ends before it starts working, it is started once more in a fresh session on the new account. If the
  new account is at its limit too, the run moves again (within the daily budget) or waits.

Every move is recorded with its outcome (succeeded, failed, fell back to waiting, cancelled), audited and published as
`fleet.account_switch.*` events. Claude Code only; Codex runs aren't moved yet.

### Moving back after the reset

A run that a usage limit moved to a stand-in account doesn't stay there for good. Once its **original account** has
reset, SpaceMan moves the run **back** to it (cause `switch_back`, shown as "Switched back"), so the pool's order, your
preferred account, applies again and the stand-in isn't used up too. It is on by default; turn it off per space with
`usage_limit_switch_back` (see [Settings](#settings)). It only applies while failover is on.

The same goes for a run that **started** on a stand-in because its account was held when it launched (failover chose
another account of the pool): typically control, started for waiting work while the default account was at its limit.
And when SpaceMan itself starts control again (after its session ended, or for new work) or resumes a parked run, it
starts on the original account if that can take it (not held, through the headroom gate); otherwise it stays on the
stand-in until it can go back. An account a person or an agent named for the launch is kept.

- **Only between turns.** A run is moved back only at an idle point: its turn has ended and it is not working, waiting
  on background tasks or at a dialog. A busy run is never interrupted for it. A run that sits idle goes home within
  10 minutes of its original account becoming usable, and right at the reset (plus 2 minutes) when that was the last
  thing missing.
- **The origin, in one move.** A run moved from A to B and then to C goes back from C straight to A, never to B. The
  note it gets says SpaceMan moved the session back to its original account, whose usage limit has reset; it continues
  the same session with `--resume`, like any move, and its task follows.
- **When the original account is ready.** Its usage-limit hold, in any space, has reset (a hold with no known reset
  blocks until it is cleared), and it still passes the same checks as any move target: bound to the space, enabled, in
  the role's pool, not held, and through the launch headroom gate. Other accounts of the pool never stand in: when the
  original isn't ready, the run stays where it is. If it stops being ready after the run was parked, the move falls
  back and the run resumes at once on the account it was on.
- **What never triggers it.** A run an operator moved, a run a switch-back already brought home, a run that was
  started on another account since, a run on an account a person or an agent named, and a run through Harbor Pilot
  are never moved back. Nor is a run that is busy,
  at a limit of its own (the ordinary switch away applies), without a session to resume, at an open dialog, or under
  a terminal takeover.
- **No ping-pong.** One switch-back per agent instance in **6 hours**, longer than a five-hour window, counted from its
  last one, including one that fell back. A switch-back also counts toward the daily budget
  (`usage_limit_switch_max_per_day`) and doesn't start when it is spent. If the original account limits again, the
  ordinary move away applies and starts a new chain there.
- **Recorded like any move.** The switch has its own row (cause `switch_back`, with the origin), audit
  (`account.switch_*`, with the cause), the `fleet.account_switch.*` events with `cause`, and one message to control.
  People aren't told. In the web UI the account switches list shows it as "Switched back", and `spaceman limits
  switches` has a `CAUSE` column.

## A refused account or an API error

Claude Code says why a turn stopped. Besides usage limits, SpaceMan acts on these (ADR-0111):

- **The account was refused**: `authentication_failed` (for example an expired or revoked OAuth token),
  `oauth_org_not_allowed`, `account_on_hold` or `billing_error`. With failover on, SpaceMan puts the account on hold (no
  run starts or resumes on it, in any space) and moves the run to another eligible account of its pool, the same way as
  at a usage limit: the role's pool, the daily switch budget, holds and the headroom gate apply. Control hears about it
  once. When no account can take the run, the run stays idle where it is, and control and the space's people are told.
  The hold ends when an operator clears it, when the account's secret is rotated (edit the account with a new secret),
  when another run on the account shows it works (its next turn starts at least 30 seconds after a turn that stopped
  with no error), or after 6 hours at the latest. The refused run's own turns never end it, so when the refused run is
  the only run on the account, the hold waits for the 6-hour expiry, a secret rotation or an operator. When the hold
  ends, waiting runs that need the account are rechecked at once, and a refused run waiting because no account could
  take it resumes as soon as its pool gains one. With failover off nothing is held or moved: control is only told. Runs
  through Harbor Pilot are not affected.
- **A temporary API error**: `overloaded` or `server_error`. Nothing is held or moved; these are usually the provider's.
  A run still idle `usage_limit_failure_retry_after_minutes` (default 5) later gets one prompt asking it to continue,
  typed when it is idle; at most two per episode, after which control is told once. An episode ends only when a turn
  is seen to finish without an error (the next turn starts with none stored); a retry turn that fails again continues
  the same episode.
  A prompt the node refuses doesn't count as a retry: it is sent again after the same time, and after three refusals
  control is told. A prompt that may or may not have been delivered counts and is not sent again.
- **A verification is needed**: `verification_required`. Only a person can do it; control is told once.
- **Any other error, or a run nothing continues**: when a run stays stopped at an error and no retry, account switch, usage
  limit wait or restart is pending, control is told once for that turn, about two minutes later. This also covers a temporary
  error while retries are off, and a run stopped by a 401 at Claude Code's sign-in prompt (status `blocked`, kind `auth`),
  where nothing is typed. About control's own run the space's operators get a message instead. Control can message the run: a Claude Code run stopped at an error is at its prompt, so a
  message wakes it.

Both typing the retry prompt and waking such a run with a message need a node agent newer than v0.1.30: an older one refuses
to type into a run stopped at an error. Control is still told then.

## When the whole pool is at its limit

With failover on, when every account of the run's pool (its role's pool, or the space's bindings) has a hold that hasn't
reset, there is no account to move to. The run then waits for the pool's **earliest reset**, not its own account's. An
account whose hold has no known reset counts as still limited and is left out of that earliest reset. When no reset in
the pool is known, the wait uses the usual time, and the run is tried again then. This section applies only with
failover on.

Control gets one message naming the pool's accounts and when the run resumes. The people get one informational human
action per space, harness, role and limit window, titled *Every claude-code account of the `<role>` pool is at its
usage limit*. It isn't raised for a single limited account, for a pool that still has a free account, or for a
move. A notice that can't be raised before its window passes is dropped, so it never announces a reset that has
already happened.

## Launch headroom gate

The setting `usage_limit_min_headroom_percent` (0 to 100, default 0: off) keeps a **new** run off an account that is
nearly full. An account fails the gate when one of its windows with known usage leaves less than that percentage free
(100 minus the used percentage; exactly at the threshold passes). It applies to:

- a launch,
- a resume of a parked run, with or without its session, including a switch's resume,

and **never to a running agent**: nothing is moved because of the gate. Gateway (Harbor Pilot) runs use no account and
are not gated.

When the gate is on:

- **The next eligible account is chosen.** The launch keeps its named or default account if that passes, otherwise
  takes the first of the rest in the usual order (priority, then the fewest live runs, then binding order); the gate
  removes the failing accounts from the pool. The role's pool applies even when failover is off.
- **If none qualifies, the launch is refused** with `rate_limited` and the earliest reset of the failing accounts'
  fullest windows. The refusal lasts at most an hour from now: a window's usage older than an hour no longer counts.
  Parked runs retry two minutes after a known reset and control retries at it; with no known reset, both retry in an
  hour. An interactive launch gets the refusal at once. A window that has reset counts as free.
- **Accounts with no known usage are not refused.** The gate reads the usage ledger; if the ledger can't be read, it
  **fails open** and the account stays eligible.

Turn it on with `usage_limit_min_headroom_percent`, per space or as an installation default
([Limits and budgets](./limits)). Set it back to 0 to turn the gate off.

## Short waits: kept alive

When the reset is at most the **usage-limit keep-alive** away (`usage_limit_keep_alive_max_minutes`, 6 hours by
default), or unknown, SpaceMan leaves the run's process alone, and Claude Code usually continues by itself after the
reset (a gateway run is different; see [below](#runs-through-harbor-pilot)). Meanwhile the run:

- doesn't count against the space's concurrency limit, so another run can start, but still counts against the node's
  capacity, because its process is still running there;
- gets no notices: messages to it wait until the limit clears;
- if it is control, isn't stopped as idle.

## Long waits: parked

A run isn't kept alive for longer than the keep-alive. When its reset is further away than that (a weekly limit),
SpaceMan stops it at once; when the limit is still open after the keep-alive, it stops it then. A run that ends at its
limit, or whose node is lost while it waits, is treated the same way. The run is **parked**: its process ends, but its
session and its task are kept, and a **wait** brings it back.

- **At the reset** (2 minutes after it, or at the hold's next try when the reset time is unknown), SpaceMan resumes the
  run as a new run of the **same instance**, resuming its conversation (`--resume`), with a short prompt saying the
  limit reset. Its task now points at the new run. Control comes back first, then the oldest waits, a few at a time,
  so a reset doesn't start every waiting run at once.
- **If it can't resume yet**, the wait keeps waiting: the space is paused, its node isn't connected, the space is at its
  run limit, or the account is still held. A resume never stops another run to make room. When the node connects again
  or the space resumes, waiting runs resume at once.
- **If the resume fails** (the run ends without ever having worked), SpaceMan tries once more in a fresh session with the
  run's original prompt, and control is told. A run that worked and ends later, also before finishing its first turn, is
  an ordinary end. A worker whose task is by then no longer running, or no longer its own, is
  not tried again.
- **If the space moved to another node** since, the conversation can't be carried over (sessions stay on their node):
  the run starts a fresh session there with its original prompt and a note, and control is told.
- **After the maximum wait** (`usage_limit_max_wait_hours`, 7 days by default), SpaceMan gives up on a worker or
  diagnostic run: its task goes back to the queue, ready and unassigned (a task in review stays in review), and control
  is told. Control itself is never given up on.
- **Launching another control replaces a parked one, once it is running.** The parked one's wait then ends as
  superseded: the old session isn't resumed at the reset, and later work starts the newer control. A launch that is
  refused or fails to start changes nothing; while one is still starting, a due resume waits for it.
- A wait ends without a resume when its task is finished, cancelled, back in the queue or given to another run, or when
  the space is archived.

KB support and dreamer runs are neither stopped at the keep-alive nor parked: their schedulers start them when needed.

## Runs through Harbor Pilot

A gateway run's limit names no reset, so SpaceMan **estimates** one from Harbor Pilot itself:

- **Exhausted accounts:** the earliest reset among the accounts Harbor Pilot's quota board shows as unavailable. The
  board lists every account of the Harbor Pilot installation, not only the ones the space's plan uses, so this is an
  estimate. A run may resume early, hit the limit again and be parked again, or resume up to 15 minutes late.
- **A used-up budget:** the budget's period end.

SpaceMan reads Harbor Pilot again every 15 minutes, and at once when a space subscribed with the Harbor Pilot quota
event template receives `quota.window.recovered`. When the account it waited for is available again, or the budget no
longer blocks, the hold clears and parked runs resume. If that account's reset moves later instead, the estimate moves
with it. Launches refused meanwhile say "until about …" with the estimate.

This needs the connection's service-principal token (`usage.read`; see
[Harbor Pilot gateway](/operators/harbor-pilot)). Without it, or while Harbor Pilot names no reset, the hold is tried
from time to time like any hold with an unknown reset. A gateway run is kept alive for at most 30 minutes before it is
parked, because Claude Code doesn't wait for a gateway by itself.

## Harbor Pilot is for third-party models only

Harbor Pilot routes a run's model traffic through a gateway, for **third-party models**. Subscription accounts don't
go through it, and account switching and pools don't apply to it: a gateway run is never moved to another account, and
a space routed through Harbor Pilot never falls back to a direct account. A gateway run that reaches its limit follows
[the gateway's own rules](#runs-through-harbor-pilot). Choosing a Harbor Pilot route per role, to pick a cheaper model,
isn't built yet.

## Usage page, API and CLI

In the web UI, a space's **Usage** page charts its tokens, and its **Accounts** page has the pools, the windows of the
accounts and the switches ([Accounts and usage in the web UI](#accounts-and-usage-in-the-web-ui)). The space overview
has a small usage totals card, and the Limits page's **Usage limits** card and each run's usage card stay too. The same
figures are on the API and in the CLI:

- **Usage over time** (tokens first; the cost is a list-price estimate, labelled as one):
  `GET /api/v1/spaces/{space_id}/usage/series` (group by `role`, `account`, `model` or `harness`),
  `GET /api/v1/accounts/{account_id}/usage` (group by `space`, `role` or `model`, in the spaces you can read), and the
  space and run totals `GET /api/v1/spaces/{space_id}/usage` and `GET /api/v1/spaces/{space_id}/runs/{run_id}/usage`.
  CLI: `spaceman usage space`, `spaceman usage account <account>`, `spaceman space usage`, `spaceman run usage`.
- **Windows:** `GET /api/v1/accounts/{account_id}/windows` and `GET /api/v1/spaces/{space_id}/account-windows`. CLI:
  `spaceman account windows <account>` and `spaceman account space-windows --space <space>`.
- **Pools:** `GET /api/v1/spaces/{space_id}/account-pools` and `PUT /api/v1/spaces/{space_id}/account-pools/{role}`
  (requires `If-Match` with the space's `accounts_version` from the GET; the CLI sends it for you). CLI:
  `spaceman account pool list` and `spaceman account pool set`.
- **Bindings and priority:** `PUT /api/v1/spaces/{space_id}/accounts`, or `spaceman account set-space`.
- **Holds and waits:** `spaceman limits holds` and `spaceman limits waits` for a space, `spaceman account holds` for an
  account in every space.

A space's usage needs the permission to read its runs. The account views count only the spaces you can read, so they
never include another space's rows.

## Who is told

**Control** gets one message when one of its runs is kept alive at its limit and one when the limit clears; one when a
run is parked, saying when it resumes and when its task would be given back; and one when it resumes or is given up.
Don't relaunch or reassign a parked run's task: its wait brings it back. See
[Control and workers](./control).

**People** are also told when a control run stays at an open limit 15 minutes after its known reset with no park, wait or
account switch scheduled: one notice per limit window (see [Control and workers](./control)). **People** are otherwise told about two things: a long wait for one account, and a whole pool at its limit (see
[above](#when-the-whole-pool-is-at-its-limit)). For a long wait, when an account (or the Harbor Pilot gateway) is held until a reset more
than **12 hours** away (`usage_limit_notify_after_hours`), typically a weekly limit, the space gets one **human action**:
an informational message from SpaceMan ("Usage limits") with normal priority, in the space's Needs-you list. It names
the account, the reset time, and how many runs (and tasks) are waiting on it, and says what you can do (below).

There is one such action per space and limit window, however many runs hit the limit and however often they report it.
A 5-hour wait raises none. A hold whose reset time is unknown raises none either, since nobody knows the wait is long.
Set the limit to 0 to turn the notice off for a space.

**Subscribers** of SpaceMan's own events get `fleet.usage_limit.reached` and `fleet.usage_limit.cleared` once per hold
([Publishing SpaceMan events](./publishing-events)).

## Accounts and usage in the web UI

A space's **Accounts** page holds everything about its pool:

- **Pool order**: the space's accounts per harness in failover order, and a **role pool** per role (add, remove, move;
  a role with a pool uses those accounts only). Saving needs an installation admin (`account:write`); `spaceman pool` and the API
  (`put-space-role-pool`) do the same.
- **Account switching** settings: usage-limit failover, how close a reset must be for a run to wait instead of
  moving, moves per day, switching back to the original account after its reset, and the launch headroom gate. They are the space limits listed under Settings, edited in
  place.
- **Account windows**: the 5-hour and 7-day windows of each bound account as the last run on it reported them, with
  the reset and how old the figure is. A percentage is an observation, not a live reading: one older than an hour, or
  past its reset, says it may be out of date, and an account no run has reported for shows no bar.
- **Account switches**: where runs moved (or waited instead, and why), and those that switched back to their original
  account, labelled "Switched back", with links to both runs. A run's own page says "Moved to account ...",
  "Switched back to its original account ..." or "Continued from the run on account ...".

<Shot name="space-account-pools" alt="A space's Accounts page: account windows with usage bars, the pool order per harness, a role pool, the account switching settings and the recent account switches" caption="A space's Accounts page" />

The **Usage** page charts the tokens the space's runs used per hour or day, stacked by role, account, model or harness,
with a table of the same numbers. Tokens come first; the cost is the harness's own list-price estimate, labelled as
one, and never a bill. Only usage that runs reported is counted, and buckets are UTC.

<Shot name="space-usage-page" alt="A space's Usage page: tokens per day stacked by role over the last seven days, the totals with an estimated cost, and a table per role" caption="A space's token usage" />

The sidebar's **Usage** page (`/usage`) shows the same across every space you can read, over 24 hours, 7, 30 or 90 days,
grouped by space, account, model, role or harness. Select an account, model or harness in the table to filter by it; the
range, grouping and filters are in the URL. Runs whose usage the ledger does not hold (Codex, and runs with only Harbor
Pilot figures) are listed as **not counted**, because their usage is missing, not zero. An **Accounts** section shows each
account's 5-hour and 7-day window and its open usage limits.

<Shot name="usage-page" alt="The Usage page across spaces: tokens per day stacked by space, totals with an estimated cost, a note on runs that are not counted, a table per space and the accounts' windows" caption="Usage across spaces" />

## What you can do

Usually nothing: if the work can wait, the waits bring it back. Otherwise:

- **Look.** A run at its limit shows the limit and its reset time ("at usage limit"), and a parked run says so. The
  space's **Limits** page has a **Usage limits** card: the held accounts with until when, and the waiting runs with
  when they resume and when they would be given up. Times are in your time zone, with UTC in the tooltip.
- **Resume a run now** (**Resume now**, `spaceman limits resume <wait>`). The usual launch checks apply, so a resume on
  a held account is still refused.
- **Give a run up now** (**Release**, `spaceman limits release <wait>`). A worker's task goes back to the queue.
- **Clear a hold** when you know the account works again (**Clear**, `spaceman limits clear <hold> --space <space>`).
  This clears it in your space only: launches on the account stay refused while another space still holds it. With
  `account:write`, **Clear in every space** (`spaceman account clear-holds <account>`) clears the account's holds in
  all spaces.
- **Add capacity:** bind another account of the same harness to the space and turn on usage-limit failover. To keep a
  role on its own accounts, give it a [role pool](#accounts-and-pools).

Resuming, releasing and clearing in a space need the permission that launches runs there (operators and admins), and
each is audited. `spaceman limits holds`, `spaceman limits waits` and `spaceman limits switches` list a space's holds, waits and account switches.

## Settings

| Limit | Default | Bounds | What it does |
|---|---|---|---|
| `usage_limit_keep_alive_max_minutes` | 360 | 1–1,440 | longest wait kept alive; also the longest gap between tries of a hold with an unknown reset |
| `usage_limit_max_wait_hours` | 168 (7 days) | 1–720 | how long a parked worker or diagnostic run waits before its task goes back to the queue |
| `usage_limit_notify_after_hours` | 12 | 0–720 (0: never) | how far away a reset must be for the people notice |
| `usage_limit_failover` | off (0) | 0 off, 1 on | use another unheld account of the same harness, and move a limited run to one |
| `usage_limit_wait_if_reset_within` | 15 | 0–1,440 minutes | a reset this near is waited for instead of moving the run |
| `usage_limit_switch_max_per_day` | 6 | 0–50 (0: never move) | moves per agent instance in 24 hours |
| `usage_limit_switch_back` | on (1) | 0 off, 1 on | move a run that a usage limit moved away (or that failover started elsewhere) back to its original account once that has reset, at an idle point, and restart control there; applies only with failover on. At most one per instance in 6 hours; counts toward `usage_limit_switch_max_per_day` |
| `usage_limit_failure_retry_after_minutes` | 5 | 0–240 (0: never) | how long a run stays idle after a temporary API error before SpaceMan types one prompt asking it to continue (see [A refused account or an API error](#a-refused-account-or-an-api-error)) |
| `usage_limit_min_headroom_percent` | 0 (off) | 0–100 | a new agent does not start on an account when a window with known usage has less than this percentage free: it takes the next eligible account of its pool, or the launch is refused until the earliest reset. An account with no known usage is not refused, and running agents are never moved for it |

They are space limits like any other: installation defaults in the `limits:` section of the configuration file,
overrides per space ([Limits and budgets](./limits)).

## What isn't covered

- **No real usage limit has been observed on a SpaceMan run.** A real subscription limit can't be forced in a test.
  Every test of this feature is simulated: scripted node reports, a fake harness, a fake clock and a fake Harbor Pilot.
  The gateway side was also checked against a real Harbor Pilot demo installation, with a scripted node. Resuming a
  real parked session is not verified. Resuming a session under another real subscription account has been seen to work
  in production.
- **Switching isn't verified with two real accounts.** A move, its resume under another account and a whole pool at its
  limit are tested with simulated accounts and a scripted node only. Of this, only resuming a session under another real
  subscription account has been seen to work, in production.
- **A move ends the old process.** Background shells and subagents of the old run end with it, and the new run's prompt
  cache starts cold, which costs an extra uncached request.
- **The headroom gate is simulated only.** It reads the windows that the status line reports, which only a
  subscription account's Claude Code run provides; an account with no windows is never refused. Its waits rely on the
  one-hour window age, so a window that stops being reported ends the refusal within the hour.
- **Pool order ignores utilisation.** Priority, then the fewest live runs, then binding order decide; the 5-hour and
  7-day windows are shown, and the headroom gate can refuse an account, but they don't rank the pool.
- **Codex isn't covered.** Codex runs are never detected at their limit, so they are neither kept alive nor parked, and
  they open no hold. A Codex launch through a Harbor Pilot connection that a Claude Code run found exhausted is still
  refused while the hold is open.
- **A gateway reset is an estimate**, from the whole Harbor Pilot installation's quota board.
- **Claude Code's transcript format is undocumented.** If it changes, detection stops and runs behave as they did before
  this feature: nothing is held or parked.
- **A run's own transcript can hold its account.** A forged record can block an account for at most 8 days; operators
  can clear the hold, and any progress on the account clears it.

The full list is in [Known limitations](/reference/limitations#usage-limits).
