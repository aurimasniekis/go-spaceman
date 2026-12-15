import { describe, expect, it } from 'vitest'
import { party } from './MessageDetail'

describe('party', () => {
  it('names an agent instance recipient (event-wait results, ADR-0123)', () => {
    expect(party('instance', 'ins_1')).toBe('agent instance ins_1')
    expect(party('instance')).toBe('an agent instance')
  })

  it('keeps the other recipients', () => {
    expect(party('control')).toBe('control')
    expect(party('role', 'implementor')).toBe('role implementor')
    expect(party('operators')).toBe('operators')
  })
})
