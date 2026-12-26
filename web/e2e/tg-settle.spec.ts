import { expect, test } from '@playwright/test'

import { settleAnimations } from './settle'

// settleAnimations must wait for a finite animation and ignore infinite ones (Mantine's Loader and Skeleton).
test('settleAnimations returns promptly while an infinite animation runs, and waits for a finite one', async ({ page }) => {
  await page.setContent(`<style>
    @keyframes spin { to { transform: rotate(1turn) } }
    @keyframes fade { from { opacity: 0 } to { opacity: 1 } }
    #loop { animation: spin 1s linear infinite }
    #fade { animation: fade 600ms linear }
  </style><div id="loop">spinner</div><div id="fade">fade</div>`)
  expect(await page.evaluate(() => document.getAnimations().some((a) => a.effect?.getComputedTiming().endTime === Infinity))).toBe(true)
  const t0 = Date.now()
  await settleAnimations(page)
  const took = Date.now() - t0
  expect(took).toBeLessThan(3000)
  expect(await page.evaluate(() => document.getElementById('fade')!.getAnimations().length)).toBe(0)
  expect(await page.evaluate(() => document.getElementById('loop')!.getAnimations()[0].playState)).toBe('running')
})

test('settleAnimations fails with a clear error when a finite animation outlasts the timeout', async ({ page }) => {
  await page.setContent('<style>@keyframes f { to { opacity: 0.5 } } div { animation: f 30s linear }</style><div>x</div>')
  await expect(settleAnimations(page, 500)).rejects.toThrow(/settleAnimations: finite animations still running after 500 ms/)
})
