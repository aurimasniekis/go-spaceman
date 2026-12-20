import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type HumanAction, type Me } from '@/api/client'
import { keys } from '@/api/queries'
import { NeedsDrawer } from './NeedsDrawer'
import { useNeedsDrawer } from './needsDrawer'

const me = { method: 'password', user: { id: 'usr_1', display_name: 'Op', grants: [{ role: 'operator', domain: 'spc_1' }] } } as unknown as Me
const question = (id: string, title: string) => ({ id, space_id: 'spc_1', title, type: 'question', priority: 'normal', status: 'open', version: 1,
  created_at: '2026-12-02T00:00:00Z', reminder_count: 0, request: { options: ['Yes', 'No'] } }) as unknown as HumanAction
const a = question('hum_a', 'First question')
const b = question('hum_b', 'Second question')

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null,
    dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  vi.spyOn(api, 'GET').mockImplementation(((path: string, init?: { params?: { path?: { action_id?: string } } }) => {
    const res = (data: unknown) => Promise.resolve({ data, response: new Response() })
    if (path === '/spaces/{space_id}/human-actions/{action_id}') return res(init?.params?.path?.action_id === 'hum_a' ? a : b)
    if (path === '/spaces') return res({ items: [{ id: 'spc_1', name: 'Alpha' }] })
    return res({})
  }) as never)
})
afterEach(() => vi.restoreAllMocks())

function Switcher() {
  const d = useNeedsDrawer()
  return <button onClick={() => d.open('spc_1', 'hum_b')}>Open second</button>
}

describe('Needs you drawer', () => {
  it('resets the form when another action opens, so an answer is never sent to the wrong action', async () => {
    const post = vi.spyOn(api, 'POST').mockResolvedValue({ data: { ...b, status: 'resolved' }, response: new Response() } as never)
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    qc.setQueryData(keys.me, me)
    // The second action is already cached, so switching shows it at once: the form must not survive the switch.
    qc.setQueryData([...keys.humanAction('spc_1', 'hum_b'), 'drawer'], b)
    qc.setQueryData(keys.humanAction('spc_1', 'hum_b'), b)
    const root = createRootRoute({
      validateSearch: (s: Record<string, unknown>): { needs?: string } => (typeof s.needs === 'string' ? { needs: s.needs } : {}),
      component: () => <><NeedsDrawer /><Switcher /><Outlet /></>,
    })
    const page = createRoute({ getParentRoute: () => root, path: '/page', component: () => <p>The current page</p> })
    const router = createRouter({ routeTree: root.addChildren([page]), history: createMemoryHistory({ initialEntries: ['/page?needs=spc_1:hum_a'] }) })
    render(<MantineProvider><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)

    expect(await screen.findByText('First question', undefined, { timeout: 4000 })).toBeInTheDocument()
    fireEvent.click(await screen.findByRole('radio', { name: 'Yes' }))
    expect(screen.getByRole('radio', { name: 'Yes' })).toBeChecked()

    fireEvent.click(screen.getByRole('button', { name: 'Open second', hidden: true }))
    expect(await screen.findByText('Second question', undefined, { timeout: 4000 })).toBeInTheDocument()
    const send = screen.getByRole('button', { name: 'Send answer' })
    expect(screen.getByRole('radio', { name: 'Yes' })).not.toBeChecked()
    expect(send).toBeDisabled()

    fireEvent.click(screen.getByRole('radio', { name: 'No' }))
    fireEvent.click(send)
    await waitFor(() => expect(post).toHaveBeenCalledTimes(1))
    const [path, init] = post.mock.calls[0] as unknown as [string, { params: { path: { action_id: string } }; body: { answer: string } }]
    expect(path).toBe('/spaces/{space_id}/human-actions/{action_id}/respond')
    expect(init.params.path.action_id).toBe('hum_b')
    expect(init.body.answer).toBe('No')
  }, 20000)
})
