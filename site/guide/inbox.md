# The inbox

Every space has an **inbox**: requests from people, alerts, events and messages that the space's control agent reads
and decides what to do with. An inbox item is **not** a task. Control may turn it into work, ask a person a question,
reply, associate it with something already in progress, defer it or reject it.

<Shot name="inbox-list" alt="Inbox of the Payments platform space with items in several states and urgencies" caption="A space's inbox" />

## Adding an item

Operators add items with **New item** on the Inbox page, or with **New inbox item** next to **Launch run** on the
space's overview or a run's terminal view (a toast then links to the new item). In the terminal view, **Send as inbox
item** next to **Send** starts the item from the message box's text and a link to the run. Write in the editor (bold, lists, task lists, tables, code blocks and links all
work), or switch the format to **JSON** for machine-readable input such as an alert payload. Paste or drop images and
files into the editor, or use the paperclip: images are placed inline, other files become links and are listed under the
editor. Press ⌘/Ctrl + Enter to add.

<Shot name="inbox-composer" alt="New inbox item dialog with formatted text, an attached CSV file and urgency set to high" caption="Writing an item with an attachment" />

The text is stored as Markdown, never HTML. Attachments are referenced as `spaceman://attachment/<id>`, which is also
how agents see them.

## Reading an item

The item page shows the rendered text, its attachments (images inline, other files as downloads), where it came from and
the **source metadata**: facts set by the authenticated source (for example the signed-in operator, the event
subscription, the schedule, the requesting space or the agent run), never taken from the text. Badges show when the
item was replayed, when it is a **human response** routed to control or the operators (made by a human-action policy,
[Responses in the inbox](/guide/human-actions#responses-in-the-inbox)), when control will be told about it only once
the paused space resumes (**control told on resume**, [While the space is paused](/guide/events#while-the-space-is-paused)),
and its automation **depth** when it came through other SpaceMan installations.

<Shot name="inbox-item" alt="Inbox item with formatted text, a task list, an inline screenshot and a log file attachment" caption="An item with an inline screenshot and a log file" />

Item text is **untrusted**: it may come from outside the team. It is rendered without scripts, styles or remote images,
links open in a new tab without a referrer, and an item never grants authority by itself.

Operators can mark an item in progress or done, defer it until a time, reject it with a reason, or reopen it. Each
change is checked against the version you saw, so two people cannot overwrite each other's decision, and every change is
audited.

An item can be **linked** to existing work, such as the task it became. A status change keeps the link: naming another one
(`linked_kind` and `linked_id`, in the CLI `--linked-kind` and `--linked-id`) replaces it, and only `unlink`
(`spaceman inbox set-status --unlink`) removes it.

## Files handed to the requester

When the item is linked to a task, the files an agent [handed to the requester](/guide/agent-tools#files-for-the-requester)
for that task appear under **Handed to the requester**, apart from the item's own attachments, each with its caption, when
it was handed over and by which run. Images open in the same viewer as other attachments. The task in the queue shows them
too. **People outside the space may be able to read these files.** With write access, **Take back** ends a hand-over after
a confirmation: the requester no longer sees the file, copies already downloaded stay, the file stays in the space, and only
control can hand it over for the task again. The [Telegram Mini App](/guide/telegram) shows these files but can't take
them back.

Over the API, one item always has `requester_files`, also empty, and `requester_files_taken_back`: the attachment ID,
task and time of each file taken back from the requester, for the task the item is linked to now. A file handed over
again leaves that list.

## Finding items by correlation ID

An item can carry a **correlation ID**, the sender's own reference for the work it belongs to. The list takes it as a
filter, in the API (`GET /api/v1/spaces/<space>/inbox?correlation_id=<id>`) and in the CLI:

```sh
spaceman inbox list --space payments --correlation-id order-4211 --status done
```

- The match is exact and case-sensitive: `order-42` finds neither `order-4211` nor `ORDER-42`.
- In a URL, percent-encode the value: `github:org/app#42` is `correlation_id=github%3Aorg%2Fapp%2342`. An unencoded `#`
  cuts the value off, and a `+` reads as a space.
- It combines with `status`, `cursor` and `limit`. Keep the same filters while following `next_cursor`.
- `counts` then counts only the items with that correlation ID. As without the filter, `status` does not narrow them.
- An empty value is the same as none: it does not mean "items without a correlation ID". A script should check that its
  value is set.
- As on create, it is at most 256 bytes.

A token with `inbox:read_own` ([own-item reads](/operators/access#narrowed-grants-and-own-item-reads)) searches only the
items it filed. An ID used only by someone else's item answers exactly like one nobody used.

## Attachments

Click an image to open it large, or move to it with **Tab** and press **Enter**. This works for the previews under
**Attachments** and for images inside a text, wherever they appear: inbox items, messages, tasks and human actions. An
image that is a link stays a link.

- The image fits the window, and a small one is not enlarged. **Actual size**, or a click on the image, shows a larger
  one in full, with scrolling.
- With several images, the arrow buttons and the **←** and **→** keys step through them.
- **Open in new tab** and **Download** are below the image.
- **Escape**, the close button or a click outside closes the viewer and leaves what is underneath open. On a narrow
  screen the viewer fills it.

In the Telegram Mini App there is no **Open in new tab**, and **Download** uses a one-time link.

An attached Markdown file (`.md` or `.markdown`, with text in it) opens rendered, like a text in SpaceMan: select **Open**
on its card, wherever attachments are listed. A link in a text opens it too when the link's text is the file's name,
such as `[proposal.md](spaceman://attachment/…)`; a link with other text downloads the file.

- Tables, code, Mermaid diagrams and attached images show as they do in an inbox item. A table of contents and footnotes
  scroll inside the viewer.
- **Download** is below the document and stays on the card.
- Files over 512 KB are only offered as a download.
- **Escape**, the close button or a click outside closes it. On a narrow screen it fills the screen.

It works in the Telegram Mini App too.

Ways to upload:

- In the web UI, paste, drop or attach a file in the text editor.
- On the command line, [`spaceman attachment upload`](../reference/cli/attachment).
- Over the API, `upload-attachment`.
- From your own MCP client, a one-time upload URL ([Attaching a file](./mcp-endpoint#attaching-a-file)).
- Agents use [`spaceman_attachment_upload`](./agent-tools#uploading-files).

What can be uploaded:

- Uploads are limited to `http.max_upload_bytes` (25 MiB by default) each and `artifacts.space_quota_bytes` (1 GiB) per
  space.
- The type is detected from the content, not the file name. Only PNG, JPEG, GIF and WebP images are shown inline;
  everything else, including SVG and HTML, is always downloaded and can never run in SpaceMan's pages.
- Attachments belong to their space: they are only reachable by people who can read that space.
- Uploads that no item uses are removed after 24 hours. Identical files are stored once.
