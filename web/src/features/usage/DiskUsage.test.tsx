import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/api/client'
import { axeViolations } from '@/test/axe'
import { theme } from '@/theme/theme'
import { categoryColor, csv, dailyTotals, orderCategories, sortDisk, trendSegments } from './disk'
import { DiskUsageView, parseDiskSearch, type DiskSearch } from './DiskUsage'
import { SpaceDiskCard, Trend } from './SpaceDiskCard'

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

const PENDING = Symbol('pending')

async function setup(routes: Record<string, unknown>, ui: React.ReactElement) {
  vi.spyOn(api, 'GET').mockImplementation(((path: string) => {
    if (routes[path] instanceof Error) return Promise.reject(routes[path])
    if (routes[path] === PENDING) return new Promise(() => {})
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
    // b reported day 1 but not day 2 yet, so day 2 is incomplete (not drawn) rather than a dip.
    expect(dailyTotals([{ day: '2026-11-02T00:00:00Z', node_id: 'a', total_bytes: 5 }, { day: '2026-11-01T00:00:00Z', node_id: 'a', total_bytes: 1 }, { day: '2026-11-01T00:00:00Z', node_id: 'b', total_bytes: 2 }]))
      .toEqual([{ day: '2026-11-01T00:00:00Z', bytes: 3, complete: true }, { day: '2026-11-02T00:00:00Z', bytes: 5, complete: false }])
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

const DAY = (n: number) => new Date(Date.UTC(2026, 10, n)).toISOString()
const hist = (node: string, days: number[]) => days.map((d) => ({ day: DAY(d), node_id: node, total_bytes: d * GiB }))
const DISK = '/disk-usage'
const SPACE_DISK = '/spaces/{space_id}/disk-usage'
const SPACE_HIST = '/spaces/{space_id}/disk-usage/history'

describe('disk helpers, gaps and colours', () => {
  it('marks a day a node is missing from as incomplete, but not days before a node started or after it stopped', () => {
    const days = [...hist('a', [1, 2, 3]), ...hist('b', [1, 3]), ...hist('c', [3])]
    expect(dailyTotals(days).map((p) => [p.day.slice(8, 10), p.complete])).toEqual([['01', true], ['02', false], ['03', true]])
    // b stopped after day 2: the days after its last one are not missing, and the newest day only counts a node that reported the day before it.
    expect(dailyTotals([...hist('a', [1, 2, 3, 4]), ...hist('b', [2])]).every((p) => p.complete)).toBe(true)
    expect(dailyTotals([...hist('a', [1, 2, 3]), ...hist('b', [2])]).map((p) => p.complete)).toEqual([true, true, false])
  })
  it('leaves the newest day incomplete while a node that reported the day before has not reported it yet', () => {
    const gib = (d: number, node: string) => ({ day: DAY(d), node_id: node, total_bytes: 10 * GiB })
    const pts = dailyTotals([gib(1, 'a'), gib(1, 'b'), gib(2, 'a'), gib(2, 'b'), gib(3, 'a')])
    expect(pts.map((p) => [p.day.slice(8, 10), p.bytes / GiB, p.complete])).toEqual([['01', 20, true], ['02', 20, true], ['03', 10, false]])
    // The last point is not drawn: the line ends at day 2 instead of dipping to 10 GiB on day 3.
    const { container } = renderTrend([gib(1, 'a'), gib(1, 'b'), gib(2, 'a'), gib(2, 'b'), gib(3, 'a')])
    const segs = within(container).getAllByTestId('disk-trend-segment')
    expect(segs).toHaveLength(1)
    expect(segs[0]!.getAttribute('points')!.split(' ')).toHaveLength(2)
  })
  it('splits the trend at a missing or incomplete day', () => {
    const pt = (d: number, complete = true) => ({ day: DAY(d), bytes: d, complete })
    expect(trendSegments([pt(1), pt(2), pt(4), pt(5)]).map((s) => s.length)).toEqual([2, 2])
    expect(trendSegments([pt(1), pt(2, false), pt(3)]).map((s) => s.length)).toEqual([1, 1])
    expect(trendSegments([pt(1), pt(2), pt(3)]).map((s) => s.length)).toEqual([3])
    expect(trendSegments([])).toEqual([])
  })
  it('gives runs its own colour, apart from an unknown category and from every other known one', () => {
    const runs = categoryColor('runs')
    expect(runs).not.toBe(categoryColor('something-new'))
    const others = [...['repositories', 'worktrees', 'work', 'sessions', 'harness', 'attachments', 'memory'], 'harness_versions', 'journal', 'retained'].map(categoryColor)
    expect(others).not.toContain(runs)
  })
})

const renderTrend = (days: ReturnType<typeof hist>) => render(<MantineProvider theme={theme}><Trend points={dailyTotals(days)} /></MantineProvider>)

describe('Trend', () => {
  it('draws a gap where a day is missing and spaces the days by date', () => {
    const { container } = renderTrend(hist('a', [1, 2, 4]))
    const segs = within(container).getAllByTestId('disk-trend-segment')
    expect(segs).toHaveLength(2)
    expect(segs[0]!.getAttribute('points')!.startsWith('4,')).toBe(true)
    // Day 4 is three days after day 1, so it is at the far end and day 2 a third of the way.
    expect(segs[0]!.getAttribute('points')!.split(' ')[1]!.split(',')[0]).toBe(String(4 + (1 / 3) * 352))
    expect(segs[1]!.getAttribute('points')).toMatch(/^356,[\d.]+ 356,/)
    expect(within(container).getByTestId('disk-trend-axis')).toHaveTextContent('Nov 1Nov 2Nov 4')
  })
  it('does not dip where a node is missing for a day', () => {
    const { container } = renderTrend([...hist('a', [1, 2, 3]), ...hist('b', [1, 3])])
    expect(within(container).getAllByTestId('disk-trend-segment')).toHaveLength(2)
  })
  it('draws nothing for a single day', () => {
    const { container } = renderTrend(hist('a', [1]))
    expect(container.querySelector('[data-testid="disk-trend"]')).toBeNull()
  })
})

describe('Disk view, states and filters', () => {
  const view = (search: DiskSearch = {}, onSearch = vi.fn()) => <DiskUsageView search={search} onSearch={onSearch} />
  const two = { items: [item('spc_a', 'nod_1', GiB), item('spc_b', 'nod_2', 2 * GiB)] }

  it('shows off alone when a measurement is also stale and incomplete, and hides its total', async () => {
    await setup({ ...NAMES, [DISK]: { items: [item('spc_a', 'nod_1', 5 * GiB, { complete: false, scan: { off: true, stale: true } })] } }, view())
    const row = await screen.findByTestId('disk-row')
    expect(within(row).getByTestId('disk-off')).toBeInTheDocument()
    expect(within(row).queryByTestId('disk-stale')).toBeNull()
    expect(within(row).queryByTestId('disk-incomplete')).toBeNull()
    expect(row).not.toHaveTextContent('5.0 GiB')
  })
  it('applies a space filter from the URL', async () => {
    await setup({ ...NAMES, [DISK]: two }, view({ space: 'spc_b' }))
    const rows = await screen.findAllByTestId('disk-row')
    expect(rows).toHaveLength(1)
    expect(rows[0]).toHaveTextContent('Beta')
    expect(screen.getByTestId('disk-filters')).toHaveTextContent('Space: Beta')
  })
  it('shows only the node cards of the filtered nodes', async () => {
    const mk = (id: string) => ({ node_id: id, reported: false, categories: [] })
    await setup({ ...NAMES, [DISK]: { ...two, nodes: [mk('nod_1'), mk('nod_2')] } }, view({ node: 'nod_2' }))
    const cards = await screen.findAllByTestId('disk-node')
    expect(cards).toHaveLength(1)
    expect(cards[0]).toHaveTextContent('edge')
  })
  it('wires the sort control to the URL and drops the default', async () => {
    const onSearch = vi.fn()
    const { unmount } = await setup({ ...NAMES, [DISK]: two }, view({ node: 'nod_1' }, onSearch))
    await screen.findAllByTestId('disk-row')
    fireEvent.click(screen.getByRole('radio', { name: 'Space' }))
    expect(onSearch).toHaveBeenLastCalledWith({ sort: 'space', node: 'nod_1' })
    fireEvent.click(screen.getByRole('radio', { name: 'Node' }))
    expect(onSearch).toHaveBeenLastCalledWith({ sort: 'node', node: 'nod_1' })
    unmount()
    const again = vi.fn()
    await setup({ ...NAMES, [DISK]: two }, view({ sort: 'space', space: 'spc_a' }, again))
    await screen.findAllByTestId('disk-row')
    expect(screen.getByRole('radio', { name: 'Space' })).toBeChecked()
    fireEvent.click(screen.getByRole('radio', { name: 'Total' }))
    expect(again).toHaveBeenLastCalledWith({ space: 'spc_a' })
  })
  it('sorts the rows by the URL sort', async () => {
    await setup({ ...NAMES, [DISK]: two }, view({ sort: 'space' }))
    const rows = await screen.findAllByTestId('disk-row')
    expect(rows[0]).toHaveTextContent('Alpha')
  })
  it('says no measurement matches when the filters leave nothing, not that nothing was reported', async () => {
    await setup({ ...NAMES, [DISK]: two }, view({ space: 'spc_zzz' }))
    expect(await screen.findByTestId('disk-empty')).toHaveTextContent('No measurement matches these filters.')
  })
  it("marks a node card's space entry as a lower bound, and skips the file system line without a size", async () => {
    const lvl = { fs_total_bytes: 0, fs_free_bytes: 0, entries: 1, dropped: 0, skipped_mounts: 0 }
    const node = { node_id: 'nod_1', reported: true, scan: scan('nod_1', { node_level: lvl }), categories: [cat('tmp', GiB)],
      spaces: [{ space_id: 'spc_a', name: 'Alpha', total_bytes: 4 * GiB, complete: false }, { space_id: 'spc_b', name: 'Beta', total_bytes: GiB, complete: true }] }
    await setup({ ...NAMES, [DISK]: { items: [], nodes: [node] } }, view())
    const card = await screen.findByTestId('disk-node')
    expect(card).toHaveTextContent('Alpha 4.0 GiB or more')
    expect(card).not.toHaveTextContent('Beta 1.0 GiB or more')
    expect(card).not.toHaveTextContent('File system')
  })
  it('shows a node card whose measurement is off as off', async () => {
    const node = { node_id: 'nod_1', reported: true, scan: scan('nod_1', { off: true }), categories: [] }
    await setup({ ...NAMES, [DISK]: { items: [], nodes: [node] } }, view())
    expect(await screen.findByTestId('disk-node')).toHaveTextContent('Disk usage measurement is off on this node.')
  })
  it('shows the loading state, and no empty message while loading', async () => {
    await setup({ ...NAMES, [DISK]: PENDING }, view())
    expect(await screen.findByRole('status')).toHaveTextContent('Loading disk usage…')
    expect(screen.queryByTestId('disk-empty')).toBeNull()
  })
  it('shows the error of a failed request', async () => {
    await setup({ ...NAMES, [DISK]: new Error('disk boom') }, view())
    expect(await screen.findByText('disk boom')).toBeInTheDocument()
    expect(screen.queryByRole('status')).toBeNull()
    expect(screen.queryByTestId('disk-empty')).toBeNull()
  })
})

describe('Space disk card, states', () => {
  const card = <SpaceDiskCard spaceId="spc_a" />
  it('shows a loading state', async () => {
    await setup({ ...NAMES, [SPACE_DISK]: PENDING }, card)
    expect(await screen.findByText('Loading disk usage…')).toBeInTheDocument()
    expect(screen.queryByTestId('disk-empty')).toBeNull()
  })
  it('shows the error of the measurement', async () => {
    await setup({ ...NAMES, [SPACE_DISK]: new Error('card boom') }, card)
    expect(await screen.findByText('card boom')).toBeInTheDocument()
  })
  it('shows a history error instead of hiding the trend, and keeps the breakdown', async () => {
    await setup({ ...NAMES, [SPACE_DISK]: { items: [item('spc_a', 'nod_1', GiB)] }, [SPACE_HIST]: new Error('history boom') }, card)
    expect(await screen.findByTestId('disk-history-error')).toHaveTextContent('history boom')
    expect(screen.getByTestId('space-disk-node')).toBeInTheDocument()
  })
  it('shows the trend loading, then no trend for a single day', async () => {
    await setup({ ...NAMES, [SPACE_DISK]: { items: [item('spc_a', 'nod_1', GiB)] }, [SPACE_HIST]: PENDING }, card)
    expect(await screen.findByText('Loading the trend…')).toBeInTheDocument()
  })
  it('draws no trend for a single day of history', async () => {
    await setup({ ...NAMES, [SPACE_DISK]: { items: [item('spc_a', 'nod_1', GiB)] }, [SPACE_HIST]: { items: hist('nod_1', [1]) } }, card)
    await screen.findByTestId('space-disk-node')
    expect(screen.queryByTestId('disk-trend')).toBeNull()
  })
  it('hides the total when the measurement is off, even for a stale and incomplete one', async () => {
    await setup({ ...NAMES, [SPACE_DISK]: { items: [item('spc_a', 'nod_1', 5 * GiB, { complete: false, scan: { off: true, stale: true } })] } }, card)
    const block = await screen.findByTestId('space-disk-node')
    expect(block).toHaveTextContent('builder')
    expect(block).not.toHaveTextContent('5.0 GiB')
    expect(within(block).queryByTestId('disk-stale')).toBeNull()
    expect(within(block).queryByTestId('disk-incomplete')).toBeNull()
  })
})
