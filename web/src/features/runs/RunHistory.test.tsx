import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Run } from '@/api/client'
import { keys, RUNS_PAGE } from '@/api/queries'
import { RunHistory } from './RunHistory'

// A page of 3 instead of 200: rendering hundreds of rows takes seconds in jsdom.
vi.mock('@/api/queries', async (original) => ({ ...(await original<typeof import('@/api/queries')>()), RUNS_PAGE: 3 }))

const SPACE = 'spc_1'
const run = (id: string) => ({ id, space_id: SPACE, kind: 'worker', role: 'dev', harness: 'claude-code', observed: 'exited', created_at: '2026-11-13T08:00:00Z' }) as unknown as Run

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
})
afterEach(() => vi.restoreAllMocks())

function show(shared: Run[]) {
  const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
  qc.setQueryData(keys.runs(SPACE), shared)
  const root = createRootRoute({ component: () => <Outlet /> })
  const page = createRoute({ getParentRoute: () => root, path: '/', component: () => <RunHistory spaceId={SPACE} /> })
  const runPage = createRoute({ getParentRoute: () => root, path: 'spaces/$spaceId/runs/$runId' })
  const router = createRouter({ routeTree: root.addChildren([page, runPage]), history: createMemoryHistory({ initialEntries: ['/'] }) })
  render(<MantineProvider><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)
}

const newest = Array.from({ length: RUNS_PAGE }, (_, i) => run(`run_new${i}`))

describe('Run history', () => {
  it('loads the older runs page by page when asked', async () => {
    const pages: Record<string, { items: Run[]; next_cursor?: string }> = {
      '': { items: newest, next_cursor: 'c1' },
      c1: { items: [run('run_old1')], next_cursor: 'c2' },
      c2: { items: [run('run_old2')] },
    }
    const get = vi.spyOn(api, 'GET').mockImplementation(((_: string, o: { params: { query: { cursor?: string } } }) =>
      Promise.resolve({ data: pages[o.params.query.cursor ?? ''], response: new Response() })) as never)
    show(newest)
    const button = await screen.findByRole('button', { name: 'Show older runs' })
    expect(get).not.toHaveBeenCalled()
    fireEvent.click(button)
    expect(await screen.findByText('run_old1')).toBeInTheDocument()
    expect(screen.queryByText('run_old2')).not.toBeInTheDocument()
    await waitFor(() => expect(button).not.toHaveAttribute('data-loading'))
    fireEvent.click(button)
    expect(await screen.findByText('run_old2')).toBeInTheDocument()
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Show older runs' })).not.toBeInTheDocument())
  })
  it('offers nothing more for a history that fits one page', async () => {
    show([run('run_only')])
    expect(await screen.findByText('run_only')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Show older runs' })).not.toBeInTheDocument()
  })
})
