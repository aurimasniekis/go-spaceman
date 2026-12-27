import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { axeViolations } from '@/test/axe'

const get = vi.fn()
const post = vi.fn()
vi.mock('@/api/queries', async (orig) => ({ ...(await orig<object>()), useMe: () => ({ data: { root: false, user: { id: 'usr_me' } } }) }))
vi.mock('@/api/client', async (orig) => {
  const real = await orig<typeof import('@/api/client')>()
  return { ...real, api: { GET: (...a: unknown[]) => get(...a), POST: (...a: unknown[]) => post(...a) } }
})
vi.mock('@/components/AnchorLink', () => ({ AnchorLink: ({ children }: { children: string }) => <span>{children}</span> }))

import { InquiryReview } from './InquiryReview'

const ok = (data: unknown) => ({ data, response: { status: 200 } })
// What a hostile asker and a steered model could write.
const hostile = '<img src=x onerror="alert(1)"> [click](https://evil.example.com) **bold** <script>alert(2)</script>'
const review = (state: string, extra: object = {}) => ({
  inquiry: { id: 'inq_1', space_id: 'spc_a', state, asked_level: 'technical_read_only', effective_level: 'documentation', correlation_id: 'ref-1', created_at: '2026-12-01T00:00:00Z', expires_at: '2026-12-04T00:00:00Z' },
  question: `${hostile} question`, context: 'the context', answer: `${hostile} answer\u{202e}txt`, findings: 'an IP address',
  evidence: [{ kind: 'file', reference: 'web:README.md#L1-L2', revision: 'abcdef0123456789' }], user_id: 'usr_me', token_id: 'tok_7', run_id: 'run_1', text_removed: false, ...extra,
})

const show = () => render(
  <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><MantineProvider><InquiryReview spaceId="spc_a" inquiryId="inq_1" /></MantineProvider></QueryClientProvider>,
)
const decide = async (open: string, confirm: string) => {
  fireEvent.click(await screen.findByRole('button', { name: open }))
  fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: confirm }))
}

beforeEach(() => {
  get.mockReset()
  post.mockReset()
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
})
afterEach(cleanup)

describe('InquiryReview', () => {
  it('shows outside text as text: no markup, no link, and reordering characters are named', async () => {
    get.mockResolvedValue(ok(review('awaiting_review')))
    const { container } = show()
    const answer = await screen.findByRole('group', { name: 'Answer' })
    expect(answer.textContent).toBe(`${hostile} answer⟨U+202E⟩txt`)
    expect(screen.getByRole('group', { name: 'Question' }).textContent).toBe(`${hostile} question`)
    expect(container.querySelectorAll('img, script, a, strong')).toHaveLength(0)
    expect(screen.getByText(/A model wrote this answer/)).toBeTruthy()
    expect(screen.getByText('an IP address')).toBeTruthy()
    expect(screen.getByText('web:README.md#L1-L2 @ abcdef012345')).toBeTruthy()
    expect(document.body.textContent).toContain('tok_7')
    expect(await axeViolations()).toEqual([])
  })

  it('releases only after a confirmation', async () => {
    get.mockResolvedValue(ok(review('awaiting_review')))
    const done = review('answered')
    post.mockResolvedValue(ok(done))
    show()
    fireEvent.click(await screen.findByRole('button', { name: 'Release the answer…' }))
    expect(post).not.toHaveBeenCalled()
    get.mockResolvedValue(ok(done))
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Release' }))
    await screen.findByText('Answered')
    expect(post.mock.calls[0][1]).toMatchObject({ body: { decision: 'release' } })
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Release the answer…' })).toBeNull())
    expect(screen.queryByText(/Nothing was released/)).toBeNull()
  })

  it('says when the inquiry ended instead of releasing', async () => {
    get.mockResolvedValue(ok(review('awaiting_review')))
    post.mockResolvedValue(ok(review('failed')))
    show()
    await decide('Release the answer…', 'Release')
    await screen.findAllByText(/Nothing was released: the inquiry ended first and is now "failed"/)
  })

  it('shows a decision made elsewhere in the meantime', async () => {
    get.mockResolvedValue(ok(review('awaiting_review')))
    post.mockResolvedValue({ error: { code: 'conflict', detail: 'the inquiry is declined' }, response: { status: 409 } })
    show()
    fireEvent.click(await screen.findByRole('button', { name: 'Deny…' }))
    get.mockResolvedValue(ok(review('declined')))
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Deny' }))
    await screen.findAllByText(/somewhere else in the meantime/)
    await screen.findByText('Declined')
    expect(screen.queryByRole('button', { name: 'Release the answer…' })).toBeNull()
  })

  it('shows a failed decision again by the buttons', async () => {
    get.mockResolvedValue(ok(review('awaiting_review')))
    post.mockResolvedValue({ error: { detail: 'the store is busy' }, response: { status: 503 } })
    show()
    await decide('Release the answer…', 'Release')
    await waitFor(() => expect(screen.getAllByText('the store is busy')).toHaveLength(2))
    const answer = screen.getByRole('group', { name: 'Answer' })
    const [, last] = screen.getAllByText('the store is busy')
    expect(answer.compareDocumentPosition(last) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  })

  it('closes the question once the inquiry is decided elsewhere', async () => {
    get.mockResolvedValue(ok(review('awaiting_review')))
    show()
    fireEvent.click(await screen.findByRole('button', { name: 'Release the answer…' }))
    await screen.findByRole('dialog')
    get.mockResolvedValue(ok(review('declined')))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull(), { timeout: 8000 })
    expect(post).not.toHaveBeenCalled()
  }, 12_000)

  it('says that the text is gone', async () => {
    get.mockResolvedValue(ok(review('answered', { question: '', context: '', answer: '', findings: '', evidence: [], text_removed: true })))
    show()
    await screen.findByText(/deleted 30 days after/)
    expect(screen.queryByRole('group', { name: 'Question' })).toBeNull()
  })
})
