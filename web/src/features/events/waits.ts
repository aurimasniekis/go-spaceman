import type { Schemas } from '@/api/client'
import { formatDuration } from '@/features/runs/runInfo'

/** Event waits (ADR-0123): wording shared by the run workbench and the Events page. */

export type EventWait = Schemas['EventwaitsWait']

export const WAIT_STATES = ['open', 'matched', 'timed_out', 'uncovered', 'cancelled', 'error'] as const
export type WaitState = (typeof WAIT_STATES)[number]

const STATE: Record<WaitState, { label: string; color: string }> = {
  open: { label: 'Waiting', color: 'owlBlue' },
  matched: { label: 'Matched', color: 'owlGreen' },
  timed_out: { label: 'Timed out', color: 'owlYellow' },
  uncovered: { label: 'No longer covered', color: 'owlYellow' },
  cancelled: { label: 'Cancelled', color: 'gray' },
  error: { label: 'Error', color: 'owlRed' },
}

// The end reasons a cancelled wait can carry (internal/eventwaits): operator (the HTTP API), agent and control (the agent
// tools), ended (the instance ended for good, settle.go) and space_archived (the space was archived, settle.go). Anything
// else reads as its own words.
const CANCELLED_BY: Record<string, string> = {
  operator: 'cancelled by an operator',
  agent: 'cancelled by the agent',
  control: 'cancelled by control',
  ended: "cancelled: the agent's session ended",
  space_archived: 'cancelled: the space was archived',
}

export const waitState = (s: string) => STATE[s as WaitState] ?? { label: s.replaceAll('_', ' '), color: 'gray' }
export const isOpenWait = (w: EventWait) => w.state === 'open'

/** "24m left" until the deadline; "overdue" once it has passed (the sweep resolves it within moments). */
export function timeLeft(deadline: string | undefined, now = Date.now()): string {
  if (!deadline) return ''
  const ms = Date.parse(deadline) - now
  return ms > 0 ? `${formatDuration(ms)} left` : 'overdue'
}

/** How far a workflows wait has come: "1 of 2 workflows completed"; empty for the other kinds. */
export function waitProgress(w: EventWait): string {
  const expected = w.matcher.workflows?.length ?? w.outcome.expected ?? 0
  // A finished run that no entry names points at a mistyped entry, so it shows even for a single one.
  const unlisted = w.state === 'open' || w.state === 'timed_out' ? (w.progress.unlisted ?? []) : []
  if (expected < 2 && unlisted.length === 0) return ''
  // A cancelled wait records no outcome.completed (Cancel fills none), so its progress entries are the truth.
  const done = !isOpenWait(w) && w.outcome.expected ? (w.outcome.completed ?? 0) : Object.keys(w.progress.entries ?? {}).length
  const seen = done < expected && unlisted.length > 0 ? `; seen, but not in your list: ${unlisted.join(', ')}` : ''
  return `${done} of ${expected} workflows completed${seen}`
}

/** What became of a resolved wait, in words, from SpaceMan's own constrained fields. */
export function waitOutcome(w: EventWait): string {
  const o = w.outcome
  switch (w.state) {
    case 'open':
      return ''
    case 'matched':
      return o.result ? `matched · ${o.result.replaceAll('_', ' ')}` : 'matched'
    case 'timed_out':
      return 'timed out'
    case 'uncovered':
      return o.reason ? `no longer covered: ${o.reason}` : 'no longer covered'
    case 'cancelled': {
      // outcome.reason is always "cancelled" here; who cancelled it is the end reason.
      if (!w.end_reason) return 'cancelled'
      return CANCELLED_BY[w.end_reason] ?? `cancelled: ${w.end_reason.replaceAll('_', ' ')}`
    }
    default:
      return o.reason ? `error: ${o.reason}` : 'error'
  }
}
