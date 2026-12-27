import { readFileSync } from 'node:fs'

import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'

import { Api, env, settle } from './stack'

/**
 * Read-only inquiries in the web UI (ADR-0130): an installation administrator sets a space up, and a held answer with
 * hostile text is reviewed. Checked with axe, at phone width, in light and dark. No model takes part: a held answer
 * needs a real run, so the two review requests are answered by the test.
 */

async function check(page: Page, what: string) {
  for (const colorScheme of ['light', 'dark'] as const) {
    // The app keeps its own theme, dark by default: the browser's preference doesn't switch it.
    await page.evaluate((t) => window.localStorage.setItem('mantine-color-scheme-value', t), colorScheme)
    await page.reload()
    await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', colorScheme)
    await expect(page.getByRole('heading', { level: 4 }).or(page.getByRole('switch', { name: /Inquiries are on/ })).or(page.getByRole('table', { name: 'Inquiries' })).first()).toBeVisible()
    for (const width of [390, 1280]) {
      await page.setViewportSize({ width, height: width < 768 ? 844 : 900 })
      await settle(page)
      const w = await page.evaluate(() => ({ page: document.documentElement.scrollWidth, view: document.documentElement.clientWidth }))
      expect(w.page, `${what} at ${width}px ${colorScheme}: page scrolls sideways`).toBeLessThanOrEqual(w.view)
      const res = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze()
      expect(res.violations.map((v) => `${v.id}: ${v.nodes.slice(0, 3).map((n) => n.target.join(' ')).join(' | ')}`), `${what} at ${width}px ${colorScheme}`).toEqual([])
    }
  }
}

test('inquiries: set a space up and review a held answer', async ({ page }) => {
  test.setTimeout(180_000)
  page.setDefaultTimeout(15_000)
  const base = env('SM_URL')
  const asRoot = new Api(page.request, base, readFileSync(env('SM_ROOT_TOKEN_FILE'), 'utf8').trim())
  const password = 'inquiry pages journey password'
  await asRoot.call('POST', '/users', { display_name: 'Ina Query', email: 'inquiry-admin@example.com', password, grants: [{ role: 'admin', domain: '*' }] })
  const api = new Api(page.request, base)
  await api.signIn('inquiry-admin@example.com', password)
  const node = await api.call<{ node: { id: string } }>('POST', '/nodes', { name: 'inquiry-node' }, { 'Idempotency-Key': 'inquiry-pages-node' })
  const space = await api.call<{ id: string }>('POST', '/spaces', { slug: 'inquiry-space', name: 'Inquiry Space', node_id: node.node.id }, { 'Idempotency-Key': 'inquiry-pages-space' })
  await api.call('POST', `/spaces/${space.id}/repositories`, { name: 'app', url: 'https://git.example.com/app.git', clone_policy: 'manual' })
  await api.call('POST', `/spaces/${space.id}/repositories`, { name: 'handmade', clone_policy: 'manual' })

  await page.goto(`/spaces/${space.id}/inquiries`)
  await expect(page.getByText('Nobody has asked this space anything.')).toBeVisible()
  await page.getByRole('link', { name: 'Settings' }).click()
  await expect(page.getByRole('switch', { name: /Inquiries are on/ })).not.toBeChecked()
  await expect(page.getByRole('checkbox', { name: 'handmade' })).toBeDisabled()
  await page.getByRole('checkbox', { name: 'app' }).check()
  await page.getByRole('textbox', { name: /Public label of app/ }).fill('web')
  await page.getByRole('textbox', { name: /Denied paths/ }).fill('internal')
  await page.getByRole('textbox', { name: /Public names/ }).fill('Inquiry Space')
  await page.getByRole('button', { name: 'Save settings' }).click()
  await expect(page.getByText('Inquiry settings saved')).toBeVisible()
  await page.reload()
  await expect(page.getByRole('textbox', { name: /Public label of app/ })).toHaveValue('web')
  // Turning on without a confirmed account, a model and an allowance is refused, and the page says why.
  await page.getByRole('switch', { name: /Inquiries are on/ }).check()
  await page.getByRole('button', { name: 'Save settings' }).click()
  await expect(page.getByRole('alert').filter({ hasText: 'Not saved' })).toBeVisible()
  await check(page, 'settings')

  const hostile = '<img src=x onerror="document.title=1"> [click](https://evil.example.com) ' + 'x'.repeat(400)
  const held = {
    inquiry: { id: 'inq_e2e', space_id: space.id, state: 'awaiting_review', asked_level: 'documentation', effective_level: 'documentation', correlation_id: 'x'.repeat(200),
      created_at: new Date().toISOString(), expires_at: new Date(Date.now() + 86_400_000).toISOString() },
    question: hostile, context: hostile, answer: hostile, findings: hostile,
    evidence: [{ kind: 'file', reference: `web:${'deep/'.repeat(30)}README.md#L1-L2`, revision: 'a'.repeat(40) }],
    user_id: 'usr_01abcdefghjkmnpqrstvwxyz00', token_id: 'tok_00000000000000000000000000', text_removed: false,
  }
  // As the server does: what was decided is what a later read says.
  let shown: Omit<typeof held, 'inquiry'> & { inquiry: object } = held
  await page.route('**/api/v1/spaces/*/inquiries/inq_e2e/review', (route) => {
    if (route.request().method() === 'POST') shown = { ...held, inquiry: { ...held.inquiry, state: 'declined', decline_reason: 'not_released' } }
    return route.fulfill({ json: shown })
  })
  await page.goto(`/spaces/${space.id}/inquiries/inq_e2e`)
  await expect(page.getByRole('group', { name: 'Answer' })).toHaveText(hostile)
  await expect(page.locator('main img, main a[href*="evil"]')).toHaveCount(0)
  await check(page, 'held answer')
  await page.getByRole('button', { name: 'Deny…' }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Deny' }).click()
  await expect(page.getByText('Declined', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Release the answer…' })).toHaveCount(0)

  // A list with inquiries in it, which on a phone shows each state in full.
  await page.route('**/api/v1/spaces/*/inquiries?*', (route) => route.fulfill({ json: { items: [{ ...held.inquiry, user_id: held.user_id, token_id: held.token_id }] } }))
  await page.goto(`/spaces/${space.id}/inquiries`)
  await check(page, 'list')
  await page.setViewportSize({ width: 390, height: 844 })
  const state = page.getByText('Waits for a person').filter({ visible: true })
  await expect(state).toBeVisible()
  expect(await state.evaluate((e) => e.scrollWidth <= e.clientWidth), 'the state is cut at 390px').toBe(true)
})
