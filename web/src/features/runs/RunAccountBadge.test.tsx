import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, render, screen, within } from '@testing-library/react'
import { beforeEach, describe, expect, it } from 'vitest'
import type { Run } from '@/api/client'
import { keys } from '@/api/queries'
import { RunAccountBadge } from './RunAccountBadge'

const run = (p: Partial<Run> & { account_ref?: string }): Run => {
  const { account_ref, ...rest } = p
  return { id: 'run_1', role: 'implementor', kind: 'worker', harness: 'claude-code', observed: 'running', space_id: 'spc_1', launch: { account_ref }, ...rest } as unknown as Run
}
const bindings = [
  { account_id: 'acc_a', name: 'claude-a', harness: 'claude-code', default: true, enabled: true },
  { account_id: 'acc_b', name: 'claude-b', harness: 'claude-code', default: false, enabled: true },
  { account_id: 'acc_x', name: 'codex-x', harness: 'codex', default: true, enabled: true },
]

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null,
    dispatchEvent: () => false })) as unknown as typeof window.matchMedia
})

function mount(r: Run, items: unknown = bindings) {
  const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
  if (items) qc.setQueryData(keys.spaceAccounts('spc_1'), items)
  const ui = (x: Run) => <MantineProvider><QueryClientProvider client={qc}><RunAccountBadge run={x} /></QueryClientProvider></MantineProvider>
  const view = render(ui(r))
  return { qc, container: view.container, rerender: (x: Run) => view.rerender(ui(x)) }
}

describe('RunAccountBadge', () => {
  it('shows the display name, not the ID, for the default account', () => {
    mount(run({ account_ref: 'acc_a' }))
    const b = screen.getByTestId('run-account-badge')
    expect(b).toHaveTextContent('claude-a')
    expect(b).not.toHaveTextContent('acc_a')
    expect(b).not.toHaveTextContent('stand-in')
  })
  it('marks a non-default account as a stand-in', () => {
    mount(run({ account_ref: 'acc_b' }))
    const b = screen.getByTestId('run-account-badge')
    expect(b).toHaveTextContent('claude-b · stand-in')
    expect(b).toHaveAttribute('data-fallback', 'true')
  })
  it('keeps each run on its own account: a switch starts a new run whose chip shows the target account', () => {
    const before = mount(run({ id: 'run_1', account_ref: 'acc_a' }))
    const after = mount(run({ id: 'run_2', account_ref: 'acc_b' }))
    expect(within(before.container).getByTestId('run-account-badge')).toHaveTextContent(/^claude-a$/)
    expect(within(after.container).getByTestId('run-account-badge')).toHaveTextContent('claude-b · stand-in')
  })
  it('follows a rename of the account', async () => {
    const { qc } = mount(run({ account_ref: 'acc_a' }))
    act(() => qc.setQueryData(keys.spaceAccounts('spc_1'), bindings.map((b) => (b.account_id === 'acc_a' ? { ...b, name: 'team-max' } : b))))
    expect(await screen.findByText('team-max')).toBeInTheDocument()
  })
  it.each([
    ['a run with no account', run({})],
    ['a non-Claude harness', run({ harness: 'codex', account_ref: 'acc_x' })],
    ['an account that is not in the space bindings', run({ account_ref: 'acc_gone' })],
  ])('is not shown for %s', (_n, r) => {
    mount(r)
    expect(screen.queryByTestId('run-account-badge')).not.toBeInTheDocument()
  })
  it('is not shown when the viewer cannot read the space accounts (no ID is shown instead)', () => {
    mount(run({ account_ref: 'acc_a' }), null)
    expect(screen.queryByTestId('run-account-badge')).not.toBeInTheDocument()
    expect(screen.queryByText(/acc_a/)).not.toBeInTheDocument()
  })
})
