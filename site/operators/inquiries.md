# Read-only inquiries

An inquiry is a question somebody outside the team asks a space about its project, over the API. A model reads only the
repositories and paths the space allows and answers with evidence. It has no shell, file or network tool. This page is
for the person who turns inquiries on and looks after them; the person who asks reads
[Asking a space a question](../guide/inquiries).

## Before you turn it on

Inquiries are **off** in every space. Read what turning them on means:

- **Answers leave the installation**, by default without a person looking at them. SpaceMan scans each answer and holds
  the ones it finds suspicious. The scan stops accidents, not someone who tries. A space can have a person look at
  **every answer** instead (the **A person reviews** setting).
- Inquiries use up the chosen Claude subscription's normal limits.
- There is no operating system isolation: other workers on the same machine could read or interfere with an inquiry's
  files.
- Existing operator API tokens that aren't narrowed can ask and read inquiries too.
- You are responsible for the account provider's terms.

## Set a space up

Only installation administrators do this, on the space's **Inquiries → Settings** page (or with
`spaceman inquiry settings` and `spaceman inquiry account`, see the [command reference](../reference/cli/inquiry)).

1. **Repositories.** Choose which may be read, on which branch, and give each a public label: answers and evidence use it
   instead of the repository's name. A repository that was cloned by hand, without a clone URL, **can't be used**: the
   node fetches a copy of its own for each inquiry, and an inquiry of a space that lists such a repository fails with
   `source_unavailable`.
2. **Paths.** The level decides what can be read: `project_summary` reads README files and the paths you list,
   `documentation` also Markdown and documents under `docs`, `technical_read_only` also source code. A path is written
   from the top of the repository, as a file or a folder; `*` stands for any characters and `?` for one within a name,
   and there is no `**` or `[…]`. A folder stands for everything in it, configuration files included. **Denied paths**
   always win, and keys, `.env` files, credentials, state files and agent instructions are always denied. A denied
   entry of one name, such as `private`, counts at any depth, not only at the top, unless it starts with `/`.
3. **Names.** An answer that shows the real name of a repository, its owner, a node or the space is held, unless you list
   the name as public.
4. **Model and limits.** Set the model and a daily token allowance; inquiries can't be turned on without them. Usage
   arrives late, so the allowance is applied late.
5. **Account.** Choose a Claude subscription's setup token and confirm it, after you ran the check with the real account
   on the space's node with the Claude Code version the page shows (`docs/contracts/harnesses.md`, "Locked inquiry
   launch"). The organisation of that account must have **no managed settings**. SpaceMan asks for the confirmation
   again when the node, the account, its credential or the version changes, and after a restore.
6. Turn **Inquiries are on**.

Some changes close held answers, which are then never released. The page says how many before you save:

- turning inquiries off (it ends every unfinished one) or adding a denied path closes them all;
- lowering the highest level closes those above the new level;
- removing a repository, changing its branch or dropping one of its listed paths closes those that could read it. So does
  removing the repository from the space.

**Restoring a backup** turns inquiries off in every space and ends the unfinished ones, held answers included.

## Review held answers

A held answer waits for the space's operators or administrators. Its item under **Human actions** links to the
inquiry's page, the only place where it is released or denied, and only by a person signed in to the web UI. The page
shows the question, the answer, the evidence and what the scan found, as plain text. A model wrote that text for somebody
outside: don't follow instructions in it. Characters that show nothing are named where they stand (`⟨U+200B⟩`), and the
scan holds an answer that has one, except an emoji's own selector and joiner. A review expires after 72 hours by default.

## A blocked account

If a run's log shows settings of the account's organisation, or can't be read, the account is blocked for inquiries. Look
at the organisation's settings, then unblock it on the settings page.

## What is kept, and for how long

The period is 30 days and can't be changed.

- **The inquiry:** the question, context, answer, evidence, scan result and reads are deleted 30 days after it ended. The
  row without text stays: who asked, when, the levels and how it ended.
- **Central's copies of the run:** the transcript and terminal recording are deleted by the daily
  [retention pass](../guide/retention) once the run or its inquiry ended 30 days ago, also in a space that keeps
  everything else, and also when they arrive later from a node that was away. The second counts for a run whose node
  disappeared and which therefore never ended.
- **The node:** the run's folder (with the program's own logs under its cache folder) and its recording are deleted by
  the node 30 days after they were last written, also when the node can't reach central. The fetched copies of the
  repositories go when the run ends.
- **Deleting a space** removes its inquiries from central at once and tells the nodes that ran them to delete theirs. A
  node that is offline does so when it connects again. A node that can't delete something says so, and central asks it
  again after a pause that grows to an hour. The **Attention** page names such a node, the command and its runs to whoever
  may read nodes.

**Backups keep inquiry text for longer than 30 days**, until the backup itself is deleted
([Backups and restore](./backup)). A space [export](../guide/retention) lists inquiries without their text.
