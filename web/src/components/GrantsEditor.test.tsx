import { MantineProvider } from '@mantine/core'
import { render, screen, within } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { TokenGrantInput } from '@/api/client'
import { GrantsEditor } from './GrantsEditor'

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
    expect(options()).not.toContain('inbox:write')
    expect(options()).not.toContain('node:read')
    rerender(<MantineProvider><GrantsEditor scoped value={[{ role: 'viewer', domain: '*' }]} onChange={vi.fn()} /></MantineProvider>)
    expect(options()).toContain('node:read')
  })
})
