import DOMPurify, { type DOMPurify as Purifier } from 'dompurify'
import { Marked, type MarkedExtension, Renderer, type Tokens } from 'marked'
import markedFootnote from 'marked-footnote'
import { API_PREFIX } from '@/api/session'
import { nestsTooDeeply } from '@/lib/markdownDepth'

/** Markdown bodies reference attachments as spaceman://attachment/<id> (SM-ATT-005). */
export const ATTACHMENT_URI = 'spaceman://attachment/'

const ID = '(att_[0-9a-z]{26})'

/** The content URL of an attachment in a space. */
export function attachmentURL(spaceId: string, id: string): string {
  return `${API_PREFIX}/spaces/${encodeURIComponent(spaceId)}/attachments/${id}/content`
}

/** Rewrites attachment references to content URLs of the space (for display and editing). */
export function resolveAttachments(md: string, spaceId: string): string {
  return md.replace(new RegExp(`spaceman://attachment/${ID}`, 'g'), (_, id: string) => attachmentURL(spaceId, id))
}

/** Rewrites content URLs of the space back to attachment references (what is stored). */
export function referenceAttachments(md: string, spaceId: string): string {
  const prefix = `${API_PREFIX}/spaces/${encodeURIComponent(spaceId)}/attachments/`.replace(/[.*+?^${}()|[\]\\/]/g, '\\$&')
  return md.replace(new RegExp(`(?:https?://[^/\\s)]+)?${prefix}${ID}/content`, 'g'), (_, id: string) => ATTACHMENT_URI + id)
}

/** The attachment IDs a Markdown body references. */
export function referencedAttachments(md: string): string[] {
  return [...new Set([...md.matchAll(new RegExp(`spaceman://attachment/${ID}`, 'g'))].map((m) => m[1]))]
}

/**
 * Turns an attachment ID into the URL an <img> or link loads. The main web app uses the content URL, which the session
 * cookie authorizes; another transport (for example a Telegram Mini App with blob: URLs) passes its own.
 */
export type AttachmentResolver = (id: string) => string

/** The web app's resolver: the attachment's content URL in the space. */
export const spaceAttachments = (spaceId: string): AttachmentResolver => (id) => attachmentURL(spaceId, id)

/** Limits that keep a hostile body from freezing the page (the enhancers in components/markdown read them too). */
export const MARKDOWN_LIMITS = {
  /** Mermaid diagrams rendered per body; later ones show their source. */
  diagrams: 20,
  /** Characters of one diagram's source (mermaid's maxTextSize). */
  diagramSource: 10_000,
  /** Edges of one diagram (mermaid's maxEdges). */
  diagramEdges: 500,
  /**
   * Statements of one diagram (lines, `;` and `&` separated parts): mermaid's layout work grows with the nodes, and
   * 4,000 bare node IDs fit in 10,000 characters (7 seconds in one task). Longer diagrams show their source.
   */
  diagramStatements: 500,
  /**
   * Blocks and spaces of one block diagram (about 5 ms of layout per block and 2 ms per space in Chromium; "space:N" and
   * many blocks on one line stay short).
   */
  diagramBlocks: 200,
  /** Rows of one packet diagram (one short field can span thousands). */
  diagramPacketRows: 512,
  /** Days a gantt chart with excluded dates may make mermaid walk, one by one (about 14 µs each). */
  diagramGanttDays: 36_500,
  /** Characters of a gantt chart's date format: mermaid writes every walked day in it. */
  diagramGanttDateFormat: 64,
  /**
   * Levels of nesting (blocks, groups, subgraphs, loops, composite states): layout work grows with them too. Up to this
   * many, every diagram type draws in under 0.1 seconds more than a flat one in Chromium; ordinary diagrams nest two or
   * three.
   */
  diagramNesting: 10,
  /** Characters of diagram source per body; diagrams past the budget show their source. */
  diagramBudget: 25_000,
  /**
   * Diagrams up to this size render on their own, near the viewport (at most about 1 second of main-thread work in
   * Chromium, whatever the diagram type: mind maps are the slowest); larger ones wait for a "Render diagram" click.
   */
  diagramAuto: { statements: 50, characters: 2_500 },
  /** Highlighted code blocks per body; later ones stay plain. */
  codeBlocks: 50,
  /** Characters of one highlighted code block; longer ones stay plain. */
  codeLength: 20_000,
  /** Columns of leading indentation outside fenced code (marked slows down steeply with list nesting depth). */
  indent: 64,
  /** Leading block markers (>, -, 1.) on one line (the DOM depth they produce slows sanitizing down quadratically). */
  markers: 16,
  /**
   * Emphasis delimiters (*, _, ~) in one paragraph; beyond this they are escaped (shown literally). marked matches them
   * in quadratic time: 8,000 unmatched "*a " took 15 seconds.
   */
  delimiters: 256,
  /**
   * Footnote references and notes in one body; with more, footnotes are shown as written. Rendering them slows down with
   * the square of their number (6,000 took 8 seconds).
   */
  footnotes: 1_000,
  /**
   * Table cells in one body. Every row has as many as its header, so 50 KB of a wide header and short rows is millions
   * of cells and crashes the tab; with more, the body shows as plain text.
   */
  tableCells: 100_000,
} as const

/** The statements of a diagram's source, as counted against the limits (lines and `;` or `&` separated parts). */
export function diagramStatements(source: string): number {
  let n = 0
  for (const part of source.split(/[\n;&]/)) if (part.trim()) n++
  return n
}

// What opens and closes a level, by diagram type.
const BLOCK_LEVELS = /(?:^|\s)(?:block|(end))(?![\w-])/g
const SEQUENCE_LEVELS = /^[^\S\n]*(?:(?:loop|alt|opt|par|par_over|critical|break|rect|box)(?=\s)(?!\s*[-<])|(end)\b)/gm
const OTHER_LEVELS = /(?:^|;)[^\S\n]*(?:subgraph\b|(end\b(?! note)|\}))|\{[^\S\n]*$/gm
const GROUP = /^[^\S\n]*group\s+([\w-]+).*\sin\s+([\w-]+)[^\S\n]*$/gm

/** The longest chain of groups inside groups, counted up to one more than the limit (a chain may also be a circle). */
export function groupNesting(parents: Map<string, string>): number {
  let deepest = 0
  for (const start of parents.keys()) {
    let n = 1
    for (let g = parents.get(start); g !== undefined && n <= MARKDOWN_LIMITS.diagramNesting; g = parents.get(g)) n++
    deepest = Math.max(deepest, n)
  }
  return deepest
}

/**
 * How many levels a diagram nests, read from its text without mermaid's parser. lib/mermaid counts the types that are
 * slow to nest once more in what mermaid parsed.
 */
export function diagramNesting(source: string): number {
  // With one kind of line end, the space before and after a line's text ([^\S\n]) is read once, however much there is.
  const text = source
    .replace(/\r\n?|[\u{2028}\u{2029}]/gu, '\n')
    .replace(/^\s*---[^\S\n]*\n[\s\S]*?\n[^\S\n]*---[^\S\n]*\n/, '')
    .replace(/%%\{[\s\S]*?\}%%/g, '')
    .replace(/^[^\S\n]*%%.*$/gm, '')
    .replace(/"[^"\n]*"/g, '""')
    .trimStart()
  const levels = /^block(?:-beta)?\s/.test(text) ? BLOCK_LEVELS : text.startsWith('sequenceDiagram') ? SEQUENCE_LEVELS : OTHER_LEVELS
  let depth = 0
  let deepest = groupNesting(new Map(Array.from(text.matchAll(GROUP), (m) => [m[1], m[2]])))
  for (const m of text.replace(/^\S+/, '').matchAll(levels)) {
    depth = m[1] ? Math.max(0, depth - 1) : depth + 1
    deepest = Math.max(deepest, depth)
  }
  return deepest
}

export type DiagramPlan =
  | { render: 'auto' | 'click' }
  | { render: 'never'; reason: string }

/**
 * Decides how a body's diagrams render, in order: on their own (small), after a click (large) or not at all (over a
 * hard limit or past the body's budget of diagram source). Rendering runs on the main thread, so this bounds the work a
 * hostile body can cause.
 */
export function planDiagrams(sources: string[]): DiagramPlan[] {
  const L = MARKDOWN_LIMITS
  let budget = L.diagramBudget
  return sources.map((src, i): DiagramPlan => {
    if (i >= L.diagrams) return { render: 'never', reason: `This body has more than ${L.diagrams} diagrams.` }
    if (src.length > L.diagramSource) return { render: 'never', reason: `The diagram is longer than ${L.diagramSource} characters.` }
    const statements = diagramStatements(src)
    if (statements > L.diagramStatements) return { render: 'never', reason: `The diagram has more than ${L.diagramStatements} statements.` }
    if (diagramNesting(src) > L.diagramNesting) return { render: 'never', reason: `The diagram nests more than ${L.diagramNesting} levels.` }
    if (src.length > budget) return { render: 'never', reason: `This body's diagrams are longer than ${L.diagramBudget} characters in all.` }
    budget -= src.length
    return { render: statements <= L.diagramAuto.statements && src.length <= L.diagramAuto.characters ? 'auto' : 'click' }
  })
}

const MARKER = '[ \\t]*(?:>[ \\t]?|(?:[-*+]|\\d{1,9}[.)])[ \\t]+)'
const EXCESS_MARKERS = new RegExp(`^((?:${MARKER}){${MARKDOWN_LIMITS.markers}})(?:${MARKER})+`)

/** Escapes the emphasis delimiters of a paragraph, leaving code spans and existing escapes alone. */
function escapeDelimiters(block: string): string {
  return block.replace(/\\[\s\S]|(`+)[\s\S]*?\1|[*_~]/g, (m) => (m.length === 1 ? `\\${m}` : m))
}

/**
 * Bounds the work a hostile body can cause, outside fenced code: leading indentation and stacked block markers are
 * capped (nesting depth), and a paragraph with too many emphasis delimiters has them escaped. Real bodies are nowhere
 * near the limits; unbounded, 2,000 nested list levels took marked minutes.
 */
export function limitNesting(md: string): string {
  const out: string[] = []
  let block: string[] = []
  const flush = () => {
    if (!block.length) return
    const text = block.join('\n')
    out.push((text.match(/[*_~]/g)?.length ?? 0) > MARKDOWN_LIMITS.delimiters ? escapeDelimiters(text) : text)
    block = []
  }
  let fence = ''
  for (let line of md.split('\n')) {
    const f = line.match(/^\s*(`{3,}|~{3,})/)
    if (fence) {
      if (f && f[1][0] === fence[0] && f[1].length >= fence.length && line.trim() === f[1]) fence = ''
      out.push(line)
      continue
    }
    if (f) {
      flush()
      fence = f[1]
      out.push(line)
      continue
    }
    if (!line.trim()) {
      flush()
      out.push(line)
      continue
    }
    const ws = line.match(/^[ \t]*/)![0]
    let cols = 0
    for (const c of ws) cols = c === '\t' ? cols + 4 - (cols % 4) : cols + 1
    if (cols > MARKDOWN_LIMITS.indent) line = ' '.repeat(MARKDOWN_LIMITS.indent) + line.slice(ws.length)
    block.push(line.replace(EXCESS_MARKERS, '$1'))
  }
  flush()
  return out.join('\n')
}

const ATTACHMENT_SRC = new RegExp(`^${API_PREFIX}/spaces/[^/?#]+/attachments/${ID}/content$`)
const FORBID_TAGS = ['style', 'form', 'iframe', 'frame', 'object', 'embed', 'svg', 'math', 'button', 'textarea', 'select', 'link', 'meta', 'base',
  // Image maps navigate from a click without passing the link rules below, and media elements load what they name
  // without passing the image rule. The renderer produces neither and bodies need neither.
  'map', 'area', 'audio', 'video', 'source', 'track', 'dialog', 'label']
/** Attributes that load or navigate outside the link and image rules, or that style the body. */
const FORBID_ATTR = ['style', 'srcset', 'sizes', 'usemap', 'ismap', 'background', 'poster', 'download',
  // No popovers, and no names to look elements up by.
  'popover', 'popovertarget', 'popovertargetaction', 'name']

// Hardening: a body keeps only the classes and data attributes the renderer below (and marked-footnote) writes. Add any
// new one here, or sanitizing removes it. IDs, tabindex and sr-only are limited to where the renderer writes them.
const OWN_CLASS = /^(?:sm-anchor|sm-codeblock|sm-mermaid|sm-table|sm-plain|sm-plain-note|footnotes|language-[a-z0-9_+#.-]{1,32})$/
const OWN_DATA = new Set(['data-lang', 'data-sm-mermaid', 'data-footnotes', 'data-sm-fn-ref', 'data-sm-fn-backref'])

/**
 * What the renderer and marked-footnote write their IDs with, new on every page load, so a body's own IDs are told apart
 * from theirs. Sanitizing swaps it for the view's prefix and drops every other ID.
 */
const MARK = `sm${Array.from(crypto.getRandomValues(new Uint32Array(2)), (n) => n.toString(36)).join('')}-`

// The footnote heading's class as marked-footnote writes it, so that a body's own "sr-only" is told apart and dropped.
const HIDDEN = `${MARK}sr`

/** State of the one render in progress (rendering is synchronous, so module state is safe). */
const current = { prefix: 'user-content-', slugs: new Map<string, number>(), resolve: ((id: string) => id) as AttachmentResolver, resolved: new Set<string>(), headings: new Set<string>(), cells: 0 }

const escapeHTML = (s: string) => s.replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]!)

/** GitHub-style heading slugs, unique within one body. */
function slug(text: string): string {
  const base = text.toLowerCase().replace(/<[^>]*>/g, '').replace(/[^\p{L}\p{N}\s_-]/gu, '').trim().replace(/\s+/g, '-').slice(0, 80) || 'section'
  let n = current.slugs.get(base) ?? 0
  let id = n ? `${base}-${n}` : base
  // "a-1" may also be another heading's own text: count up until the ID is unused.
  while (current.headings.has(id)) id = `${base}-${++n}`
  current.slugs.set(base, n + 1)
  current.headings.add(id)
  return id
}

/** A fence's language: its first word, restricted to safe characters (it becomes a class and a data attribute). */
function fenceLang(lang?: string): string {
  return (lang ?? '').trim().split(/\s+/)[0].toLowerCase().replace(/[^a-z0-9_+#.-]/g, '').slice(0, 32)
}

// The ":" tells footnote IDs apart from heading IDs; sanitizing removes it.
const FN = `${MARK}:fn-`

/**
 * marked-footnote writes a note's ID as "fn-<label>", a reference's as "fn-ref-<label>[-2]" and its heading's as
 * "fn-label", so labels such as "label", "ref-1" or "1-2" repeat another's ID. References and the heading get forms with
 * a ":", which the percent-encoded label of a note never has.
 */
function separateFootnoteIDs(extension: ReturnType<typeof markedFootnote>): ReturnType<typeof markedFootnote> {
  for (const e of extension.extensions ?? []) {
    if (!('renderer' in e) || !e.renderer) continue
    const render = e.renderer
    e.renderer = function (token) {
      const html = render.call(this, token)
      if (typeof html !== 'string') return html
      if (e.name === 'footnoteRef') {
        const label = encodeURIComponent(token.label)
        const nth = token.index > 0 ? [`-${token.index + 1}`, `:${token.index + 1}`] : ['', '']
        return html
          .replace(`id="${FN}ref-${label}${nth[0]}"`, () => `id="${FN}ref:${label}${nth[1]}"`)
          .replace(`aria-describedby="${FN}label"`, `aria-describedby="${FN}:label"`)
      }
      if (e.name !== 'footnotes') return html
      const out = html.replace(`<h2 id="${FN}label"`, `<h2 id="${FN}:label"`)
      // The back links are replaced in the order they were written: two of them can read the same before. The parts are
      // joined at the end, so the work does not grow with the links times the length.
      const parts: string[] = []
      let from = 0
      for (const item of token.items as { label: string; refs: unknown[] }[]) {
        const label = encodeURIComponent(item.label)
        item.refs.forEach((_, i) => {
          const before = `href="#${FN}ref-${label}${i ? `-${i + 1}` : ''}" data-${FN}backref`
          const after = `href="#${FN}ref:${label}${i ? `:${i + 1}` : ''}" data-${FN}backref`
          const at = out.indexOf(before, from)
          if (at < 0) return
          parts.push(out.slice(from, at), after)
          from = at + before.length
        })
      }
      return parts.join('') + out.slice(from)
    }
  }
  return extension
}

// A footnote marker, or the rest of a line that does not close one: taking that too reads each character once.
const FOOTNOTE = /\[\^[^\]\n]*\]?/g

const rendering: MarkedExtension = {
  tokenizer: {
    // Runs before marked builds the cells. False hands the table on to marked's own tokenizer.
    table(src: string) {
      const m = this.rules.block.table.exec(src)
      if (m) {
        const columns = m[2].replace(/^[\s|]+|[\s|]+$/g, '').split('|').length
        const rows = 1 + (m[3]?.trimEnd().split('\n').length ?? 0)
        current.cells += columns * rows
        if (current.cells > MARKDOWN_LIMITS.tableCells) throw new Error('too many table cells')
      }
      return false
    },
  },
  renderer: {
    code({ text, lang }: Tokens.Code) {
      const l = fenceLang(lang)
      if (l === 'mermaid') {
        // Rendered by components/markdown/MermaidDiagram once mounted; until then (and without it) the source shows.
        return `<div class="sm-mermaid" data-sm-mermaid=""><pre tabindex="0"><code>${escapeHTML(text)}</code></pre></div>\n`
      }
      const cls = l ? ` class="language-${l}" data-lang="${l}"` : ''
      return `<div class="sm-codeblock"><pre tabindex="0"><code${cls}>${escapeHTML(text)}</code></pre></div>\n`
    },
    heading({ tokens, depth, text }: Tokens.Heading) {
      const id = MARK + slug(text)
      const inner = this.parser.parseInline(tokens)
      return `<h${depth} id="${id}">${inner}<a class="sm-anchor" href="#${id}" aria-label="Link to this section">#</a></h${depth}>\n`
    },
    table(token: Tokens.Table) {
      // Wide tables scroll inside their block (no page overflow at 390 px); the block is focusable for keyboard scrolling.
      return `<div class="sm-table" tabindex="0">${Renderer.prototype.table.call(this, token)}</div>\n`
    },
  },
  hooks: {
    // marked-footnote names its data attributes after its ID prefix.
    postprocess: (html: string) => html.replaceAll(`data-${MARK}:`, 'data-sm-'),
  },
}

const marked = new Marked({ gfm: true, breaks: true, async: false })
marked.use(separateFootnoteIDs(markedFootnote({ prefixId: FN, description: 'Footnotes', headingClass: HIDDEN })), rendering)

// For bodies over the footnote limit. A note's line is not a link definition either, which would hide it.
const withoutFootnotes = new Marked({ gfm: true, breaks: true, async: false })
withoutFootnotes.use(rendering, {
  tokenizer: {
    def(src: string) {
      return /^ {0,3}\[\^/.test(src) ? undefined : false
    },
  },
})

let purifier: Purifier | undefined

/**
 * A DOMPurify instance of its own: its hooks must not touch other users of DOMPurify (Mermaid sanitizes its labels and
 * SVG with the shared instance, and would get target="_blank" or rewritten images otherwise).
 */
function purify(): Purifier {
  if (purifier) return purifier
  const p = DOMPurify(window)
  p.addHook('beforeSanitizeAttributes', (node) => {
    // Attachment references become the resolver's URL (DOMPurify would drop the unknown spaceman: scheme).
    for (const attr of ['src', 'href']) {
      const v = node.getAttribute?.(attr)
      const m = v?.match(new RegExp(`^spaceman://attachment/${ID}$`))
      if (m) {
        const url = current.resolve(m[1])
        current.resolved.add(url)
        node.setAttribute(attr, url)
      }
    }
  })
  p.addHook('uponSanitizeAttribute', (node, data) => {
    const { attrName: name, attrValue: value } = data
    // The renderer's IDs and the links to them get the view's prefix, so two bodies on one page don't share IDs.
    const hash = name === 'href' ? '#' : ''
    if ((name === 'id' || name === 'href' || name === 'aria-describedby') && value.startsWith(hash + MARK)) {
      let id = value.slice(hash.length + MARK.length)
      if (id.startsWith(':')) {
        // A footnote ID. Where a heading has the same one ("fn-1"), the footnote's gets a suffix no heading can have.
        id = id.slice(1)
        if (current.headings.has(id)) id += ':note'
      }
      data.attrValue = hash + current.prefix + id
    } else if (name === 'id') data.keepAttr = false
    // Only the blocks that scroll (code, diagram source, wide tables) are focusable.
    if (name === 'tabindex' && !(value === '0' && (node.tagName === 'PRE' || (node.tagName === 'DIV' && node.classList.contains('sm-table'))))) data.keepAttr = false
    if (data.attrName === 'class') {
      data.attrValue = data.attrValue.split(/\s+/).map((c) => (c === HIDDEN ? 'sr-only' : OWN_CLASS.test(c) ? c : '')).filter(Boolean).join(' ')
      if (!data.attrValue) data.keepAttr = false
    }
    if (data.attrName.startsWith('data-') && !OWN_DATA.has(data.attrName)) data.keepAttr = false
    // A resolver may return blob: URLs (another transport's attachments), which DOMPurify's URI allow-list drops. Keep
    // exactly the URLs the resolver produced for this body; a blob: URL written in the body is still removed.
    if ((data.attrName === 'src' || data.attrName === 'href') && /^blob:/i.test(data.attrValue) && current.resolved.has(data.attrValue)) data.forceKeepAttr = true
  })
  p.addHook('afterSanitizeAttributes', (node) => {
    if (node.tagName === 'A') {
      const href = node.getAttribute('href') ?? ''
      // In-page links (heading anchors, footnotes) stay in the tab; everything else opens a new one without a referrer.
      if (!href.startsWith('#')) {
        node.setAttribute('target', '_blank')
        node.setAttribute('rel', 'noopener noreferrer nofollow')
      }
    }
    // Only attachment images render; anything else (tracking pixels, remote content, data: URLs) becomes a link or text.
    if (node.tagName === 'IMG') {
      const src = node.getAttribute('src') ?? ''
      if (!current.resolved.has(src) && !ATTACHMENT_SRC.test(src)) {
        const alt = node.getAttribute('alt') || src
        if (/^https?:\/\//i.test(src)) {
          const a = node.ownerDocument.createElement('a')
          a.setAttribute('href', src)
          a.setAttribute('target', '_blank')
          a.setAttribute('rel', 'noopener noreferrer nofollow')
          a.textContent = alt
          node.replaceWith(a)
        } else node.replaceWith(node.ownerDocument.createTextNode(alt))
      } else {
        node.setAttribute('loading', 'lazy')
        node.setAttribute('decoding', 'async')
      }
    }
    if (node.tagName === 'INPUT') {
      // Task-list checkboxes are read-only and get their item's text as their name (axe label); no other inputs.
      if (node.getAttribute('type') !== 'checkbox') node.remove()
      else {
        node.setAttribute('disabled', '')
        node.setAttribute('aria-label', (node.parentElement?.textContent ?? '').trim().slice(0, 200) || 'Task item')
      }
    }
  })
  purifier = p
  return p
}

export interface RenderOptions {
  /** How attachment references load (default: the space's content URLs). */
  resolveAttachment?: AttachmentResolver
  /** Prefix of heading and footnote IDs; unique per view on a page (default "user-content-"). */
  idPrefix?: string
}

/**
 * Renders untrusted Markdown to sanitized HTML (SM-ATT-003, SM-UI-005): GFM (tables, task lists, strikethrough,
 * autolinks, footnotes, heading anchors), attachment references resolved, code blocks marked for highlighting and
 * Mermaid fences marked for diagrams (components/markdown does both, lazily). No scripts, styles, event handlers,
 * frames, forms, dialogs, labels, image maps, media elements, downloads, popovers, javascript: URLs or remote images;
 * IDs, classes, data attributes and tabindex are limited to the renderer's own.
 */
export function renderMarkdown(md: string, spaceId: string, opts: RenderOptions = {}): string {
  current.prefix = (opts.idPrefix ?? 'user-content-').replace(/[^A-Za-z0-9_-]/g, '')
  current.slugs = new Map()
  current.resolve = opts.resolveAttachment ?? spaceAttachments(spaceId)
  current.resolved = new Set()
  current.headings = new Set()
  current.cells = 0
  // A pathological body (nesting deep enough to exhaust the parser's stack or to slow down sanitizing, or a huge
  // table) shows as plain text.
  const plainText = () => `<p class="sm-plain-note">Shown as plain text: too complex to format</p><pre class="sm-plain" tabindex="0">${escapeHTML(md)}</pre>`
  let html: string
  try {
    const footnotes = md.match(FOOTNOTE)?.filter((m) => m.length > 3 && m.endsWith(']')).length ?? 0
    const parser = footnotes > MARKDOWN_LIMITS.footnotes ? withoutFootnotes : marked
    html = parser.parse(limitNesting(md)) as string
    if (nestsTooDeeply(html)) html = plainText()
  } catch {
    html = plainText()
  }
  // Raw HTML can turn the renderer's markup into text or an attribute value: no mark stays in the output.
  return purify().sanitize(html, { FORBID_TAGS, FORBID_ATTR }).replaceAll(MARK, current.prefix)
}
