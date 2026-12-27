# GitLab webhooks

GitLab can post its events straight to central, without Pulse or NATS (ADR-0129, security-relevant). This has not been
tried against a live GitLab yet. Sources and grants are managed by installation administrators only, in the web UI
(**Events → GitLab webhooks**, see [Events](/guide/events#gitlab-webhook-sources)), over the API or with
`spaceman event webhook`.

## Before you start

- **One path must be reachable by GitLab without signing in:** `POST /webhooks/gitlab/<hook id>` on central's **main** host
  (not the Mini App host). Everything else stays behind your sign-in.
- If GitLab reaches central under another address than `public_url`, set `webhooks.public_base_url` (environment
  `SPACEMAN_WEBHOOKS_PUBLIC_BASE_URL`): `https`, for example `https://hooks.example.com`.
- A self-managed GitLab in the same private network blocks requests to local addresses until its administrator allows
  them.

## Reverse proxy

For the prefix `/webhooks/gitlab/`, and nothing else, the proxy in front of central must:

1. Let `POST` through **without sign-in and without any redirect**. GitLab counts a redirect as success, so a sign-in page
   there looks healthy in GitLab while every event is lost.
2. Serve it over TLS only, with a certificate GitLab trusts.
3. Pass the body unchanged, up to at least 4 MiB, and the `Content-Type`, `webhook-*`, `Idempotency-Key` and
   `X-Gitlab-*` headers.
4. Set `X-Forwarded-For`, and be listed in `http.trusted_proxies`. Without this, every request seems to come from the
   proxy, so the address list and the per-address limit do not work. List only the proxy there, not the network GitLab is
   in: what a trusted address says about the client is believed.
5. Log no request headers or bodies there: `X-Gitlab-Token` is the secret itself.

An nginx example (keep your existing sign-in on every other location):

```nginx
location /webhooks/gitlab/ {
    auth_request off;   # or whatever turns your sign-in off
    client_max_body_size 5m;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_pass http://127.0.0.1:8080;   # central's listen address
}
```

**Check it from outside:** an unsigned `POST` must get central's bare `404` with an empty body, not a sign-in page and not
a redirect:

```bash
curl -i -X POST https://hooks.example.com/webhooks/gitlab/does-not-exist
```

## Set up a source

```bash
spaceman event webhook create --name acme --gitlab-url https://gitlab.example.com \
  --allowed-address 203.0.113.0/24 --secret-file acme.token
spaceman event webhook get ecn_01...                 # hook_id (and url, when public_base_url is set)
spaceman event webhook grant add ecn_01... --space payments --path acme/payments/
```

In GitLab, add a webhook to the group or project (**Settings → Webhooks**):

- **URL:** the source's URL, `<public address>/webhooks/gitlab/<hook id>`.
- **Signing token** (GitLab 19.0 and later): either generate it in GitLab, and give it to SpaceMan with
  `--signing-token-file` (on `create` or `rotate`), or let SpaceMan generate it and set it on the webhook through GitLab's
  API (`signing_token`). A token GitLab's UI generates belongs to one webhook, so it means one webhook per source.
- **Secret token** (older GitLab, `--auth-mode secret_token`): paste the token SpaceMan showed.
- **Triggers:** push, tag push, comments, issues, merge requests, job, pipeline, deployment and releases events, as far as
  you want them; also the confidential triggers if a subscription includes confidential events.
- **Enable SSL verification** stays on.
- **Log successful deliveries: turn it on.** GitLab 19.7 and later leaves it off for a new webhook, and a delivery it did
  not log cannot be resent.

Then use **Test** in GitLab: only that proves the public path works. The source's `last_event_at` must change and the event
appear in `spaceman event webhook deliveries`.

**Set an allowed-addresses list, above all in signing mode.** Without one, someone who knows the hook ID can occupy the
source's body slots and stop a sender whose address has not yet sent a verified request (after a restart of central, for
instance). The list is checked before any slot. gitlab.com publishes its outgoing ranges in its documentation; for your
own GitLab use the address central sees it as.

**One source is one trust boundary:** whoever holds its secret can forge events for every project it covers. Feed several
spaces from one installation source with one **group** webhook; give a project whose maintainers must not affect the others
a source of its own.

### Group and project webhooks together

A group webhook (GitLab Premium or Ultimate) and a project webhook that cover the same project both fire. Each sends its own
delivery, so one event can become two inbox items. Keep one of them: the group webhook for a whole group, project webhooks
otherwise.

## Rotate a secret

`--secret-file` names a file SpaceMan writes the new secret to. It must not exist yet: rotation happens first, so a secret
that cannot be written is lost and you have to rotate again. Use a new name each time.

```bash
# the old secret stays valid for 24 hours
spaceman event webhook rotate ecn_01... --secret-file acme-2.token
# after a leak: the old secret ends at once
spaceman event webhook rotate ecn_01... --overlap-seconds 0 --secret-file acme-3.token
```

Set the new secret on the GitLab webhook within the overlap (at most 7 days); `drop-previous-secret` ends it early. With a
token generated in GitLab's UI: save the webhook with the new token, then run `rotate` with `--signing-token-file` (which
cannot be given together with `--secret-file`: a token you give is not returned). Requests in between are refused and can
be resent.

**Changing the mode** has no overlap. To move from the secret token to signing without loss, add the signing token to the
GitLab webhook first (GitLab then sends both), change the source's mode with that token, and remove the secret token in
GitLab:

```bash
spaceman event webhook auth-mode ecn_01... --auth-mode signing --signing-token-file gitlab.token
```

## Resend a lost event

A delivery that failed is not sent again by itself. In GitLab, open the webhook's **Recent events** and resend it (the UI
shows about two days, the API seven). The resend carries the same message ID, so what was already handled is not made
twice; a subscription or grant added since gets it. A resend through GitLab's API uses the logged body, in which GitLab
replaces values that are only an e-mail address.

SpaceMan keeps a message's ID for 30 days, but at most 100,000 finished messages per source: a very busy source forgets
sooner, and a later resend then makes a second item. A push of more than 3 branches or tags (GitLab's default limit)
sends no webhook at all.

## What is kept and for how long

| What | Limit |
|---|---|
| Waiting events of a subscription | 10,000 events, 64 MiB, 7 days; the oldest expire |
| Waiting events of a space / of a source | 128 MiB / 256 MiB; the oldest expire |
| Stored event bodies in total | 1 GiB, then the endpoint answers 503 |
| Event body | deleted once no subscription waits for it |
| Message record (ID, project, event type) | 30 days, at most 100,000 per source without a body |
| When a project of a space's own source last sent an event | 30 days, at most 5,000 projects per source, those outside its allowed list included; a new one over that drops the oldest |
| Quarantine of webhook subscriptions | 30 days; 100 entries and 16 MiB per subscription, 1,000 and 64 MiB per space; resolved and older entries go first |

Cleanup runs at central's start and hourly. The limits are fixed.

An **open** quarantine entry dropped over a limit was never delivered. Its event counts as expired (reason
`quarantine_limit`, also logged): fix what the subscription cannot use, then resend it from GitLab.

## Back up and restore

Sources, their sealed secrets, grants and waiting events are in [backups](/operators/backup). A restore brings them back as
they were when the backup was made, so it **disables every webhook source**, with the reason `restored from a backup`
(`disabled_reason` in `spaceman event webhook get`, which a space that may use the source can read too). Until an installation administrator enables a source, nothing of it is
delivered: not the waiting events, whatever a subscription's `while_paused` says, not a reprocessed quarantine entry, and
new requests are refused.

Before you enable a source, review what may have come back since the backup:

- **grants** that were revoked;
- **address and project lists** that were narrowed, and the authentication **mode**;
- **sources** that were deleted or disabled;
- **secrets** that were replaced or dropped, a leaked one among them.

Then:

1. Correct the grants and lists, and delete what should not exist.
2. Rotate with no overlap (the default would keep the restored secret valid for 24 more hours), and set the new secret on
   the GitLab webhook:

   ```bash
   spaceman event webhook rotate ecn_01... --overlap-seconds 0 --secret-file acme-restored.token
   ```

3. Enable the source: `spaceman event webhook enable ecn_01...`. What waited is delivered from then on, also to spaces that
   are still paused, as their subscriptions' `while_paused` says.
4. **Check the webhook in GitLab.** GitLab may have switched it off after the refusals: use **Test**, and enable it there
   again if needed.

Events accepted after the backup are lost, although GitLab saw a success: resend them from GitLab's recent events. Waiting
events still expire 7 days after they arrived, also while their source is disabled.

## Monitor

See [Observability](/operators/observability#webhook-sources). Alert on `spaceman_webhook_events_expired_total` (events
lost to a budget or the quarantine's limits), `spaceman_webhook_silent_sources` (a source that used to send has been quiet for a week) and on
refusals without accepted requests in `spaceman_webhook_requests_total` (a source that fails).

The [Attention page](/guide/attention) tells installation administrators about a source, one row per source and cause,
with a link to its page. A row goes away when its cause does.

| Cause | When | Goes away |
|---|---|---|
| Keeps failing | the last 5 or more requests were all refused or failed; counted since central started, and requests other than POST not at all | after a request that succeeds, 24 hours after the last one that failed, a restart of central, or disabling the source |
| Silent | it has sent events before and none for 7 days; a source that never sent one is not listed | after its next event |
| Losing events | an event was given up over a subscription, space, source or quarantine budget | 24 hours after the last such loss |

Anyone who knows a source's address can send requests that fail, so read the refusal reasons on the source's page.

## Troubleshooting

`spaceman event webhook requests <source>` shows what was refused since central started, and why.

| Symptom | Likely cause |
|---|---|
| GitLab shows success, SpaceMan has nothing | A sign-in page or redirect in front of the path. Run the check above. |
| GitLab shows 404, `requests` is empty | A wrong hook ID. |
| `inactive` | The source is disabled (after a restore, see above) or its space archived. |
| `bad_credentials` | The wrong token, or a rotation without updating GitLab. |
| `bad_timestamp` | The clock of GitLab or central is more than 5 minutes off. |
| `bad_address` | GitLab sends from an address outside the list, or the proxy is not in `http.trusted_proxies`. |
| `bad_headers` | The proxy drops the `webhook-*` or `X-Gitlab-*` headers, or the source's mode is not the webhook's. |
| 413 / `too_large` | A body over 4 MiB. It is lost: GitLab's payload cannot be reduced by SpaceMan. |
| 429 / `rate_limited` | Over 3,000 a minute for one source, or many failing requests from one address. |
| 503 / `busy` or `store_full` | Central is overloaded, or 1 GiB of events waits: look for a paused space or disabled subscription. |
| GitLab disabled the webhook | It does after repeated failures. Fix the cause, then use **Test**. |
| Accepted, but no inbox item | No grant covers the project (`deliveries --unmatched`), the subscription's subject or template filters it, it is confidential and the subscription does not include that (turning it on brings no earlier events: resend them from GitLab), or it is in the subscription's quarantine. |
