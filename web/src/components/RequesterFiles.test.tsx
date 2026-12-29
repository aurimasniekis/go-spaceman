import { MantineProvider } from '@mantine/core'
import { notifications } from '@mantine/notifications'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type RequesterFile } from '@/api/client'
import { keys } from '@/api/queries'
import { RequesterFiles } from './RequesterFiles'

window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver

const file = (n: string, name: string, mime: string, extra: Partial<RequesterFile> = {}): RequesterFile => ({
  attachment_id: `att_${n.repeat(26)}`, task_id: 'tsk_1', name, size: 10, mime, sha256: n.repeat(64), handed_over_at: '2026-12-28T10:00:00Z', ...extra,
})
const files = [file('a', 'screen.png', 'image/png', { caption: 'After the fix', handed_over_by: 'run_1' }), file('b', 'report.html', 'text/html')]

let del: ReturnType<typeof vi.spyOn>
beforeEach(() => {
  del = vi.spyOn(api, 'DELETE').mockImplementation((() => Promise.resolve({ response: new Response(null, { status: 204 }) })) as never)
})
afterEach(() => vi.restoreAllMocks())

async function show(canWrite: boolean, list = files) {
  const qc = new QueryClient()
  const invalidate = vi.spyOn(qc, 'invalidateQueries')
  const root = createRootRoute({ component: () => <RequesterFiles spaceId="spc_1" files={list} canWrite={canWrite} /> })
  const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ['/'] }) })
  render(<MantineProvider><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)
  if (list.length) await screen.findByText('Handed to the requester')
  return invalidate
}

describe('files handed to the requester', () => {
  it('shows caption, time and run, warns about outsiders, and opens only images in the viewer', async () => {
    await show(false)
    expect(screen.getByText('People outside this space may be able to read these files.')).toBeInTheDocument()
    expect(screen.getByText('After the fix')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'run_1' })).toHaveAttribute('href', '/spaces/spc_1/runs/run_1')
    expect(screen.getAllByText(/^Handed over /)).toHaveLength(2)
    expect(screen.getByRole('link', { name: 'Download report.html' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Open report.html' })).toBeNull()
    expect(screen.queryByRole('button', { name: /Take back/ })).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: 'Open screen.png' }))
    expect(await screen.findByRole('dialog', { name: 'screen.png' })).toBeInTheDocument()
  })

  it('takes a file back only after a confirmation', async () => {
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false)
    const invalidate = await show(true)
    fireEvent.click(screen.getByRole('button', { name: 'Take back report.html' }))
    expect(confirm).toHaveBeenCalledOnce()
    expect(del).not.toHaveBeenCalled()

    confirm.mockReturnValue(true)
    fireEvent.click(screen.getByRole('button', { name: 'Take back report.html' }))
    await waitFor(() => expect(invalidate).toHaveBeenCalledWith({ queryKey: keys.queue('spc_1') }))
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['inbox-item', 'spc_1'] })
    expect(del).toHaveBeenCalledWith('/spaces/{space_id}/tasks/{task_id}/requester-files/{attachment_id}', {
      params: { path: { space_id: 'spc_1', task_id: 'tsk_1', attachment_id: files[1].attachment_id } },
    })
  })

  it('says why a take-back failed and offers it again', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true)
    const toast = vi.spyOn(notifications, 'show')
    del.mockImplementation((() => Promise.resolve({ error: { detail: 'nothing is handed over' }, response: new Response(null, { status: 404 }) })) as never)
    const invalidate = await show(true)
    const button = screen.getByRole('button', { name: 'Take back report.html' })
    fireEvent.click(button)
    await waitFor(() => expect(toast).toHaveBeenCalledWith(expect.objectContaining({ title: 'Could not take the file back', message: 'nothing is handed over' })))
    await waitFor(() => expect(button).toBeEnabled())
    expect(invalidate).not.toHaveBeenCalled()
  })

  it('shows nothing without hand-overs', async () => {
    await show(true, [])
    expect(screen.queryByText('Handed to the requester')).toBeNull()
  })
})
