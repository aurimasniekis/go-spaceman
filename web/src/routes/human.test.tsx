import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type HumanAction, type Me } from '@/api/client'
import { keys } from '@/api/queries'
import { Route } from './human'

const mini = vi.hoisted(() => ({ on: false }))
vi.mock('@/api/session', async (orig) => ({ ...(await orig<typeof import('@/api/session')>()), isMiniApp: () => mini.on }))
const pendingAction = { id: 'hum_1', space_id: 'spc_1', title: 'Approve the deploy', type: 'question', priority: 'normal', status: 'open', version: 1,
  created_at: '2026-12-02T00:00:00Z', reminder_count: 0 } as unknown as HumanAction

const me = { method: 'password', user: { id: 'usr_1', display_name: 'Op', grants: [{ role: 'operator', domain: 'spc_1' }] } } as unknown as Me

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null,
    dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  mini.on = false
  vi.spyOn(api, 'GET').mockImplementation((path: string) => Promise.resolve(path === '/messages'
    ? { data: { items: [], unread_count: 3 }, response: new Response() }
    : { data: { items: path === '/human-actions' ? [pendingAction] : [], total: path === '/human-actions' ? 1 : 0, counts: path === '/human-actions' ? { spc_1: 1 } : {} }, response: new Response() }) as never)
})
afterEach(() => vi.restoreAllMocks())

async function open(url: string) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  qc.setQueryData(keys.me, me)
  const root = createRootRoute({ validateSearch: (s: Record<string, unknown>): { needs?: string } => (typeof s.needs === 'string' ? { needs: s.needs } : {}), component: () => <Outlet /> })
  const human = Route.update({ id: '/human', path: '/human', getParentRoute: () => root } as never)
  const router = createRouter({ routeTree: root.addChildren([human]), history: createMemoryHistory({ initialEntries: [url] }) })
  render(<MantineProvider><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)
  await screen.findByRole('tab', { name: /Messages/ }, { timeout: 4000 })
  return router
}

describe('Needs you tabs', () => {
  it('opens the actions list by default, with the unread count on the Messages tab', async () => {
    await open('/human')
    expect(screen.getByRole('tab', { name: 'Actions' })).toHaveAttribute('aria-selected', 'true')
    expect(await screen.findByRole('tab', { name: /Messages/ })).toHaveTextContent(/3/)
  }, 15000)
  it('opens the Messages tab for ?tab=messages', async () => {
    await open('/human?tab=messages')
    expect(screen.getByRole('tab', { name: /Messages/ })).toHaveAttribute('aria-selected', 'true')
    expect(await screen.findByRole('list', { name: 'Messages to operators' })).toBeInTheDocument()
  }, 15000)

  it('opens an item in the page-wide drawer (?needs=) and keeps the route', async () => {
    const router = await open('/human')
    fireEvent.click(await screen.findByRole('listitem', { name: /Approve the deploy/ }, { timeout: 4000 }))
    await waitFor(() => expect(router.state.location.search).toMatchObject({ needs: 'spc_1:hum_1' }))
    expect(router.state.location.pathname).toBe('/human')
  }, 15000)
  it('keeps the list drawer in the Mini App: no ?needs=', async () => {
    mini.on = true
    const router = await open('/human')
    fireEvent.click(await screen.findByRole('listitem', { name: /Approve the deploy/ }, { timeout: 4000 }))
    expect(await screen.findByRole('dialog', { name: 'Human action' })).toBeInTheDocument()
    expect(router.state.location.search).not.toHaveProperty('needs')
  }, 15000)
})
