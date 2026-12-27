import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from '@tanstack/react-router'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Me, type Subscription } from '@/api/client'
import { keys } from '@/api/queries'
import { SubscriptionModal } from '@/features/events/SubscriptionModal'
import { axeViolations } from '@/test/axe'
import { SourceDetail } from './SourceDetail'
import { SpaceSourceDetail } from './SpaceSources'
import { SourcesTab } from './SourcesTab'
import { VersionWaiting, WebhookState } from './SubscriptionWebhook'
import { setWarning, warnings } from './warnings'

const SPACE = 'spc_1'
const person = (role: string, domain: string) => ({ method: 'password', user: { id: 'usr_1', display_name: 'Pat', grants: [{ role, domain }] } }) as unknown as Me
const admin = person('admin', '*')
const operator = person('operator', SPACE)
const viewer = person('viewer', SPACE)

const source = { id: 'whs_1', name: 'example', source_key: 'example', gitlab_url: 'https://gitlab.example.com', hook_id: 'hook123', url: null, auth_mode: 'signing', enabled: true,
  allowed_projects: [], allowed_addresses: [], secret_set_at: '2026-12-27T10:00:00Z', version: 3, created_at: '2026-12-27T10:00:00Z', updated_at: '2026-12-27T10:00:00Z' }
const owned = { id: 'whs_1', name: 'example', source_key: 'example', gitlab_url: 'https://gitlab.example.com', enabled: true, owned: true, auth_mode: 'signing' }

const ok = (data: unknown) => Promise.resolve({ data, response: new Response(null, { status: 200 }) }) as never

beforeEach(() => {
  window.matchMedia = ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  Element.prototype.scrollIntoView = () => {}
  vi.spyOn(api, 'GET').mockImplementation(() => new Promise(() => {}))
  warnings.setState(() => ({}))
})
afterEach(() => vi.restoreAllMocks())

function show(me: Me, ui: () => ReactNode, seed: [readonly unknown[], unknown][] = []) {
  const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false, refetchInterval: false } } })
  qc.setQueryData(keys.me, me)
  for (const [k, v] of seed) qc.setQueryData(k, v)
  const root = createRootRoute({ component: () => <Outlet /> })
  const page = createRoute({ getParentRoute: () => root, path: '/', component: () => <>{ui()}</> })
  const others = ['events', 'events/webhooks/$sourceId', 'spaces/$spaceId/events', 'spaces/$spaceId/events/webhooks/$sourceId', 'spaces/$spaceId/events/$subscriptionId']
  const router = createRouter({ routeTree: root.addChildren([page, ...others.map((path) => createRoute({ getParentRoute: () => root, path }))]), history: createMemoryHistory({ initialEntries: ['/'] }) })
  render(<MantineProvider env="test"><QueryClientProvider client={qc}><RouterProvider router={router} /></QueryClientProvider></MantineProvider>)
  return qc
}

const detailSeed = (s: object, requests: unknown[] = []): [readonly unknown[], unknown][] => [
  [keys.webhookSource('whs_1'), s], [keys.webhookRequests('whs_1'), requests], [keys.webhookDeliveries('whs_1', false), []], [keys.webhookGrants('whs_1'), []], [keys.spaces, []],
]

describe('GitLab sources: administrator', () => {
  it('shows a generated secret once, names the missing setting and keeps the warning', async () => {
    const post = vi.spyOn(api, 'POST').mockImplementation(() => ok({ source, secret: 'whsec_c2VjcmV0', warning: 'there is no https public address' }))
    show(admin, () => <SourcesTab />, [[keys.webhookSources, []], [keys.spaces, []]])
    fireEvent.click(await screen.findByRole('button', { name: 'Add GitLab source' }))
    fireEvent.change(await screen.findByRole('textbox', { name: /^Name/ }), { target: { value: 'example' } })
    fireEvent.click(screen.getByRole('button', { name: 'Create source' }))
    expect(await screen.findByText('whsec_c2VjcmV0')).toBeInTheDocument()
    expect(post).toHaveBeenCalledWith('/webhook-sources', { body: expect.objectContaining({ name: 'example', auth_mode: 'signing', signing_token: undefined }) })
    expect(screen.getByText('The full address is unknown')).toBeInTheDocument()
    expect(screen.getAllByText('webhooks.public_base_url', { selector: 'code' })).not.toHaveLength(0)
    expect(screen.getByText('there is no https public address')).toBeInTheDocument()
    const done = screen.getByRole('button', { name: 'Done' })
    expect(done).toBeDisabled()
    fireEvent.click(screen.getByRole('switch', { name: 'I have copied the secret' }))
    fireEvent.click(done)
    await waitFor(() => expect(screen.queryByText('whsec_c2VjcmV0')).not.toBeInTheDocument())
    expect(warnings.state.whs_1).toBe('there is no https public address')
  })

  it('keeps a warning until it is dismissed, and waits only when nothing arrived', async () => {
    setWarning('whs_1', 'there is no https public address')
    show(admin, () => <SourceDetail sourceId="whs_1" />, detailSeed(source))
    expect(await screen.findByText('waiting for the first event')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Dismiss warning' }))
    await waitFor(() => expect(screen.queryByText('there is no https public address')).not.toBeInTheDocument())
    expect(await axeViolations()).toEqual([])
  })

  it('lists refused requests instead of waiting', async () => {
    show(admin, () => <SourceDetail sourceId="whs_1" />, detailSeed(source, [{ result: 'bad_credentials', count: 2, last: '2026-12-27T10:00:00Z' }]))
    expect(await screen.findByText('requests refused')).toBeInTheDocument()
    expect(screen.getByText(/does not match the secret/)).toBeInTheDocument()
  })

  it('says a source was restored from a backup', async () => {
    show(admin, () => <SourceDetail sourceId="whs_1" />, detailSeed({ ...source, enabled: false, disabled_reason: 'restored from a backup' }))
    expect(await screen.findByText('restored from a backup')).toBeInTheDocument()
    expect(screen.getByText(/Review its grants/)).toBeInTheDocument()
  })

  it('disables with If-Match and sends every list again', async () => {
    const put = vi.spyOn(api, 'PUT').mockImplementation(() => ok({ ...source, enabled: false, version: 4 }))
    show(admin, () => <SourceDetail sourceId="whs_1" />, detailSeed({ ...source, allowed_addresses: ['192.0.2.1'] }))
    fireEvent.click(await screen.findByRole('switch', { name: 'Enabled' }))
    await waitFor(() => expect(put).toHaveBeenCalledWith('/webhook-sources/{source_id}', {
      params: { path: { source_id: 'whs_1' }, header: { 'If-Match': '"3"' } },
      body: expect.objectContaining({ enabled: false, allowed_addresses: ['192.0.2.1'], allowed_projects: [] }),
    }))
  })
})

describe('GitLab sources: a space', () => {
  it('shows its own source read-only, without claiming to wait', async () => {
    show(viewer, () => <SpaceSourceDetail spaceId={SPACE} sourceId="whs_1" />, [[keys.spaceWebhookSource(SPACE, 'whs_1'), owned], [keys.spaceWebhookDeliveries(SPACE, 'whs_1'), []]])
    expect(await screen.findByText('Last event: no event to show')).toBeInTheDocument()
    expect(screen.queryByRole('button')).not.toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Manage this source' })).not.toBeInTheDocument()
    expect(screen.queryByText(/waiting for the first event/i)).not.toBeInTheDocument()
    expect(await axeViolations()).toEqual([])
  })
})

const sub = (p: Record<string, unknown> = {}) => ({ id: 'sub_1', connection_id: 'whs_1', enabled: true, version: 7, follow: 'latest', include_confidential: false,
  webhook: { access: true, waiting: 0, expired: 0 }, template: { template_id: 'tpl_1', template_slug: 'gitlab-note', version: 1, version_id: 'tv_1' }, ...p }) as unknown as Subscription

describe('subscription on a GitLab source', () => {
  const seed: [readonly unknown[], unknown][] = [[keys.spaceWebhookSources(SPACE), [owned]]]

  it('lets only an administrator turn confidential events on, after a warning', async () => {
    const apply = vi.fn(() => Promise.resolve())
    show(operator, () => <WebhookState spaceId={SPACE} sub={sub()} canWrite admin={false} apply={apply} />, seed)
    expect(await screen.findByText('Confidential issues and comments: left out')).toBeInTheDocument()
    expect(screen.queryByRole('switch')).not.toBeInTheDocument()
  })

  it('asks before turning confidential events on', async () => {
    const apply = vi.fn(() => Promise.resolve())
    show(admin, () => <WebhookState spaceId={SPACE} sub={sub()} canWrite admin apply={apply} />, seed)
    fireEvent.click(await screen.findByRole('switch', { name: 'Include confidential issues and comments' }))
    expect(apply).not.toHaveBeenCalled()
    expect(await screen.findByText('Confidential content will reach this space')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Include them' }))
    expect(apply).toHaveBeenCalledWith({ include_confidential: true }, expect.any(String), 7)
  })

  it('moves to exactly the version shown, on the subscription version shown', async () => {
    const apply = vi.fn(() => Promise.resolve())
    const templates = [{ id: 'tpl_1', versions: [{ id: 'tv_3', version: 3, status: 'published' }, { id: 'tv_2', version: 2, status: 'published' }] }]
    show(admin, () => <VersionWaiting sub={sub({ include_confidential: true, version_waiting_for_admin: 2 })} admin apply={apply} />, [[keys.templates, templates]])
    fireEvent.click(await screen.findByRole('button', { name: 'Move to version 2' }))
    fireEvent.click(await screen.findByRole('button', { name: 'Move' }))
    expect(apply).toHaveBeenCalledWith({ template_version_id: 'tv_2' }, 'Moved to version 2', 7)
  })

  it('offers no move to others', async () => {
    show(operator, () => <VersionWaiting sub={sub({ version_waiting_for_admin: 2 })} admin={false} apply={vi.fn()} />, [[keys.templates, []]])
    expect(await screen.findByText('Version 2 waits for an installation administrator')).toBeInTheDocument()
    expect(screen.queryByRole('button')).not.toBeInTheDocument()
  })

  it('fills the source key, delivers new events only and leaves confidential events out', async () => {
    const post = vi.spyOn(api, 'POST').mockImplementation(() => ok({ id: 'sub_2' }))
    const def = { subject: 'evt.gitlab.{{vars.source_key}}.webhook.note.*', variables: [{ name: 'source_key', required: true }] }
    const templates = [{ id: 'tpl_1', name: 'GitLab comments', versions: [{ id: 'tv_1', version: 1, status: 'published', definition: def }] },
      { id: 'tpl_2', name: 'GitHub issues', versions: [{ id: 'tv_9', version: 1, status: 'published', definition: { subject: 'evt.github.>', variables: [] } }] }]
    show(operator, () => <SubscriptionModal spaceId={SPACE} opened onClose={() => {}} initialConnection="whs_1" />,
      [...seed, [keys.templates, templates], [keys.connections, []]])
    fireEvent.change(await screen.findByRole('textbox', { name: 'Name' }), { target: { value: 'notes' } })
    expect(screen.queryByRole('switch', { name: /confidential/i })).not.toBeInTheDocument()
    expect(screen.queryByText('Start with')).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('textbox', { name: 'Template' }))
    const list = await screen.findByRole('listbox')
    expect(within(list).queryByText(/GitHub issues/)).not.toBeInTheDocument()
    fireEvent.click(within(list).getByText('GitLab comments · v1'))
    expect(screen.queryByRole('textbox', { name: 'source_key' })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Subscribe' }))
    await waitFor(() => expect(post).toHaveBeenCalledWith('/spaces/{space_id}/subscriptions', { params: { path: { space_id: SPACE } },
      body: expect.objectContaining({ connection_id: 'whs_1', template_version_id: 'tv_1', vars: { source_key: 'example' }, delivery: 'durable', start: { policy: 'new', replay: false, generation: 0 }, include_confidential: undefined }) }))
  })
})
