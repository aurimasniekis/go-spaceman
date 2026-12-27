import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Node, type NodeSlots as Slots } from '@/api/client'
import { NodeSlots, placeText } from './NodeSlots'

vi.mock('@/lib/notify', () => ({ notifyError: vi.fn(), notifyOk: vi.fn() }))
// The space's name links to its limits; the router is not under test.
vi.mock('@/components/AnchorLink', () => ({ AnchorLink: ({ children }: { children: React.ReactNode }) => <span>{children}</span> }))

beforeEach(() => {
  // jsdom has no matchMedia (Mantine's color scheme reads it).
  window.matchMedia = ((q: string) => ({
    matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia
  window.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} }
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

const node = { id: 'nod_1', name: 'n1', version: 3 } as Node
const slots = (p: Partial<Slots>): Slots => ({
  node_id: 'nod_1', version: 7, capacity: 4, used: 3, moving: 0, held: 1, reserved: 0, free: 0, reserved_total: 1,
  spaces: [
    { space_id: 'spc_a', name: 'Alpha', slug: 'alpha', in_use: 3, reserved_slots: 1, reservation_counts: true },
    { space_id: 'spc_b', name: 'Beta', slug: 'beta', in_use: 0, reserved_slots: 0, reservation_counts: false, waiting_since: '2026-12-27T14:05:00Z', spaces_ahead: 2 },
  ],
  ...p,
})

function show(s: Slots, admin: boolean) {
  vi.spyOn(api, 'GET').mockImplementation((async (path: string) => ({
    data: path === '/spaces' ? { items: [{ id: 'spc_c', name: 'Gamma', node_id: 'nod_1', state: 'active' }] } : s, response: new Response(),
  })) as never)
  return render(
    <QueryClientProvider client={new QueryClient()}><MantineProvider><NodeSlots node={node} admin={admin} /></MantineProvider></QueryClientProvider>,
  )
}

describe('node worker slots', () => {
  it('words a place', () => {
    expect(placeText({})).toBe('')
    expect(placeText({ waiting_since: '2026-12-27T14:05:00Z', spaces_ahead: 0 })).toMatch(/next in line$/)
    expect(placeText({ waiting_since: '2026-12-27T14:05:00Z', spaces_ahead: 1 })).toMatch(/1 space ahead$/)
    expect(placeText({ waiting_since: '2026-12-27T14:05:00Z', spaces_ahead: 0, reserved_for_others: 'free' })).toMatch(/the free slots are reserved for other spaces$/)
    expect(placeText({ waiting_since: '2026-12-27T14:05:00Z', spaces_ahead: 1, reserved_for_others: 'all' })).toMatch(/all slots are reserved for other spaces$/)
    expect(placeText({ waiting_since: '2026-12-27T14:05:00Z', hold_until: '2026-12-27T14:10:00Z' })).toMatch(/^Slot held until /)
  })

  it('shows the counts and who waits, without controls for others than an administrator', async () => {
    show(slots({}), false)
    expect(await screen.findByText(/3 in use, 1 held, 0 kept for restarting runs, 0 reserved and unused, 0 free \(capacity 4\)/)).toBeTruthy()
    expect(screen.getByText(/2 spaces ahead$/)).toBeTruthy()
    expect(screen.queryByRole('button')).toBeNull()
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('saves a reservation at the version shown', async () => {
    const put = vi.spyOn(api, 'PUT').mockResolvedValue({ data: slots({ version: 8 }), response: new Response() } as never)
    show(slots({}), true)
    const input = await screen.findByLabelText('Reserved slots for Alpha')
    const save = screen.getByRole('button', { name: 'Save the reservation of Alpha' }) as HTMLButtonElement
    expect(save.disabled).toBe(true)
    fireEvent.change(input, { target: { value: '2' } })
    fireEvent.click(save)
    await waitFor(() => expect(put).toHaveBeenCalledWith('/nodes/{node_id}/slots/{space_id}', {
      params: { path: { node_id: 'nod_1', space_id: 'spc_a' }, header: { 'If-Match': '"7"' } }, body: { reserved_slots: 2 },
    }))
  })

  it('shows the stored number again after a refused save, and keeps the focus on the field', async () => {
    vi.spyOn(api, 'PUT').mockResolvedValue({ error: { title: 'Invalid', status: 400 }, response: new Response(null, { status: 400 }) } as never)
    show(slots({}), true)
    const input = await screen.findByLabelText('Reserved slots for Alpha') as HTMLInputElement
    fireEvent.change(input, { target: { value: '9' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save the reservation of Alpha' }))
    await waitFor(() => expect(input.value).toBe('1'))
    await waitFor(() => expect(document.activeElement).toBe(input))
  })

  it('warns when the whole capacity, or more, is reserved', async () => {
    show(slots({ reserved_total: 4 }), true)
    expect(await screen.findByText('The whole capacity is reserved')).toBeTruthy()
    cleanup()
    show(slots({ reserved_total: 6 }), true)
    expect(await screen.findByText('Reservations exceed the capacity')).toBeTruthy()
  })
})
