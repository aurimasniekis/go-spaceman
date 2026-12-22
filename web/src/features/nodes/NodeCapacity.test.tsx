import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Node } from '@/api/client'
import { NodeCapacity } from './NodeCapacity'

vi.mock('@/lib/notify', () => ({ notifyError: vi.fn(), notifyOk: vi.fn() }))

beforeEach(() => {
  // jsdom has no matchMedia (Mantine's color scheme reads it).
  window.matchMedia = ((q: string) => ({
    matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia
})

const node = (p: Partial<Node>) => ({ id: 'nod_1', name: 'n1', version: 3, capacity: 4, reported_capacity: 4, ...p }) as Node

function show(n: Node, admin = true) {
  return render(
    <QueryClientProvider client={new QueryClient()}><MantineProvider><NodeCapacity node={n} admin={admin} /></MantineProvider></QueryClientProvider>,
  )
}

describe('node capacity', () => {
  it('shows reported, override and effective, and gives a non-admin no controls', () => {
    show(node({ capacity: 9, capacity_override: 9 }), false)
    expect(screen.getByText('Reported by the agent: 4')).toBeTruthy()
    expect(screen.getByText('Override: 9')).toBeTruthy()
    expect(screen.getByText('Effective: 9')).toBeTruthy()
    expect(screen.queryByRole('button')).toBeNull()
  })

  it('sets and clears the override at the version shown', async () => {
    const put = vi.spyOn(api, 'PUT').mockResolvedValue({ data: {}, response: new Response() } as never)
    const view = show(node({}))
    expect((screen.getByRole('button', { name: 'Clear override' }) as HTMLButtonElement).disabled).toBe(true)
    fireEvent.change(screen.getByLabelText('Capacity override'), { target: { value: '12' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(put).toHaveBeenCalledWith('/nodes/{node_id}/capacity', {
      params: { path: { node_id: 'nod_1' }, header: { 'If-Match': '"3"' } }, body: { capacity_override: 12 },
    }))
    view.unmount()
    put.mockClear()
    show(node({ capacity: 12, capacity_override: 12 }))
    fireEvent.click(screen.getByRole('button', { name: 'Clear override' }))
    await waitFor(() => expect(put.mock.calls[0]?.[1]).toMatchObject({ body: { capacity_override: null } }))
  })
})
