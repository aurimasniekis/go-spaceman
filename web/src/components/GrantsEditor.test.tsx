import { MantineProvider } from '@mantine/core'
import { useState } from 'react'
import { fireEvent, render, screen, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { TokenGrantInput } from '@/api/client'
import { grantablePermissions } from '@/lib/permissions'
import { GrantsEditor, hasEmptyNarrowing, MAX_GRANT_PERMISSIONS } from './GrantsEditor'

vi.mock('@/api/queries', () => ({ useSpaces: () => ({ data: [{ id: 'spc_1', name: 'Alpha' }] }) }))

window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia

globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver

const show = (value: TokenGrantInput[], scoped: boolean, onChange = vi.fn()) =>
  render(<MantineProvider><GrantsEditor scoped={scoped} value={value} onChange={onChange} /></MantineProvider>)

describe('GrantsEditor permission picker', () => {
  it('has no picker unless scoped', () => {
    show([{ role: 'viewer', domain: '*' }], false)
    expect(screen.queryByRole('textbox', { name: 'Permissions of grant 1' })).toBeNull()
  })
  it('offers a picker per grant when scoped and shows the narrowed permissions', () => {
    show([{ role: 'operator', domain: '*', permissions: ['inbox:write', 'inbox:read_own'] }, { role: 'viewer', domain: 'spc_1' }], true)
    expect(screen.getByRole('textbox', { name: 'Permissions of grant 1' })).toBeTruthy()
    expect(screen.getByRole('textbox', { name: 'Permissions of grant 2' })).toBeTruthy()
    expect(screen.getAllByText('inbox:write').length).toBeGreaterThan(0)
    expect(screen.getAllByText('inbox:read_own').length).toBeGreaterThan(0)
  })
  it('lists only what the role holds, and global-only permissions only in *', () => {
    const options = () => within(screen.getByRole('listbox', { name: 'Permissions of grant 1', hidden: true })).getAllByRole('option', { hidden: true }).map((o) => o.textContent)
    const { rerender } = show([{ role: 'viewer', domain: 'spc_1' }], true)
    expect(options()).toContain('inbox:read_own')
    expect(options()).toContain('attachment:read_own')
    expect(options()).not.toContain('inbox:write')
    expect(options()).not.toContain('node:read')
    rerender(<MantineProvider><GrantsEditor scoped value={[{ role: 'viewer', domain: '*' }]} onChange={vi.fn()} /></MantineProvider>)
    expect(options()).toContain('node:read')
  })
  it('gives the picker a visible label', () => {
    show([{ role: 'admin', domain: '*' }], true)
    expect(screen.getByText('Permissions of grant 1')).toBeTruthy()
  })
})

describe('GrantsEditor narrowing never widens', () => {
  const Harness = ({ initial, spy }: { initial: TokenGrantInput[]; spy: (g: TokenGrantInput[]) => void }) => {
    const [v, setV] = useState(initial)
    return <GrantsEditor scoped value={v} onChange={(g) => { spy(g); setV(g) }} />
  }
  it('keeps an empty narrowing when a scope change drops every pick (admin, *, [user:write] -> a space)', () => {
    const spy = vi.fn()
    render(<MantineProvider><Harness initial={[{ role: 'admin', domain: '*', permissions: ['user:write'] }]} spy={spy} /></MantineProvider>)
    fireEvent.click(screen.getByRole('textbox', { name: 'Scope' }))
    fireEvent.click(screen.getByRole('option', { name: 'Alpha', hidden: true }))
    const last = spy.mock.calls.at(-1)![0] as TokenGrantInput[]
    expect(last[0].domain).toBe('spc_1')
    expect(last[0].permissions).toEqual([])
    expect(hasEmptyNarrowing(last)).toBe(true)
    expect(screen.getByText(/No permissions left/)).toBeTruthy()
    expect(screen.getByText(/Dropped .*user:write/)).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Use the whole role' }))
    expect((spy.mock.calls.at(-1)![0] as TokenGrantInput[])[0].permissions).toBeUndefined()
  })
  it('reports only the dropped picks when some survive', () => {
    const spy = vi.fn()
    render(<MantineProvider><Harness initial={[{ role: 'admin', domain: '*', permissions: ['user:write', 'inbox:write'] }]} spy={spy} /></MantineProvider>)
    fireEvent.click(screen.getByRole('textbox', { name: 'Scope' }))
    fireEvent.click(screen.getByRole('option', { name: 'Alpha', hidden: true }))
    expect((spy.mock.calls.at(-1)![0] as TokenGrantInput[])[0].permissions).toEqual(['inbox:write'])
    expect(screen.getByText(/Dropped .*user:write/)).toBeTruthy()
  })
  it('clearing a narrowed picker gives [] (stays narrowed), never undefined', () => {
    const spy = vi.fn()
    render(<MantineProvider><Harness initial={[{ role: 'operator', domain: '*', permissions: ['inbox:write', 'inbox:read_own'] }]} spy={spy} /></MantineProvider>)
    const clear = document.querySelector('.mantine-InputClearButton-root') as HTMLElement
    fireEvent.click(clear)
    const last = spy.mock.calls.at(-1)![0] as TokenGrantInput[]
    expect(last[0].permissions).toEqual([])
    expect(hasEmptyNarrowing(last)).toBe(true)
  })
  it('caps a grant at 32 permissions (maxValues): the 32nd pick is taken, the 33rd refused', () => {
    expect(MAX_GRANT_PERMISSIONS).toBe(32)
    const all = grantablePermissions('admin', '*')
    expect(all.length).toBeGreaterThan(33)
    const pick = (name: string) => fireEvent.click(screen.getByRole('option', { name, hidden: true }))
    const spy = vi.fn()
    const { unmount } = render(<MantineProvider><Harness initial={[{ role: 'admin', domain: '*', permissions: all.slice(0, 31) }]} spy={spy} /></MantineProvider>)
    pick(all[31])
    expect((spy.mock.calls.at(-1)![0] as TokenGrantInput[])[0].permissions).toHaveLength(32)
    unmount()
    const spy2 = vi.fn()
    render(<MantineProvider><Harness initial={[{ role: 'admin', domain: '*', permissions: all.slice(0, 32) }]} spy={spy2} /></MantineProvider>)
    pick(all[32])
    expect(spy2).not.toHaveBeenCalled()
  })
  it('hasEmptyNarrowing is false for whole-role and narrowed grants', () => {
    expect(hasEmptyNarrowing([{ role: 'viewer', domain: '*' }, { role: 'admin', domain: '*', permissions: ['user:write'] }])).toBe(false)
  })
})
