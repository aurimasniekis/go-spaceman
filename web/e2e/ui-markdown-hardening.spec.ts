import { type Browser, expect, test } from '@playwright/test'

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
    `<svg width=9 height=9><image href=${u('svg-image')} width=9 height=9 /></svg>`,
  ),
  `sequenceDiagram\n A->>B: <img src=${u('message')}>\n Note over A: <img src=${u('note')}>`,
  `classDiagram\n class A["<img src=${u('class')}>"]`,
  init({ dompurifyConfig: { FORBID_TAGS: [], FORBID_ATTR: [] } }, flow(`<img src=${u('override')}>`)),
]

const NAMED = 'Styles that load a resource are not supported'
/** Diagrams that are refused, with the reason shown above their source. */
const refused: [string, string][] = [
  [flow(`<span style='display:block;width:9px;height:9px;background-image:${css('style')}'>x</span>`), NAMED],
  [flow(`<span style='display:block;width:9px;height:9px;background-image:u\\72l(${u('escape')})'>x</span>`), NAMED],
  [flow(`<svg width=9 height=9><filter id=f><feImage href=${u('fe-image')} /></filter><rect width=9 height=9 filter='url(#f)'/></svg>`), NAMED],
  [init({ c4: { person_bg_color: css('c4-fill.svg#a'), person_border_color: css('c4-border.svg#a') } }, 'C4Context\n Person(a, "A")'), NAMED],
  [init({ sankey: { linkColor: css('sankey.svg#a') } }, 'sankey-beta\n a,b,1'), NAMED],
  [`flowchart LR\n A@{ img: "${u('image-shape')}", h: 20 } --> B`, 'Image shapes are not supported'],
  [`sequenceDiagram\n participant A\n properties A: {"icon": "${u('actor-icon')}"}\n A->>A: x`, 'Actor icons from an address are not supported'],
  [`block-beta\n a\n style a background-image:${css('block-style')}`, NAMED],
  [`stateDiagram-v2\n classDef c background-image:${css('state-class')}\n [*] --> a:::c`, NAMED],
  [`C4Context\n Person(a, "A")\n UpdateElementStyle(a, $borderColor="${css('c4-style.svg#a')}")`, NAMED],
]

const formatted = flow("<b>bold</b><br/><span style='color:rgb(255, 0, 0)'>red</span>", '`**markdown bold**`')

/** Styles that name a resource, wherever a diagram type takes them; one probe each. */
const fill = (name: string) => css(`${name}.svg#a`)
const styles: [string, string][] = [
  ['c4-context', `C4Context\n Person(a, "A", "d", $bgColor="${fill('c4-context')}")`],
  ['c4-container', `C4Container\n ContainerDb(a, "A", "t", "d", $borderColor="${fill('c4-container')}")`],
  ['c4-component', `C4Component\n ContainerDb(a, "A", "t", "d", $bgColor="${fill('c4-component')}")`],
  ['c4-dynamic', `C4Dynamic\n Person(a, "A", "d", $bgColor="${fill('c4-dynamic')}")`],
  ['c4-deployment', `C4Deployment\n ContainerDb(a, "A", "t", "d", $bgColor="${fill('c4-deployment')}")`],
  ['c4-font', `C4Context\n Person(a, "A", "d", $fontColor="${fill('c4-font')}")`],
  ['c4-escape', `C4Context\n Person(a, "A", "d", $bgColor="u\\72l(${u('c4-escape.svg#a')})")`],
  ['block-style', `block-beta\n a style a fill:${fill('block-style')}`],
  ['block-class', `block-beta\n a classDef c fill:${fill('block-class')}\n class a c`],
  ['block-lines', `block-beta\n a\n classDef c\n fill:${fill('block-lines')}\n class a c`],
  ['block-set', `block-beta\n a style a background-image:image-set('${u('block-set')}' 1x)`],
  ['state-style', `stateDiagram-v2\n A style A fill:${fill('state-style')}`],
  ['state-lines', `stateDiagram-v2\n A\n classDef c\n fill:${fill('state-lines')}\n class A c`],
  ['state1-style', `stateDiagram\n A style A fill:${fill('state1-style')}`],
  ['state1-lines', `stateDiagram\n A\n classDef c\n fill:${fill('state1-lines')}\n class A c`],
  ['state-parts', `stateDiagram-v2\n A\n style A fill:ur;l(${u('state-parts.svg#a')})`],
  ['state-property', `stateDiagram-v2\n classDef c --x:u/**/rl(${u('state-property.svg#a')}),fill:var(--x)\n [*] --> A:::c`],
  ['state-escape', `stateDiagram-v2\n A\n style A fill:\\7;5rl(${u('state-escape.svg#a')})`],
  ['state-escape-space', `stateDiagram-v2\n A\n style A fill:\\75; rl(${u('state-escape-space.svg#a')})`],
  ['state-comment', `stateDiagram-v2\n classDef c --x:\\75r/*\\2a/x*/l(${u('state-comment.svg#a')}),fill:var(--x)\n [*] --> A:::c`],
  ['block-escape', `block-beta\n a\n classDef c fill:\\7;5rl(${u('block-escape.svg#a')})\n class a c`],
  ['c4-directive', `C4Context\n Person(a, "A", "d", $bgColor="u%%{x:y}%%rl(${u('c4-directive.svg#a')})")`],
]
/** On a page of its own. */
const rectangle: [string, string][] = [
  ['sequence-rect', `sequenceDiagram\n participant A\n links A: {"Docs": "https://example.com/"}\n rect ${css('sequence-rect')}\n A->>A: x\n end`],
]

/** Ordinary diagrams with words the rule above looks for. */
const ordinary = [
  'flowchart LR\n A["x\n style image (jpg)"] --> B["url (cached), curl(1)"]\n style A fill:#ffeeee,stroke:#333333',
  'C4Context\n Person(a, "A", "C:\\temp and image (jpg)")\n UpdateElementStyle(a, $bgColor="#cc0000")\n Person(b, "back\\slash")',
  'stateDiagram-v2\n classDef bad fill:#ff0000,color:white\n A --> B: src (main)\n class B bad',
  'stateDiagram-v2\n classDef c fill:rgb(255, 238, 238),stroke:hsl(10, 60%, 40%)\n A: a/* (b)\n style A stroke-dasharray:5 5\n class A c',
  'classDiagram\n class Image {\n +style(url) void\n +color(int c)\n }\n style Image fill:#ffeeee',
  `block-beta\n${'block\n'.repeat(10)}a["deep"]\n${'end\n'.repeat(10)}`,
]
/** Nested deeper than drawn; the last one only as mermaid reads it. */
const nested = [
  `block-beta\n${'block\n'.repeat(24)}a\n${'end\n'.repeat(24)}`,
  `architecture-beta\n${Array.from({ length: 24 }, (_, i) => `group g${i}(cloud)[G]${i ? ` in g${i - 1}` : ''}`).join('\n')}`,
  `block-beta\n${Array.from({ length: 11 }, (_, i) => `block b${i}["\nend\n"]`).join('\n')}\n${'end\n'.repeat(11)}`,
]

/** Diagrams with more to draw than allowed, and the reason shown. */
const large: [string, string][] = [
  ['block-beta\n a space:20000 b', 'more than 200 blocks and spaces'],
  ['block-beta\n a ' + 'space:100 '.repeat(3), 'more than 200 blocks and spaces'],
  ['block-beta\n ' + Array.from({ length: 201 }, (_, i) => `n${i}`).join(' '), 'more than 200 blocks and spaces'],
  ['packet-beta\n 0-1000000: "a"', 'more than 512 packet rows'],
  [['gantt', ' dateFormat YYYY-MM-DD', ' excludes weekends', ...Array.from({ length: 10 }, (_, i) => ` t${i} :a${i}, 2000-01-01, 6000d`)].join('\n'), 'more than 36500 days'],
  ['gantt\n dateFormat YYYY-MM-DD\n excludes 1900-01-01\n B :b, 9999-01-01, 1d\n A :a, 1000-01-01, until b', 'more than 36500 days'],
  ['gantt\n dateFormat YYYY/MM/DD\n excludes 1900-01-01\n A :a, 1000/01/01, 9999/01/01', 'more than 36500 days'],
  [['gantt', ' dateFormat YYYY-MM-DD', ' excludes monday,tuesday,wednesday,thursday,friday,saturday,sunday', ' includes 2026-12-01', ...Array.from({ length: 40 }, (_, i) => ` t${i} :a${i}, 2000-01-01, 1d`)].join('\n'), 'more than 36500 days'],
  ['eventmodeling\ntf 01 evt Start \`json\`{ "a": "<b>" }', '"<" is not supported'],
]
const largest = [
  'block-beta\n columns 3\n a space:2 b:2 c space:190',
  'packet-beta\n 0-15: "Source Port"\n 16-31: "Destination Port"',
  'gantt\n dateFormat YYYY-MM-DD\n excludes weekends\n Design :d, 2026-01-05, 30d\n Build :after d, 12w',
  'gantt\n dateFormat YYYY-MM-DD\n excludes weekends\n Deploy build 12345678d :a, 2026-01-05, 2d\n Retention policy 100y records :after a, 3d',
  'eventmodeling\ntf 01 ui CartUI\ntf 02 cmd AddItem \`json\`{ "quantity": 1 }\ntf 03 evt ItemAdded',
  'sequenceDiagram\n participant A\n links A: {"color": "https://example.com/a_(b)"}\n A->>A: x',
]

/** Opens an item with the diagrams, draws each and returns their figures and the probes requested meanwhile. */
async function draw(browser: Browser, name: string, sources: string[]) {
  const { base, state, sp, item } = await seedItem(browser, name, 'Diagram hardening', () =>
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
  return { ctx, figs, requested }
}

test('drawing hostile diagrams requests nothing they name', async ({ browser }) => {
  test.setTimeout(180_000)
  const { ctx, figs, requested } = await draw(browser, 'hardening', [...rendered, formatted, ...refused.map(([src]) => src)])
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

test('a style that names a resource is refused wherever it stands', async ({ browser }) => {
  test.setTimeout(180_000)
  // A body draws up to 20 diagrams.
  for (const cases of [styles.slice(0, 12), styles.slice(12), rectangle]) {
    const { ctx, figs, requested } = await draw(browser, 'styles', cases.map(([, src]) => src))
    for (const [i, [name]] of cases.entries()) {
      expect.soft(requested.filter((r) => r.replace(/\.svg$/, '') === name), `requests of ${name}`).toEqual([])
      await expect.soft(figs.nth(i).getByRole('status'), name).toContainText(NAMED, { timeout: 1_000 })
      await expect.soft(figs.nth(i).locator('details')).toHaveAttribute('open', { timeout: 1_000 })
    }
    await ctx.close()
  }
})

test('a diagram with too much to draw shows its source and the reason', async ({ browser }) => {
  test.setTimeout(120_000)
  const { ctx, figs } = await draw(browser, 'large', [...largest, ...large.map(([src]) => src)])
  for (let i = 0; i < largest.length; i++) await expect(figs.nth(i), `diagram ${i}`).toHaveAttribute('data-state', 'rendered')
  for (const [i, [, reason]] of large.entries()) {
    await expect(figs.nth(largest.length + i).getByRole('status')).toContainText(reason)
  }
  await ctx.close()
})

test('ordinary diagrams draw, and nesting has a limit', async ({ browser }) => {
  test.setTimeout(120_000)
  const { ctx, figs } = await draw(browser, 'nesting', [...ordinary, ...nested])
  for (let i = 0; i < ordinary.length; i++) await expect(figs.nth(i), `diagram ${i}`).toHaveAttribute('data-state', 'rendered')
  for (let i = 0; i < nested.length; i++) await expect(figs.nth(ordinary.length + i).getByRole('status')).toContainText('more than 10 levels')
  await ctx.close()
})
