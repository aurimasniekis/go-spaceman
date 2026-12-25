import type { Page } from '@playwright/test'

/**
 * Wait until every finite CSS transition and animation on the page has finished. axe samples colors, and a fade in
 * mid-flight gives blended ones (a contrast ratio that changes from run to run). Infinite animations (the Mantine Loader
 * and Skeleton) never finish and are not waited for. Polls (it never awaits `Animation.finished`), and fails after
 * `timeout` ms with a message instead of hanging until the test timeout.
 */
export async function settleAnimations(page: Page, timeout = 5000): Promise<void> {
  try {
    await page.waitForFunction(
      () =>
        document.getAnimations().every((a) => a.playState !== 'running' || a.effect?.getComputedTiming().endTime === Infinity),
      undefined,
      { timeout },
    )
  } catch (e) {
    throw new Error(`settleAnimations: finite animations still running after ${timeout} ms: ${(e as Error).message}`)
  }
}
