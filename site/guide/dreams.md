# Dreams

A **dream** is a run of a dreamer agent that tidies role memory: it reads what the space's agents wrote since the last
dream, merges what matters into the roles' memory, fixes notes that turned out wrong, and reports what it found. It is a
normal agent on the space's node, with the same tools as other agents and nothing more.

## Setting up a dream

1. Give the space a role whose template is of kind **dreamer**. The built-in prompt **Dream: memory consolidation**
   (`dream-consolidation` in Prompts) describes the method; use it or your own.
2. In **Memory → Dreams → Add dream**, choose:
   - **Dreams as** (the space role of kind dreamer),
   - **Memories to consolidate** (role names, or `*`),
   - **Transcripts it may read** (role names, or `*`; the dreamer's own transcripts are left out unless you include
     them),
   - **Every (hours)** for a schedule, or 0 to dream only on demand,
   - **budgets**: time (the dream is stopped when it runs out), tokens (told to the dreamer, not enforced) and
     evidence (how many transcript files and bytes it is given).

<Shot name="dream-runs" alt="Nightly consolidation dream: a manual dream that succeeded with no change, its summary and an insight finding" caption="A dream's report" />

## What a dream sees

When a dream starts, the node prepares a folder for it:

- `memory/<role>/`: the dreamer's own copy of each role memory it consolidates. Its changes are kept the same way as
  any instance's: checkpointed, merged and synced ([Role memory](./memory)).
- `evidence/`: the part of each permitted transcript written since the last successful dream, newest first, within
  the budget.
- `DREAM.md`: what is where.

A dream finds the newest transcripts first, going by when each instance's runs last changed. A transcript that no dream
has read within `dream_unread_retention` of its last change is **skipped**: 7 days by default, a setting of the node agent
([configuration](/reference/configuration)). It is not offered any more, and it no longer keeps its instance's folder on
the node ([retention](./retention#ended-instances-folders-on-the-node)). The next dream says how many were skipped, in
`DREAM.md` and in its record under Memory → Dreams. `dream_unread_retention: 0` skips none: a transcript then waits until
the node's journal forgets its run (`journal_retention`).

The limit does not shorten what a schedule needs: for a dream that runs every `interval_hours`, it is never less than
two intervals plus a day, so one failed dream costs a weekly or monthly schedule nothing. The node learns the interval
from central; with an older central the limit is the setting alone, so set it to more than twice the longest dream
interval. A dream that only runs by hand gets the setting alone.

A shorter limit applies at once: after you lower `dream_unread_retention` or shorten a dream's interval, the next dream
skips the unread transcripts that are older than the new limit.

The node's journal forgets an ended run after `journal_retention` (30 days by default), and a forgotten run's transcripts
are no longer offered. So a monthly dream that starts late can miss the first hours of its month, and for a dream that
runs less often than about every two weeks, set `journal_retention` longer than the limit you need.

The age also does not count long stops of the node agent, only shorter ones. After an upgrade, after turning the limit on again, with a new
or lost journal, or after the agent was stopped for more than a day, nothing is skipped until the limit has passed once,
so dreams can still read the backlog. A node that is off for more than a day again and again, each time before the limit
has passed, therefore skips nothing; its transcripts then wait until `journal_retention` ends.

It may also ask knowledge bases ([Knowledge bases](./knowledge)) and read the space's instructions. It needs no
recordings and no administrative access.

## How a dream ends

The dreamer calls `spaceman_dream_report` with a summary, the files it changed and its **findings** (contradictions,
instruction conflicts, stale facts, insights, questions). Findings that need someone go out through the usual tools: a
message to control, a human action, a KB question.

Then SpaceMan checkpoints the dream's memory changes, and only after that marks the evidence it read as done. A dream
that ends without reporting, or runs out of time, leaves the evidence for the next dream.

A dream that **changes nothing** is a successful dream.

::: warning What a dream never does
A dream does not change instructions, prompts, approvals or permissions, and it does not turn one agent's remark into a
rule. When it finds a conflict with instructions it reports it.
:::
