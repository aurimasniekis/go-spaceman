# Sign-in and access

## First administrator

`spaceman admin bootstrap` issues the **root token** (`spaceman_rt_…`), shown once. It can create the first
administrator, through **Set up SpaceMan** in the web UI or the API. It is never given to nodes or agents, every use is
audited, and administrators can rotate or revoke it on the **Account** page. Treat it as a break-glass secret and keep
it offline.

A second `admin bootstrap` is refused once a root token was issued. If the root token is lost, run
`spaceman admin root-token rotate` on the server with central stopped: it revokes the active root token and prints a
new one. Once an administrator exists, `spaceman admin recover` (below) is the way back in.

<Shot name="setup-bootstrap" alt="Setup page asking for the root token, name, email and password" caption="Creating the first administrator" />

## Signing in

People sign in with a provider such as Porch ([Single sign-on](/guide/sign-in)) or with a local password. Local
accounts sign in with email and password. Accounts that hold an operator or admin grant must use an
authenticator app (TOTP), and with `auth.require_totp` (the default) every local account must. On first sign-in the user
scans a QR code, confirms a code, saves ten single-use recovery codes and then signs in with a fresh code.

<Shot name="setup-mfa" alt="Two-factor setup page with a QR code and the manual entry key" caption="Enrolling an authenticator on first sign-in" />

Sessions are cookies (`__Host-sm_session` over HTTPS) with an idle and an absolute timeout. State-changing requests carry
a CSRF token and must come from the configured public origin. Each user sees and can revoke their sessions on the
**Account** page.

**Sensitive actions ask again.** Creating users or nodes, changing grants, enabling or disabling users, issuing reset
or enrollment tokens, creating API tokens and managing the root token need a recent re-authentication with your password
and a TOTP code; changing your password needs the password. The UI prompts and retries the action once confirmed.

## Roles

Grants assign a role in one space, or in every space (`*`, global). Stronger roles include the weaker ones.

| Role | Can |
|---|---|
| **viewer** | Read spaces, runs, configuration and catalogs. Global viewers also see nodes. |
| **operator** | Everything a viewer can, plus launch and stop runs (including diagnostic runs, `run:diagnose`), pause and edit spaces, watch terminals and read recordings. Those of a read-only inquiry only in the web UI (`inquiry:review`). |
| **admin** | Everything, including terminal takeover, recording deletion, secrets and [human-action type permissions](../guide/human-actions#type-permissions). In `*`: nodes, users, tokens, audit, system settings and creating spaces. |

Authorization uses [Casbin](https://casbin.org) with roles per domain. A space you cannot read looks exactly like one
that does not exist.

<Shot name="auth-users" alt="Users page with an admin, a space operator and a global viewer" caption="Users and their grants" />

## Editing a user

**Edit** on the **Users** page (or `spaceman user update`) changes a user's email, display name and whether MFA is
required. It needs a global administrator, a recent re-authentication, and the user's current version, so a concurrent
change is refused. Rules:

- An email belongs to one user. Changing it never links, unlinks or merges an SSO identity: SpaceMan matches sign-in
  identities by issuer and subject, never by email.
- A user with a password keeps an email, because it is their sign-in name; changing it ends that user's sessions (API
  tokens keep working).
- **MFA required** is the administrator's setting. Clearing it never lifts MFA that policy forces: `auth.require_totp`
  (on in production) and operator or admin grants on a password account. The user record shows both the setting and
  whether MFA is required in effect.

Every edit is audited (`user.profile_updated`, with the old and new email).

<Shot name="auth-user-profile" alt="Edit profile dialog with email, display name and an MFA required switch" caption="Editing a user" />

## API tokens

Users create API tokens (`spaceman_at_…`) on the **API tokens** page. Each token has its own grants, every one of which
must be within the creator's own grants, and an expiry (or none). A request with a token is allowed only when both the
token and its creator are allowed, so a token loses whatever its creator loses. Tokens are shown once. A token used to
create another token limits it too: every grant must also be within that token's own grants.

### Narrowed grants and own-item reads

A token grant can list `permissions` to narrow its role to those permissions only (ADR-0117). Each name is
`object:action` and must be a permission the role holds; global-only permissions such as `node:read` work only in `*`.
Unknown names are refused. A narrowed grant is within the creator's grants when the creator holds every listed
permission in that domain.

Four permissions exist for narrowed grants: `inbox:read_own` reads only the inbox items the token filed itself (other
items are not found, including items another token of the same user filed), and `queue:read_own` reads only the tasks
those items are linked to. `attachment:read_own` reads only the files an agent
[handed to the requester](/guide/agent-tools#files-for-the-requester) for those items: the item and the task list them in
`requester_files` (the item also lists the IDs of files taken back, in `requester_files_taken_back`), and any other attachment is not found, the token's own uploads included. A replaced token doesn't see
what the old one filed, so fetch the files first. Every requester whose item is linked to a task sees all of the task's files,
also when the item is linked later: give requesters who must not see each other's files separate tasks. `inquiry:read_own` reads only the
[inquiries](../reference/cli/inquiry) the token asked itself. With `inbox:read`, `queue:read`, `attachment:read` or `inquiry:read` a token reads everything, as before. Linking an inbox item
to a task needs `queue:read`.

A narrowed list that holds `object:write` without `object:read` can still read and change any `object` through the write
operations that need only `object:write`. Only `set-inbox-status` is own-scoped, and it also needs `inbox:read` or
`inbox:read_own`.

A token for an intake service that files inbox items with files in every space, follows them and downloads the files agents
hand over for them, and reads back only its own:

```sh
spaceman token create intake --grant 'operator:*+inbox:write+inbox:read_own+queue:read_own+attachment:write+attachment:read_own' --expires-in-days 90
```

`attachment:write` lets it upload files for its items and `attachment:read_own` download the handed-over ones; leave out
what it doesn't need. A token uploads with `upload-attachment`, or through a one-time URL it opens with
`create-attachment-upload`, as an MCP client does ([Attaching a file](../guide/mcp-endpoint#attaching-a-file)); both
count as its own uploads. Without `attachment:read`, a token can put only two kinds of files in `attachment_ids`:
those it uploaded itself, and those handed over for its items. Any other ID is refused like an unknown one. A new token has to
upload a file again, and so does any such token for files uploaded before the upgrade that added `attachment:read_own`.

::: warning Don't add `queue:read` to such a grant
`queue:read` opens every task of the space, and lets the token link its items to any of them. With `attachment:read_own` it then
also reads the files handed to other requesters.
:::

A token for a service that only asks a space read-only questions, once an installation administrator has turned them on there:

```sh
spaceman token create asker --grant 'operator:<space>+inquiry:ask+inquiry:read_own' --expires-in-days 90
```

The narrowed token can't list spaces, so it needs the space's ID, not its slug (`--space`, and in the API path).

An operator token that isn't narrowed can ask too. Answers that wait for a review are shown to people with
`inquiry:review` in a web session only, never to a token.

Over the API, the first grant is `{"role": "operator", "domain": "*", "permissions": ["inbox:write", "inbox:read_own",
"queue:read_own", "attachment:write", "attachment:read_own"]}` in `POST /api/v1/tokens`. In the web UI, the **New token** dialog has an optional
permission list under each grant. It offers only the permissions the grant's role holds (and global-only ones only for
"All spaces"), and leaving it empty keeps the whole role. It allows at most 32 permissions per grant. If a role or scope
change leaves none of the picked permissions valid, the grant stays narrowed and empty: the dialog says so, lists what
was dropped and blocks **Create token** until you pick permissions again or choose **Use the whole role**. The **API tokens** page lists narrowed grants with their
permissions. A token the creator's own grants don't cover is refused when you create it.

::: warning Write without read
A grant with `X:write` but without `X:read` can still read and change any `X` through write responses and `409`
version errors (they carry the item). Only `set-inbox-status` is own-scoped, for a token holding `inbox:read_own`. Don't
treat a write permission as write-only: grant `X:read` knowingly, or accept that `X:write` implies reading `X`.
:::

<Shot name="auth-tokens" alt="API tokens page listing terraform-ci and grafana-readonly with their grants" caption="Scoped API tokens" />

## When access ends

Every request is checked when it arrives, so a revoked session, token or grant is refused from the next request on.
Open connections follow this policy:

| Change | Open live terminals and live updates |
|---|---|
| Sign out, a session revoked on the **Account** page, an API token or the root token revoked or rotated, a user disabled, a password changed or reset, an authenticator changed, grants changed | End at once. The browser checks its session and returns to sign-in if it is gone. |
| A user's grant for a space removed | That space's live updates stop at once. Its live terminals end and show **Access lost**. |
| A session expires or idles out, an API token expires, a change made with central stopped (`spaceman admin`) | End within `auth.stream_revalidate` (default 30 s, at most 60 s). |
| A node disabled, revoked or re-enrolled | Its connection closes at once. |
| A node credential expires | Its connection closes within `auth.stream_revalidate`, and the node cannot reconnect with it. |
| A run stopped or ended | Its run credential is revoked, and the run's next tool call fails. |

An open stream never counts as activity, so a tab left open cannot keep an idle session alive. Each open stream
re-checks its session or token once per interval, and once more when a matching revocation is committed.

**Revocation never undoes completed actions.** Users, runs, tasks, messages and approvals created with a credential
remain after the credential is revoked, and the audit log still attributes them to it. Runs keep running when the
person who launched them loses access. To stop work, stop the run, pause the space or disable the node. A download
that has already started finishes.

## Lost passwords and authenticators

- **Forgotten password:** an administrator issues a single-use **password reset token** from the user's menu on the
  **Users** page. The user opens `/reset`, pastes it and chooses a new password; every session of the account ends.
- **Lost authenticator:** sign in with a recovery code instead of a TOTP code. **Replace recovery codes** on the Account
  page issues a new set.
- **Locked out entirely:** on the server, with central stopped, `spaceman admin recover <user-id>` (or
  `--new-admin EMAIL`) issues a recovery token. Open `/recover` and paste it. The account's other sessions, authenticator
  and recovery codes are removed and a new password is set. Every administrator sees a red banner until one of them
  acknowledges the break-glass use.

## Audit log

Every security-relevant action is appended to a hash-chained audit log with actor, target, outcome and source address.
Secret values are never recorded. **Verify chain** recomputes the chain and reports the first broken link, if any.

The page and `GET /audit` list events newest first. A consumer that copies the log elsewhere (a SIEM, say) reads it
forward instead: `GET /audit?after=0` returns the oldest events first, and each page's `next_after` is the position to
store and pass as `after` next time (`spaceman audit list --after <seq>`). Events are never renumbered, so the position
stays valid across restarts.

The log is kept forever unless the installation sets `retention.audit_days` (at least 30). Then the daily retention
pass deletes older events, records the sequence and hash of the last one it deleted, and appends an `audit.pruned`
event. Verification checks the chain from the first retained event, so changes to the retained events are still
detected. A forward reader whose position is older than the first retained event gets
`"gap": {"after": <its position>, "oldest": <first retained sequence>}`: the events in between were deleted before it
read them. The page shows a notice once events were pruned. See [Retention and export](/guide/retention).

<Shot name="audit-log" alt="Audit log listing run launches, space creation, node enrollment and sign-in events" caption="The audit log" />
