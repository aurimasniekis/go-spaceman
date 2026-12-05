import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/api/client'
import { axeViolations } from '@/test/axe'
import { theme } from '@/theme/theme'
import { csv, dailyTotals, orderCategories, sortDisk } from './disk'
import { DiskUsageView, parseDiskSearch, type DiskSearch } from './DiskUsage'
import { SpaceDiskCard } from './SpaceDiskCard'

beforeEach(() => {
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
})
afterEach(() => vi.restoreAllMocks())

const NOW = Date.now()
const iso = (msAgo: number) => new Date(NOW - msAgo).toISOString()
const cat = (name: string, b: number, complete = true) => ({ name, bytes: b, files: 3, complete })
const scan = (node: string, o: Record<string, unknown> = {}) => ({ node_id: node, scan_id: 's1', started_at: iso(23 * 60_000 + 40_000), finished_at: iso(23 * 60_000), reported_at: iso(22 * 60_000), interval_seconds: 3600, complete: true, off: false, stale: false, ...o })
const GiB = 1024 ** 3
const item = (space: string, node: string, total: number, o: Record<string, unknown> = {}, cats = [cat('repositories', total * 0.75), cat('worktrees', total * 0.25)]) => ({ space_id: space, node_id: node, total_bytes: total, complete: true, categories: cats, scan: scan(node, o.scan as Record<string, unknown>), ...o, })

async function setup(routes: Record<string, unknown>, ui: React.ReactElement) {
  vi.spyOn(api, 'GET').mockImplementation(((path: string) => {
    if (path in routes) return Promise.resolve({ data: routes[path], response: new Response() })
    return Promise.resolve({ data: { items: [] }, response: new Response() })
  }) as never)
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  // The rows link to a space's usage page, which needs a router around them.
  const router = createRouter({
    routeTree: createRootRoute({ component: () => <MantineProvider theme={theme}><QueryClientProvider client={qc}>{ui}</QueryClientProvider></MantineProvider> }),
    history: createMemoryHistory(),
  })
  await router.load()
  return render(<RouterProvider router={router} />)
}

const NAMES = { '/spaces': { items: [{ id: 'spc_a', name: 'Alpha' }, { id: 'spc_b', name: 'Beta' }] }, '/nodes': { items: [{ id: 'nod_1', name: 'builder' }, { id: 'nod_2', name: 'edge' }] } }

describe('disk helpers', () => {
  it('orders categories in their fixed order', () => {
    expect(orderCategories([cat('memory', 1), cat('zzz', 1), cat('repositories', 1), cat('tmp', 1)]).map((c) => c.name)).toEqual(['repositories', 'memory', 'tmp', 'zzz'])
  })
  it('sorts by total by default, then by name', () => {
    const rows = [item('spc_a', 'nod_2', 10), item('spc_b', 'nod_1', 30), item('spc_a', 'nod_1', 10)] as never[]
    const sp = (id: string) => ({ spc_a: 'Alpha', spc_b: 'Beta' })[id] ?? id
    const nd = (id: string) => ({ nod_1: 'builder', nod_2: 'edge' })[id] ?? id
    const ids = (s: 'total' | 'space' | 'node') => sortDisk(rows, s, sp, nd).map((r: { space_id: string; node_id: string }) => r.space_id + r.node_id)
    expect(ids('total')).toEqual(['spc_bnod_1', 'spc_anod_1', 'spc_anod_2'])
    expect(ids('space')).toEqual(['spc_anod_1', 'spc_anod_2', 'spc_bnod_1'])
    expect(ids('node')).toEqual(['spc_anod_1', 'spc_bnod_1', 'spc_anod_2'])
  })
  it('sums the daily totals over nodes, oldest first', () => {
    expect(dailyTotals([{ day: '2026-11-02T00:00:00Z', node_id: 'a', total_bytes: 5 }, { day: '2026-11-01T00:00:00Z', node_id: 'a', total_bytes: 1 }, { day: '2026-11-01T00:00:00Z', node_id: 'b', total_bytes: 2 }]))
      .toEqual([{ day: '2026-11-01T00:00:00Z', bytes: 3 }, { day: '2026-11-02T00:00:00Z', bytes: 5 }])
  })
  it('reads the URL defensively', () => {
    expect(parseDiskSearch({ sort: 'bogus', node: ' a, a,b ', space: 5 })).toEqual({ node: 'a,b' })
    expect(parseDiskSearch({ sort: 'node' })).toEqual({ sort: 'node' })
    expect(csv(undefined)).toEqual([])
  })
})

describe('Disk view', () => {
  const view = (search: DiskSearch = {}, onSearch = vi.fn()) => <DiskUsageView search={search} onSearch={onSearch} />

  it('lists a row per space and node with the total, the bar, the age and the flags, and has no axe violations', async () => {
    const list = { items: [item('spc_a', 'nod_1', 4 * GiB), item('spc_b', 'nod_1', 1 * GiB, { complete: false, scan: { stale: true } }), item('spc_b', 'nod_2', 0, { scan: { off: true } }, [])] }
    const v = await setup({ ...NAMES, '/disk-usage': list }, view())
    const rows = await screen.findAllByTestId('disk-row')
    expect(rows).toHaveLength(3)
    expect(rows[0]).toHaveTextContent('Alpha')
    expect(rows[0]).toHaveTextContent('4.0 GiB')
    expect(rows[0]).toHaveTextContent('measured 23m ago')
    expect(within(rows[0]!).getByRole('img', { name: /Alpha on builder: Repositories 3\.0 GiB, Worktrees 1\.0 GiB/ })).toBeInTheDocument()
    expect(rows[1]).toHaveTextContent('stale')
    expect(rows[1]).toHaveTextContent('incomplete')
    expect(rows[2]).toHaveTextContent('Disk usage measurement is off on this node.')
    expect(within(rows[2]!).getByTestId('disk-off')).toBeInTheDocument()
    expect(screen.queryByTestId('disk-node')).toBeNull()
    expect(await axeViolations(v.container)).toEqual([])
  })

  it('says so when nothing was measured', async () => {
    await setup({ ...NAMES, '/disk-usage': { items: [] } }, view())
    expect(await screen.findByTestId('disk-empty')).toHaveTextContent('too old to report disk usage')
  })

  it('filters by clicking a node and removes the filter again', async () => {
    const onSearch = vi.fn()
    await setup({ ...NAMES, '/disk-usage': { items: [item('spc_a', 'nod_1', GiB), item('spc_a', 'nod_2', GiB)] } }, view({}, onSearch))
    await screen.findAllByTestId('disk-row')
    fireEvent.click(screen.getAllByRole('button', { name: 'Filter by node edge' })[0]!)
    expect(onSearch).toHaveBeenCalledWith({ node: 'nod_2' })
  })

  it('applies a node filter from the URL', async () => {
    await setup({ ...NAMES, '/disk-usage': { items: [item('spc_a', 'nod_1', GiB), item('spc_a', 'nod_2', GiB)] } }, view({ node: 'nod_2' }))
    expect(await screen.findAllByTestId('disk-row')).toHaveLength(1)
    expect(screen.getByTestId('disk-filters')).toHaveTextContent('Node: edge')
  })

  it('shows node cards for node:read, with the other spaces entry named', async () => {
    const lvl = { fs_total_bytes: 100 * GiB, fs_free_bytes: 60 * GiB, entries: 12345, dropped: 0, skipped_mounts: 0 }
    const node = { node_id: 'nod_1', reported: true, scan: scan('nod_1', { node_level: lvl }), categories: [cat('harness_versions', 2 * GiB), cat('tmp', GiB / 2)],
      spaces: [{ space_id: 'spc_a', name: 'Alpha', total_bytes: 4 * GiB, complete: true }, { space_id: '', name: '', other: true, total_bytes: 6 * GiB, complete: true }] }
    const quiet = { node_id: 'nod_2', reported: false, categories: [] }
    const v = await setup({ ...NAMES, '/disk-usage': { items: [item('spc_a', 'nod_1', 4 * GiB, { scan: { node_level: lvl } })], nodes: [node, quiet] } }, view())
    const cards = await screen.findAllByTestId('disk-node')
    expect(cards).toHaveLength(2)
    expect(cards[0]).toHaveTextContent('40.0 GiB used, 60.0 GiB free of 100.0 GiB')
    expect(cards[0]).toHaveTextContent('Spaces together: 10.0 GiB')
    expect(cards[0]).toHaveTextContent('Last scan took 40 s')
    expect(cards[0]).toHaveTextContent('Harness versions 2.0 GiB')
    expect(cards[0]).toHaveTextContent('Other spaces 6.0 GiB')
    expect(cards[0]).toHaveTextContent('Alpha 4.0 GiB')
    expect(cards[1]).toHaveTextContent('No measurement yet')
    expect(await axeViolations(v.container)).toEqual([])
  })
})

describe('Space disk card', () => {
  it('shows a block per node with the breakdown, the age and the trend', async () => {
    const v = await setup({ ...NAMES, '/spaces/{space_id}/disk-usage': { items: [item('spc_a', 'nod_1', 2 * GiB)] },
      '/spaces/{space_id}/disk-usage/history': { items: [{ day: '2026-11-01T00:00:00Z', node_id: 'nod_1', total_bytes: GiB }, { day: '2026-11-02T00:00:00Z', node_id: 'nod_1', total_bytes: 2 * GiB }] } }, <SpaceDiskCard spaceId="spc_a" />)
    const block = await screen.findByTestId('space-disk-node')
    expect(block).toHaveTextContent('builder · 2.0 GiB')
    expect(block).toHaveTextContent('measured 23m ago')
    expect(await screen.findByTestId('disk-trend')).toHaveTextContent('Nov 1 to Nov 2: 1.0 GiB to 2.0 GiB')
    expect(await axeViolations(v.container)).toEqual([])
  })
  it('says the measurement is off, and when there is none', async () => {
    await setup({ ...NAMES, '/spaces/{space_id}/disk-usage': { items: [item('spc_a', 'nod_1', 0, { scan: { off: true } }, [])] } }, <SpaceDiskCard spaceId="spc_a" />)
    expect(await screen.findByText('Disk usage measurement is off on this node.')).toBeInTheDocument()
  })
  it('shows the empty state', async () => {
    await setup({ ...NAMES, '/spaces/{space_id}/disk-usage': { items: [] } }, <SpaceDiskCard spaceId="spc_a" />)
    expect(await screen.findByTestId('disk-empty')).toHaveTextContent('No measurement yet')
  })
})
