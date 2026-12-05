import { readFileSync } from 'node:fs'

import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page, type Route } from '@playwright/test'

import { Api, env, settle } from './stack'

/**
 * The Disk view of the Usage page and the Disk card of a space's Usage page (ADR-0121, T4). Checked at 390 and 1280 px,
 * without sideways scrolling and with axe (WCAG 2.1 A/AA).
 *
 * The figures are served by route stubs on top of the real stack (sign-in, space, node, every other request): the stub
 * harness's node does not run the periodic disk scan within a test. The API side is covered by the Go tests
 * (internal/diskusage, internal/app disk usage).
 */

const WIDTHS = [390, 1280] as const

async function axe(page: Page, what: string) {
  const res = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze()
  const found = res.violations.map((v) => `${v.id} [${v.impact}]: ${v.nodes.slice(0, 3).map((n) => n.target.join(' ')).join(' | ')}`)
  expect(found, `${what}: accessibility violations`).toEqual([])
}

async function noSideways(page: Page, what: string) {
  const w = await page.evaluate(() => ({ page: document.documentElement.scrollWidth, view: document.documentElement.clientWidth }))
  expect(w.page, `${what}: page scrolls sideways`).toBeLessThanOrEqual(w.view)
}

const json = (route: Route, body: unknown) => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) })
const GiB = 1024 ** 3

test('disk usage: the Disk view, node cards, filters and the space card', async ({ page }) => {
  test.setTimeout(120_000)
  const base = env('SM_URL')
  const asRoot = new Api(page.request, base, readFileSync(env('SM_ROOT_TOKEN_FILE'), 'utf8').trim())
  const password = 'disk usage journey password'
  await asRoot.call('POST', '/users', { display_name: 'Dana Disk', email: 'disk-admin@example.com', password, grants: [{ role: 'admin', domain: '*' }] })
  const api = new Api(page.request, base)
  await api.signIn('disk-admin@example.com', password)
  const node = await api.call<{ node: { id: string } }>('POST', '/nodes', { name: 'disk-node' }, { 'Idempotency-Key': 'disk-usage-node' })
  const sp = await api.call<{ id: string }>('POST', '/spaces', { slug: 'disk-space', name: 'Disk Space', node_id: node.node.id }, { 'Idempotency-Key': 'disk-usage-space' })

  const now = Date.now()
  const iso = (msAgo: number) => new Date(now - msAgo).toISOString()
  const cat = (name: string, bytes: number, complete = true) => ({ name, bytes, files: 10, complete })
  const lvl = { fs_total_bytes: 200 * GiB, fs_free_bytes: 120 * GiB, entries: 48210, dropped: 0, skipped_mounts: 0 }
  const scan = { node_id: node.node.id, scan_id: 'scn_e2e', started_at: iso(24 * 60_000 + 42_000), finished_at: iso(23 * 60_000), reported_at: iso(22 * 60_000), interval_seconds: 3600,
    complete: true, off: false, stale: false, node_level: lvl }
  const row = { space_id: sp.id, node_id: node.node.id, total_bytes: 5 * GiB, complete: true, scan,
    categories: [cat('repositories', 3 * GiB), cat('worktrees', 1.5 * GiB), cat('sessions', GiB / 2, false)] }
  const nodeView = { node_id: node.node.id, reported: true, scan, categories: [cat('harness_versions', 2 * GiB), cat('tmp', GiB / 4)],
    spaces: [{ space_id: sp.id, name: 'Disk Space', total_bytes: 5 * GiB, complete: true }, { space_id: '', name: '', other: true, total_bytes: 7 * GiB, complete: true }] }
  await page.route('**/api/v1/disk-usage', (r) => json(r, { items: [row], nodes: [nodeView] }))
  await page.route(`**/api/v1/spaces/${sp.id}/disk-usage`, (r) => json(r, { items: [row] }))
  await page.route(new RegExp(`/api/v1/spaces/${sp.id}/disk-usage/history`), (r) => json(r, { items: [0, 1, 2].map((i) => ({ day: new Date(Date.UTC(2026, 10, 1 + i)).toISOString(), node_id: node.node.id, total_bytes: (3 + i) * GiB })) }))

  for (const width of WIDTHS) {
    await page.setViewportSize({ width, height: width < 768 ? 844 : 900 })
    await page.goto('/usage')
    await page.getByRole('radiogroup', { name: 'Usage view' }).getByText('Disk', { exact: true }).click()
    await expect(page).toHaveURL(/view=disk/)
    const r = page.getByTestId('disk-row')
    await expect(r).toContainText('Disk Space')
    await expect(r).toContainText('5.0 GiB')
    await expect(r).toContainText('measured 23m ago')
    await expect(r).toContainText('Sessions 512.0 MiB or more')
    const card = page.getByTestId('disk-node')
    await expect(card).toContainText('80.0 GiB used, 120.0 GiB free of 200.0 GiB')
    await expect(card).toContainText('Other spaces 7.0 GiB')
    await settle(page)
    await noSideways(page, `disk ${width}px`)
    await axe(page, `disk ${width}px`)
  }

  // A filter by node lands in the URL and shows as a chip; removing it empties the URL again.
  await page.getByRole('button', { name: 'Filter by node disk-node' }).click()
  await expect(page).toHaveURL(/node=/)
  await expect(page.getByTestId('disk-filters')).toContainText('Node: disk-node')
  await page.getByRole('button', { name: 'Remove filter Node disk-node' }).click()
  await expect(page).not.toHaveURL(/node=/)

  for (const width of WIDTHS) {
    await page.setViewportSize({ width, height: width < 768 ? 844 : 900 })
    await page.goto(`/spaces/${sp.id}/usage`)
    const c = page.getByTestId('space-disk')
    await expect(c).toContainText('disk-node · 5.0 GiB')
    await expect(c.getByTestId('disk-trend')).toContainText('Nov 1 to Nov 3: 3.0 GiB to 5.0 GiB')
    await settle(page)
    await noSideways(page, `space disk ${width}px`)
    await axe(page, `space disk ${width}px`)
  }
})
