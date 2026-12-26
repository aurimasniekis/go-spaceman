import { describe, expect, it } from 'vitest'
import type { Run } from '@/api/client'
import { agentMessageBody, isBlockedOnDialog, formatDuration, runLabels, runStateText, runWaitsBadgeText, runTitle, runTone, sortRuns } from './runInfo'

const base = { id: 'run_1', role: 'control', kind: 'control', harness: 'claude-code', observed: 'running', desired: 'running', turn: 0,
  created_at: '2026-11-06T10:00:00Z', started_at: '2026-11-06T10:00:00Z' } as unknown as Run
const run = (p: Partial<Run>): Run => ({ ...base, ...p }) as Run
const now = Date.parse('2026-11-06T10:12:30Z')

describe('run display', () => {
  it('derives one tone from the observed state and the program status', () => {
    expect(runTone(run({ status: 'working' }))).toBe('working')
    expect(runTone(run({ status: 'idle' }))).toBe('idle')
    expect(runTone(run({ status: 'blocked' }))).toBe('attention')
    expect(runTone(run({ status_kind: 'permission' }))).toBe('attention')
    expect(runTone(run({ observed: 'starting' }))).toBe('starting')
    expect(runTone(run({ observed: 'unknown' }))).toBe('offline')
    expect(runTone(run({ observed: 'failed' }))).toBe('failed')
    expect(runTone(run({ observed: 'exited' }))).toBe('ended')
  })
  it('says the state in words', () => {
    expect(runStateText(run({ status: 'working' }), now)).toBe('working · 12m')
    expect(runStateText(run({ status: 'done' }), now)).toBe('idle')
    expect(runStateText(run({ status_kind: 'permission' }), now)).toBe('waiting for permission')
    expect(runStateText(run({ observed: 'exited', ended_at: '2026-11-06T10:10:30Z', end_reason: 'killed' }), now)).toBe('exited 2m ago · killed')
    expect(runStateText(run({ observed: 'unknown' }), now)).toBe('node offline')
    // ADR-0079: a live run waiting for its usage limit to reset, and one that ended (parked) at it.
    expect(runStateText(run({ status: 'idle', limit: { kind: 'five_hour', since: '2026-11-06T10:00:00Z' } }), now)).toBe('at usage limit')
    expect(runStateText(run({ status: 'idle', failure: 'authentication_failed' }), now)).toBe('idle · authentication failed')
    expect(runStateText(run({ status: 'working', failure: 'overloaded' }), now)).not.toContain('overloaded')
    expect(runStateText(run({ observed: 'exited', ended_at: '2026-11-06T10:10:30Z', end_reason: 'usage_limit' }), now)).toBe('exited 2m ago · usage limit')
  })
  it('says waiting for event for an idle run with open event waits, and badges a working one (ADR-0123)', () => {
    const waits = (open: number, next_deadline?: string) => ({ open, next_deadline, label: 'workflow_run owner/repo@1a2b3c4' })
    expect(runStateText(run({ status: 'idle', waits: waits(1, '2026-11-06T10:36:30Z') }), now)).toBe('waiting for event · 24m left')
    expect(runStateText(run({ status: 'idle', waits: waits(2, '2026-11-06T10:12:00Z') }), now)).toBe('waiting for event')
    expect(runStateText(run({ status: 'idle', waits: waits(0) }), now)).toBe('idle')
    // A usage limit wins; a working run keeps its state and gets the badge.
    expect(runStateText(run({ status: 'idle', waits: waits(1), limit: { kind: 'five_hour', since: '2026-11-06T10:00:00Z' } }), now)).toBe('at usage limit')
    expect(runStateText(run({ status: 'working', waits: waits(1, '2026-11-06T10:36:30Z') }), now)).toBe('working · 12m')
    expect(runWaitsBadgeText(run({ status: 'working', waits: waits(1) }))).toBe('1 wait')
    expect(runWaitsBadgeText(run({ status: 'working', waits: waits(3) }))).toBe('3 waits')
    expect(runWaitsBadgeText(run({ status: 'idle', waits: waits(1) }))).toBeNull()
    expect(runWaitsBadgeText(run({ status: 'working' }))).toBeNull()
  })
  it('says blocked on dialog instead of waiting for input', () => {
    const blocked = run({ status: 'blocked', status_kind: 'dialog' })
    expect(isBlockedOnDialog(blocked)).toBe(true)
    expect(runTone(blocked)).toBe('attention')
    expect(runStateText(blocked, now)).toBe('blocked on dialog')
    // Other blocked kinds, and a run that is gone, are not blocked on a dialog.
    expect(isBlockedOnDialog(run({ status: 'blocked', status_kind: 'question' }))).toBe(false)
    expect(runStateText(run({ status: 'blocked', status_kind: 'question' }), now)).toBe('waiting for input')
    expect(isBlockedOnDialog(run({ status: 'blocked', status_kind: 'dialog', observed: 'exited' }))).toBe(false)
    expect(isBlockedOnDialog(run({ status: 'blocked', status_kind: 'dialog', observed: 'unknown' }))).toBe(false)
  })
  it('formats durations in their two largest units', () => {
    expect(formatDuration(45_000)).toBe('45s')
    expect(formatDuration(750_000)).toBe('12m')
    expect(formatDuration(330_000)).toBe('5m 30s')
    expect(formatDuration(3 * 3600_000 + 5 * 60_000)).toBe('3h 5m')
    expect(formatDuration(2 * 86400_000 + 4 * 3600_000)).toBe('2d 4h')
  })
  it('titles, numbers duplicates and orders live agents first', () => {
    expect(runTitle(run({ turn: 4 }))).toBe('control #4')
    const a = run({ id: 'a', role: 'kb-support', kind: 'kb' }), b = run({ id: 'b', role: 'kb-support', kind: 'kb' }), c = run({ id: 'c', role: 'control' })
    expect([...runLabels([a, b, c]).values()]).toEqual(['kb-support (1)', 'kb-support (2)', 'control'])
    const ended = run({ id: 'e', observed: 'exited', role: 'old' })
    expect(sortRuns([ended, a, c]).map((r) => r.id)).toEqual(['c', 'a', 'e'])
  })
})

describe('message the agent', () => {
  it('forces delivery so a busy program still receives the message', () => {
    expect(agentMessageBody('stop and read the plan')).toEqual({ text: 'stop and read the plan', force: true })
  })
})
