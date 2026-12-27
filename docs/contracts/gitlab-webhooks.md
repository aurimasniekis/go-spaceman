# Contract: GitLab webhooks

**SpaceMan receives GitLab webhooks, but nothing has been tried against a live GitLab.** This file records what the design (ADR-0129, Proposed,
security-relevant change, in `docs/DECISIONS.md`; SM-EVT-021…028 in `docs/GOAL.md`) relies on.

**How this was established:**
- Read on **2026-12-26** from GitLab's `master` branch: the documentation pages as their Markdown sources, and the code
  files listed below (head `4007258ea4937d418cc884dc440c0b6ac43f5d72` at the time; the facts citing TOK, PLB or MRB, and
  the delivery-logging default, at `c69d81d990c67379e18a2fca89a033a1cd487f27` the same day; the facts citing NTD, NTB,
  ISD, ISB, JOB or PIH, and those on events without a project, from `master` later that day, near
  `12ab71bd7cdf21c1a78be28fd2789dcb64bab3d0`, and from the release tags named with them). It can change without notice.
- **No fact here has been observed against a live GitLab.** **docs** means read in the documentation; **source** means read
  in GitLab's code, where the documentation says nothing or something else.
- Implementors must not invent payload or header shapes (AGENTS.md). A fact SpaceMan needs that isn't here is looked up and
  added with its source and date first.

**Sources** (keys used below):

| Key | Page (under https://docs.gitlab.com/) or file (in https://gitlab.com/gitlab-org/gitlab) |
|---|---|
| WH | user/project/integrations/webhooks/ |
| EV | user/project/integrations/webhook_events/ |
| API | api/project_webhooks/ |
| LIM | administration/instance_limits/ |
| SEC | security/webhooks/ |
| COM | user/gitlab_com/ |
| SVC | `app/services/web_hook_service.rb` |
| WRK | `app/workers/web_hook_worker.rb` |
| DIS | `app/models/concerns/web_hooks/auto_disabling.rb` |
| LOG | `app/services/web_hooks/log_execution_service.rb` |
| HOOK | `app/models/concerns/web_hooks/hook.rb` |
| LIB | `lib/gitlab/web_hooks.rb` |
| TOK | `app/assets/javascripts/webhooks/components/webhook_token_input.vue` |
| PLB | `lib/gitlab/data_builder/pipeline.rb` |
| MRB | `lib/gitlab/hook_data/merge_request_builder.rb` |
| NTD | `lib/gitlab/data_builder/note.rb` |
| NTB | `lib/gitlab/hook_data/note_builder.rb` |
| ISD | `lib/gitlab/data_builder/issuable.rb` (13.12: `lib/gitlab/hook_data/issuable_builder.rb`) |
| ISB | `lib/gitlab/hook_data/issue_builder.rb` |
| JOB | `lib/gitlab/data_builder/build.rb` |
| PIH | `app/models/ci/pipeline.rb`, `lib/gitlab/ci/pipeline_object_hierarchy.rb` |

## Authentication

| Fact | Source |
|---|---|
| **Signing token** (recommended; introduced in 19.0, generally available in 19.1): `webhook-signature: v1,<base64>` is HMAC-SHA256 over `{webhook-id}.{webhook-timestamp}.{raw body}`; the key is the base64-decoded part after `whsec_`. The header may hold several space-separated signatures (GitLab sends one today). It follows Standard Webhooks. | docs WH (2026-12-26) |
| **Secret token** (not recommended for new webhooks): sent in plain text in `X-Gitlab-Token`. | docs WH (2026-12-26) |
| A webhook can have both; GitLab then sends both headers. | docs WH; source SVC (2026-12-26) |
| A webhook holds one signing token. In the UI one is generated (**Generate signing token**) and shown once; the documentation describes no way to enter one. Through the API it can be supplied as `signing_token` (`whsec_` plus base64 of 32 bytes). Neither token is returned. | docs WH, API; source HOOK (2026-12-26) |
| The UI code generates the token in the browser and shows it, in an editable field, before the form is saved. Whether an entered value is accepted was not tried; SpaceMan does not rely on it. | source TOK (2026-12-26) |
| A regenerated token takes effect when the form is saved: GitLab signs with it from then on. | source TOK (2026-12-26) |
| Changing a webhook's URL resets its secret token (the source resets only that one, not the signing token). | docs API; source HOOK (2026-12-26) |
| `webhook-timestamp` is Unix seconds, set on every send, so a resend carries a new timestamp and signature. | docs WH; source SVC (2026-12-26) |

## Headers and identifiers

| Fact | Source |
|---|---|
| From 19.0 every request has `webhook-id` and `webhook-timestamp`. From 17.4 it has `Idempotency-Key`, which `webhook-id` equals. Both stay the same when a delivery is sent again. **Before 17.4 there is no message ID.** | docs WH (2026-12-26) |
| `X-Gitlab-Event-UUID` is shared by recursive webhooks. | docs WH (2026-12-26) |
| `X-Gitlab-Webhook-UUID` is called unique per webhook by the page, but the code generates a random one per request. Neither UUID header is used for deduplication. | docs WH; source SVC, LIB (2026-12-26) |
| `X-Gitlab-Event` names the event type and `X-Gitlab-Instance` the sender. Neither is covered by the signature. | docs WH; source SVC (2026-12-26) |

## Delivery, failure and resending

| Fact | Source |
|---|---|
| The receiver should answer 200 or 201 quickly, ideally with an empty body, and process later. | docs WH (2026-12-26) |
| gitlab.com's webhook timeout is 10 s. | docs COM (2026-12-26) |
| 4xx, 5xx, timeouts and other HTTP errors are failures. Four in a row disable the webhook for 1 minute, growing to 24 hours; 40 in a row disable it until a test request succeeds. **It may be off:** a feature flag (`auto_disabling_web_hooks`) controls it, the documented history says it was disabled on self-managed for project webhooks (15.10), and the code read enables it for project webhooks only (extensions of the paid editions not read). Don't rely on it either way. | docs WH; source DIS (2026-12-26) |
| **A failed delivery is not sent again automatically.** The page speaks of "webhook retries" without promising any. In the code an HTTP error or a non-2xx answer ends the job normally (the job's retries only cover unexpected exceptions). | docs WH; source SVC, WRK (2026-12-26) |
| **A redirect counts as success.** A sign-in page or redirect in front of the endpoint would look healthy in GitLab while every event is lost. | source SVC (2026-12-26) |
| A person can resend a logged delivery, with the same `Idempotency-Key`: the UI shows the last two days, the API reaches back seven. Not after the URL changed. | docs WH, API (2026-12-26) |
| A resend through the API uses the logged body, in which GitLab replaces values that are only an e-mail address; an event whose body was not logged cannot be resent. | docs API (2026-12-26) |
| **From 19.7 a new webhook (UI or API) does not log successful deliveries by default**; failed ones it does. Webhooks made before keep logging all until changed. A delivery that was not logged can be neither seen nor resent; test deliveries are always logged. API: `log_successful_deliveries` (default `false`), `log_failed_deliveries` (default `true`). | docs WH, API (2026-12-26) |

## Limits and triggers

| Fact | Source |
|---|---|
| Maximum payload 25 MB. | docs LIM, COM; source SVC (2026-12-26) |
| A push of more than 3 branches, or 3 tags, sends no webhook at all (the default of `push_event_hooks_limit`). A push lists at most its 20 newest commits (`total_commits_count` has the real number). | docs EV, LIM (2026-12-26) |
| gitlab.com limits calls per minute per top-level group: 500 on Free, 1,600 to 13,000 on paid plans and open source; above it all webhooks of the group pause until the next minute. | docs COM (2026-12-26) |
| Group webhooks need Premium or Ultimate. Identical group and project webhooks both fire. | docs WH (2026-12-26) |
| The webhook form's triggers are labelled **Push events**, **Tag push events**, **Comments**, **Confidential comments**, **Work item events**, **Confidential work item events** (older versions: issues events), **Merge request events**, **Job events**, **Pipeline events**, **Deployment events** and **Releases events**. | source `app/assets/javascripts/webhooks/constants.js`, `components/push_events.vue` on `master` (2026-12-27) |
| gitlab.com sends from `34.74.90.64/28` and `34.74.226.0/24`. | docs COM (2026-12-26) |
| GitLab blocks webhook requests to local network addresses until an administrator allows them. | docs SEC (2026-12-26) |
| Confidential issues (work items) and confidential comments have their own triggers; a comment on a confidential issue has `event_type` `confidential_note`. | docs EV, API (2026-12-26) |
| GitLab computes a comment's `event_type` from the comment **and its target**: `confidential_note` when either is confidential, else `note` (13.12 and `master`). | source NTD (2026-12-26) |
| A comment's `object_attributes.internal` is in `master` and **not in 13.12**; when it was added was not established. | source NTB (2026-12-26) |
| A comment on an issue carries `issue`, with `issue.confidential`. | source NTD, ISB (2026-12-26) |
| Issue and work item events have `object_attributes.confidential`, and `event_type` `confidential_` plus the object kind when confidential, else the object kind (`issue`, `work_item`). | source ISD, ISB (2026-12-26) |
| Pipeline payloads include the pipeline's **variables with their values**, and many payloads carry e-mail addresses. | docs EV (2026-12-26) |

## Content set by the webhook's owner, and references to other projects

| Fact | Source |
|---|---|
| A project or group Maintainer or Owner can set a **custom webhook template** and custom headers, so a correctly signed request can carry a body of any valid JSON shape. | docs WH (2026-12-26) |
| A pipeline with an upstream has `source_pipeline` with `project` (`id`, `web_url`, `path_with_namespace`), `pipeline_id`, `job_id` and, from 19.2 (flag until 19.5), `bridge_id`. | docs EV; source PLB (2026-12-26) |
| A merge request payload has `source` and `target` project objects and `source_project_id`; for a fork, `source` is the fork. A pipeline's `merge_request` has `source_project_id` and `target_project_id`. | source MRB, PLB; docs EV (2026-12-26) |
| A comment on a merge request carries `merge_request` with the same `source` project object, so the fork's. | source NTD, MRB; docs EV (2026-12-26) |
| A **job** event of a pipeline with an upstream has `source_pipeline` too (`project`, `pipeline_id`, `job_id`), at the latest from 16.4. | docs EV; source JOB, also at 16.4 (2026-12-26) |
| A pipeline's `object_attributes.root_pipeline_id` is the top of its parent-child hierarchy. The code read follows only links within one project; SpaceMan still treats it as a possible upstream pipeline's ID. | docs EV; source PLB, PIH (2026-12-26) |
| A pipeline's `merge_request` belongs to its target project, and a fork runs its merge requests' pipelines itself by default, so there `project` is the fork and `merge_request` the upstream project's. | docs EV; source PLB (2026-12-26) |
| A project or group path segment may start with a dot: `PATH_START_CHAR` is `[a-zA-Z0-9_\.]`. | source `lib/gitlab/path_regex.rb` at `v13.12.0-ee` and `master` (2026-12-26) |
| An event about something that belongs to a group and no project has no `project`: a group-level epic arrives as `work_item` (group webhooks only). | docs EV; source ISD (2026-12-26) |

## Comment actions before edits sent events

| Fact | Source |
|---|---|
| At 13.12 a comment event's data has no `object_attributes.action`, and editing a comment runs no webhooks. At 16.11 it has an action, and editing runs them. The normaliser therefore reads a missing comment action as `create`. | source `lib/gitlab/data_builder/note.rb`, `app/services/notes/update_service.rb` at `v13.12.0-ee` and `v16.11.0-ee` (2026-12-26) |

## Body types

The type is `object_kind` in the body (docs EV, 2026-12-26). The planned design reads these: `push`, `tag_push`, `issue`,
`work_item` (other work item types than issues), `note`, `merge_request`, `pipeline`, `build` (a job), `deployment` and
`release`. A merge request `update` has `object_attributes.oldrev` only when the code changed. Other types are counted and
ignored. The field shapes below come from the examples on that page, with samples derived from them in
`internal/webhooks/gitlab/testdata/derived` (names and values invented) until real payloads replace them.

## Fields the normaliser reads

The allowlist itself is `internal/webhooks/gitlab/allowlist.go`; a field that is not listed there, or has another type, is
not stored (docs EV, 2026-12-26).

| `object_kind` | Event | Action | `resource`: number, SHA, ref, status, link |
|---|---|---|---|
| `push` | `push` | `created` (`before` all zeros), `deleted` (`after` all zeros), else `updated` | `checkout_sha` or `after`; `ref` without `refs/heads/` |
| `tag_push` | `tag_push` | as `push` | as `push`, without `refs/tags/` |
| `issue`, `work_item` | `issue` | `object_attributes.action` | `object_attributes`: `iid`, `state`, `url` |
| `note` | `note` | `object_attributes.action`, else `create` | by `noteable_type`: the target's `iid` or ID; `object_attributes.url` |
| `merge_request` | `merge_request` | `object_attributes.action`; `update` with `oldrev` is `new_commits` | `iid`, `last_commit.id`, `source_branch`, `state`, `url` |
| `pipeline` | `pipeline` | `object_attributes.status` | `object_attributes`: `id`, `sha`, `ref`, `status`, `url` |
| `build` | `job` | `build_status` | `build_id`, `sha`, `ref`, `build_status`; the body has no job link |
| `deployment` | `deployment` | `status` | `deployment_id`, the full SHA at the end of `commit_url` (else `short_sha`), `ref`, `status`, `deployable_url` |
| `release` | `release` | `action` | `id`, `commit.id`, `tag`, `url` |

- An action or status that is not a word of lower-case letters and `_` becomes `unknown` or is left out.
- The actor is `approver` (a deployment approval or rejection), else `user`, else `user_id` and `user_username` (push and
  tag). The documented release body names nobody, so its login is empty.
- A deployment's commit ID is the end of `commit_url` when that is a full SHA starting with `short_sha`, so that it matches
  the ID in pipeline and job events.
- `payload.latest_job_id` of a pipeline: the highest ID among all its `builds` and `bridges`, which event waits use to
  order a retried pipeline's events.
- Four values are added for the templates. `payload.deleted_key` of a push that deletes a branch: `deleted:` and a hash
  of its `ref`, because such a push has no commit to be keyed by. `payload.is_default_branch` of a push: its `ref` is `refs/heads/` plus
  `project.default_branch`. `payload.target_title` of a comment: the title of its merge request or issue.
  `payload.failed_jobs` of a pipeline: the names of the jobs and bridges that failed and were not allowed to (at most 20,
  then "and N more").
- A body without a valid `project.path_with_namespace` is counted and not delivered. A path segment and a username may
  start with a dot; `.` and `..` are refused.
- A pipeline keeps at most 500 `builds` and 500 `bridges`; an event with more is marked as shortened.
- References to other projects are marked in the stored body and removed per reader (`gitlab.Stored.Filter`):
  `source_pipeline` and `root_pipeline_id`, a fork's `source` and `source_project_id`, and every kept link that is not below
  the event's own project. A reference known only by ID is always removed.
- In a pipeline event, a `merge_request` whose `target_project_id` is not the event's project ID (one that is there and is
  not a positive integer included) is marked as a whole, as a reference to the project in its `url`; so is one without that ID (or in an event without a project ID) whose link is
  not below the event's own project.

## Which fields say that an event is confidential

The planned normaliser reads exactly these (ADR-0129 decision 8). One field saying "confidential" is enough.

| Event | Confidential when | Not confidential only when none of those holds and |
|---|---|---|
| Comment (`note`) | `event_type` is `confidential_note`, or `object_attributes.internal` is `true` (when present), or `issue.confidential` is `true` | `event_type` is `note`. A missing `internal` changes nothing: without this rule every merge request comment from a GitLab that does not send it would be dropped |
| Issue or work item (`issue`, `work_item`) | `object_attributes.confidential` is `true`, or `event_type` is `confidential_issue` or `confidential_work_item` | `object_attributes.confidential` is `false`, or `event_type` is `issue` or `work_item` |

Anything else in these two rows counts as confidential.

## What SpaceMan is planned to do with this

ADR-0129 holds the design: a signature over the raw body with a 5-minute window, or in secret-token mode the token alone
(no replay protection beyond it); deduplication per subscription on `webhook-id`, else `Idempotency-Key`, else a hash of
the body for a short time (kept beside the unique key, not in it); a commit before the 200; and setup confirmed in SpaceMan rather than by GitLab's success mark,
with **Log successful deliveries** turned on.

## Not verified

- Nothing was tried against a live GitLab, gitlab.com or self-managed.
- No header example for confidential events was found, so the design relies on the body.
- The code was read in the files above only; extensions of the paid editions were not read.
