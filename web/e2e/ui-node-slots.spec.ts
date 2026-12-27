import { readFileSync } from 'node:fs'

import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'

import { settleAnimations } from './settle'
import { Api, env } from './stack'

/**
 * A node's worker slots (ADR-0131): an administrator reserves slots for a space in the node's drawer, a reservation
 * above the capacity is refused, a fully reserved node is warned about, and the space's Limits page shows its own part.
 * Checked at 390 and 1280 px, light and dark, without sideways scrolling and with axe (WCAG 2.1 A/AA). What waiting and
 * held places look like is covered by the component tests: they need live runs on a full node.
 */

async function check(page: Page, what: string) {
  await settleAnimations(page)
  const res = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze()
  const found = res.violations.map((v) => `${v.id} [${v.impact}]: ${v.nodes.slice(0, 3).map((n) => n.target.join(' ')).join(' | ')}`)
  expect(found, `${what}: accessibility violations`).toEqual([])
  const w = await page.evaluate(() => ({ page: document.documentElement.scrollWidth, view: document.documentElement.clientWidth }))
  expect(w.page, `${what}: page scrolls sideways`).toBeLessThanOrEqual(w.view)
}

test('node worker slots: reserve, refuse above the capacity, and the space’s view', async ({ page }) => {
  test.setTimeout(120_000)
  const base = env('SM_URL')
  const asRoot = new Api(page.request, base, readFileSync(env('SM_ROOT_TOKEN_FILE'), 'utf8').trim())
  const password = 'node slots journey password'
  await asRoot.call('POST', '/users', { display_name: 'Sol Admin', email: 'slots-admin@example.com', password, grants: [{ role: 'admin', domain: '*' }] })
  const api = new Api(page.request, base)
  await api.signIn('slots-admin@example.com', password)
  const { node } = await api.call<{ node: { id: string; version: number } }>('POST', '/nodes', { name: 'slots-node' }, { 'Idempotency-Key': 'node-slots-node' })
  const sp = await api.call<{ id: string }>('POST', '/spaces', { slug: 'node-slots', name: 'Harbor', node_id: node.id }, { 'Idempotency-Key': 'node-slots-space' })
  await api.call('PUT', `/nodes/${node.id}/capacity`, { capacity_override: 2 }, { 'If-Match': `"${node.version}"` })

  await page.goto('/nodes')
  await page.getByRole('row', { name: 'Node slots-node' }).click()
  const drawer = page.getByRole('dialog', { name: 'Node slots-node' })
  const slots = drawer.getByRole('group', { name: 'Worker slots' })
  await expect(slots).toContainText('2 free (capacity 2)')

  // Above the capacity: refused, with the reason.
  await slots.getByRole('textbox', { name: 'Reserve for a space' }).click()
  await page.getByRole('option', { name: 'Harbor' }).click()
  await slots.getByRole('textbox', { name: 'Slots', exact: true }).fill('3')
  await slots.getByRole('button', { name: 'Reserve' }).click()
  await expect(page.getByText(/above its capacity of 2/)).toBeVisible()

  await slots.getByRole('textbox', { name: 'Slots', exact: true }).fill('2')
  await slots.getByRole('button', { name: 'Reserve' }).click()
  await expect(slots).toContainText('2 reserved and unused')
  await expect(slots.getByText('The whole capacity is reserved')).toBeVisible()

  for (const scheme of ['dark', 'light'] as const) {
    // The app is dark unless told otherwise, whatever the system prefers.
    await page.evaluate((t) => localStorage.setItem('mantine-color-scheme-value', t), scheme)
    for (const width of [390, 1280]) {
      await page.setViewportSize({ width, height: width < 768 ? 844 : 900 })
      await page.goto('/nodes')
      await page.getByRole('row', { name: 'Node slots-node' }).click()
      await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', scheme)
      await expect(slots.getByRole('textbox', { name: 'Reserved slots for Harbor' })).toHaveValue('2')
      // Nothing of the table is off to the side, its last control included. The drawer slides in: measure it once settled.
      await settleAnimations(page)
      const save = await slots.getByRole('button', { name: 'Save the reservation of Harbor' }).boundingBox()
      expect(save!.x + save!.width, `${scheme} ${width}: the Save button's right edge`).toBeLessThanOrEqual(width)
      await check(page, `nodes drawer ${scheme} ${width}`)
      await page.goto(`/spaces/${sp.id}/limits`)
      await expect(page.getByText('0 in use by this space, 2 reserved for it.')).toBeVisible()
      await expect(page.getByText('This space is not waiting for a slot.')).toBeVisible()
      await check(page, `limits ${scheme} ${width}`)
    }
  }
})
