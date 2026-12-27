import { describe, expect, it } from 'vitest'
import { timeLeft, waitOutcome, waitProgress, waitState, type EventWait } from './waits'

const wait = (p: Partial<EventWait>): EventWait => ({ id: 'ewt_1', state: 'open', label: 'workflow_run owner/repo@1a2b3c4', matcher: { kind: 'workflow_run' }, outcome: {}, progress: {},
  covered_by: [], deadline: '2026-12-14T10:30:00Z', version: 1, ...p }) as unknown as EventWait

describe('event wait wording', () => {
  it('labels the states and keeps an unknown one readable', () => {
    expect(waitState('open').label).toBe('Waiting')
    expect(waitState('timed_out').label).toBe('Timed out')
    expect(waitState('some_new_state').label).toBe('some new state')
  })
  it('says the time left, or overdue', () => {
    const now = Date.parse('2026-12-14T10:06:00Z')
    expect(timeLeft('2026-12-14T10:30:00Z', now)).toBe('24m left')
    expect(timeLeft('2026-12-14T10:00:00Z', now)).toBe('overdue')
    expect(timeLeft(undefined, now)).toBe('')
  })
  it('counts the workflows of a wait that has several', () => {
    const m = { kind: 'workflow_run', workflows: ['ci.yml', 'lint.yml'] }
    expect(waitProgress(wait({ matcher: m as EventWait['matcher'], progress: { entries: { 'ci.yml': { kind: 'workflow_run', object_id: '1' } } } }))).toBe('1 of 2 workflows completed')
    expect(waitProgress(wait({ state: 'matched', matcher: m as EventWait['matcher'], outcome: { completed: 2, expected: 2 } }))).toBe('2 of 2 workflows completed')
    expect(waitProgress(wait({}))).toBe('')
    // A cancelled wait has no outcome.completed: its progress entries still count.
    expect(waitProgress(wait({ state: 'cancelled', matcher: m as EventWait['matcher'], outcome: { reason: 'cancelled' }, progress: { entries: { 'ci.yml': { kind: 'workflow_run', object_id: '1' } } } }))).toBe('1 of 2 workflows completed')
  })
  it('names the finished runs that no entry matches while the wait is unmet, also for a single entry', () => {
    const matcher = { kind: 'workflow_run', workflows: ['.github/workflows/ci.yaml'] } as EventWait['matcher']
    const progress = { unlisted: ['CI (.github/workflows/ci.yml)'] }
    const seen = '0 of 1 workflows completed; seen, but not in your list: CI (.github/workflows/ci.yml)'
    expect(waitProgress(wait({ matcher, progress }))).toBe(seen)
    expect(waitProgress(wait({ state: 'timed_out', matcher, progress, outcome: { expected: 1 } }))).toBe(seen)
    expect(waitProgress(wait({ state: 'matched', matcher, progress, outcome: { completed: 1, expected: 1 } }))).toBe('')
  })
  it('says what became of a resolved wait from its constrained fields', () => {
    expect(waitOutcome(wait({}))).toBe('')
    expect(waitOutcome(wait({ state: 'matched', outcome: { result: 'success' } }))).toBe('matched · success')
    expect(waitOutcome(wait({ state: 'timed_out' }))).toBe('timed out')
    expect(waitOutcome(wait({ state: 'uncovered', outcome: { reason: 'the subscription was removed' } }))).toBe('no longer covered: the subscription was removed')
    expect(waitOutcome(wait({ state: 'cancelled' }))).toBe('cancelled')
    // Cancel stores outcome.reason "cancelled"; who cancelled it is the end reason.
    // The end reasons the server writes (internal/eventwaits: Cancel and settle).
    expect(waitOutcome(wait({ state: 'cancelled', outcome: { reason: 'cancelled' }, end_reason: 'operator' }))).toBe('cancelled by an operator')
    expect(waitOutcome(wait({ state: 'cancelled', outcome: { reason: 'cancelled' }, end_reason: 'agent' }))).toBe('cancelled by the agent')
    expect(waitOutcome(wait({ state: 'cancelled', outcome: { reason: 'cancelled' }, end_reason: 'control' }))).toBe('cancelled by control')
    expect(waitOutcome(wait({ state: 'cancelled', outcome: { reason: 'The agent instance ended.' }, end_reason: 'ended' }))).toBe("cancelled: the agent's session ended")
    expect(waitOutcome(wait({ state: 'cancelled', outcome: { reason: 'cancelled' }, end_reason: 'space_archived' }))).toBe('cancelled: the space was archived')
    // An unknown reason still reads as words, never as a bare code.
    expect(waitOutcome(wait({ state: 'cancelled', end_reason: 'some_new_reason' }))).toBe('cancelled: some new reason')
  })
})
