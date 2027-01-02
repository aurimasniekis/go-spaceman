import { diagramNesting, diagramStatements, limitNesting, MARKDOWN_LIMITS, planDiagrams, referenceAttachments, referencedAttachments, renderMarkdown, resolveAttachments } from './markdown'

const id = 'att_01m6e3fshfe1d8efqs2sd4hyma'

describe('markdown', () => {
  it('round-trips attachment references and content URLs', () => {
    const md = `![shot](spaceman://attachment/${id}) and [log](spaceman://attachment/${id})`
    const shown = resolveAttachments(md, 'spc_1')
    expect(shown).toContain(`/api/v1/spaces/spc_1/attachments/${id}/content`)
    expect(referenceAttachments(shown, 'spc_1')).toBe(md)
    expect(referenceAttachments(`![x](http://127.0.0.1:38180/api/v1/spaces/spc_1/attachments/${id}/content)`, 'spc_1')).toBe(`![x](spaceman://attachment/${id})`)
    // Another space's URL is left alone.
    expect(referenceAttachments(`/api/v1/spaces/spc_2/attachments/${id}/content`, 'spc_1')).not.toContain('spaceman://')
    expect(referencedAttachments(md)).toEqual([id])
  })

  it('removes scripts, handlers, styles and remote images', () => {
    const html = renderMarkdown(
      '<script>alert(1)</script><img src=x onerror=alert(1)><p style="color:red" onclick="x()">hi</p>\n\n![t](https://evil.example/pixel.gif)\n\n[a](javascript:alert(1))',
      'spc_1',
    )
    expect(html).not.toMatch(/<script|onerror|onclick|style=|javascript:/i)
    expect(html).not.toContain('<img src="https://evil.example')
    expect(html).toContain('href="https://evil.example/pixel.gif"')
  })

  it('renders attachment images, task lists and tables', () => {
    const html = renderMarkdown(`![shot](spaceman://attachment/${id})\n\n- [x] done\n- [ ] todo\n\n| a | b |\n|---|---|\n| 1 | 2 |`, 'spc_1')
    expect(html).toContain(`<img src="/api/v1/spaces/spc_1/attachments/${id}/content"`)
    expect(html).toContain('type="checkbox"')
    expect(html).toContain('<table>')
  })

  it('opens links in a new tab without a referrer', () => {
    expect(renderMarkdown('[docs](https://example.com)', 'spc_1')).toContain('rel="noopener noreferrer nofollow"')
  })
})

describe('task lists', () => {
  it('names and disables task checkboxes', () => {
    const html = renderMarkdown('- [ ] Confirm the window\n- [x] Draft the plan', 'spc_a')
    expect(html).toContain('aria-label="Confirm the window"')
    expect(html).toContain('aria-label="Draft the plan"')
    expect(html.match(/disabled/g)?.length).toBe(2)
  })
})

describe('GFM features', () => {
  it('renders strikethrough, autolinks, tables in a scroll block and footnotes', () => {
    const html = renderMarkdown('~~old~~ see https://example.com/x\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\nClaim[^1].\n\n[^1]: Source **here**.', 'spc_1')
    expect(html).toContain('<del>old</del>')
    expect(html).toMatch(/<a href="https:\/\/example\.com\/x"[^>]*>https:\/\/example\.com\/x<\/a>/)
    expect(html).toMatch(/<div class="sm-table" tabindex="0"><table>/)
    expect(html).toContain('<section class="footnotes"')
    // Footnote links stay in the page and carry the view's ID prefix.
    expect(html).toMatch(/<a id="user-content-fn-ref:1" href="#user-content-fn-1"[^>]*>1<\/a>/)
    expect(html).not.toMatch(/href="#user-content-fn-1"[^>]*target=/)
    expect(html).toContain('<li id="user-content-fn-1">')
  })

  it('gives headings unique, prefixed anchors', () => {
    const html = renderMarkdown('# Title\n\n## Next steps\n\n## Next steps\n\n### Location', 'spc_1', { idPrefix: 'user-content-r1-' })
    expect(html).toContain('<h1 id="user-content-r1-title">Title<a class="sm-anchor" href="#user-content-r1-title"')
    expect(html).toContain('id="user-content-r1-next-steps"')
    expect(html).toContain('id="user-content-r1-next-steps-1"')
    // Not removed as DOM clobbering (a bare id="location" would be).
    expect(html).toContain('id="user-content-r1-location"')
  })

  it('marks fenced code for highlighting and Mermaid fences for diagrams', () => {
    const html = renderMarkdown('```go\nfunc main() { fmt.Println("<b>") }\n```\n\n```\nplain\n```\n\n```mermaid\ngraph TD; A-->B\n```', 'spc_1')
    expect(html).toContain('<div class="sm-codeblock"><pre tabindex="0"><code class="language-go" data-lang="go">func main() { fmt.Println("&lt;b&gt;") }')
    expect(html).toContain('<div class="sm-codeblock"><pre tabindex="0"><code>plain')
    expect(html).toContain('<div class="sm-mermaid" data-sm-mermaid=""><pre tabindex="0"><code>graph TD; A--&gt;B')
  })

  it('resolves attachments through a custom resolver (another transport)', () => {
    const html = renderMarkdown(`![shot](spaceman://attachment/${id}) [log](spaceman://attachment/${id})`, 'spc_1', { resolveAttachment: (a) => `/mini/${a}` })
    expect(html).toContain(`<img src="/mini/${id}" alt="shot" loading="lazy" decoding="async">`)
    expect(html).toContain(`href="/mini/${id}"`)
  })

  it('keeps blob: URLs the resolver produced, and only those', () => {
    const blob = 'blob:https://app.example/0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0'
    const html = renderMarkdown(`![shot](spaceman://attachment/${id}) [file](spaceman://attachment/${id}) <img src="blob:https://app.example/other"> [x](blob:https://app.example/other)`, 'spc_1', {
      resolveAttachment: () => blob,
    })
    const doc = new DOMParser().parseFromString(`<body>${html}</body>`, 'text/html')
    const imgs = Array.from(doc.querySelectorAll('img'))
    expect(imgs.map((i) => i.getAttribute('src'))).toEqual([blob])
    const links = Array.from(doc.querySelectorAll('a'))
    expect(links.map((a) => a.getAttribute('href'))).toEqual([blob, null])
    expect(html).not.toContain('blob:https://app.example/other')
  })

  it('leaves attachment references inside code alone', () => {
    expect(renderMarkdown(`\`spaceman://attachment/${id}\``, 'spc_1')).toContain(`<code>spaceman://attachment/${id}</code>`)
  })
})

describe('hostile input', () => {
  const vectors = [
    '<script>alert(1)</script>',
    '<img src=x onerror=alert(1)>',
    '<svg onload=alert(1)><circle /></svg>',
    '<math><mtext><table><mglyph><style><img src=x onerror=alert(1)></style></mglyph></table></mtext></math>',
    '<iframe src="https://evil.example"></iframe>',
    '<object data="x.swf"></object><embed src="x.swf">',
    '<form action="https://evil.example"><input name="password"><button>Sign in</button></form>',
    '<a href="javascript:alert(1)">x</a>',
    '<a href="JaVaScRiPt:alert(1)">x</a>',
    '<a href="&#106;avascript:alert(1)">x</a>',
    '<a href=" javascript:alert(1)">x</a>',
    '[x](javascript:alert(1))',
    '[x](<javascript:alert(1)>)',
    '[x](vbscript:msgbox(1))',
    '![x](javascript:alert(1))',
    '<img src="data:image/svg+xml;base64,PHN2ZyBvbmxvYWQ9YWxlcnQoMSk+">',
    '![x](data:text/html,<script>alert(1)</script>)',
    '<div style="background:url(javascript:alert(1))" onclick="x()">x</div>',
    '<style>body{display:none}</style>',
    '<link rel="stylesheet" href="https://evil.example/x.css"><meta http-equiv="refresh" content="0;url=https://evil.example"><base href="https://evil.example/">',
    '<details open ontoggle=alert(1)>x</details>',
    '<p><textarea><img src=x onerror=alert(1)></textarea></p>',
    '```"><img src=x onerror=alert(1)>\ncode\n```',
    '```mermaid\n</code></pre><img src=x onerror=alert(1)>\n```',
    '<input type="text" value="phish" autofocus onfocus=alert(1)>',
    `![x](spaceman://attachment/${id}" onerror="alert(1))`,
    '<a href="https://example.com" target="_self" rel="opener">x</a>',
    '<img src="/api/v1/spaces/spc_1/../../auth/logout">',
    '<noscript><p title="</noscript><img src=x onerror=alert(1)>"></noscript>',
    `<img src="spaceman://attachment/${id}" srcset="https://evil.example/p.gif 1x" sizes="1px">`,
  ]
  it.each(vectors)('neutralizes %s', (v) => {
    const html = renderMarkdown(v, 'spc_1')
    const doc = new DOMParser().parseFromString(`<body>${html}</body>`, 'text/html')
    for (const el of Array.from(doc.body.querySelectorAll('*'))) {
      expect(['SCRIPT', 'IFRAME', 'OBJECT', 'EMBED', 'FORM', 'BUTTON', 'TEXTAREA', 'STYLE', 'LINK', 'META', 'BASE', 'SVG', 'MATH']).not.toContain(el.tagName.toUpperCase())
      for (const a of Array.from(el.attributes)) {
        expect(a.name).not.toMatch(/^on/i)
        expect(a.name).not.toMatch(/^(style|srcset|sizes)$/)
        if (['href', 'src', 'action', 'formaction', 'xlink:href'].includes(a.name)) expect(a.value.trim()).not.toMatch(/^(javascript|vbscript|data):/i)
      }
      if (el.tagName === 'IMG') expect(el.getAttribute('src')).toMatch(/^\/api\/v1\/spaces\/spc_1\/attachments\/att_[0-9a-z]{26}\/content$/)
      if (el.tagName === 'INPUT') expect(el.getAttribute('type')).toBe('checkbox')
      if (el.tagName === 'A' && !el.getAttribute('href')?.startsWith('#')) {
        expect(el.getAttribute('target')).toBe('_blank')
        expect(el.getAttribute('rel')).toBe('noopener noreferrer nofollow')
      }
    }
  })

  it.each([
    ['nested lists', Array.from({ length: 2000 }, (_, i) => `${'  '.repeat(i)}- level ${i}`).join('\n')],
    ['tab-nested lists', Array.from({ length: 2000 }, (_, i) => `${'\t'.repeat(i)}- level ${i}`).join('\n')],
    ['stacked list markers', '- '.repeat(20_000) + 'x'],
    ['stacked ordered markers', '1. '.repeat(20_000) + 'x'],
    ['nested quotes', '>'.repeat(20_000) + ' deep'],
    ['quotes and lists', '> - '.repeat(10_000) + 'x'],
    ['brackets', '['.repeat(50_000) + 'x' + ']'.repeat(50_000)],
    ['an asterisk run', '*'.repeat(20_000) + 'x' + '*'.repeat(20_000)],
    ['unmatched emphasis', '*a '.repeat(20_000)],
    ['unmatched mixed emphasis', '*a _b ~c '.repeat(10_000)],
  ])('renders %s without freezing', (_, md) => {
    const t0 = performance.now()
    expect(typeof renderMarkdown(md, 'spc_1')).toBe('string')
    // jsdom is several times slower than a browser; unbounded, these took from seconds to minutes.
    expect(performance.now() - t0).toBeLessThan(3_000)
  })

  it('limits nesting outside fenced code only', () => {
    expect(limitNesting(' '.repeat(100) + '- x')).toBe(' '.repeat(64) + '- x')
    expect(limitNesting('> '.repeat(20) + 'x')).toBe('> '.repeat(16) + 'x')
    const fenced = '```\n' + ' '.repeat(100) + '- x\n' + '> '.repeat(20) + '\n```'
    expect(limitNesting(fenced)).toBe(fenced)
    expect(limitNesting('- a\n  - b\n    > c')).toBe('- a\n  - b\n    > c')
    // Too many delimiters in a paragraph: escaped, except in code spans and existing escapes; other paragraphs untouched.
    const many = '*a '.repeat(300) + '`x*y` \\*'
    const limited = limitNesting(`**bold**\n\n${many}`).split('\n\n')
    expect(limited[0]).toBe('**bold**')
    expect(limited[1]).toBe('\\*a '.repeat(300) + '`x*y` \\*')
    expect(renderMarkdown(many, 'spc_1')).toContain('*a *a')
  })

  it('plans diagrams: small ones render on their own, large ones on a click, none over the limits or the budget', () => {
    const nodes = (n: number, sep = '\n') => 'graph TD' + sep + Array.from({ length: n }, (_, i) => `N${i}`).join(sep)
    expect(diagramStatements('graph TD; A-->B\n  C & D --> E\n\n')).toBe(4)
    expect(planDiagrams([nodes(40), nodes(49, ';')])).toEqual([{ render: 'auto' }, { render: 'auto' }])
    expect(planDiagrams([nodes(60)])).toEqual([{ render: 'click' }])
    expect(planDiagrams(['graph TD\nA["' + 'x'.repeat(3000) + '"]'])).toEqual([{ render: 'click' }])
    expect(planDiagrams([nodes(600)])[0]).toMatchObject({ render: 'never', reason: expect.stringMatching(/500 statements/) })
    expect(planDiagrams(['graph TD\n' + 'A-->B\n'.repeat(2000)])[0]).toMatchObject({ render: 'never', reason: expect.stringMatching(/10000 characters/) })
    // The budget: 3 × 9,000 characters is over 25,000, so the third doesn't render; a later small one still fits.
    const long = 'graph TD\nA["' + 'x'.repeat(9000) + '"]'
    expect(planDiagrams([long, long, long, nodes(3)]).map((p) => p.render)).toEqual(['click', 'click', 'never', 'auto'])
    expect(planDiagrams(Array.from({ length: 21 }, () => nodes(2)))[20]).toMatchObject({ render: 'never' })
  })

  it('limits how deep a diagram nests', () => {
    const nest = (head: string, open: string, close: string, n: number) => [head, ...Array.from({ length: n }, (_, i) => open.replace('#', String(i))), 'a', ...Array.from({ length: n }, () => close)].join('\n')
    for (const [head, open, close] of [
      ['block-beta', 'block', 'end'], ['block-beta', 'block:b#["x"]', 'end'], ['flowchart TD', 'subgraph s#', 'end'], ['stateDiagram-v2', 'state s# {', '}'],
      ['classDiagram', 'namespace n# {', '}'], ['C4Context', 'Boundary(b#, "b") {', '}'], ['sequenceDiagram', 'loop x', 'end'], ['sequenceDiagram', 'rect rgb(1, 2, 3)', 'end'],
    ]) {
      expect(diagramNesting(nest(head, open, close, 3))).toBe(3)
      expect(planDiagrams([nest(head, open, close, 10)])).toEqual([{ render: 'auto' }])
      expect(planDiagrams([nest(head, open, close, 11)])[0]).toMatchObject({ render: 'never', reason: expect.stringMatching(/more than 10 levels/) })
    }
    const groups = (n: number) => 'architecture-beta\n' + Array.from({ length: n }, (_, i) => `group g${i}(cloud)[G]${i ? ` in g${i - 1}` : ''}`).join('\n')
    expect(diagramNesting(groups(10))).toBe(10)
    expect(planDiagrams([groups(11)])[0]).toMatchObject({ render: 'never' })
    expect(planDiagrams(['architecture-beta\ngroup a(cloud)[A] in b\ngroup b(cloud)[B] in a'])[0]).toMatchObject({ render: 'never' })
  })

  it('counts levels, not blocks side by side', () => {
    const side = (head: string, part: string) => diagramNesting([head, ...Array.from({ length: 20 }, () => part)].join('\n'))
    expect(side('block-beta', 'block:g["a block"]\n x\nend')).toBe(1)
    expect(side('flowchart LR', 'subgraph s\n a\nend')).toBe(1)
    expect(side('sequenceDiagram', 'alt x\n A->>B: loop\nelse y\n box->>B: x\nend')).toBe(1)
    expect(side('stateDiagram-v2', 'state s {\n a\n}\nnote right of a\n x\nend note')).toBe(1)
    expect(side('erDiagram', 'A {\n string x\n}')).toBe(1)
    expect(side('flowchart LR', 'box --> block')).toBe(0)
  })

  it('reads the nesting of repetitive text fast, and past its front matter', () => {
    expect(diagramNesting('---\ntitle: x {\n---\nflowchart LR\nsubgraph s\na\nend')).toBe(1)
    expect(diagramNesting('---  \r\ntitle: x {\r\n --- \r\n%% subgraph a\r\nflowchart LR\r\nsubgraph s\r\na\r\nend')).toBe(1)
    const start = performance.now()
    for (const part of ['\n', ' \n', '\r', ' ', '\t', '\u{2028}', '---\n', ' ---', '%%{', '%%{x}', '%%\n', '"', '{ ', ';', '; ', 'group ', 'group a in ', ' in a', 'loop ', 'loop\n', 'end\n', 'block ']) {
      for (const head of ['', '---\n', '---', 'group a', 'sequenceDiagram\n', 'block-beta\n', '%%{']) diagramNesting(head + part.repeat(MARKDOWN_LIMITS.diagramSource / part.length))
    }
    expect(performance.now() - start).toBeLessThan(2_000)
  })

  it('renders a huge body and a huge diagram as text', () => {
    const big = renderMarkdown('word '.repeat(200_000), 'spc_1')
    expect(big.length).toBeGreaterThan(1_000_000)
    const diagram = renderMarkdown('```mermaid\n' + 'graph TD\n' + Array.from({ length: 5000 }, (_, i) => `N${i}-->N${i + 1}`).join('\n') + '\n```', 'spc_1')
    expect(diagram).toContain('data-sm-mermaid')
    expect(diagram).not.toContain('<svg')
  })
})

describe('allowed elements and attributes', () => {
  const parse = (md: string) => new DOMParser().parseFromString(`<body>${renderMarkdown(md, 'spc_1')}</body>`, 'text/html').body
  const image = `![shot](spaceman://attachment/${id})`
  const attached = `<img src="spaceman://attachment/${id}" alt="shot"`

  it.each([
    `${attached} usemap="#m"><map name="m"><area shape="default" href="https://evil.example/"></map>`,
    `${attached} usemap="#user-content-m">\n\n<map id="user-content-m" name="user-content-m"><area shape="rect" coords="0,0,9999,9999" href="//evil.example/"></map>`,
    `<MAP NAME=m><AREA SHAPE=default HREF=https://evil.example/></MAP>\n\n${attached} USEMAP=#m>`,
    `<area shape="default" href="/inbox">`,
    `<a href="https://example.com">${attached} ismap></a>`,
    `<video src="/api/v1/auth/me" poster="/api/v1/spaces" autoplay></video>`,
    `<video controls><source src="https://evil.example/a.mp4"><track src="/api/v1/spaces" default></video>`,
    `<audio src="https://evil.example/a.mp3" preload="auto" autoplay></audio>`,
    `<picture><source src="https://evil.example/a.png" media="all">${attached}></picture>`,
    `<source src="/api/v1/spaces"><track src="/api/v1/spaces">`,
    '<table background="https://evil.example/p.gif"><tbody background="/p"><tr background="/p"><td background="https://evil.example/p.gif">x</td></tr></tbody></table>',
    '<div background="/p" poster="/p" usemap="#m" ismap>x</div>',
  ])('neutralizes %s', (md) => {
    const body = parse(md)
    expect(body.querySelectorAll('map, area, audio, video, source, track')).toHaveLength(0)
    expect(body.querySelectorAll('[usemap], [ismap], [background], [poster]')).toHaveLength(0)
    for (const el of Array.from(body.querySelectorAll('[href]'))) expect(el.tagName).toBe('A')
    for (const el of Array.from(body.querySelectorAll('[src]'))) expect(el.getAttribute('src')).toBe(`/api/v1/spaces/spc_1/attachments/${id}/content`)
  })

  it('keeps the image and the surrounding text', () => {
    const body = parse(`before <map name="m">inside<area href="https://evil.example/"></map> after\n\n${image}\n\n${attached} usemap="#m">`)
    expect(body.textContent).toContain('before inside after')
    expect(body.querySelectorAll('img')).toHaveLength(2)
  })
})

describe('hardening: only the renderer\'s own markup', () => {
  const parse = (md: string) => new DOMParser().parseFromString(`<body>${renderMarkdown(md, 'spc_1')}</body>`, 'text/html').body

  it('keeps only the renderer\'s own classes', () => {
    const body = parse('<div class="mantine-Modal-root sm-copy th-token other">a</div>\n\n<p class="x sm-table\ty language-go">b</p>\n\n<span class="">c</span>')
    expect(Array.from(body.querySelectorAll('[class]')).map((e) => e.getAttribute('class'))).toEqual(['sm-table language-go'])
    expect(body.textContent).toContain('a')
  })

  it('keeps only the renderer\'s own data attributes', () => {
    const body = parse('<div data-sm-mounted="" data-state="x" data-testid="y" DATA-X="z" data-lang="go">a</div>')
    expect(Array.from(body.querySelector('div')!.attributes).map((a) => a.name)).toEqual(['data-lang'])
  })

  it('removes dialogs and labels, keeping their text', () => {
    const body = parse('<dialog open>one</dialog>\n\n<label for="x">two</label>')
    expect(body.querySelector('dialog, label')).toBeNull()
    expect(body.textContent).toContain('one')
    expect(body.textContent).toContain('two')
  })

  it('removes the download attribute', () => {
    const body = parse(`<a href="spaceman://attachment/${id}" download="x.txt">a</a> <map name="m"><area href="/b" download></map>`)
    expect(body.querySelector('a')?.getAttribute('href')).toContain(id)
    expect(body.querySelector('[download]')).toBeNull()
  })

  it('keeps what footnotes, task lists, code, diagrams, tables and heading links need', () => {
    const body = parse('# Title\n\n- [x] done\n\nA[^1] B[^1]\n\n[^1]: s\n\n| a |\n|---|\n| 1 |\n\n```c++\nx\n```\n\n```mermaid\ngraph TD; A\n```')
    for (const sel of [
      'a.sm-anchor', 'input[type="checkbox"]', 'section.footnotes[data-footnotes]', 'h2.sr-only', 'a[data-sm-fn-ref]',
      'a[data-sm-fn-backref]', 'div.sm-table', 'div.sm-codeblock code.language-c\\+\\+[data-lang="c++"]', 'div.sm-mermaid[data-sm-mermaid]',
    ]) {
      expect(body.querySelector(sel), sel).not.toBeNull()
    }
  })
})

describe('hardening: IDs, focus and hidden text', () => {
  const parse = (md: string, idPrefix = 'user-content-v-') =>
    new DOMParser().parseFromString(`<body>${renderMarkdown(md, 'spc_1', { idPrefix })}</body>`, 'text/html').body
  const ids = (body: HTMLElement) => Array.from(body.querySelectorAll('[id]'), (e) => e.id)
  const full = '# Title\n\nA[^1] B[^1]\n\n[^1]: s\n\n| a |\n|---|\n| 1 |\n\n```go\nx\n```\n\n```mermaid\ngraph TD; A\n```'

  it.each([
    '<div id="root">x</div>',
    '<p ID=main-content>x</p>',
    '<span id="user-content-v-title">x</span>',
    '<span id="user-content-v-fn-1">x</span>',
    '<span id="sm-fn-1">x</span>',
    '<a id="sm-fn-ref-1" href="#sm-fn-1">x</a>',
    'A[^1]\n\n[^1]: <b id="sm-fn-label">x</b>',
    '## Head <em id="mantine-x">x</em>',
  ])('drops a hand-written ID: %s', (md) => {
    for (const el of Array.from(parse(md).querySelectorAll('[id]'))) expect(el.textContent, el.outerHTML).not.toMatch(/^x#?$/)
  })

  it('writes its own IDs and the links to them with the view prefix', () => {
    const one = parse(full, 'user-content-a-')
    const two = parse(full, 'user-content-b-')
    expect(ids(one)).toEqual(['user-content-a-title', 'user-content-a-fn-ref:1', 'user-content-a-fn-ref:1:2', 'user-content-a-fn-:label', 'user-content-a-fn-1'])
    expect(ids(two)).toEqual(ids(one).map((i) => i.replace('-a-', '-b-')))
    for (const a of Array.from(one.querySelectorAll('a[href^="#"]'))) expect(ids(one)).toContain(a.getAttribute('href')!.slice(1))
    expect(one.querySelector('a[data-sm-fn-ref]')?.getAttribute('aria-describedby')).toBe('user-content-a-fn-:label')
    expect(one.querySelectorAll('a[data-sm-fn-backref]')).toHaveLength(2)
  })

  it('removes popovers and names', () => {
    const body = parse('<div popover="auto" name="a">x</div>\n\n<input type="checkbox" popovertarget="p" popovertargetaction="show" name="q">\n\n<details name="d"><summary name="s">y</summary></details>\n\n<a href="https://example.com" name="n">z</a>')
    expect(body.querySelectorAll('[popover], [popovertarget], [popovertargetaction], [name]')).toHaveLength(0)
    expect(body.textContent).toContain('x')
  })

  it('keeps tabindex only as 0 on code and table blocks', () => {
    const body = parse('<div tabindex="0">a</div>\n\n<a href="https://example.com" tabindex="1">b</a>\n\n<pre tabindex="5">c</pre>\n\n<div class="sm-table" tabindex="-1">d</div>\n\n<div class="sm-codeblock" tabindex="0">e</div>\n\n<span class="sm-table" tabindex="0">f</span>')
    expect(body.querySelectorAll('[tabindex]')).toHaveLength(0)
    const own = parse(full)
    expect(Array.from(own.querySelectorAll('[tabindex]'), (e) => [e.tagName, e.getAttribute('tabindex')])).toEqual([['DIV', '0'], ['PRE', '0'], ['PRE', '0']])
  })

  it('keeps sr-only off a heading that takes the footnote heading ID', () => {
    const body = parse('<h2 class="sr-only"\n\n## fn-label < any hidden words >\n\nvisible')
    expect(body.querySelectorAll('.sr-only')).toHaveLength(0)
  })

  it('writes the view prefix where raw HTML turns a heading into text', () => {
    const body = parse('<div><textarea>\n\n# Heading')
    expect(body.innerHTML).toContain('user-content-v-heading')
    expect(body.innerHTML).not.toMatch(/sm[0-9a-z]{6,}-/)
  })

  it('gives a heading and a footnote different IDs', () => {
    const body = parse('# fn-1\n\n# fn-label\n\nA[^1]\n\n[^1]: note')
    expect(new Set(ids(body)).size).toBe(ids(body).length)
    const target = (sel: string) => body.querySelector(`[id="${body.querySelector(sel)!.getAttribute('href')!.slice(1)}"]`)
    const [one, label] = Array.from(body.querySelectorAll('h1'))
    expect([one.id, label.id]).toEqual(['user-content-v-fn-1', 'user-content-v-fn-label'])
    expect(target('h1 a.sm-anchor')).toBe(one)
    expect(target('a[data-sm-fn-ref]')?.tagName).toBe('LI')
    expect(target('a[data-sm-fn-backref]')?.textContent).toBe('1')
    const heading = body.querySelector('h2.sr-only')!
    expect(body.querySelector('a[data-sm-fn-ref]')!.getAttribute('aria-describedby')).toBe(heading.id)
  })

  it('gives headings unique IDs where one repeats another\'s numbered ID', () => {
    const body = parse('# fn-1\n\n# fn-1\n\n# fn-1-1\n\n# a-1\n\n# a\n\n# a')
    expect(Array.from(body.querySelectorAll('h1'), (h) => h.id.replace('user-content-v-', ''))).toEqual(['fn-1', 'fn-1-1', 'fn-1-1-1', 'a-1', 'a', 'a-2'])
  })

  it.each([
    ['a note labelled like the footnote heading', 'A[^label]\n\n[^label]: n'],
    ['a note labelled like a reference', 'A[^1] B[^ref-1]\n\n[^1]: n\n\n[^ref-1]: m'],
    ['a note labelled like a second reference', 'A[^1] B[^1] C[^1-2]\n\n[^1]: n\n\n[^1-2]: m'],
  ])('keeps IDs apart for %s', (_, md) => {
    const body = parse(md)
    expect(new Set(ids(body)).size).toBe(ids(body).length)
    const target = (a: Element) => body.querySelector(`[id="${a.getAttribute('href')!.slice(1)}"]`)
    for (const ref of body.querySelectorAll('a[data-sm-fn-ref]')) {
      expect(target(ref)?.tagName).toBe('LI')
      expect(body.querySelector(`[id="${ref.getAttribute('aria-describedby')}"]`)?.tagName).toBe('H2')
    }
    // Every back link leads to a reference of its own note.
    for (const back of body.querySelectorAll('a[data-sm-fn-backref]')) expect(target(target(back)!)).toBe(back.closest('li'))
  })

  it('keeps sr-only on the footnote heading only', () => {
    const body = parse('<h2 class="sr-only">a</h2>\n\n<p class="sr-only">b</p>\n\n<h2 id="user-content-v-fn-label" class="sr-only sm-table">c</h2>\n\nA[^1]\n\n[^1]: <span class="sr-only">d</span>')
    expect(Array.from(body.querySelectorAll('.sr-only'), (e) => [e.tagName, e.id])).toEqual([['H2', 'user-content-v-fn-:label']])
    expect(body.querySelector('h2.sm-table')?.textContent).toBe('c')
  })
})

describe('limits of one body', () => {
  const fill = (unit: string, size = 200_000) => unit.repeat(Math.ceil(size / unit.length))
  const body = (md: string) => new DOMParser().parseFromString(renderMarkdown(md, 'spc_1'), 'text/html').body
  // Generous: without the limits these take far longer, and a loaded CI runner is much slower than a workstation.
  const slow = { timeout: 30_000 }

  it.each([
    ['blocks', fill('<div>')],
    ['blocks on their own lines', fill('<div>\n')],
    ['tables', fill('<table><tr><td>')],
    ['formatting', fill('<b>')],
  ])('shows deeply nested %s as plain text', slow, (_, md) => {
    const out = body(md)
    expect(Array.from(out.children, (c) => c.tagName)).toEqual(['P', 'PRE'])
    expect(out.firstElementChild?.textContent).toBe('Shown as plain text: too complex to format')
    expect(out.querySelector('pre.sm-plain')?.textContent).toBe(md)
  })

  it('renders the raw HTML and nested Markdown of an ordinary body', () => {
    const out = body(`<details><summary>more</summary>\n\n${'> '.repeat(8)}- **a** *b*\n\n</details>\n\n` + '<p align="center"><a href="https://example.com"><b>x</b></a></p>\n\n'.repeat(200))
    expect(out.querySelector('details blockquote li strong')).not.toBeNull()
    expect(out.querySelectorAll('p a b')).toHaveLength(200)
  })

  it('shows footnotes as written when there are too many', slow, () => {
    const notes = (n: number) => Array.from({ length: n }, (_, i) => `a[^${i}]\n\n[^${i}]: note ${i}`).join('\n\n')
    expect(body(notes(MARKDOWN_LIMITS.footnotes / 2)).querySelector('section.footnotes')).not.toBeNull()
    const out = body(`# Title\n\n${notes(MARKDOWN_LIMITS.footnotes)}`)
    expect(out.querySelector('section.footnotes, sup')).toBeNull()
    expect(out.querySelector('h1')).not.toBeNull()
    // Neither the references nor the notes are lost.
    expect(out.textContent).toContain('a[^7]')
    expect(out.textContent).toContain('[^7]: note 7')
  })

  it('does not count footnote markers that are never closed', () => {
    const out = body(`${'[^open\n'.repeat(MARKDOWN_LIMITS.footnotes * 2)}\na[^1]\n\n[^1]: n`)
    expect(out.querySelector('section.footnotes')).not.toBeNull()
  })

  it('links every one of many references to one footnote both ways', slow, () => {
    const out = body(`${'a[^1] '.repeat(300)}\n\n[^1]: n`)
    const back = out.querySelectorAll('a[data-sm-fn-backref]')
    expect(back).toHaveLength(300)
    for (const a of back) expect(out.querySelector(`[id="${a.getAttribute('href')!.slice(1)}"]`)).not.toBeNull()
  })

  it('shows a body with too many table cells as plain text', slow, () => {
    const table = (columns: number, rows: number) => `${'|a'.repeat(columns)}|\n${'|-'.repeat(columns)}|\n${'|x\n'.repeat(rows)}`
    expect(body(table(20, 100)).querySelectorAll('td')).toHaveLength(2_000)
    // One huge table, and many that are each within the limit.
    for (const md of [table(2_000, 2_000), `${table(1_000, 40)}\n`.repeat(20)]) expect(body(md).querySelector('table')).toBeNull()
  })
})
