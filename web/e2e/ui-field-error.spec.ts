import { readFileSync } from 'node:fs'

import AxeBuilder from '@axe-core/playwright'
import { expect, test } from '@playwright/test'

import { Api, env, settle } from './stack'

/** A field error is small red text: axe checks its contrast in a dialog, in both themes. */
test('a field error passes axe in both themes', async ({ page }) => {
  const base = env('SM_URL')
  const asRoot = new Api(page.request, base, readFileSync(env('SM_ROOT_TOKEN_FILE'), 'utf8').trim())
  const password = 'field error journey password'
  await asRoot.call('POST', '/users', { display_name: 'Finn Field', email: 'field-admin@example.com', password, grants: [{ role: 'admin', domain: '*' }] })
  await new Api(page.request, base).signIn('field-admin@example.com', password)

  await page.goto('/tokens')
  for (const theme of ['dark', 'light'] as const) {
    await page.evaluate((t) => window.localStorage.setItem('mantine-color-scheme-value', t), theme)
    await page.goto('/tokens')
    await expect(page.locator('html')).toHaveAttribute('data-mantine-color-scheme', theme)
    await page.getByRole('button', { name: 'New token' }).click()
    const dialog = page.getByRole('dialog', { name: 'New API token' })
    const name = dialog.getByRole('textbox', { name: 'Name' })
    await name.focus()
    await name.blur()
    await expect(dialog.getByText('Name is required')).toBeVisible()
    await settle(page)
    const res = await new AxeBuilder({ page }).include('[role="dialog"]').withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze()
    const found = res.violations.map((v) => `${v.id} [${v.impact}]: ${v.nodes.map((n) => n.target.join(' ')).join(' | ')}`)
    expect(found, `field error, ${theme}: accessibility violations`).toEqual([])
  }
})
