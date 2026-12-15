import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Me } from '@/api/client'
import { keys } from '@/api/queries'
import { axeViolations } from '@/test/axe'
import { WaitsTab } from './WaitsTab'

const SPACE = 'spc_1'
const me = { method: 'password', user: { id: 'usr_1', display_name: 'Op', grants: [{ role: 'operator', domain: SPACE }] } } as unknown as Me
const ew = (p: Record<string, unknown>) => ({ id: 'ewt_1', space_id: SPACE, instance_id: 'ins_1', created_run_id: 'run_1', state: 'open', label: 'pull_request owner/repo#7', matcher: { kind: 'pull_request' },
  outcome: {}, progress: {}, covered_by: ['sub_1'], deadline: new Date(Date.now() + 3_600_000).toISOString(), created_at: '2026-11-13T08:00:00Z', version: 1, ...p })

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  vi.spyOn(api, 'GET').mockImplementation(() => new Promise(() => {}))
})
afterEach(() => vi.restoreAllMocks())

function show(waits: unknown[]) {
  const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
  qc.setQueryData(keys.me, me)
  qc.setQueryData(keys.eventWaits(SPACE, {}), waits)
  qc.setQueryData(keys.subscriptions(SPACE), [{ id: 'sub_1', name: 'github-ci' }])
  qc.setQueryData(keys.runs(SPACE), [])
  const root = createRootRoute({ component: () => <Outlet /> })
  const page = createRoute({ getParentRoute: () => root, path: '/', component: () => <WaitsTab spaceId={SPACE} /> })
  const runPage = createRoute({ getParentRoute: () => root, path: 'spaces/$spaceId/runs/$runId' })
  const router = createRouter({ routeTree: root.addChildren([page, runPage]), history: createMemoryHistory({ initialEntries: ['/'] }) })
  render(<MantineProvider><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)
}

describe('Events page: Waits tab', () => {
  it('lists waits with the subscription that covers each', async () => {
    show([ew({}), ew({ id: 'ewt_2', state: 'timed_out', label: 'workflow_run owner/repo@abc', covered_by: [] })])
    const rows = await screen.findAllByTestId('event-wait')
    expect(rows).toHaveLength(2)
    expect(rows[0]).toHaveTextContent('Covered by github-ci')
    expect(rows[1]).toHaveTextContent('Timed out')
  })
  it('sends the State and Run filters as query parameters', async () => {
    const get = vi.spyOn(api, 'GET').mockImplementation(() => new Promise(() => {}))
    show([ew({})])
    fireEvent.click(await screen.findByRole('textbox', { name: 'State' }))
    fireEvent.click(await screen.findByRole('option', { name: 'Timed out', hidden: true }))
    await waitFor(() => expect(get).toHaveBeenCalledWith('/spaces/{space_id}/event-waits', expect.objectContaining({ params: { path: { space_id: SPACE }, query: { state: 'timed_out', run_id: undefined } } })))
  })
  it('has no axe violations with waits listed', async () => {
    show([ew({}), ew({ id: 'ewt_2', state: 'matched', label: 'workflow_run owner/repo@abc', message_id: 'msg_1', resolved_at: '2026-11-13T09:00:00Z', outcome: { result: 'success' } })])
    await screen.findAllByTestId('event-wait')
    expect(await axeViolations()).toEqual([])
  })
  it('says so when there are none', async () => {
    show([])
    expect(await screen.findByText(/No event waits\./)).toBeInTheDocument()
  })
})
