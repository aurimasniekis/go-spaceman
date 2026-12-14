import { MantineProvider } from '@mantine/core'
import { Notifications } from '@mantine/notifications'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, apiError, type Me, type Run } from '@/api/client'
import { axeViolations } from '@/test/axe'
import { keys } from '@/api/queries'
import { NARROW_QUERY } from '@/lib/media'
import { RunWorkbench } from './RunWorkbench'

// ghostty-web needs WebAssembly and a canvas; these tests are about the actions around the terminal.
vi.mock('@/features/terminal/TerminalView', () => ({ TerminalView: () => <div data-testid="terminal" /> }))

const SPACE = 'spc_1'
let narrow = false

const run = (p: Partial<Run> = {}): Run => ({
  id: 'run_1', role: 'implementor', kind: 'worker', harness: 'claude-code', observed: 'running', desired: 'running', status: 'working', turn: 3, space_id: SPACE,
  created_at: '2026-11-13T08:00:00Z', started_at: '2026-11-13T08:00:00Z', created_by: 'user:usr_1', instance_id: 'ins_1', generation: 1, node_id: 'nod_1',
  launch: {}, ...p,
}) as unknown as Run

const me = (grants: { role: string; domain: string }[]): Me => ({ method: 'password', user: { id: 'usr_1', display_name: 'Op', grants } }) as unknown as Me
const operator = me([{ role: 'operator', domain: SPACE }])

let post: ReturnType<typeof vi.spyOn>

beforeEach(() => {
  narrow = false
  window.matchMedia = ((q: string) => ({
    matches: narrow && q === NARROW_QUERY, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null,
    dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  window.scrollTo = () => {}
  // The editor scrolls a prefilled text's selection into view; jsdom has no layout.
  const rects = () => ({ length: 0, item: () => null, [Symbol.iterator]: [][Symbol.iterator] }) as unknown as DOMRectList
  Range.prototype.getClientRects ??= rects
  Range.prototype.getBoundingClientRect ??= () => new DOMRect()
  Element.prototype.getClientRects ??= rects
  vi.spyOn(api, 'GET').mockImplementation(() => new Promise(() => {}))
  post = vi.spyOn(api, 'POST').mockImplementation(() => new Promise(() => {}))
})
afterEach(() => vi.restoreAllMocks())

const ew = (p: Record<string, unknown>) => ({ id: 'ewt_1', space_id: SPACE, instance_id: 'ins_1', created_run_id: 'run_1', state: 'open', kind: 'workflow_run', label: 'workflow_run owner/repo@1a2b3c4',
  note: 'then merge and report', matcher: { kind: 'workflow_run' }, outcome: {}, progress: {}, covered_by: [], deadline: new Date(Date.now() + 24.5 * 60_000).toISOString(),
  created_at: '2026-11-13T08:00:00Z', version: 4, ...p })

async function show(who: Me, waits: unknown[]) {
  const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
  qc.setQueryData(keys.me, who)
  qc.setQueryData(keys.nodes, [])
  qc.setQueryData(keys.eventWaits(SPACE, {}), waits)
  qc.setQueryData(keys.eventWaits(SPACE, { state: 'open' }), (waits as { state: string }[]).filter((w) => w.state === 'open'))
  const root = createRootRoute({ component: () => <Outlet /> })
  const page = createRoute({ getParentRoute: () => root, path: '/', component: () => <RunWorkbench spaceId={SPACE} run={run()} mode="live" onMode={() => {}} inspectorDefault /> })
  const other = ['spaces/$spaceId/runs/$runId', 'spaces/$spaceId/messages'].map((path) => createRoute({ getParentRoute: () => root, path }))
  const router = createRouter({ routeTree: root.addChildren([page, ...other]), history: createMemoryHistory({ initialEntries: ['/'] }) })
  render(
    <MantineProvider>
      <Notifications />
      <QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider>
    </MantineProvider>,
  )
  await screen.findByTestId('run-header')
}

describe('workbench: event waits (ADR-0123)', () => {
  it('lists the open waits of the instance in the Waiting row and cancels one with its version', async () => {
    await show(operator, [ew({}), ew({ id: 'ewt_other', instance_id: 'ins_2', label: 'workflow_run other/repo@ffff' })])
    const rows = await screen.findAllByTestId('event-wait')
    expect(rows).toHaveLength(1)
    expect(rows[0]).toHaveTextContent('workflow_run owner/repo@1a2b3c4')
    expect(rows[0]).toHaveTextContent('Then: then merge and report')
    expect(rows[0]).toHaveTextContent('24m left')
    fireEvent.click(within(rows[0]).getByRole('button', { name: /^Cancel wait/ }))
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Cancel wait' }))
    await waitFor(() => expect(post).toHaveBeenCalledTimes(1))
    expect(post).toHaveBeenCalledWith('/spaces/{space_id}/event-waits/{wait_id}/cancel', { params: { path: { space_id: SPACE, wait_id: 'ewt_1' }, header: { 'If-Match': '"4"' } } })
  })

  it('builds the Waiting row from the open-state query, not from the capped full listing', async () => {
    // An open wait absent from the unfiltered listing (cut off at 500) still shows.
    const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
    qc.setQueryData(keys.me, operator)
    qc.setQueryData(keys.nodes, [])
    qc.setQueryData(keys.eventWaits(SPACE, {}), [])
    qc.setQueryData(keys.eventWaits(SPACE, { state: 'open' }), [ew({})])
    const root = createRootRoute({ component: () => <Outlet /> })
    const page = createRoute({ getParentRoute: () => root, path: '/', component: () => <RunWorkbench spaceId={SPACE} run={run()} mode="live" onMode={() => {}} inspectorDefault /> })
    const router = createRouter({ routeTree: root.addChildren([page]), history: createMemoryHistory({ initialEntries: ['/'] }) })
    render(<MantineProvider><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)
    expect(await screen.findByTestId('event-wait')).toHaveTextContent('workflow_run owner/repo@1a2b3c4')
  })

  it('on a 409 refreshes the waits, explains in plain words and keeps focus in the dialog', async () => {
    post.mockRejectedValueOnce(apiError({ detail: 'the wait changed since version 3', code: 'conflict' }, 409))
    await show(operator, [ew({})])
    const invalidate = vi.spyOn(QueryClient.prototype, 'invalidateQueries')
    fireEvent.click(within(await screen.findByTestId('event-wait')).getByRole('button', { name: /Cancel wait/ }))
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Cancel wait' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('This wait changed or already ended')
    expect(alert).not.toHaveTextContent(/version|\d/)
    expect(invalidate).toHaveBeenCalledWith({ queryKey: keys.eventWaitsAll(SPACE) })
    await waitFor(() => expect(screen.getByRole('dialog').contains(document.activeElement)).toBe(true))
  })

  it('has no axe violations with open and resolved waits showing', async () => {
    await show(operator, [ew({}), ew({ id: 'ewt_done', state: 'matched', outcome: { result: 'success' }, message_id: 'msg_1', resolved_at: '2026-11-13T09:00:00Z' })])
    fireEvent.click(await screen.findByText('1 resolved'))
    await screen.findByTestId('resolved-waits')
    expect(await axeViolations()).toEqual([])
  })

  it('offers no cancel to a viewer', async () => {
    await show(me([{ role: 'viewer', domain: SPACE }]), [ew({})])
    expect(await screen.findByTestId('event-wait')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /^Cancel wait/ })).not.toBeInTheDocument()
  })

  it('keeps resolved waits in a collapsed list with the outcome and the result message', async () => {
    await show(operator, [ew({ id: 'ewt_done', state: 'matched', outcome: { result: 'success' }, message_id: 'msg_1', resolved_at: '2026-11-13T09:00:00Z' })])
    fireEvent.click(await screen.findByText('1 resolved'))
    const done = await screen.findByTestId('resolved-waits')
    expect(done).toHaveTextContent('Matched')
    expect(done).toHaveTextContent('matched · success')
    expect(within(done).getByRole('link', { name: 'result message', hidden: true })).toBeInTheDocument()
    expect(within(done).queryByRole('button', { name: /^Cancel wait/ })).not.toBeInTheDocument()
  })
})
