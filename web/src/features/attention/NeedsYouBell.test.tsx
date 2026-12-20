import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type HumanAction, type Me } from '@/api/client'
import { keys } from '@/api/queries'
import { changeListeners } from '@/api/watch'
import { NotificationWatcher } from '@/features/notifications/NotificationWatcher'
import { NeedsDrawer } from './NeedsDrawer'
import { NeedsYouBell } from './NeedsYouBell'

vi.mock('@/features/human/ActionDetail', () => ({ ActionDetail: ({ action }: { action: HumanAction }) => <div>Detail of {action.title}</div> }))

const me = { method: 'password', user: { id: 'usr_1', display_name: 'Op', grants: [{ role: 'operator', domain: 'spc_1' }] } } as unknown as Me
const act1 = (id: string, title: string, created_at: string) =>
  ({ id, space_id: 'spc_1', title, type: 'question', priority: 'normal', status: 'open', version: 1, created_at, reminder_count: 0 }) as unknown as HumanAction
const older = act1('hum_old', 'Older question', '2026-12-01T00:00:00Z')
const newer = act1('hum_new', 'Newer approval', '2026-12-02T00:00:00Z')

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null,
    dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  vi.spyOn(api, 'GET').mockImplementation(((path: string, init?: { params?: { path?: { action_id?: string } } }) => {
    const res = (data: unknown) => Promise.resolve({ data, response: new Response() })
    if (path === '/human-actions') return res({ items: [older, newer], total: 2, counts: { spc_1: 2 } })
    if (path === '/spaces') return res({ items: [{ id: 'spc_1', name: 'Alpha' }] })
    if (path === '/auth/me/notification-preferences') return res({ enabled: true, desktop: true, new_actions: true, min_priority: 'low', muted_spaces: [] })
    if (path === '/spaces/{space_id}/human-actions/{action_id}') return res(init?.params?.path?.action_id === 'hum_old' ? older : newer)
    return res({})
  }) as never)
})
afterEach(() => vi.restoreAllMocks())

async function mount(url = '/page', extra?: React.ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  qc.setQueryData(keys.me, me)
  const root = createRootRoute({
    validateSearch: (s: Record<string, unknown>): { needs?: string } => (typeof s.needs === 'string' ? { needs: s.needs } : {}),
    component: () => <><NeedsYouBell /><NeedsDrawer />{extra}<Outlet /></>,
  })
  const page = createRoute({ getParentRoute: () => root, path: '/page', component: () => <p>The current page</p> })
  const human = createRoute({ getParentRoute: () => root, path: '/human', component: () => <p>The Needs you page</p> })
  const router = createRouter({ routeTree: root.addChildren([page, human]), history: createMemoryHistory({ initialEntries: [url] }) })
  render(<MantineProvider><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)
  await screen.findByText('The current page')
  return router
}

describe('Needs you bell', () => {
  it('shows the pending count in its accessible name', async () => {
    await mount()
    expect(await screen.findByRole('button', { name: 'Needs you, 2 pending' })).toBeInTheDocument()
  })

  it('lists the newest first, with title, space and a link to the Needs you page', async () => {
    await mount()
    fireEvent.click(await screen.findByRole('button', { name: 'Needs you, 2 pending' }))
    const rows = await screen.findAllByRole('listitem')
    expect(rows).toHaveLength(2)
    expect(rows[0]).toHaveTextContent('Newer approval')
    expect(rows[0]).toHaveTextContent('Alpha')
    expect(rows[1]).toHaveTextContent('Older question')
    expect(screen.getByText('All in Needs you').closest('a')).toHaveAttribute('href', '/human')
  })

  it('opens an item in the drawer without changing the route, and Esc closes it', async () => {
    const router = await mount()
    fireEvent.click(await screen.findByRole('button', { name: 'Needs you, 2 pending' }))
    fireEvent.click(await screen.findByRole('listitem', { name: /Older question/ }))
    const dialog = await screen.findByRole('dialog', { name: 'Needs you' })
    expect(await within(dialog).findByText('Detail of Older question')).toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/page')
    expect(router.state.location.search).toMatchObject({ needs: 'spc_1:hum_old' })
    expect(screen.getByText('The current page')).toBeInTheDocument()
    fireEvent.keyDown(dialog, { key: 'Escape' })
    await waitFor(() => expect(router.state.location.search).not.toHaveProperty('needs'))
    expect(router.state.location.pathname).toBe('/page')
  })

  it('opens the drawer from a deep link', async () => {
    await mount('/page?needs=spc_1:hum_new')
    expect(await screen.findByText('Detail of Newer approval')).toBeInTheDocument()
  })

  it('opens the drawer when a desktop notification is clicked', async () => {
    const made: { onclick?: () => void; close: () => void }[] = []
    class FakeNotification {
      static permission = 'granted'
      onclick?: () => void
      close = vi.fn()
      constructor() { made.push(this) }
    }
    vi.stubGlobal('Notification', FakeNotification)
    window.focus = vi.fn()
    const router = await mount('/page', <NotificationWatcher />)
    await waitFor(() => expect(changeListeners.size).toBeGreaterThan(0))
    await act(async () => {
      for (const l of changeListeners) l({ resource_type: 'human_action', space_id: 'spc_1', resource_id: 'hum_new', action: 'created' } as never)
    })
    await waitFor(() => expect(made).toHaveLength(1))
    act(() => made[0].onclick?.())
    expect(await screen.findByText('Detail of Newer approval')).toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/page')
    vi.unstubAllGlobals()
  })
})
