import { MantineProvider } from '@mantine/core'
import { Notifications, notifications } from '@mantine/notifications'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Me, type Run } from '@/api/client'
import { keys } from '@/api/queries'
import type { LimitWait } from '@/features/limits/usageLimit'
import { axeViolations } from '@/test/axe'
import { RunWorkbench } from './RunWorkbench'

vi.mock('@/features/terminal/TerminalView', () => ({ TerminalView: () => <div data-testid="terminal" /> }))

const SPACE = 'spc_1'
const run = (p: Partial<Run> = {}): Run => ({
  id: 'run_1', role: 'implementor', kind: 'worker', harness: 'claude-code', observed: 'running', desired: 'running', status: 'working', turn: 3, space_id: SPACE,
  created_at: '2026-11-13T08:00:00Z', started_at: '2026-11-13T08:00:00Z', created_by: 'user:usr_1', instance_id: 'ins_1', generation: 1, node_id: 'nod_1',
  launch: {}, ...p,
}) as unknown as Run
const wait = (p: Partial<LimitWait> = {}): LimitWait => ({
  id: 'lwt_1', space_id: SPACE, run_id: 'run_1', run_kind: 'worker', role: 'implementor', node_id: 'nod_1', instance_id: 'ins_1', harness: 'claude-code',
  cause: 'planned_restart', state: 'waiting', last_error: 'waiting_for_idle', resume_at: new Date(Date.now() + 600_000).toISOString(), attempts: 0, version: 1,
  created_at: '2026-12-22T08:00:00Z', updated_at: '2026-12-22T08:00:00Z', ...p,
})
const me = (role: string): Me => ({ method: 'password', user: { id: 'usr_1', display_name: 'Op', grants: [{ role, domain: SPACE }] } }) as unknown as Me

let post: ReturnType<typeof vi.spyOn>
beforeEach(() => {
  window.matchMedia = ((q: string) => ({
    matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  window.scrollTo = () => {}
  notifications.clean() // the store outlives a test's tree
  vi.spyOn(api, 'GET').mockImplementation(() => new Promise(() => {}))
  post = vi.spyOn(api, 'POST').mockResolvedValue({ data: wait(), response: new Response() } as never)
})
afterEach(() => vi.restoreAllMocks())

async function show(role: string, waits: LimitWait[] = [], r = run()) {
  const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
  qc.setQueryData(keys.me, me(role))
  qc.setQueryData(keys.nodes, [])
  qc.setQueryData(keys.limitWaits(SPACE), waits)
  const root = createRootRoute({ component: () => <Outlet /> })
  const page = createRoute({ getParentRoute: () => root, path: '/', component: () => <RunWorkbench spaceId={SPACE} run={r} mode="live" onMode={() => {}} inspectorDefault={false} /> })
  const other = createRoute({ getParentRoute: () => root, path: 'spaces/$spaceId/runs/$runId' })
  const router = createRouter({ routeTree: root.addChildren([page, other]), history: createMemoryHistory({ initialEntries: ['/'] }) })
  render(
    <MantineProvider>
      <Notifications />
      <QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider>
    </MantineProvider>,
  )
  await screen.findByTestId('run-header')
}

describe('restarting a run (ADR-0127)', () => {
  it.each([['idle', /Restart when idle/], ['now', /Restart now/]])('asks for a restart: %s', async (when, item) => {
    await show('operator')
    fireEvent.click(screen.getByRole('button', { name: 'Restart' }))
    fireEvent.click(await screen.findByRole('menuitem', { name: item }))
    await waitFor(() => expect(post).toHaveBeenCalledWith('/spaces/{space_id}/runs/{run_id}/restart', {
      params: { path: { space_id: SPACE, run_id: 'run_1' } }, body: { when, reason: 'restarted from the web UI' } }))
  })

  it('offers no restart to a viewer, nor for a knowledge-base run or one that is stopping', async () => {
    await show('viewer', [wait()])
    expect(screen.queryByRole('button', { name: 'Restart' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Cancel restart' })).toBeNull()
  })
  it.each([{ kind: 'kb' }, { kind: 'dreamer' }, { desired: 'stopped' }])('offers no restart for %o', async (p) => {
    await show('operator', [], run(p as Partial<Run>))
    expect(screen.queryByRole('button', { name: 'Restart' })).toBeNull()
  })

  it('shows an armed restart and cancels it', async () => {
    await show('operator', [wait()])
    expect(screen.getByTestId('run-restart')).toHaveTextContent('Restarts at its next idle point')
    expect(await axeViolations(screen.getByTestId('run-restart'))).toEqual([])
    fireEvent.click(screen.getByRole('button', { name: 'Cancel restart' }))
    await waitFor(() => expect(post).toHaveBeenCalledWith('/spaces/{space_id}/runs/{run_id}/restart/cancel', { params: { path: { space_id: SPACE, run_id: 'run_1' } } }))
    expect(await screen.findByText('Restart cancelled')).toBeInTheDocument()
  })

  it('claims no cancel when the run is already restarting', async () => {
    post.mockResolvedValue({ error: { title: 'Precondition failed', status: 412, detail: 'the run is already restarting; it is too late to cancel' }, response: new Response(null, { status: 412 }) } as never)
    await show('operator', [wait()])
    fireEvent.click(screen.getByRole('button', { name: 'Cancel restart' }))
    expect(await screen.findByText('Could not cancel the restart')).toBeInTheDocument()
    expect(screen.queryByText('Restart cancelled')).toBeNull()
  })

  it('links the two runs of a restart, and ignores other waits', async () => {
    await show('operator', [wait({ state: 'resumed', last_error: '', new_run_id: 'run_2' }), wait({ id: 'lwt_0', run_id: 'run_0', new_run_id: 'run_1', state: 'resumed', last_error: '' })])
    expect(screen.getByRole('link', { name: 'a new run' })).toHaveAttribute('href', `/spaces/${SPACE}/runs/run_2`)
    expect(screen.getByRole('link', { name: 'an earlier run' })).toHaveAttribute('href', `/spaces/${SPACE}/runs/run_0`)
  })
  it('says what a restart would pick up, without restarting', async () => {
    await show('viewer', [], run({ restart_needed: ['model', 'mcp'] }))
    const notice = screen.getByTestId('run-restart-needed')
    expect(notice).toHaveTextContent('Changed since this run started: model, MCP servers.')
    expect(await axeViolations(notice)).toEqual([])
    expect(post).not.toHaveBeenCalled()
  })

  it('shows nothing for a usage-limit wait', async () => {
    await show('operator', [wait({ cause: undefined, last_error: '' })])
    expect(screen.queryByTestId('run-restart')).toBeNull()
  })
})
