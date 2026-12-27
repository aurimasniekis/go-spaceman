import { MantineProvider } from '@mantine/core'
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from '@tanstack/react-router'
import { render, screen } from '@testing-library/react'
import { beforeEach, describe, expect, it } from 'vitest'
import { AttentionView, type Attention } from './AttentionView'

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null,
    dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
})

describe('Attention page', () => {
  it('names each webhook source and cause, linked to the source', async () => {
    const data = { spaces: [], items: [], item_counts: {}, total: 2, checked_at: '2026-12-27T12:00:00Z', webhooks: [
      { source_id: 'con_1', name: 'team-gitlab', cause: 'failing', since: '2026-12-27T10:00:00Z' },
      { source_id: 'con_1', name: 'team-gitlab', cause: 'silent', since: '2026-12-19T10:00:00Z' },
    ] } as unknown as Attention
    const root = createRootRoute({ component: () => <AttentionView data={data} /> })
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ['/'] }) })
    render(<MantineProvider><RouterProvider router={router} /></MantineProvider>)

    expect(await screen.findByText(/keeps failing/)).toBeInTheDocument()
    expect(screen.getByText(/is silent/)).toBeInTheDocument()
    for (const link of screen.getAllByRole('link', { name: 'team-gitlab' })) expect(link).toHaveAttribute('href', '/events/webhooks/con_1')
  })

  it('names the node, command and runs of an inquiry discard that keeps failing', async () => {
    const data = { spaces: [], items: [], item_counts: {}, total: 23, failed_discard_count: 23, checked_at: '2026-12-27T12:00:00Z', failed_discards: [
      { node_id: 'nod_1', node_name: 'builder', command_id: 'cmd_1', run_ids: ['run_1', 'run_2'], since: '2026-12-27T10:00:00Z' },
    ] } as unknown as Attention
    const root = createRootRoute({ component: () => <AttentionView data={data} /> })
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ['/'] }) })
    render(<MantineProvider><RouterProvider router={router} /></MantineProvider>)

    expect(await screen.findByText('cmd_1')).toBeInTheDocument()
    expect(screen.getByText('run_1, run_2')).toBeInTheDocument()
    expect(screen.getByText('22 more are not listed.')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'builder' })).toHaveAttribute('href', '/nodes')
  })
})
