import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Node } from '@/api/client'
import { NodeDrain } from './NodeDrain'

vi.mock('@/lib/notify', () => ({ notifyError: vi.fn(), notifyOk: vi.fn() }))

beforeEach(() => {
  // jsdom has no matchMedia (Mantine's color scheme reads it).
  window.matchMedia = ((q: string) => ({
    matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia
})

const node = (p: Partial<Node>) => ({ id: 'nod_1', name: 'n1', state: 'active', live_runs: 2, ...p }) as Node
const parked = { mode: 'park', started_at: '2026-12-22T10:00:00Z', deadline: '2026-12-22T10:10:00Z' } as const

function show(n: Node, admin = true) {
  return render(
    <QueryClientProvider client={new QueryClient()}><MantineProvider><NodeDrain node={n} admin={admin} /></MantineProvider></QueryClientProvider>,
  )
}

describe('node drain', () => {
  it('counts the runs left, says when the runner can be restarted, and gives a non-admin no controls', () => {
    const view = show(node({ drain: parked }), false)
    expect(screen.getByText('2 live runs left (park).')).toBeTruthy()
    expect(screen.queryByText(/safe to restart/)).toBeNull()
    expect(screen.queryByRole('button')).toBeNull()
    view.unmount()
    show(node({ drain: parked, live_runs: 0 }), false)
    expect(screen.getByText('No live runs left: it is safe to restart the runner.')).toBeTruthy()
  })

  it('does not call an idle node safe while it still takes new runs', () => {
    show(node({ live_runs: 0 }))
    expect(screen.queryByText(/safe to restart/)).toBeNull()
  })

  it('drains with the chosen mode and lifts the drain', async () => {
    const post = vi.spyOn(api, 'POST').mockResolvedValue({ data: {}, response: new Response() } as never)
    const view = show(node({}))
    expect(screen.queryByRole('button', { name: 'Lift drain' })).toBeNull()
    fireEvent.click(screen.getByRole('radio', { name: 'Stop' }))
    fireEvent.change(screen.getByRole('textbox', { name: 'Reason' }), { target: { value: 'new image' } })
    fireEvent.click(screen.getByRole('button', { name: 'Drain node' }))
    await waitFor(() => expect(post).toHaveBeenCalledWith('/nodes/{node_id}/drain', { params: { path: { node_id: 'nod_1' } }, body: { mode: 'stop', reason: 'new image' } }))
    view.unmount()
    show(node({ drain: parked }))
    expect((screen.getByRole('button', { name: 'Change drain' }) as HTMLButtonElement).disabled).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: 'Lift drain' }))
    await waitFor(() => expect(post).toHaveBeenLastCalledWith('/nodes/{node_id}/drain/lift', { params: { path: { node_id: 'nod_1' } } }))
  })
})
