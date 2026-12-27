# Asking a space a question

A service or a person outside a space's team can ask it about its project and get an answer with evidence. A model reads
only what the space allows. This page is for who builds the asking side; an administrator turns inquiries on
([Read-only inquiries](../operators/inquiries)).

## A token

Give the asker a token narrowed to asking and reading its own inquiries:

```sh
spaceman token create asker --grant 'operator:<space>+inquiry:ask+inquiry:read_own' --expires-in-days 90
```

Use the space's ID, not its slug: the narrowed token can't list spaces.

## Ask

```sh
curl -sS https://spaceman.example.com/api/v1/spaces/<space>/inquiries \
  -H "Authorization: Bearer $SPACEMAN_TOKEN" \
  -H "Idempotency-Key: ticket-4711" \
  -H "Content-Type: application/json" \
  -d '{"question": "How are refunds retried?", "level": "documentation", "correlation_id": "ticket-4711"}'
```

The question has at most 4,000 characters, `context` at most 16 KB. `level` is the most you ask for:
`project_summary`, `documentation` or `technical_read_only`. The space's highest applies when it is lower
(`effective_level`). The `Idempotency-Key` is required. Repeating it with the same token returns the same inquiry
(200 instead of 201); with another request it is a conflict.

The command line asks too. It makes a new key each time unless you give one, so pass `--idempotency-key` when you may
have to repeat the request: without it a retry asks a second time.

```sh
spaceman inquiry ask --space <space> --level documentation --question "How are refunds retried?" \
  --idempotency-key ticket-4711
spaceman inquiry get <inquiry> --space <space>
```

## Wait for the end

Read `GET /api/v1/spaces/<space>/inquiries/<inquiry>` until the state has ended. There is no callback. A run takes
minutes, and a held answer can take days.

| State | Meaning |
|---|---|
| `queued`, `running` | Not there yet |
| `awaiting_review` | A person has to look at the answer |
| `answered` | `answer` and `evidence` are there |
| `declined` | No answer, see `decline_reason`: `out_of_scope`, `not_found`, `not_allowed`, `unclear`, `not_released` |
| `failed` | See `failure_code`: `source_unavailable`, `run_failed`, `not_verified`, `account_unavailable`, `review_full`, `withdrawn`, `internal_error` |
| `expired`, `cancelled` | It ran out of time, or was cancelled |

`POST …/inquiries/<inquiry>/cancel` cancels an inquiry you asked. The text is deleted 30 days after the inquiry ended:
keep what you need.

## Errors

- `409 inquiries_disabled`: the space takes no inquiries.
- `429`: a limit of the space or your token is reached. For the hourly and daily counts `Retry-After` says when a
  place frees up, rounded up on purpose. For the other limits it is always 60 seconds, which only means "later".
- `404`: the inquiry isn't yours, or doesn't exist. An inquiry belongs to the token that asked it: another token of the
  same user gets 404 too.

## Treat the answer as untrusted

The answer is Markdown written by a model that read your question. Show it as text, don't render it as HTML, and don't
let it drive anything. `evidence` says what the model was given to read (the repository's public label, the file, the
lines and the commit). It doesn't show that the answer follows from it.

See the [HTTP API](../reference/api) for every field.
