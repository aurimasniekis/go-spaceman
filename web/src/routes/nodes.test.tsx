import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { render, screen } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/api/client'
import { Route } from './nodes'

const node = (name: string, warnings?: string[]) => ({
  id: `nod_${name}`, name, state: 'active', connected: true, live_runs: 0, agent_version: '1', last_seen_at: '2026-12-27T10:00:00Z',
  capabilities: { os: 'linux', arch: 'amd64', features: [], harnesses: [], runner: { kind: 'herdr-core', version: '0.4.0', core_id: 'c' }, warnings },
})

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null,
    dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  vi.spyOn(api, 'GET').mockImplementation((() => Promise.resolve({ data: { items: [node('held', ['Clean-up is held back.']), node('fine')] }, response: new Response() })) as never)
})
afterEach(() => vi.restoreAllMocks())

describe('nodes page', () => {
  it("marks a node that reports a warning, and only that one", async () => {
    const root = createRootRoute({ component: () => <Outlet /> })
    const nodes = Route.update({ id: '/nodes', path: '/nodes', getParentRoute: () => root } as never)
    const router = createRouter({ routeTree: root.addChildren([nodes]), history: createMemoryHistory({ initialEntries: ['/nodes'] }) })
    render(<MantineProvider><QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)
    await screen.findByText('held', {}, { timeout: 4000 })
    expect(screen.getAllByText('warning')).toHaveLength(1)
  })
})
