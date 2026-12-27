import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/api/client'
import { EarlierSources, NewerNodeAlert, RelocationCard } from './RelocationCard'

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

describe('kept folders', () => {
  const kept = { ...relocation, id: 'rel_0', state: 'done', source_state: 'kept', generation_after: 2, destination_node_id: 'nod_2' }
  const back = { ...kept, id: 'rel_1', source_state: 'retained', source_node_id: 'nod_2', destination_node_id: 'nod_1', generation_after: 3 }
  const show = (items: unknown[], nodeID: string, { canMove = true, desired = '' } = {}) => {
    vi.spyOn(api, 'GET').mockImplementation((async (path: string) => ({
      data: path.endsWith('/relocation') ? { ...relocation, mode: 'precheck', state: 'checked' } : path.endsWith('/relocations') ? { items }
        : path === '/spaces/{space_id}' ? { id: 'spc_1', workdir: 'app-1', node_id: nodeID, desired_node_id: desired } : { items: [] },
      response: new Response(),
    })) as never)
    const post = vi.spyOn(api, 'POST').mockResolvedValue({ data: kept, response: new Response() } as never)
    post.mockClear()
    render(
      <QueryClientProvider client={new QueryClient()}>
        <MantineProvider>
          <EarlierSources spaceId="spc_1" canMove={canMove} />
        </MantineProvider>
      </QueryClientProvider>,
    )
    return post
  }

  it('names the folders and says to delete them by hand', async () => {
    show([kept], 'nod_2')
    expect(await screen.findByText(/delete them on the node by hand/)).toBeInTheDocument()
    expect(screen.getByText('spaces/app-1')).toBeInTheDocument()
    expect(screen.getByText('memory/spc_1')).toBeInTheDocument()
    expect(screen.getByText('automemory/spc_1')).toBeInTheDocument()
  })

  it('never says to delete the folders of a space that came back, and asks the node again', async () => {
    const post = show([back, kept], 'nod_1')
    expect(await screen.findByText(/don't delete these folders by hand/)).toBeInTheDocument()
    expect(screen.queryByText(/delete them on the node by hand/)).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Ask the node again' }))
    await waitFor(() => expect(post).toHaveBeenCalled())
    expect(post.mock.calls[0]?.[1]).toMatchObject({ params: { query: { relocation_id: 'rel_0' } } })
  })

  it('leaves alone the folders of a space that is on its way back', async () => {
    show([kept], 'nod_1')
    expect(await screen.findByText(/on its way there: don't delete/)).toBeInTheDocument()
    expect(screen.queryByText(/delete them on the node by hand/)).toBeNull()
  })

  it('leaves alone the folders of a space whose way back is still running', async () => {
    show([kept], 'nod_2', { desired: 'nod_1' })
    expect(await screen.findByText(/on its way there: don't delete/)).toBeInTheDocument()
    expect(screen.queryByText(/delete them on the node by hand/)).toBeNull()
  })

  it('says to look into the folders first when central was restored since', async () => {
    show([{ ...kept, restored_since: true }], 'nod_2')
    expect(await screen.findByText(/restored from a backup.*Look into these folders/)).toBeInTheDocument()
    expect(screen.queryByText(/delete them on the node by hand/)).toBeNull()
  })

  it.each([
    ['moved away', [kept], 'nod_2'],
    ['came back', [back, kept], 'nod_1'],
    ['restored', [{ ...kept, restored_since: true }], 'nod_2'],
  ])('tells a viewer who may not relocate nothing about asking again (%s)', async (_, items, node) => {
    show(items, node, { canMove: false })
    expect(await screen.findByText('spaces/app-1')).toBeInTheDocument()
    expect(screen.queryByText(/ask the node again/i)).toBeNull()
    expect(screen.queryByRole('button', { name: 'Ask the node again' })).toBeNull()
  })
})

describe('after a restore of central', () => {
  const ended = { ...relocation, id: 'rel_0', state: 'cancelled', source_state: 'kept', restored_since: true, error: 'ended by a restore: …' }
  const show = (latest: unknown, { canMove = true, newer = '' } = {}) => {
    vi.spyOn(api, 'GET').mockImplementation((async (path: string) => ({
      data: path.endsWith('/relocation') ? latest : path.endsWith('/relocations') ? { items: [ended, { ...ended, id: 'rel_c', source_state: '' }] }
        : path === '/spaces/{space_id}' ? { id: 'spc_1', workdir: 'app-1', node_id: 'nod_1', newer_node_ids: newer ? newer.split(',') : [] }
          : { items: [{ id: 'nod_1', name: 'alpha' }, { id: 'nod_2', name: 'beta' }] },
      response: new Response(),
    })) as never)
    const post = vi.spyOn(api, 'POST').mockResolvedValue({ data: ended, response: new Response() } as never)
    post.mockClear()
    render(
      <QueryClientProvider client={new QueryClient()}>
        <MantineProvider>
          <NewerNodeAlert spaceId="spc_1" canMove={canMove} />
          <RelocationCard spaceId="spc_1" canMove={canMove} />
          <EarlierSources spaceId="spc_1" canMove={canMove} />
        </MantineProvider>
      </QueryClientProvider>,
    )
    return post
  }

  it('dismisses the note of newer work one node at a time', async () => {
    const post = show(ended, { newer: 'nod_2,nod_3' })
    expect(await screen.findByText('Newer work is probably on beta or nod_3')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'I have what I need from nod_3: dismiss' }))
    await waitFor(() => expect(post).toHaveBeenCalledWith('/spaces/{space_id}/newer-work/dismiss',
      { params: { path: { space_id: 'spc_1' } }, body: { node_ids: ['nod_3'] } }))
    expect(screen.getByRole('button', { name: 'I have what I need from beta: dismiss' })).toBeInTheDocument()
  })

  it.each([
    ['the latest', ended],
    ['an earlier one', { ...relocation, mode: 'precheck', state: 'checked' }],
  ])('lists the folders on both nodes once and clears the entry (%s)', async (_, latest) => {
    const post = show(latest)
    expect(await screen.findByText(/Look into the folders on both nodes before you delete anything/)).toBeInTheDocument()
    expect(await screen.findByText(/alpha → beta: ended by a restore/)).toBeInTheDocument()
    expect(screen.queryByText(/Newer work is probably on/)).toBeNull()
    expect(screen.queryByRole('button', { name: /Delete/ })).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: /clear this entry/ }))
    await waitFor(() => expect(post).toHaveBeenCalled())
    expect(post.mock.calls[0]?.[1]).toMatchObject({ params: { query: { relocation_id: 'rel_0' } } })
  })

  it('names the node that had the space last', async () => {
    show(ended, { newer: 'nod_2', canMove: false })
    expect(await screen.findByText('Newer work is probably on beta')).toBeInTheDocument()
    expect(await screen.findByText(/beta had the space last before the restore/)).toBeInTheDocument()
    expect(screen.queryByRole('button')).toBeNull()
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
