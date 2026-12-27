import { describe, expect, it } from 'vitest'
import { RESTORED_REASON, resultText, sourceStatus, type SourceWithReason } from './status'

const src = (p: Partial<SourceWithReason> = {}) => ({ enabled: true, ...p }) as SourceWithReason
const req = (result: string) => ({ result, count: 1, last: '2026-12-27T10:00:00Z' })

describe('sourceStatus', () => {
  it('waits only when nothing has arrived at all', () => {
    expect(sourceStatus(src()).label).toBe('waiting for the first event')
    expect(sourceStatus(src(), [req('bad_credentials')]).label).toBe('requests refused')
    expect(sourceStatus(src(), [req('bad_credentials'), req('unsupported')]).label).toBe('no stored event')
    expect(sourceStatus(src({ last_event_at: '2026-12-27T10:00:00Z' })).label).toBe('receiving')
  })
  it('says why a source is disabled, an unknown reason as text', () => {
    expect(sourceStatus(src({ enabled: false })).label).toBe('disabled')
    expect(sourceStatus(src({ enabled: false, disabled_reason: RESTORED_REASON })).label).toBe('restored from a backup')
    const other = sourceStatus(src({ enabled: false, disabled_reason: 'something new' }))
    expect(other.label).toBe('disabled')
    expect(other.detail).toContain('something new')
  })
  it('shows an unknown result by its name', () => {
    expect(resultText('brand_new')).toBe('brand_new')
  })
})
