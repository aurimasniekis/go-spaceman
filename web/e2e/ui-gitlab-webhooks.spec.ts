import { createHmac, randomBytes } from 'node:crypto'
import { readFileSync } from 'node:fs'

import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'

import { Api, env, settle } from './stack'

/**
 * GitLab webhooks in the web UI (ADR-0129): an administrator creates a source, a signed event arrives on the real
 * endpoint, the space subscribes, the secret is replaced and the source disabled. Checked with axe and at phone width.
 * No GitLab takes part: the request is signed as GitLab documents it.
 */

async function check(page: Page, what: string) {
  for (const width of [390, 1280]) {
    await page.setViewportSize({ width, height: width < 768 ? 844 : 900 })
    await settle(page)
    const w = await page.evaluate(() => ({ page: document.documentElement.scrollWidth, view: document.documentElement.clientWidth }))
    expect(w.page, `${what} at ${width}px: page scrolls sideways`).toBeLessThanOrEqual(w.view)
    const res = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze()
    expect(res.violations.map((v) => `${v.id}: ${v.nodes.slice(0, 3).map((n) => n.target.join(' ')).join(' | ')}`), `${what} at ${width}px`).toEqual([])
  }
}

test('GitLab webhooks: set up a source, receive an event, subscribe, replace the secret', async ({ page }) => {
  test.setTimeout(180_000)
  // A wrong locator must fail in seconds, not at the end of the test's own limit.
  page.setDefaultTimeout(15_000)
  const base = env('SM_URL')
  const asRoot = new Api(page.request, base, readFileSync(env('SM_ROOT_TOKEN_FILE'), 'utf8').trim())
  const password = 'gitlab webhooks journey password'
  await asRoot.call('POST', '/users', { display_name: 'Gil Hook', email: 'gitlab-admin@example.com', password, grants: [{ role: 'admin', domain: '*' }] })
  const api = new Api(page.request, base)
  await api.signIn('gitlab-admin@example.com', password)
  const node = await api.call<{ node: { id: string } }>('POST', '/nodes', { name: 'gitlab-node' }, { 'Idempotency-Key': 'gitlab-webhooks-node' })
  const space = await api.call<{ id: string }>('POST', '/spaces', { slug: 'gitlab-space', name: 'GitLab Space', node_id: node.node.id }, { 'Idempotency-Key': 'gitlab-webhooks-space' })

  // The recommended way: GitLab generates the signing token, and it is pasted while adding the source.
  const secret = `whsec_${randomBytes(32).toString('base64')}`
  await page.goto('/events?tab=webhooks')
  await page.getByRole('button', { name: 'Add GitLab source' }).click()
  await page.getByRole('textbox', { name: 'Name' }).fill('e2e-gitlab')
  await page.getByRole('textbox', { name: 'GitLab address' }).fill('https://gitlab.example.com')
  await page.getByLabel(/Signing token from GitLab/).first().fill(secret)
  await page.getByRole('button', { name: 'Create source' }).click()

  await expect(page).toHaveURL(/\/events\/webhooks\//)
  await expect(page.getByText('waiting for the first event')).toBeVisible()
  await expect(page.getByText('to do', { exact: true })).toHaveCount(5)
  await expect(page.locator('body')).not.toContainText(secret)
  await check(page, 'new source')

  const sourceId = new URL(page.url()).pathname.split('/').pop()!
  const source = await api.call<{ hook_id: string; source_key: string }>('GET', `/webhook-sources/${sourceId}`)
  const send = (messageId: string, key: string) => {
    const body = JSON.stringify({
      object_kind: 'merge_request', event_type: 'merge_request', user: { id: 1, username: 'alice' },
      project: { id: 7, path_with_namespace: 'example-group/tool', web_url: 'https://gitlab.example.com/example-group/tool', default_branch: 'main' },
      object_attributes: { id: 70, iid: 7, title: 'Add a thing', state: 'opened', action: 'open', source_branch: 'thing', target_branch: 'main', url: 'https://gitlab.example.com/example-group/tool/-/merge_requests/7' },
    })
    const ts = String(Math.floor(Date.now() / 1000))
    const sig = createHmac('sha256', Buffer.from(key.slice('whsec_'.length), 'base64')).update(`${messageId}.${ts}.${body}`).digest('base64')
    return page.request.post(`/webhooks/gitlab/${source.hook_id}`, { data: Buffer.from(body), headers: { 'Content-Type': 'application/json', 'webhook-id': messageId, 'webhook-timestamp': ts, 'webhook-signature': `v1,${sig}` } })
  }
  expect((await send('e2e-1', `whsec_${Buffer.alloc(32).toString('base64')}`)).status()).toBe(404)
  await page.reload()
  await expect(page.getByText('requests refused')).toBeVisible()

  const grant = page.getByRole('form', { name: 'Add a grant' })
  await grant.getByRole('textbox', { name: 'Space' }).click()
  await page.getByRole('option', { name: 'GitLab Space' }).click()
  await grant.getByRole('textbox', { name: 'Project or group' }).fill('example-group/')
  await grant.getByRole('button', { name: 'Add grant' }).click()
  await expect(page.getByRole('table', { name: 'Grants' })).toContainText('example-group/')

  await page.goto(`/spaces/${space.id}/events?tab=webhooks`)
  await page.getByRole('link', { name: 'e2e-gitlab' }).click()
  await expect(page.getByText('not shown for a granted source')).toBeVisible()
  await check(page, 'space source')
  await page.getByRole('button', { name: 'Subscribe' }).click()
  const dialog = page.getByRole('dialog', { name: 'Subscribe to events' })
  await dialog.getByRole('textbox', { name: 'Name' }).fill('merge-requests')
  await dialog.getByRole('textbox', { name: 'Template' }).click()
  await page.getByRole('option', { name: /GitLab merge requests/ }).first().click()
  await dialog.getByRole('button', { name: 'Subscribe' }).click()
  await expect(page).toHaveURL(/\/events\/[^/?]+$/)
  await expect(page.getByText('GitLab webhook (new events only)')).toBeVisible()
  await check(page, 'subscription')

  await page.goto(`/events/webhooks/${sourceId}`)
  expect((await send('e2e-2', secret)).status()).toBe(200)
  await page.reload()
  await expect(page.getByText('receiving', { exact: true })).toBeVisible()
  await expect(page.getByRole('table', { name: 'Recent events' })).toContainText('example-group/tool')
  // Once the event is in the space's inbox the steps fold.
  await expect(async () => {
    await page.reload()
    await expect(page.getByRole('button', { name: 'Show the steps' })).toBeVisible({ timeout: 2000 })
  }).toPass({ timeout: 30_000 })
  await check(page, 'receiving source')
  // A request signed with another token after it: the source says so instead of "receiving".
  expect((await send('e2e-bad', `whsec_${Buffer.alloc(32).toString('base64')}`)).status()).toBe(404)
  await page.reload()
  await expect(page.getByText('latest request refused')).toBeVisible()
  await check(page, 'refused source')

  await page.getByRole('button', { name: 'Replace secret' }).click()
  const rotate = page.getByRole('dialog', { name: /Replace the secret/ })
  await rotate.getByRole('radio', { name: 'SpaceMan generates it' }).check()
  await rotate.getByRole('button', { name: 'Replace secret' }).click()
  const fresh = page.getByRole('dialog', { name: 'New secret' })
  const next = (await fresh.locator('pre', { hasText: /^whsec_/ }).textContent())!
  expect(next).not.toBe(secret)
  await fresh.getByRole('switch', { name: 'I have copied the secret' }).click()
  await fresh.getByRole('button', { name: 'Done' }).click()
  await expect(page.locator('body')).not.toContainText(next)
  await expect(page.getByText(/The old secret is accepted until/)).toBeVisible()

  await page.getByRole('switch', { name: 'Enabled' }).click()
  await expect(page.getByText('disabled', { exact: true })).toBeVisible()
  expect((await send('e2e-3', next)).status()).toBe(404)
})
