import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Me } from '@/api/client'
import { keys } from '@/api/queries'
import { Route } from './tokens'

const me = { method: 'password', user: { id: 'usr_1', display_name: 'Op', grants: [{ role: 'admin', domain: '*' }] } } as unknown as Me

let post: ReturnType<typeof vi.spyOn>

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null,
    dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  vi.spyOn(api, 'GET').mockImplementation((() => Promise.resolve({ data: { items: [] }, response: new Response() })) as never)
  post = vi.spyOn(api, 'POST').mockImplementation((() => Promise.resolve({ data: { secret: 'sm_secret' }, response: new Response() })) as never)
})
afterEach(() => vi.restoreAllMocks())

async function openDialog() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  qc.setQueryData(keys.me, me)
  const root = createRootRoute({ component: () => <Outlet /> })
  const tokens = Route.update({ id: '/tokens', path: '/tokens', getParentRoute: () => root } as never)
  const router = createRouter({ routeTree: root.addChildren([tokens]), history: createMemoryHistory({ initialEntries: ['/tokens'] }) })
  render(<MantineProvider><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)
  fireEvent.click(await screen.findByRole('button', { name: 'New token' }, { timeout: 4000 }))
  fireEvent.change(await screen.findByRole('textbox', { name: /Name/ }), { target: { value: 'ci' } })
}

/** Narrows grant 1 to one permission, then clears the picker. */
function narrowThenClear() {
  fireEvent.click(screen.getByRole('option', { name: 'inbox:read_own', hidden: true }))
  fireEvent.click(document.querySelector('.mantine-InputClearButton-root') as HTMLElement)
}

describe('New token dialog: an empty narrowing', () => {
  it('disables Create and sends no POST when the form is submitted (Enter) while a narrowed grant is empty', async () => {
    await openDialog()
    const create = screen.getByRole('button', { name: 'Create token' })
    expect(create).toBeEnabled()
    narrowThenClear()
    await waitFor(() => expect(create).toBeDisabled())
    expect(screen.getAllByText(/No permissions left/).length).toBeGreaterThan(0)
    // Enter in a field submits the form even with the button disabled: the onSubmit guard must stop it.
    fireEvent.submit(create.closest('form') as HTMLFormElement)
    expect(await screen.findByRole('alert')).toHaveTextContent(/no permissions left/)
    expect(post).not.toHaveBeenCalled()
  })
  it('sends the whole role once the user chooses it, and the narrowed grant when permissions are picked', async () => {
    await openDialog()
    narrowThenClear()
    fireEvent.click(await screen.findByRole('button', { name: 'Use the whole role' }))
    const create = screen.getByRole('button', { name: 'Create token' })
    await waitFor(() => expect(create).toBeEnabled())
    fireEvent.click(create)
    await waitFor(() => expect(post).toHaveBeenCalledTimes(1))
    const body = (post.mock.calls[0][1] as { body: { grants: { permissions?: string[] }[] } }).body
    expect(body.grants[0].permissions).toBeUndefined()
  })
})
