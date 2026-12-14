import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { HumanAction } from '@/api/client'

const post = vi.fn()
vi.mock('@/api/client', () => ({ api: { POST: (...a: unknown[]) => post(...a) }, ifMatch: () => '', unwrap: (r: unknown) => r }))

vi.mock('@/components/ErrorAlert', () => ({ errorMessage: (e: unknown) => (e as Error).message }))

import { QuestionsAnswers, QuestionsForm } from './QuestionsForm'

const request = {
  questions: [
    { id: 'db', prompt: 'Which database?', options: ['sqlite', 'postgres'], required: true },
    { id: 'extras', prompt: 'Which extras?', options: ['a', 'b', 'c'], multi: true, default: ['a'] },
    { id: 'why', prompt: 'Why?' },
  ],
}
const action = { id: 'hum_1', space_id: 'spc_a', type: 'questions', version: 1, status: 'open', request } as unknown as HumanAction

const wrap = (ui: React.ReactNode) => render(<QueryClientProvider client={new QueryClient()}><MantineProvider>{ui}</MantineProvider></QueryClientProvider>)

beforeEach(() => {
  post.mockReset()
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
})

describe('QuestionsForm', () => {
  it('needs the required questions, then submits every answer in one request', async () => {
    post.mockResolvedValue({ ...action, status: 'resolved' })
    const done = vi.fn()
    wrap(<QuestionsForm action={action} onDone={done} />)
    const send = screen.getByRole('button', { name: /send answers/i })
    expect((send as HTMLButtonElement).disabled).toBe(true)
    fireEvent.click(screen.getByLabelText('postgres'))
    fireEvent.click(screen.getByLabelText('c'))
    fireEvent.change(screen.getByLabelText('Answer to question 3'), { target: { value: ' because ' } })
    await waitFor(() => expect((send as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(send)
    await waitFor(() => expect(done).toHaveBeenCalled())
    const body = post.mock.calls[0][1].body
    expect(body).toEqual({ outcome: 'answered', answers: { db: { choices: ['postgres'] }, extras: { choices: ['a', 'c'] }, why: { text: 'because' } } })
  })

  it('shows a server refusal and does not finish', async () => {
    post.mockRejectedValue(new Error('answers: the question is required'))
    const done = vi.fn()
    wrap(<QuestionsForm action={action} onDone={done} />)
    fireEvent.click(screen.getByLabelText('sqlite'))
    fireEvent.click(screen.getByRole('button', { name: /send answers/i }))
    await screen.findByRole('alert')
    expect(done).not.toHaveBeenCalled()
  })
})

describe('QuestionsAnswers', () => {
  it('lists every question with its answer', () => {
    const resolved = { ...action, status: 'resolved', response: { answers: { db: { choices: ['sqlite'] }, why: { text: 'cheap' } } } } as unknown as HumanAction
    wrap(<QuestionsAnswers action={resolved} />)
    expect(screen.getByTestId('answer-db').textContent).toContain('sqlite')
    expect(screen.getByTestId('answer-why').textContent).toContain('cheap')
    expect(screen.getByTestId('answer-extras').textContent).toContain('Not answered')
  })
})
