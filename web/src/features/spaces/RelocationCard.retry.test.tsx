import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/api/client'
import { EarlierSources, RelocationCard } from './RelocationCard'

beforeEach(() => {
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
})

const relocation = {
  id: 'rel_1', mode: 'clean', state: 'blocked', blocked_step: 'check', dirty_state: 'refuse', version: 7,
  source_node_id: 'nod_1', destination_node_id: 'nod_2', created_at: '2026-12-25T08:00:00Z', issues: [],
  error: 'confirm before the source folder is deleted', continuity: { label: '', detail: '' }, source_state: '', acknowledgement: '',
}

describe('folders of earlier relocations', () => {
  it('can be deleted although a precheck is the latest relocation', async () => {
    const old = { ...relocation, id: 'rel_0', state: 'done', source_state: 'unreachable' }
    vi.spyOn(api, 'GET').mockImplementation((async (path: string) => ({
      data: path.endsWith('/relocation') ? { ...relocation, mode: 'precheck', state: 'checked' } : path.endsWith('/relocations')
        ? { items: [{ ...relocation, mode: 'precheck', state: 'checked' }, old, { ...old, id: 'rel_00', source_state: 'deleted' }] } : { items: [] },
      response: new Response(),
    })) as never)
    const post = vi.spyOn(api, 'POST').mockResolvedValue({ data: old, response: new Response() } as never)
    post.mockClear()
    render(
      <QueryClientProvider client={new QueryClient()}>
        <MantineProvider>
          <EarlierSources spaceId="spc_1" canMove />
        </MantineProvider>
      </QueryClientProvider>,
    )
    fireEvent.click(await screen.findByRole('button', { name: 'Delete this source folder' }))
    await waitFor(() => expect(post).toHaveBeenCalled())
    expect(post.mock.calls[0]?.[1]).toMatchObject({ params: { query: { relocation_id: 'rel_0' } } })
  })
})

describe('relocation retry', () => {
  it('sends the version of the relocation it shows', async () => {
    vi.spyOn(api, 'GET').mockImplementation((async (path: string) => ({
      data: path.endsWith('/relocation') ? relocation : { items: [] },
      response: new Response(),
    })) as never)
    const post = vi.spyOn(api, 'POST').mockResolvedValue({ data: relocation, response: new Response() } as never)
    render(
      <QueryClientProvider client={new QueryClient()}>
        <MantineProvider>
          <RelocationCard spaceId="spc_1" canMove />
        </MantineProvider>
      </QueryClientProvider>,
    )
    fireEvent.click(await screen.findByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(post).toHaveBeenCalled())
    expect(post.mock.calls[0]?.[1]).toMatchObject({ body: { version: 7 } })
  })
})
