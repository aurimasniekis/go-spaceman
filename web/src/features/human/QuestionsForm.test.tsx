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
    fireEvent.change(screen.getByLabelText('Answer to question 3: Why?'), { target: { value: ' because ' } })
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

const md = 'Pick a **store**.\n\nWeigh:\n\n- speed\n- cost\n\n<script>window.__x=1</script><img src=x onerror="window.__x=1">'
const mdAction = { ...action, request: { questions: [{ id: 'db', prompt: md, options: ['a', 'b'] }] } } as unknown as HumanAction

describe('question prompts are Markdown', () => {
  const check = (c: HTMLElement) => {
    expect(c.querySelectorAll('p').length).toBeGreaterThanOrEqual(2)
    expect(c.querySelectorAll('li')).toHaveLength(2)
    expect(c.querySelector('strong')?.textContent).toBe('store')
    expect(c.querySelector('script')).toBeNull()
    expect(c.querySelector('img')).toBeNull()
    expect(c.innerHTML).not.toContain('onerror')
  }
  it('renders in the form, and the options stay plain', () => {
    const { container } = wrap(<QuestionsForm action={mdAction} />)
    check(container)
    expect(screen.getByLabelText('a')).toBeTruthy()
  })
  it('renders in the answered view', () => {
    const { container } = wrap(<QuestionsAnswers action={{ ...mdAction, status: 'resolved', response: { answers: { db: { choices: ['a'] } } } } as unknown as HumanAction} />)
    check(container)
  })
})

describe('QuestionsForm optional single choice', () => {
  it('can be cleared after it is picked, and is then left out of the answers', async () => {
    const opt = { ...action, request: { questions: [
      { id: 'tz', prompt: 'Which zone?', options: ['eu', 'us'] },
      { id: 'why', prompt: 'Why?' },
    ] } } as unknown as HumanAction
    post.mockResolvedValue({ ...opt, status: 'resolved' })
    wrap(<QuestionsForm action={opt} />)
    expect(screen.queryByRole('button', { name: /clear the choice/i })).toBeNull()
    fireEvent.click(screen.getByLabelText('eu'))
    fireEvent.click(screen.getByRole('button', { name: 'Clear the choice for question 1' }))
    expect((screen.getByLabelText('eu') as HTMLInputElement).checked).toBe(false)
    expect(screen.queryByRole('button', { name: /clear the choice/i })).toBeNull()
    expect((screen.getByRole('button', { name: /send answers/i }) as HTMLButtonElement).disabled).toBe(true)
    fireEvent.change(screen.getByLabelText('Answer to question 2: Why?'), { target: { value: 'x' } })
    fireEvent.click(screen.getByRole('button', { name: /send answers/i }))
    await waitFor(() => expect(post).toHaveBeenCalled())
    expect(post.mock.calls[0][1].body.answers).toEqual({ why: { text: 'x' } })
  })

  it('has no clear button on a required question', () => {
    wrap(<QuestionsForm action={action} />)
    fireEvent.click(screen.getByLabelText('sqlite'))
    expect(screen.queryByRole('button', { name: /clear the choice for question 1/i })).toBeNull()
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
