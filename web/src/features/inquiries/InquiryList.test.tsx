import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const get = vi.fn()
vi.mock('@/api/queries', async (orig) => ({ ...(await orig<object>()), useMe: () => ({ data: { root: false, user: { id: 'usr_me' } } }) }))
vi.mock('@/api/client', async (orig) => {
  const real = await orig<typeof import('@/api/client')>()
  return { ...real, api: { GET: (...a: unknown[]) => get(...a) } }
})
vi.mock('@/components/AnchorLink', () => ({ AnchorLink: ({ children }: { children: string }) => <span>{children}</span> }))

import { InquiryList } from './InquiryList'

beforeEach(() => {
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  window.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
})
afterEach(cleanup)

describe('InquiryList', () => {
  // On a phone the other columns are hidden, so the first cell has to say all of it.
  it('says state, asker, age and level under the ID too', async () => {
    get.mockResolvedValue({ data: { items: [{ id: 'inq_1', state: 'awaiting_review', user_id: 'usr_me', token_id: 'tok_1', effective_level: 'documentation', created_at: new Date().toISOString() }] }, response: { status: 200 } })
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MantineProvider><InquiryList spaceId="spc_a" /></MantineProvider></QueryClientProvider>)
    const narrow = await screen.findByTestId('narrow-row')
    for (const said of ['Waits for a person', 'you', 'API token', 'Documentation']) expect(within(narrow).getByText(said)).toBeTruthy()
    expect(within(narrow).getByTitle(/\d/)).toBeTruthy()
  })
})
