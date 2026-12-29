import { MantineProvider } from '@mantine/core'
import { notifications } from '@mantine/notifications'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Me, type Schedule } from '@/api/client'
import { keys } from '@/api/queries'
import { Route } from './spaces.$spaceId.schedules'

const me = { method: 'password', user: { id: 'usr_1', display_name: 'Op', grants: [{ role: 'operator', domain: 'spc_1' }] } } as unknown as Me
const schedule = { id: 'sch_1', name: 'Morning', kind: 'cron', cron: '0 9 * * *', timezone: 'UTC', enabled: true, missed: 'skip', target: 'inbox', title: 'Check', priority: 'normal' } as unknown as Schedule

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null,
    dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  vi.spyOn(api, 'GET').mockImplementation(() => new Promise(() => {}))
})
afterEach(() => vi.restoreAllMocks())

describe('schedules route', () => {
  it('reports a deleted schedule (204) as deleted and refreshes the list', async () => {
    const del = vi.spyOn(api, 'DELETE').mockImplementation((() => Promise.resolve({ response: new Response(null, { status: 204 }) })) as never)
    const toast = vi.spyOn(notifications, 'show')
    vi.spyOn(window, 'confirm').mockReturnValue(true)
    const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
    qc.setQueryData(keys.me, me)
    qc.setQueryData(keys.schedules('spc_1'), [schedule])
    qc.setQueryData(keys.schedule('spc_1', 'sch_1'), schedule)
    const invalidate = vi.spyOn(qc, 'invalidateQueries')
    const root = createRootRoute({ component: () => <Outlet /> })
    const route = Route.update({ id: '/spaces/$spaceId/schedules', path: 'spaces/$spaceId/schedules', getParentRoute: () => root } as never)
    const router = createRouter({ routeTree: root.addChildren([route]), history: createMemoryHistory({ initialEntries: ['/spaces/spc_1/schedules'] }) })
    render(<MantineProvider><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)

    fireEvent.click(await screen.findByText('Morning', {}, { timeout: 4000 }))
    fireEvent.click(await screen.findByRole('button', { name: 'Delete' }))
    await waitFor(() => expect(toast).toHaveBeenCalledWith(expect.objectContaining({ message: 'Schedule deleted' })))
    expect(toast).toHaveBeenCalledOnce()
    expect(invalidate).toHaveBeenCalledWith({ queryKey: keys.schedules('spc_1') })
    expect(del).toHaveBeenCalledOnce()
  })
})
