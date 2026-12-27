# Events and subscriptions

Spaces can receive events from [Pulse](https://github.com/aurimasniekis/go-pulse), for example GitHub issue and pull
request events published by go-pulse-github. Each matching event becomes an item in the space's [inbox](/guide/inbox).

```mermaid
flowchart LR
  G["go-pulse-github"] -->|"publish evt.github.…"| P[("Pulse: JetStream EVENTS")]
  P -->|"durable consumer sm-… (space A)"| S1["subscription in space A"]
  P -->|"durable consumer sm-… (space B)"| S2["subscription in space B"]
  S1 -->|"validate, filter, render"| I1["inbox of space A"]
  S2 -->|"validate, filter, render"| I2["inbox of space B"]
  S1 -.->|"invalid"| Q["quarantine"]
```

Three things are configured separately:

- **Connections** say how to reach Pulse: its URL and the `.creds` Pulse issued for SpaceMan. Credentials are stored
  encrypted and never shown again. Administrators manage them under **Events → Connections**.
- **Templates** are a shared catalog. A template says which subjects to consume, which events to accept (payload filters
  and an optional JSON Schema) and how to present an event as an inbox item: title, Markdown body, instructions for the
  space's control agent, correlation and urgency. Published versions never change.
- **Subscriptions** bind a template version to a space with variable values, for example the GitHub account and the
  repository. Spaces can also use a custom definition instead of a template.

<Shot name="events-catalog" alt="Events page with the built-in GitHub issues and pull requests templates" caption="The template catalog" />

## Built-in GitHub templates

The built-in templates follow the go-pulse-github v0.1.0 event contract, where subjects are
`evt.github.<account>.webhook.<event>.<action>`. The repository is not part of the subject, so `account_key` is the
subject token and the repository is a payload filter on `repository.full_name`. Each template page can test the
definition against a sample event; the GitHub issues template is pre-filled with the event go-pulse-github builds for
its `issues_opened` fixture.

| Template | Subject (after `evt.github.<account>.webhook.`) | Accepts | Urgency | Correlation |
|---|---|---|---|---|
| `github-issue` | `issues.*` | every issue action (opened, edited, closed, reopened, assigned, labeled, …) | normal | `github:<repo>#<number>` |
| `github-pull-request` | `pull_request.*` | every pull request action (opened, synchronize, edited, closed and merged, reopened, ready_for_review, review_requested, …); version 2 can drop `synchronize` and `edited` | normal | `github:<repo>#<number>` |
| `github-pr-comment` | `issue_comment.created` | new comments in a pull request's conversation | normal | `github:<repo>#<number>` |
| `github-issue-comment` | `issue_comment.created` | new comments on issues that are not pull requests | normal | `github:<repo>#<number>` |
| `github-pr-review` | `pull_request_review.submitted` | submitted reviews: approved, changes requested, commented | normal | `github:<repo>#<number>` |
| `github-pr-review-comment` | `pull_request_review_comment.created` | new inline comments on a pull request's diff | normal | `github:<repo>#<number>` |
| `github-workflow-run` | `workflow_run.completed` | completed GitHub Actions runs; by default only `failure`, `timed_out`, `cancelled`, `startup_failure` | high | `github:<repo>@<head sha>` |
| `github-workflow-run-progress` | `workflow_run.*` | every workflow run action (requested, in_progress, completed), **facts only**: it never makes an inbox item; it only tells event waits (`spaceman_wait_for`) that a re-run is underway, so a wait does not report the previous attempt's conclusion. Subscribe it next to `github-workflow-run` | none | none |
| `github-check-suite` | `check_suite.completed` | completed check suites of any CI app; the same default conclusions | high | `github:<repo>@<head sha>` |

Variables:

| Variable | Templates | Meaning |
|---|---|---|
| `account_key` | all, required | the monitored account configured in pulse-github (the subject token) |
| `repository` | required in `github-issue` and `github-pull-request` version 1, optional in the others | only this repository, as `owner/name` |
| `owner` | all but `github-issue` and `github-pull-request` version 1 | only repositories of this owner |
| `exclude_author` | all but `github-issue` and `github-pull-request` version 1 | ignore events by this login, for example the space's own agent account (agents push to and comment on pull requests too) |
| `ignore_updates` | `github-pull-request` version 2 | `true` ignores new commits pushed to a pull request (`synchronize`) and edits of its title, body or base (`edited`) |
| `include_bots` | comment and review templates | `true` keeps events by bot accounts; by default they are ignored |
| `exclude_bots` | CI templates | `true` ignores runs a bot triggered; by default they are kept, since a bot's pull request can fail CI too |
| `include_successes` | CI templates | `true` accepts every conclusion, including `success`, `neutral` and `skipped` |
| `app` | `github-check-suite` | only suites of this GitHub App (its slug, e.g. `github-actions`) |

Notes on choosing templates:

- Comments on issues and on pull requests are the same GitHub event, so the two comment templates split it; subscribe
  to both to hear about every comment.
- A review with inline comments arrives as one review and one review comment per inline comment. Subscribe to
  `github-pr-review` alone for one item per review.
- GitHub Actions runs also produce a check suite, so `github-workflow-run` and `github-check-suite` overlap for Actions;
  use `github-check-suite` with `app` for another CI, or the workflow run template for Actions' run details. Both
  correlate on the commit, so reruns of a commit and both templates group together.
- Edits and deletions are other actions and match none of the comment, review or CI templates. A GitHub redelivery is
  the same event and creates nothing new.
- Untrusted text stays out of item titles: titles hold only the repository, number, login, review state, CI
  conclusion and a short commit SHA. Issue and pull request titles, comments, file paths and workflow and branch names
  appear only in the body and the raw payload attachment, and instructions never contain event text.

`github-pull-request` has two published versions. Version 2 (ADR-0072) adds the optional `owner`, `exclude_author`
and `ignore_updates` filters, makes `repository` optional, and moves the pull request title from the item title to
the body. Its subject is version 1's, so a version 1 subscription's variables work with it unchanged. Subscriptions
that follow the latest version moved to it when central started on this release; pinned ones stay on version 1 until
you switch them.

### Ignoring your own agent's pull requests

A space's agents push to and edit their own pull requests all the time, and with `github-pull-request` version 1 each
push (`synchronize`) and each body edit (`edited`) becomes an inbox item that wakes control. To keep only what people
do, plus the lifecycle events your agents cause (opened, closed and merged, ready for review), set `exclude_author` to
the agent's GitHub login and `ignore_updates` to `true`. `exclude_author` drops every event the agent caused;
`ignore_updates` drops every push and edit, whoever made them. Use either or both.

Find the subscription and the template versions first:

```sh
spaceman event subscription list --space <space>
spaceman event template list                      # github-pull-request's newest version ID
spaceman event template get <template-id>        # every version's ID
```

**With version 2** (this release or later), switch each pull request subscription. `--var` replaces all variables,
so repeat `account_key` and `repository`:

```sh
spaceman event subscription update --space <space> <subscription-id> \
  --template-version <github-pull-request version 2 ID> --follow latest \
  --var account_key=<account-key> --var repository=<owner>/<repo> \
  --var exclude_author=<agent-login> --var ignore_updates=true
```

**Without version 2** (v0.1.0-rc.9 or v0.1.0), create a custom template with exactly version 2's definition and
point the subscription at it. Save the definition (shown under **Events → Templates → GitHub pull requests**,
version 2, on an upgraded instance; or copy it from `internal/events/template/github.go`, `GitHubPullRequestV2`) as
`github-pull-request-quiet.json`, then:

```sh
spaceman event template create github-pull-request-quiet --name "GitHub pull requests (quiet)" \
  --definition-file github-pull-request-quiet.json
spaceman event template get <new template-id>     # the draft's version ID
spaceman event template publish <draft version-id>
spaceman event subscription update --space <space> <subscription-id> \
  --template-version <quiet version-id> --follow pinned \
  --var account_key=<account-key> --var repository=<owner>/<repo> \
  --var exclude_author=<agent-login> --var ignore_updates=true
```

In the web UI, an administrator can create and publish the template under **Events → Templates**: **New template**,
paste the definition, test it against a sample event, then **Publish v1**. The UI can't change an existing subscription's
template or variables yet, so use the CLI or the API (`PUT /api/v1/spaces/{space_id}/subscriptions/{subscription_id}`)
for that. A new subscription made in the UI instead gets a new durable consumer and needs its own Pulse grant.

The subject stays the same either way, so the durable consumer, its Pulse grant and its cursor are unchanged. Check
the result with `spaceman event subscription get --space <space> <subscription-id>`: it shows the template version
and the variables, and the next pushes appear under **Deliveries** as filtered (`actor.login` or `github.action`).

To hear about CI failures instead of every push, add a `github-workflow-run` subscription. By default it accepts
only `failure`, `timed_out`, `cancelled` and `startup_failure`:

```sh
spaceman event subscription create --space <space> --name github-ci-failures --connection <connection-id> \
  --template-version <github-workflow-run version ID> \
  --var account_key=<account-key> --var repository=<owner>/<repo>
```

It has a new subject (`evt.github.<account-key>.webhook.workflow_run.completed`), so the Pulse operator must add the
grant the subscription page shows before it delivers anything.

<Shot name="event-template" alt="GitHub issues template with its definition and an accepted sample test" caption="Testing a template with a sample event" />

::: v-pre
Templates are data, not code. Placeholders such as `{{data.repository.full_name}}` read the event, its payload and the
subscription's variables, with a few filters (`default`, `truncate`, `json`, `upper`, `lower`, `oneline`, `code`).
Rendering is deterministic and bounded, and variables can never add wildcards or extra subject tokens.

Payload filters compare a path with `eq`, `ne`, `in`, `prefix`, `exists` or `absent` (missing or null). A filter can be
optional: with `"if_set": "repository"` it applies only when the subscription sets `repository`, with
`"unless_set": "include_bots"` only when that variable is empty. This is how the built-in templates make their
repository, author, bot and conclusion filters switchable.
:::

## Built-in Harbor Pilot templates

[Harbor Pilot](../operators/harbor-pilot.md) (0.1.3 or later; 0.1.4 recommended) publishes its events to Pulse as `evt.harborpilot.<area>.<entity>.<action>`,
with its event envelope as the payload, once an administrator adds a Pulse event destination in Harbor Pilot. Three
built-in templates turn the ones that matter to agent work into inbox items:

| Template | Subject (after `evt.harborpilot.`) | Accepts | Urgency | Correlation |
|---|---|---|---|---|
| `harbor-pilot-budget` | `budget.threshold.*` | a budget crossed its warning fraction (`warning`) or was used up (`exceeded`) in its current period | high | `harborpilot:budget:<budget id>:<period start>` |
| `harbor-pilot-quota` | `quota.window.*` | a monitored provider quota window ran out (`exhausted`) or has capacity again (`recovered`) | normal | `harborpilot:quota:<monitor id>` |
| `harbor-pilot-access-blocked` | `access.request.blocked` | Harbor Pilot refused a model request by policy: a routing restriction, privacy, compatibility or a blocking budget | normal | `harborpilot:blocked:<binding id>` |

All variables are optional:

| Variable | Template | Meaning |
|---|---|---|
| `project_id` | `harbor-pilot-budget` | only budgets of this Harbor Pilot project id (`prj_…`; events carry ids, so a project name is refused), normally the project the space uses; empty for every budget |
| `budget_id` | `harbor-pilot-budget` | only this budget |
| `exceeded_only` | `harbor-pilot-budget` | `true` ignores warnings |
| `blocking_only` | `harbor-pilot-budget` | `true` keeps only budgets that refuse requests (`enforcement: block`), not warn-only ones |
| `account_id` | `harbor-pilot-quota` | only windows of this provider account |
| `monitor_id` | `harbor-pilot-quota` | only this quota monitor |
| `exhausted_only` | `harbor-pilot-quota` | `true` ignores recoveries |
| `binding_id` | `harbor-pilot-access-blocked` | only requests of this client binding, for example SpaceMan's (shown on the Harbor Pilot connection) |
| `budget_only` | `harbor-pilot-access-blocked` | `true` keeps only budget refusals |

Which space gets what:

- **A project's budgets go to the space of that project.** Subscribe each space that uses Harbor Pilot to
  `harbor-pilot-budget` with its project. Only project budgets name a project.
- **Everything else is not routed automatically.** Quota windows, blocked requests and binding, workspace, account or
  global budgets name no project, so they reach only spaces that subscribe to them, for example an operations space
  subscribed without filters. How to route them automatically is still undecided.
- Harbor Pilot sends one `access.request.blocked` per refused request. Refusals of one binding share a correlation, so
  a burst groups together. A budget's warning and its exhaustion in the same period also group, as do a quota window's
  exhaustion and recovery. A redelivered event creates nothing new.
- Untrusted text stays out of item titles and correlation keys: they hold only Harbor Pilot's ids, resource names,
  states and amounts. The templates' input schemas enforce those formats, so an event with anything else there goes
  to quarantine. Refusal reasons, the model name a client asked for and quota labels appear only in the body and the
  raw payload attachment.
- A new Pulse destination in Harbor Pilot starts at Harbor Pilot's newest event, so events from before it was added are
  not sent unless you replay them from Harbor Pilot.

## GitLab webhook sources

GitLab posts its events straight to central, without Pulse or NATS: `POST /webhooks/gitlab/<hook id>`. A **webhook source**
is what accepts them. This is new and has not been tried against a live GitLab.

**Only installation administrators** create, change, enable, disable, rotate and delete sources and give grants, each time
with a recent re-authentication, so agents and chats cannot. A source belongs to one space, or to the installation, which
reaches a space only through a grant naming projects (`group/project`) or groups (`group/`).

### In the web UI

Administrators manage sources under **Events → GitLab webhooks**:

1. In GitLab, open the group or project, start **Settings → Webhooks → Add new webhook**, press **Generate signing
   token** and copy it. Keep the form open.
2. **Add GitLab source**: a name, the GitLab's address, the owner and that token. For a webhook made with GitLab's API or
   Terraform, choose **SpaceMan generates it** instead: the secret is shown once, in a dialog that stays until you confirm
   you copied it. Older GitLab uses a secret token, which SpaceMan always generates.
3. The source's page lists the steps and shows which are done: add the webhook in GitLab (the URL to paste, or, while
   `webhooks.public_base_url` is unset, the path and the missing setting; the triggers; **Log successful deliveries**),
   grant a project or group to a space, subscribe in that space, send a test from GitLab and see it reach the
   subscription. A subscription's filters may still leave it out of the inbox, and confidential issues and comments are
   left out unless the subscription includes them.

A source shows **waiting for the first event** until a verified one arrives. When the newest request was refused, a
source that never accepted one shows **requests refused**, with the reason and what to do. A source that has accepted
requests before shows **latest request refused**: SpaceMan cannot tell who sent a request that failed verification, so
look at the webhook's recent events in GitLab before changing anything, and act only if failed ones are listed there.
The same page replaces the secret, changes the mode, enables and
disables the source, gives grants and lists recent events.

A space's **Events → GitLab webhooks** tab shows, read-only, the sources the space may use. **Subscribe** offers them next
to Pulse connections, with the GitLab templates; only an administrator sees **Include confidential issues and comments**.

### From the command line

```bash
spaceman event webhook create --name acme --gitlab-url https://gitlab.example.com \
  --allowed-address 203.0.113.0/24 --secret-file acme.token
spaceman event webhook get ecn_01...        # the hook_id of the URL to give GitLab
spaceman event webhook grant add ecn_01... --space payments --path acme/payments/
```

- **The secret is shown once**, by create and rotate, when SpaceMan generated it. A signing token that GitLab generated is
  read with `--signing-token-file` or `--signing-token-stdin`, never as a flag value, and belongs to one webhook.
- **Use signing mode** (the default, GitLab 19.0 and later) and **set an allowed-addresses list**, above all for a GitLab
  that sends from several addresses. Without one, someone who knows the hook ID can occupy the source's body slots and stop
  a sender on an address the source has not seen verify yet.
- `secret_token` mode (older GitLab) has no replay protection beyond the token and needs an https public address.
- **One source is one trust boundary:** whoever holds its secret can forge events for every project it covers.
- A source waits for its first event until one verifies (`last_event_at`). `event webhook requests` shows what was refused
  since central started and why, and the audit log sums refusals up. `event webhook deliveries --unmatched` lists events no
  grant covered. Administrators read the full URL to give GitLab as `url`; it is null while `webhooks.public_base_url` is
unset, and the URL is then `public_url` followed by `/webhooks/gitlab/<hook_id>`. Without an https public address a
signing source is made with a `warning`, and a secret-token one is refused.

A space sees the sources it may use, without the hook ID (`spaceman event webhook space list --space payments`), and
subscribes to them like to any connection: the subject starts with `evt.gitlab.<source_key>.webhook.`, and the built-in
`gitlab-*` templates take `source_key`. A webhook subscription starts at new events and cannot be replayed. After a grant
is removed the subscription stays and receives nothing.

**Confidential issues and comments** are dropped unless the subscription has `include_confidential`. Only an installation
administrator turns it on, and while it is on, only one changes the subject, variables, definition or following. A space
operator can turn it off. Turning it on does not bring earlier events: what arrived while it was off was not queued for
the subscription. To get one, resend it from the webhook's recent events in GitLab. Publishing a template needs no such administrator, so a subscription that follows the latest
version and includes confidential events stays on its version when one is published: its page and
`version_waiting_for_admin` say so, and an administrator moves it by updating it to that version. Turning confidential
events off releases it: it moves to the latest version at once, unless that version changes the subject.

A space's own list of a source's recent events (`spaceman event webhook space deliveries`) never shows confidential
ones, whatever its subscriptions include, and neither does the source's `last_event_at` there, which counts only events
of the allowed projects. Only the installation administrators' list shows them, marked `confidential`.

## Subscribing a space

In a space's **Events** section, **Subscribe** asks for a connection, a published template version and its variables.
SpaceMan validates and binds everything before the subscription starts. By default only **new** events are delivered;
choosing history is a replay.

<Shot name="events-subscribe" alt="Subscribe dialog with a connection, the GitHub pull requests template and its variables" caption="Subscribing a space" />

**Custom definition** in the same dialog subscribes with a definition of this subscription's own instead of a catalog
template (it has no catalog entry and no versions). It is written as JSON in an editor that checks it as you type:
the subject must start with `evt.`, a title and a valid urgency are required, variables must be named once with valid
patterns, every placeholder of a variable (`vars.<name>` in double braces) must be defined, filter paths start with `event.` or `data.` and use a known
operator. **Copy from a template** starts from a published template's definition. **Test against a sample event**
runs the server's preview (the same validation the subscription gets) with a sample subject and payload and shows the
resulting inbox item or why the event would be filtered or quarantined. The subscription page shows a custom
definition read-only under **Definition**. A definition may set `"facts_only": true`: its events are still recorded
(they feed event waits for pull requests and CI runs) but never make an inbox item, and each delivery shows as filtered
with the reason "facts only (event waits)". A facts-only subscription cannot satisfy a wait on a plain `event` subject,
which needs accepted deliveries. The editor is a validated JSON text editor, not a field-by-field form.

<Shot name="events-subscribe-custom" alt="Subscribe dialog in custom-definition mode: a JSON definition, a variable value and an accepted sample-event preview" caption="Subscribing with a custom definition" />

Each subscription has its own **durable consumer**, so two spaces subscribed to the same events each get their own copy.
The subscription page shows the exact **Pulse grant** it needs; the Pulse operator adds it for SpaceMan's client.

<Shot name="events-subscription" alt="Subscription page with its subject, durable, grant and three deliveries, one filtered" caption="Deliveries: accepted and filtered events" />

## Event waits and coverage

[Agents can wait for events](./event-waits) that a space's subscriptions deliver. A wait is accepted only when an enabled
subscription covers its subject and repository, and what a wait sees depends on its kind:

- **The fixed GitHub kinds** (`workflow_run`, `check_suite`, `pull_request`, `pull_request_review`) see every accepted and
  every filtered event within the subscription's repository scope. A failure-only CI subscription therefore still lets a
  wait see a successful run. Filtered events become **facts** only: they never make an inbox item, and each delivery shows
  as filtered.
- **The generic `event` kind** sees only the events the subscription **accepted**, with all of its filters, so a wait
  cannot reveal an event the subscription drops.

An owner or repository scope covers its repositories. An account-wide subscription (no repository or owner variable)
covers a repository only after the space has seen an event of that repository through it in the last 30 days.
Disabling, deleting or changing a subscription so that it no longer covers an open wait resolves the wait as `uncovered`,
unless another subscription still covers it. The `github-workflow-run-progress` template is facts-only: it tells event
waits when a workflow run is underway, including a re-run, and never makes an item. A custom definition can be facts-only
too, with `"facts_only": true`.

## Durable or core NATS delivery

A subscription receives its events in one of two ways, chosen when it is created (**Delivery** in the subscribe
dialog, `delivery` in the API and Terraform). It cannot be changed later; delete and subscribe again instead.

| | Durable (JetStream), the default | Core NATS (non-durable) |
|---|---|---|
| For | Events published to Pulse's JetStream stream | Sources that publish plain NATS messages without JetStream |
| Pulse grant | `durable:<subject>:<durable>` | `subscribe:<subject>` |
| Acknowledgement | after the inbox item or disposition is stored | none |
| A storage failure | the event is redelivered with backoff | the message is **lost** (the subscription shows the error) |
| While SpaceMan is down or disconnected | events wait in the stream | messages are **lost** |
| Faster than SpaceMan stores them | events wait in the stream | the client drops messages once its buffer is full (slow consumer); they are **lost** |
| Over the ingestion rate | events wait in the stream | messages are **dropped** |
| Start position, Start now, Replay | yes | no: only new messages, and cursor operations are refused |
| Deduplication | `Nats-Msg-Id` (the Pulse event ID) | `Nats-Msg-Id` when the message carries a well-formed one (letters, digits, `.`, `_`, `:`, `-`; at most 128 characters), otherwise a content hash |
| Filtering, schema, quarantine, inbox items | the same | the same |

Core NATS subscriptions are labelled **core NATS · non-durable** wherever they appear, and their page explains what they
give up. Use them only when the source cannot publish to JetStream.

<Shot name="events-subscribe-core" alt="Subscribe dialog with Core NATS delivery selected and the non-durable warning" caption="Choosing core NATS delivery" />

A message without a usable `Nats-Msg-Id` gets the ID `sha256-` followed by 32 hexadecimal characters: the first 128 bits
of a SHA-256 over its subject, `ce-type`, `ce-source` and `ce-time` headers and its payload. A source that re-sends the
same message is therefore deduplicated, but two identical messages without an ID or a time stamp also count as one: give
repeated messages an ID or a `ce-time` header if each must become an item. Messages without `ce-time` are dated when
SpaceMan received them. Every core delivery has the origin **live**: core NATS never redelivers, so a repeated message
is the source sending it again.

<Shot name="events-core-subscription" alt="Core NATS subscription page with the non-durable badge and explanation, a subscribe grant and a disabled cursor" caption="A core NATS subscription" />

## Delivery and failures

- A durable subscription acknowledges an event only after its inbox item is stored, or after it was recorded as
  **filtered** (a filter did not match) or as a **duplicate** (the same event was delivered before).
- An event that fails the template's schema goes to **quarantine** and is never redelivered. Fix the template and
  **Reprocess** it, or **Discard** it.
- Storage problems are retried with backoff (durable subscriptions; a core NATS message is lost).
- Items keep the event ID, subject, type, subscription, template version, rendered instructions and correlation, and the
  raw payload as an attachment.
- An event that has already passed through too many SpaceMan installations goes to **quarantine** with the reason
  "automation depth" (see [Event loops between installations](#event-loops-between-installations)).

## While the space is paused

Each subscription says what it does while its space is paused (**While the space is paused** in the subscribe dialog
and on the subscription page; `while_paused` in the API and Terraform, `--while-paused` in the CLI):

| Choice | `while_paused` | What happens while the space is paused |
|---|---|---|
| Keep ingesting, tell control on resume (default) | `defer` | Events become inbox items as usual, marked **control told on resume**. Control is not told about them (so a control run still running under **Hold** does not start work on them). When the space resumes, control gets the usual new-item notification for each item still new. |
| Keep ingesting, tell control at once | `wake` | Events become inbox items and control is told at once, as in an active space. |
| Stop until the space resumes | `stop` | The subscription stops; its state shows **paused**. A durable subscription's events wait in the Pulse stream (its consumer keeps its position) and are ingested after the resume, so only the stream's own retention limits how much can wait. A core NATS subscription receives nothing meanwhile: those messages are lost. |

<Shot name="events-subscribe-paused" alt="Subscribe dialog with While the space is paused set to Stop until the space resumes, noting that durable events wait in the stream and core NATS messages are lost" caption="Choosing what a subscription does while its space is paused" />

Pausing never starts new runs, whatever the choice: launches are refused while a space is paused. The deferred
notices go out when the space is resumed, and again at central's start for any a resume did not get to; nothing polls
for them.

## Event loops between installations

Two installations can be subscribed to each other's events (installation A publishes, B ingests the event and
publishes about the new item, A ingests that, and so on). SpaceMan bounds such a loop with its own header
`spaceman-depth`, the **automation depth**: how many SpaceMan ingestions led to an event.

- An event from a source that is not SpaceMan has no depth; its inbox item has depth 1. An item made from an event with
  depth *n* has depth *n* + 1, and so do the events SpaceMan publishes about it. A task created from the item (and its
  subtasks) has the item's depth, and so do the task's events.
- An event whose depth is at or over the space's **Event automation depth** limit (`event_depth`, default 8, on the
  [Limits](/guide/limits) page) is quarantined with the reason, never turned into an item. So is an event whose
  `spaceman-depth` is not a number.
- **Reprocess** ingests a quarantined event anyway (a person's decision). The item gets the next depth, so the chain
  continues from there and is stopped again at the next installation.
- Each installation still drops its own events (by `spaceman-origin`, [Publishing SpaceMan events](/guide/publishing-events)),
  except where a subscription opts in with **Ingest own events**, below.

The depth follows the links SpaceMan records itself: an event, its item, tasks made from the item, and their events. A
run, a human action or another change that control makes on its own judgement starts a new chain at depth 0.

### Ingest own events

A subscription can ingest events this installation published itself, for two purposes: turning a run that is stopped
at an interactive dialog into an inbox item, and turning a node that went offline (or came back) into one. Set `ingest_own` (`--ingest-own` in the CLI) on a subscription whose
subject is exactly one of:

| Subject | When |
|---|---|
| `evt.spaceman.fleet.run.dialog_detected` | A run waits at a dialog SpaceMan does not answer |
| `evt.spaceman.fleet.run.dialog_cleared` | That dialog is gone |
| `evt.spaceman.fleet.node.disconnected` | A node stayed disconnected past the grace ([Node connection events](/guide/publishing-events#node-connection-events)) |
| `evt.spaceman.fleet.node.connected` | That node is back |

Anything else is refused when you create or update the subscription (`validation_failed`, HTTP 422), including
wildcards such as `evt.spaceman.fleet.run.*` and every event ingestion can itself cause, such as inbox and task events.
An update that changes the subject keeps the flag only on one of these subjects; turn it off in the same update to move
elsewhere.

Admission is scoped to the subscription's own space: an own event is ingested only when its `data.space_id` is the
subscription's space, so a subscription never raises items for another space's runs; one with no readable
`space_id` is filtered. A node event has no `space_id`: it is the subscription's space's when that space is listed in
its `spaces` (pinned to the node), and the item shows only that space's entry in `spaces`: the IDs and slugs of the other
spaces pinned to the node are removed before the item is made. The one exception is an operations space with a fleet-scope
grant, below.

Even with the flag, SpaceMan ingests one of its own events only at automation depth 0 (no `spaceman-depth`): its events
about what an ingestion caused (the item, tasks made from it) carry a depth and are still filtered, so ingestion never
feeds itself. A run carries no depth, though: if control starts a run for a dialog item and that run stops at a dialog
too, that is a new item, one per real dialog occurrence. Everything else applies as usual: the
rate limit, `event_depth`, the template's filters, deduplication and quarantine. Each dialog occurrence becomes one
item per subscription. Subscriptions without the flag, including others on the same subject, keep filtering own events
(ADR-0104).

#### Fleet scope: one operations space for every space's dialogs

An installation that runs an operations space can let it ingest the dialog events of **every** space, so a run stopped
at a dialog anywhere becomes an item there. It takes two steps, by two different people:

1. **An installation administrator grants the space.** Only a global administrator can (`system:write`, with a fresh
   second factor in the browser, or an administrator's API token); a space's own admin cannot, and neither can an
   agent through the SpaceMan MCP or a Telegram chat.

   ```sh
   spaceman event fleet-scope grant operations --reason "triage dialogs of every space"
   spaceman event fleet-scope list
   ```

   Over the API this is `PUT /event-fleet-scope-grants/{space_id}` (idempotent, with an optional `reason`),
   `GET` to read one or the list, and `DELETE` to revoke. Granting again replaces the reason: `granted_at` and
   `granted_by` keep the first grant, `updated_at` and `updated_by` say who wrote it last.
2. **The space opts in on a subscription** with `ingest_own_scope: fleet` (`--ingest-own-scope fleet`) next to
   `ingest_own`. Without the grant this is refused (`forbidden`, HTTP 403).

The grant covers node events too: a fleet-scoped subscription on a node subject ingests the events of every node, with
all their fields (`node_id`, `name`, `labels`, `spaces` with every space pinned to the node, `last_seen_at`,
`disconnected_at`, `connected_at`).

Nothing else widens: the subject must still be exactly one of the four subjects above, and only events at automation
depth 0 are ingested. Of a dialog event, a fleet-scoped subscription ingests only the fields that identify the dialog:

| Field | Meaning |
|---|---|
| `space_id` | The space whose run is waiting |
| `run_id` | The run |
| `dialog_id` | The dialog occurrence |
| `dialog` | The recognised dialog, or `unknown` |
| `signal` | Why SpaceMan did not answer it |
| `detected_at`, `cleared_at` | When it appeared and when it went away |

The node, role, harness, instance, lease generation and harness version of the other space's run are dropped before
the item is made. The dialog's screen text never leaves the run's own space.

Revoking the grant takes effect with the next event: the subscription's setting stays `fleet`, but other spaces'
events are filtered (shown as such in its deliveries) and only its own space's are ingested. Until you set the scope
back to `space`, an update of that subscription is refused (ADR-0106).

<Shot name="events-quarantine" alt="Quarantined alert missing a required field, with reprocess and discard" caption="A quarantined event" />

## Cursor: continue, start now, replay

This applies to durable subscriptions; core NATS subscriptions have no cursor. Editing a subscription never replays
anything by itself. **Cursor → Start now** skips whatever is pending. Changing a
subscription's subject (for example another account) always asks where the new consumer starts.

**Cursor → Replay…** delivers events again from a time, a stream sequence or everything Pulse still keeps. A replay is an
explicit operation: it needs the replay permission and a **reason**, and it is recorded in the audit log and in the
subscription's **Replays** history (who, why, from where, and when it took effect). A cursor change that re-delivers
history through an edit is recorded the same way.

Replays are never confused with retries. Every delivery records its **origin**:

| Origin | Meaning |
|---|---|
| live | the first delivery of the event to this subscription |
| redelivery | the stream delivering it again on its own (after a failed acknowledgement, a timeout, a restart or a restore): a retry, with its attempt number |
| replay | delivered again because someone replayed the subscription; it names the replay |
| reprocess | a quarantined event someone reprocessed |

Items created by a replay are marked **replayed** and name the replay. By default deduplication holds during a replay:
an event that already produced an item is recorded as a duplicate and creates nothing. Tick **Create fresh items** to make
one new item per replayed event instead (once per replay), for example after fixing a template.

<Shot name="event-replay" alt="A subscription after an explicit replay: deliveries with live and replay origins in the Origin column, and the Replays tab" caption="Replays and retries, told apart" />

Each subscription ingests at most its space's **event ingestion rate** (600 events per minute by default, see
[Limits](/guide/limits)); events beyond it wait in Pulse's durable stream and are never dropped. Core NATS messages
beyond it are dropped.

Operators can watch ingestion on the management listener's `/metrics` (handled events by result, processing latency,
pending events, subscriptions and connections by state, quarantine size, replays); see
[Observability](/operators/observability).

A subscription that **follows** its template moves to newly published versions only when they keep the same subject;
otherwise it stays on its version, because a new subject needs a new Pulse grant.

SpaceMan can also publish its own events to Pulse; see [Publishing SpaceMan events](/guide/publishing-events). An
installation never re-ingests what it published itself.

See [known limitations](/reference/limitations) for what is not covered yet.
