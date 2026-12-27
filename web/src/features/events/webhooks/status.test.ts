import { describe, expect, it } from 'vitest'
import type { WebhookSource } from '@/api/client'
import { RESTORED_REASON, resultText, sourceStatus } from './status'

const src = (p: Partial<WebhookSource> = {}) => ({ enabled: true, auth_mode: 'signing', ...p }) as WebhookSource
const req = (result: string, last = '2026-12-27T10:00:00Z') => ({ result, count: 1, last })

describe('sourceStatus', () => {
  it('waits only when nothing has arrived at all', () => {
    expect(sourceStatus(src()).label).toBe('waiting for the first event')
    expect(sourceStatus(src(), [req('bad_credentials')]).label).toBe('requests refused')
    expect(sourceStatus(src({ last_event_at: '2026-12-27T10:00:00Z' })).label).toBe('receiving')
  })
  it('follows the newest result', () => {
    const s = src({ last_event_at: '2026-12-27T10:00:00Z' })
    expect(sourceStatus(s, [req('bad_credentials', '2026-12-27T09:00:00Z')]).label).toBe('receiving')
    // last_event_at is written at intervals: a newer accepted request counts too.
    expect(sourceStatus(s, [req('bad_credentials', '2026-12-27T11:00:00Z'), req('repeat', '2026-12-27T12:00:00Z')]).label).toBe('receiving')
  })
  it('does not call a source that has worked broken: anybody can send a refused request', () => {
    const later = '2026-12-27T11:00:00Z'
    for (const s of [src({ last_event_at: '2026-12-27T10:00:00Z' }), src()]) {
      const got = sourceStatus(s, [req('stored'), req('bad_credentials', later)])
      expect(got).toMatchObject({ label: 'latest request refused', color: 'owlYellow' })
      expect(got.detail).toContain('The last accepted request was at')
      expect(got.detail).toContain('was refused: the signature or token does not match the secret.')
      expect(got.detail).toContain('from anyone else who knows it')
      expect(got.detail).toMatch(/If failed ones are listed there: .*Replace secret.*Otherwise this source needs no change/)
      expect(got.detail).not.toContain('refusing GitLab')
    }
  })
  it('calls a source that never accepted a request broken', () => {
    const got = sourceStatus(src(), [req('bad_credentials')])
    expect(got).toMatchObject({ label: 'requests refused', color: 'owlRed' })
    expect(got.detail).toContain('Replace secret')
    expect(got.detail).not.toContain('refusing GitLab')
  })
  it('asks to add a refused address only if it is GitLab’s', () => {
    expect(sourceStatus(src(), [req('bad_address')]).detail).toContain('but only if it is your GitLab’s')
  })
  it('does not blame an archived space for a request that came while the source was disabled', () => {
    for (const s of [src(), src({ last_event_at: '2026-12-27T09:00:00Z' })]) {
      const got = sourceStatus(s, [req('inactive')])
      expect(got.detail).toContain('when the request arrived')
      expect(got.detail).toContain('Send a test')
      expect(got.detail).toContain('check whether')
      expect(got.detail).not.toContain('Restore')
    }
  })
  it('does not say receiving when nothing accepted was stored', () => {
    const s = src({ last_event_at: '2026-12-27T10:00:00Z' })
    // Healthy, as after a restart of central: not a warning.
    expect(sourceStatus(s, [req('unsupported'), req('no_project')])).toMatchObject({ label: 'nothing stored since start', color: 'owlBlue' })
    expect(sourceStatus(s, [req('unsupported'), req('stored')]).label).toBe('receiving')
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
