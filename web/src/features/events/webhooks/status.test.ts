import { describe, expect, it } from 'vitest'
import type { WebhookSource } from '@/api/client'
import { RESTORED_REASON, resultText, sourceStatus } from './status'

const src = (p: Partial<WebhookSource> = {}) => ({ enabled: true, auth_mode: 'signing', ...p }) as WebhookSource
const req = (result: string, last = '2026-12-27T10:00:00Z') => ({ result, count: 1, last })

describe('sourceStatus', () => {
  it('waits only when nothing has arrived at all', () => {
    expect(sourceStatus(src()).label).toBe('waiting for the first event')
    expect(sourceStatus(src(), [req('bad_credentials')]).label).toBe('requests refused')
    expect(sourceStatus(src(), [req('unsupported')]).label).toBe('no stored event')
    expect(sourceStatus(src({ last_event_at: '2026-12-27T10:00:00Z' })).label).toBe('receiving')
  })
  it('follows the newest result', () => {
    const s = src({ last_event_at: '2026-12-27T10:00:00Z' })
    const broken = sourceStatus(s, [req('stored'), req('bad_credentials', '2026-12-27T11:00:00Z')])
    expect(broken.label).toBe('requests refused')
    expect(broken.detail).toContain('No request has been accepted since')
    expect(broken.detail).toContain('does not match the secret')
    expect(broken.detail).toContain('Replace secret')
    expect(sourceStatus(s, [req('bad_credentials', '2026-12-27T09:00:00Z')]).label).toBe('receiving')
    // last_event_at is written at intervals: a newer accepted request counts too.
    expect(sourceStatus(s, [req('bad_credentials', '2026-12-27T11:00:00Z'), req('repeat', '2026-12-27T12:00:00Z')]).label).toBe('receiving')
    expect(sourceStatus(src(), [req('unsupported'), req('bad_address', '2026-12-27T11:00:00Z')]).label).toBe('requests refused')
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
