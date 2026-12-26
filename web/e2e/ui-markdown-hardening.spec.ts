import { expect, test } from '@playwright/test'

import { open, seedItem } from './markdown'

/**
 * Hardening of Mermaid diagrams from untrusted bodies: drawing one requests nothing the diagram names, neither while
 * mermaid measures it nor once its SVG is shown (so the page's requests are counted, not only the SVG inspected).
 * Formatted labels keep their formatting.
 */

const PROBE = '/hardening-probe/'
const u = (name: string) => `${PROBE}${name}`
const css = (name: string) => `url(${u(name)})`
const flow = (...labels: string[]) => ['flowchart TD', ...labels.map((l, i) => `N${i}["${l}"]`)].join('\n')
const init = (config: object, src: string) => `%%{init: ${JSON.stringify(config)}}%%\n${src}`

/** Diagrams that render, without the parts that would request something. */
const rendered = [
  flow(
    `<img src=${u('img')}>`,
    `<video src=${u('video')}></video>`,
    `<video poster=${u('poster')}></video>`,
    `<audio preload=auto src=${u('audio')}></audio>`,
    `<video><source src=${u('source')}></video>`,
    `<video src=data:,><track default src=${u('track')}></video>`,
    `<input type=image src=${u('input')}>`,
    `<picture><source srcset=${u('picture')}><img></picture>`,
    `<table background=${u('table')}><tr><td background=${u('cell')}>x</td></tr></table>`,
    `<span style='display:block;width:9px;height:9px;background-image:${css('style')}'>x</span>`,
    `<span style='display:block;width:9px;height:9px;background-image:u\\72l(${u('escape')})'>x</span>`,
    `<svg width=9 height=9><image href=${u('svg-image')} width=9 height=9 /></svg>`,
    `<svg width=9 height=9><filter id=f><feImage href=${u('fe-image')} /></filter><rect width=9 height=9 filter='url(#f)'/></svg>`,
  ),
  `sequenceDiagram\n A->>B: <img src=${u('message')}>\n Note over A: <img src=${u('note')}>`,
  `classDiagram\n class A["<img src=${u('class')}>"]`,
  init({ dompurifyConfig: { FORBID_TAGS: [], FORBID_ATTR: [] } }, flow(`<img src=${u('override')}>`)),
  init({ c4: { person_bg_color: css('c4-fill.svg#a'), person_border_color: css('c4-border.svg#a') } }, 'C4Context\n Person(a, "A")'),
  init({ sankey: { linkColor: css('sankey.svg#a') } }, 'sankey-beta\n a,b,1'),
]

/** Diagrams that are refused, with the reason shown above their source. */
const refused: [string, string][] = [
  [`flowchart LR\n A@{ img: "${u('image-shape')}", h: 20 } --> B`, 'Image shapes are not supported'],
  [`sequenceDiagram\n participant A\n properties A: {"icon": "${u('actor-icon')}"}\n A->>A: x`, 'Actor icons from an address are not supported'],
  [`block-beta\n a\n style a background-image:${css('block-style')}`, 'Styles that load a resource are not supported'],
  [`stateDiagram-v2\n classDef c background-image:${css('state-class')}\n [*] --> a:::c`, 'Styles that load a resource are not supported'],
  [`C4Context\n Person(a, "A")\n UpdateElementStyle(a, $borderColor="${css('c4-style.svg#a')}")`, 'Styles that load a resource are not supported'],
]

const formatted = flow("<b>bold</b><br/><span style='color:rgb(255, 0, 0)'>red</span>", '`**markdown bold**`')

test('drawing hostile diagrams requests nothing they name', async ({ browser }) => {
  test.setTimeout(180_000)
  const sources = [...rendered, formatted, ...refused.map(([src]) => src)]
  const { base, state, sp, item } = await seedItem(browser, 'hardening', 'Diagram hardening', () =>
    sources.map((s, i) => `### Diagram ${i}\n\n\`\`\`mermaid\n${s}\n\`\`\``).join('\n\n'))
  const ctx = await browser.newContext({ baseURL: base, storageState: state, viewport: { width: 1280, height: 900 } })
  const page = await ctx.newPage()
  const requested: string[] = []
  page.on('request', (r) => {
    const { pathname } = new URL(r.url())
    if (pathname.startsWith(PROBE)) requested.push(pathname.slice(PROBE.length))
  })
  await open(page, `/spaces/${sp.id}/inbox/${item.id}`, 'light')
  const figs = page.locator('main figure.sm-mermaid-figure')
  await expect(figs).toHaveCount(sources.length)
  // A diagram renders when it is near the viewport.
  for (let i = 0; i < sources.length; i++) {
    await figs.nth(i).scrollIntoViewIfNeeded()
    await expect(figs.nth(i)).toHaveAttribute('data-state', /rendered|error/, { timeout: 30_000 })
  }
  await page.waitForTimeout(500)
  expect(requested).toEqual([])

  for (let i = 0; i <= rendered.length; i++) await expect(figs.nth(i), `diagram ${i}`).toHaveAttribute('data-state', 'rendered')
  const fig = figs.nth(rendered.length)
  await expect(fig.locator('svg b')).toHaveText('bold')
  await expect(fig.locator('svg strong')).toContainText('markdown')
  await expect(fig.locator('svg span', { hasText: /^red$/ })).toHaveCSS('color', 'rgb(255, 0, 0)')
  for (const [i, [, reason]] of refused.entries()) {
    await expect(figs.nth(rendered.length + 1 + i).getByRole('status')).toContainText(reason)
  }
  await ctx.close()
})
