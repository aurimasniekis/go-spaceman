import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { axeViolations } from '@/test/axe'

const get = vi.fn()
const put = vi.fn()
const repos = [
  { id: 'rep_1', name: 'app', url: 'ssh://git.example.com/app.git', default_branch: 'main' },
  { id: 'rep_2', name: 'handmade', url: '', default_branch: 'main' },
]
vi.mock('@/api/queries', async (orig) => ({
  ...(await orig<object>()),
  useRepositories: () => ({ data: { items: repos } }),
  useSpace: () => ({ data: { id: 'spc_a', name: 'Shop' } }),
  useAccounts: () => ({ data: [{ id: 'acc_1', name: 'for-inquiries', kind: 'claude_oauth_token' }] }),
  useNodes: () => ({ data: [{ id: 'nod_1', name: 'builder' }] }),
}))
vi.mock('@/api/client', async (orig) => {
  const real = await orig<typeof import('@/api/client')>()
  return { ...real, api: { GET: (...a: unknown[]) => get(...a), PUT: (...a: unknown[]) => put(...a) } }
})
vi.mock('@/lib/notify', () => ({ notifyOk: () => {} }))

import { InquirySettingsPage } from './InquirySettings'

const ok = (data: unknown) => ({ data, response: { status: 200 } })
const settings = {
  space_id: 'spc_a', enabled: false, max_level: 'project_summary', review_mode: 'held', repositories: [], extra_text: '', denied_paths: ['internal'],
  public_names: [], link_hosts: [], model: '', version: 3,
  limits: { running: 1, unfinished: 10, held: 5, held_per_token: 2, hourly_per_token: 10, daily: 30, run_minutes: 10, open_minutes: 60, review_hours: 72, reads: 80, read_bytes: 614400, daily_tokens: 0 },
}
const serve = (held: number) => get.mockImplementation((path: string) => {
  if (path.endsWith('/inquiry-settings')) return Promise.resolve(ok(settings))
  if (path.endsWith('/inquiry-account')) return Promise.resolve(ok({ node_id: 'nod_1', harness_version: '2.1.358', problem: 'no account is confirmed' }))
  return Promise.resolve(ok({ items: Array.from({ length: held }, (_, n) => ({ id: `inq_${n}` })) }))
})
const show = () => render(
  <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MantineProvider><InquirySettingsPage spaceId="spc_a" /></MantineProvider></QueryClientProvider>,
)

beforeEach(() => {
  get.mockReset()
  put.mockReset()
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  window.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
})
afterEach(cleanup)

describe('InquirySettingsPage', () => {
  it('says what turning inquiries on means, and which repository cannot be read', async () => {
    serve(0)
    show()
    await screen.findByRole('switch', { name: /Inquiries are on/ })
    for (const said of [/Answers leave this installation/, /subscription's normal limits/, /read or interfere with an inquiry's files/, /aren't narrowed/]) {
      expect(screen.getByText(said)).toBeTruthy()
    }
    expect((screen.getByRole('checkbox', { name: 'handmade' }) as HTMLInputElement).disabled).toBe(true)
    expect(screen.getByText(/Cloned by hand/)).toBeTruthy()
    expect((screen.getByRole('switch', { name: /Inquiries are on/ }) as HTMLInputElement).checked).toBe(false)
    expect(screen.getByText(/name, Shop, is not listed as public/)).toBeTruthy()
    await screen.findByText(/no account is confirmed/)
    expect(await axeViolations()).toEqual([])
  })

  it('tells how many held answers a new denied path closes, before it is saved', async () => {
    serve(3)
    show()
    const denied = await screen.findByRole('textbox', { name: /Denied paths/ })
    expect(screen.queryByText(/Saving closes/)).toBeNull()
    fireEvent.change(denied, { target: { value: 'internal\nsecrets-notes' } })
    await screen.findByText(/Saving closes 3 held answers/)
    // Taking the new entry back closes nothing.
    fireEvent.change(denied, { target: { value: 'internal\n' } })
    await waitFor(() => expect(screen.queryByText(/Saving closes/)).toBeNull())
  })

  it('saves the whole settings against the version read, and shows why it was refused', async () => {
    serve(0)
    put.mockResolvedValue({ error: { detail: 'set the daily token allowance before turning inquiries on' }, response: { status: 412 } })
    show()
    fireEvent.click(await screen.findByRole('switch', { name: /Inquiries are on/ }))
    fireEvent.click(screen.getByRole('checkbox', { name: 'app' }))
    fireEvent.change(screen.getByRole('textbox', { name: /Public label of app/ }), { target: { value: 'web' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save settings' }))
    await screen.findByText(/set the daily token allowance/)
    const [, req] = put.mock.calls[0]
    expect(req.params.header).toEqual({ 'If-Match': '"3"' })
    expect(req.body).toMatchObject({ enabled: true, repositories: [{ repository_id: 'rep_1', branch: 'main', public_label: 'web', summary_paths: [] }] })
    expect(req.body).not.toHaveProperty('space_id')
    expect(req.body).not.toHaveProperty('version')
  })
})
