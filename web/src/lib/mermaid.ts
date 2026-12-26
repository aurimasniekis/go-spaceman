/**
 * Mermaid diagrams from untrusted sources. Loaded lazily (only when a diagram is shown): mermaid is large.
 * Same mermaid version as the documentation site (site/package.json), which uses mermaid's defaults; here the
 * security level is pinned to 'strict' (labels are sanitized, no click handlers or links run scripts), the input size
 * and edge count are capped, and the SVG mermaid returns is sanitized once more before it reaches the DOM.
 */
import DOMPurify from 'dompurify'
import mermaid, { type MermaidConfig } from 'mermaid'
import { diagramNesting, diagramStatements, groupNesting, MARKDOWN_LIMITS } from '@/lib/markdown'
import { lightOwl, nightOwl } from '@/theme/nightowl'

export type Scheme = 'light' | 'dark'

/** mermaid's default secure keys (11.17.2), kept when the list is replaced. */
const SECURE_DEFAULTS = ['secure', 'securityLevel', 'startOnLoad', 'maxTextSize', 'suppressErrorRendering', 'maxEdges']

const FONT = "'Inter Variable', Inter, system-ui, -apple-system, 'Segoe UI', sans-serif"

/**
 * What a diagram's markup may not contain, in its labels (mermaid's dompurifyConfig) and in the finished SVG: elements and
 * attributes that fetch a resource. Inline styles and presentation attributes stay (formatted labels use them) as long as
 * they only reference the diagram itself; see cssFetches.
 */
const FORBIDDEN_TAGS = ['img', 'video', 'audio', 'source', 'track', 'input', 'map', 'area', 'picture', 'image', 'feimage']
const FORBIDDEN_ATTRS = ['src', 'srcset', 'sizes', 'background', 'poster', 'usemap']

/**
 * Mermaid settings whose values become SVG paint, which may address a resource: a diagram can't set them (`secure` matches
 * a key by name at any depth).
 */
const C4_ELEMENTS = [
  'person', 'external_person',
  ...['system', 'container', 'component'].flatMap((k) => ['', '_db', '_queue'].flatMap((v) => [`${k}${v}`, `external_${k}${v}`])),
]
const PAINT_KEYS = ['linkColor', ...C4_ELEMENTS.flatMap((e) => [`${e}_bg_color`, `${e}_border_color`])]

// Characters and comments that don't end a name in a value.
const DROPPED = String.raw`(?:[;,]|!important|/\*(?:[^*]|\*(?!/))*\*/)*`
const word = (name: string) => Array.from(name).join(DROPPED)
/**
 * The CSS functions that take the address of a resource (filter() takes one as a string; what else it takes is one of the
 * others), and @import. A function's name stands directly before its bracket: with a space between them CSS sees no
 * function (the same in Chromium, Firefox and WebKit), so "image (logo)" is ordinary text.
 */
const RESOURCE = new RegExp(
  [
    String.raw`(?:^|[^\w-])(?:-[a-z]+-)?(?:${['url', 'src', 'image', 'image-set', 'image-rect', 'cross-fade'].map(word).join('|')})${DROPPED}\(`,
    String.raw`(?:^|[^\w-])${word('filter')}${DROPPED}\(\s*["']`,
    String.raw`${word('@import')}(?![\w-])`,
  ].join('|'),
  'i',
)

const char = (code: number) => (code > 0 && code <= 0x10ffff ? String.fromCodePoint(code) : '�')
/** The named character references that matter to CSS. */
const ENTITIES = new Map(Object.entries({ lpar: '(', commat: '@', bsol: '\\', sol: '/', ast: '*', midast: '*', quot: '"', apos: "'", num: '#', amp: '&', semi: ';', comma: ',' }))

/** CSS escapes as the characters they stand for. */
const decodeCSS = (s: string) => s.replace(/\\(?:([\da-f]{1,6})(?:\r\n|\s)?|([^\n\r\f]))/gi, (_, hex?: string, c?: string) => (hex ? char(parseInt(hex, 16)) : c!))

/** HTML character references and mermaid's entity codes (#40; or #lpar;, also in the form mermaid holds them while it renders). */
const decodeEntities = (s: string) =>
  s
    .replace(/&#(?:x([\da-f]+)|(\d+));?/gi, (_, hex?: string, dec?: string) => char(hex ? parseInt(hex, 16) : parseInt(dec!, 10)))
    .replace(/(?:&|#|ﬂ°°?)(\w+)(?:;|¶ß)/g, (m, code: string) => (/^\d+$/.test(code) ? char(parseInt(code, 10)) : (ENTITIES.get(code.toLowerCase()) ?? m)))

/** A text without its CSS comments (an open one runs to the end); they are found before escapes are decoded, as in CSS. */
const withoutComments = (s: string) => s.replace(/\/\*[\s\S]*?(?:\*\/|$)/g, '')

/**
 * Whether a text names a resource in CSS, as it is written or once its comments are removed and its escapes and entity
 * codes are decoded.
 */
export function namesResource(text: string): boolean {
  for (let i = 0; i < 4; i++) {
    if ([text, withoutComments(text)].some((s) => RESOURCE.test(s) || RESOURCE.test(decodeCSS(s)))) return true
    const decoded = decodeEntities(text)
    if (decoded === text) return false
    text = decoded
  }
  return true // Encoded again and again, which nothing ordinary is.
}

/** Whether a finished style could fetch something: it names a resource outside the diagram, or holds an escape. */
function cssFetches(css: string): boolean {
  return css.includes('\\') || namesResource(css.replace(/url\(\s*(["']?)#[\w.:-]*\1\s*\)/gi, ''))
}

// The CSS functions a style may use: colors, calculations, transforms, gradients and simple effects.
const STYLE_FUNCTIONS = new Set([
  'rgb', 'rgba', 'hsl', 'hsla', 'hwb', 'lab', 'lch', 'oklab', 'oklch', 'color', 'color-mix', 'light-dark', 'var', 'calc', 'min', 'max', 'clamp',
  'translate', 'translatex', 'translatey', 'rotate', 'scale', 'scalex', 'scaley', 'skew', 'skewx', 'skewy', 'matrix',
  'linear-gradient', 'radial-gradient', 'conic-gradient', 'drop-shadow', 'blur', 'brightness', 'contrast', 'grayscale', 'opacity', 'saturate',
  'cubic-bezier', 'steps',
])

/**
 * Whether a value is a plain style: no escapes or comments, and a bracket only after one of the functions above. Such a
 * value stays plain when mermaid cuts it up or joins it with others.
 */
export function plainStyle(css: string): boolean {
  const text = decodeEntities(css)
  if (/\\|\/\*|\*\//.test(text) || namesResource(css)) return false
  // The slice is longer than any of the names.
  return text.split('(').slice(0, -1).every((before) => STYLE_FUNCTIONS.has(/[^\s(),:;]*$/.exec(before.slice(-20))![0].toLowerCase()))
}

// The properties of parsed diagrams and configurations that hold styles (names mermaid gives, not the diagram).
const STYLE_KEY = /^(?=[a-z])\w*(?:[sS]tyles?|[sS]tyleClass(?:es)?|[cC]olou?rs?|[fF]ills?|[sS]troke)$/
const MAX_VALUES = 200_000

/**
 * Refuses values that name a resource, whatever holds them: every string in them is read, and what is stored as a style
 * must be a plain one. Bounded, and safe with values that refer to each other.
 */
function checkValues(roots: [key: string, value: unknown][]) {
  const seen = { style: new Set<unknown>(), other: new Set<unknown>() }
  const queue: { value: unknown; style: boolean; labels?: boolean }[] = roots.map(([key, value]) => ({ value, style: STYLE_KEY.test(key) }))
  for (let at = 0; at < queue.length; at++) {
    if (at > MAX_VALUES) throw new Error('The diagram is too large to check.')
    const { value, style, labels } = queue[at]
    const known = style ? seen.style : seen.other
    if (known.has(value) || !value || (typeof value !== 'string' && typeof value !== 'object')) continue
    known.add(value)
    if (typeof value === 'string') {
      if (style ? !plainStyle(value) : namesResource(value)) throw new Error(NAMED)
    } else if (value instanceof Map || value instanceof Set || Array.isArray(value)) {
      for (const v of value instanceof Map ? [...value.keys(), ...value.values()] : value) queue.push({ value: v, style })
    } else {
      // Keys with a $ lead from what langium parsed into its grammar.
      // The keys of an actor's links are the titles the diagram gave them ("color" is one), not names of styles.
      for (const [k, v] of Object.entries(value)) {
        if (!k.startsWith('$')) queue.push({ value: v, style: style || (!labels && STYLE_KEY.test(k)), labels: k === 'links' })
      }
    }
  }
}

/**
 * What a parsed diagram holds: its fields and what its getters return, called without arguments (some types keep their
 * values in the module and have getters only). A getter that needs an argument may throw; it returns one of the values
 * another getter lists. What is known already is taken as it is, and its getter is not called.
 */
function parsedValues(db: object, known: Map<string, unknown>): [string, unknown][] {
  const names = new Set<string>()
  for (let o = db; o && o !== Object.prototype; o = Object.getPrototypeOf(o) as object) for (const k of Object.getOwnPropertyNames(o)) names.add(k)
  return Array.from(names, (name): [string, unknown] => {
    if (known.has(name)) return [name, known.get(name)]
    const value = (db as Record<string, unknown>)[name]
    if (typeof value !== 'function') return [name, value]
    if (!name.startsWith('get')) return [name, undefined]
    try {
      return [name, value.call(db)]
    } catch (e) {
      if (value.length) return [name, undefined]
      throw e
    }
  })
}

// Attributes whose value is read as CSS.
const CSS_ATTRS = new Set(['style', 'fill', 'stroke', 'filter', 'mask', 'clip-path', 'marker', 'marker-start', 'marker-mid', 'marker-end', 'cursor'])

// Hooks of the default DOMPurify instance, which mermaid and this module share (bodies are sanitized by their own instance).
DOMPurify.addHook('uponSanitizeAttribute', (_node, data) => {
  if (CSS_ATTRS.has(data.attrName) && cssFetches(data.attrValue)) data.keepAttr = false
})
DOMPurify.addHook('uponSanitizeElement', (node, data) => {
  if (data.tagName === 'style' && cssFetches(node.textContent ?? '')) node.textContent = ''
})

/** Mermaid's configuration for a color scheme: the 'base' theme with the app's Night Owl / Light Owl colors. */
export function mermaidConfig(scheme: Scheme): MermaidConfig {
  const p = scheme === 'dark' ? nightOwl : lightOwl
  return {
    startOnLoad: false,
    securityLevel: 'strict',
    suppressErrorRendering: true,
    maxTextSize: MARKDOWN_LIMITS.diagramSource,
    maxEdges: MARKDOWN_LIMITS.diagramEdges,
    // What labels may contain. Mermaid applies it before it measures them; setting it replaces mermaid's default, which
    // forbids <style>.
    dompurifyConfig: { FORBID_TAGS: ['style', ...FORBIDDEN_TAGS], FORBID_ATTR: [...FORBIDDEN_ATTRS] },
    // Keys a diagram's %%{init}%% directive or front matter can't change: mermaid's own, the label sanitizer, the theme (a
    // diagram keeps the app's colors and can't bring its own CSS) and the settings that become paint.
    secure: [...SECURE_DEFAULTS, 'dompurifyConfig', 'theme', 'themeVariables', 'themeCSS', 'darkMode', 'fontFamily', 'altFontFamily', ...PAINT_KEYS],
    fontFamily: FONT,
    theme: 'base',
    darkMode: scheme === 'dark',
    themeVariables: {
      darkMode: scheme === 'dark',
      fontFamily: FONT,
      background: scheme === 'dark' ? p.bgRaised : '#ffffff',
      primaryColor: scheme === 'dark' ? p.border : p.bgRaised,
      primaryTextColor: p.fg,
      primaryBorderColor: p.blue,
      secondaryColor: scheme === 'dark' ? p.bg : p.selection,
      tertiaryColor: scheme === 'dark' ? p.bgRaised : '#ffffff',
      lineColor: p.teal,
      textColor: p.fg,
      noteBkgColor: scheme === 'dark' ? p.bg : '#fff8e1',
      noteTextColor: p.fg,
    },
  }
}

let seq = 0
let queue: Promise<unknown> = Promise.resolve()

/** Defense in depth over mermaid's own strict mode: an SVG (with HTML labels) and nothing that runs code. */
function sanitizeSVG(svg: string): string {
  return DOMPurify.sanitize(svg, {
    USE_PROFILES: { svg: true, svgFilters: true, html: true },
    // What mermaid's own sanitizer adds (its HTML labels and text alignment); tag names are compared lowercased.
    ADD_TAGS: ['foreignobject'],
    ADD_ATTR: ['dominant-baseline'],
    HTML_INTEGRATION_POINTS: { foreignobject: true },
    // Diagrams have no images of their own (images in bodies render only from attachments).
    FORBID_TAGS: ['script', 'iframe', 'object', 'embed', 'form', 'a', 'animate', 'set', ...FORBIDDEN_TAGS],
    FORBID_ATTR: FORBIDDEN_ATTRS,
  })
}

/** A directive as mermaid removes it from a diagram (11.17.2). */
const DIRECTIVE = /%{2}{\s*(?:(\w+)\s*:|(\w+))\s*(?:(\w+)|((?:(?!}%{2}).|\r?\n)*))?\s*(?:}%{2})?/gi

function checkBlocks(count: number) {
  if (count > MARKDOWN_LIMITS.diagramBlocks) throw new Error(`The diagram has more than ${MARKDOWN_LIMITS.diagramBlocks} blocks and spaces.`)
}

/**
 * Refuses the spaces of a block diagram ("space:N", in all) that mermaid adds one by one while it parses, so before it
 * does. The text is read without directives and comment lines, which mermaid removes and which could split a number.
 */
function checkSpaces(source: string) {
  let text = source.replace(/\r\n?/g, '\n')
  for (let before = ''; before !== text; ) {
    before = text
    text = text.replace(DIRECTIVE, '').replace(/^\s*%%(?!{)[^\n]+\n?/gm, '')
  }
  if (/^\s*block/m.test(text)) checkBlocks(Array.from(text.matchAll(/space:(\d+)/g)).reduce((n, m) => n + Number(m[1]), 0))
}

/** The parts of mermaid's parsed gantt chart that decide how many days it walks. */
interface Gantt {
  getDateFormat: () => string
  getIncludes: () => string[]
  getTasks: () => unknown
}

/**
 * With excluded dates mermaid walks every day of a task whose end is not a plain date, and pushes the end on for each
 * excluded one. It does that when the tasks are first asked for, not while it parses, and the days follow from
 * dependencies and the date format, not only from the text: so ask for them here, and stop the walk at the limit. Every
 * walked day looks itself up in the chart's included dates (once or twice), which is where the days are counted.
 * Returns the tasks: mermaid works the dates out again on each ask, from those of the ask before, which can take far
 * longer, so they are asked for only here.
 */
function checkGantt(db: Gantt): unknown {
  // Each day is also written out in the date format.
  if (db.getDateFormat().length > MARKDOWN_LIMITS.diagramGanttDateFormat) {
    throw new Error(`The diagram's date format is longer than ${MARKDOWN_LIMITS.diagramGanttDateFormat} characters.`)
  }
  const included = db.getIncludes()
  let lookups = 0
  included.includes = (date) => {
    if (++lookups > 2 * MARKDOWN_LIMITS.diagramGanttDays) {
      throw new Error(`The diagram has more than ${MARKDOWN_LIMITS.diagramGanttDays} days to step through because of its excluded dates.`)
    }
    return included.indexOf(date) >= 0
  }
  try {
    return db.getTasks()
  } finally {
    Reflect.deleteProperty(included, 'includes')
  }
}

interface Block {
  children?: Block[]
}

/**
 * The parts of mermaid's parsed diagrams that name an image (flowchart shapes, sequence actors) or are slow to nest
 * (blocks, architecture groups).
 */
interface ParsedDiagram {
  getVertices?: () => Map<string, { img?: unknown }>
  getActors?: () => { values: () => Iterable<unknown> }
  getBlocks?: () => Block[]
  getGroups?: () => { id: string; in?: string }[]
  getPacket?: () => unknown[]
}

/** How deep the parsed blocks or groups nest; refuses too many blocks on the way. */
function parsedNesting(db: ParsedDiagram): number {
  let blocks = 0
  const top = db.getBlocks?.() ?? []
  let count = top.length
  checkBlocks(count)
  const inside = (level: Block[]) => level.flatMap((b) => b.children ?? [])
  for (let level = inside(top); level.length; level = inside(level)) {
    blocks++
    checkBlocks((count += level.length))
  }
  const groups = (db.getGroups?.() ?? []).flatMap((g): [string, string][] => (g.in ? [[g.id, g.in]] : []))
  return Math.max(blocks, groupNesting(new Map(groups)))
}

function checkNesting(levels: number) {
  if (levels > MARKDOWN_LIMITS.diagramNesting) throw new Error(`The diagram nests more than ${MARKDOWN_LIMITS.diagramNesting} levels.`)
}

const NAMED = 'Styles that load a resource are not supported in diagrams here.'

/**
 * Refuses the diagram features that would fetch a resource and that dompurifyConfig doesn't govern, what mermaid rewrites
 * after its own sanitizer and what is too large to draw; the view then shows
 * the reason and the source. One rule covers styles wherever a diagram type takes them: the source names no resource in
 * CSS, nor does what mermaid reads from it (its text without comments and directives, its decoded configuration and
 * every value it parsed), and the parsed styles are plain ones.
 */
async function checkFeatures(source: string): Promise<void> {
  checkValues([['source', source]])
  // Also puts the diagram's configuration in effect for the parse below, as render does.
  const { config } = await mermaid.parse(source)
  const diagram = await mermaid.mermaidAPI.getDiagramFromText(source)
  const db = diagram.db as ParsedDiagram
  checkNesting(parsedNesting(db))
  const known = new Map<string, unknown>()
  if (diagram.type === 'gantt') known.set('getTasks', checkGantt(diagram.db as unknown as Gantt))
  if ((db.getPacket?.().length ?? 0) > MARKDOWN_LIMITS.diagramPacketRows) {
    throw new Error(`The diagram has more than ${MARKDOWN_LIMITS.diagramPacketRows} packet rows.`)
  }
  // Event modeling data is cut up and re-wrapped as HTML after mermaid sanitized it: no markup there at all.
  if (diagram.type === 'eventmodeling' && diagram.text.includes('<')) throw new Error('"<" is not supported in event modeling diagrams here.')
  checkValues([['text', diagram.text], ['config', config], ...parsedValues(db, known)])
  if (Array.from(db.getVertices?.().values() ?? []).some((v) => v.img)) throw new Error('Image shapes are not supported in diagrams here.')
  // An icon starting with @ names a symbol of the diagram itself.
  const actors = Array.from(db.getActors?.().values() ?? [])
  const icons = actors.map((a) => (a as { properties?: { icon?: unknown } }).properties?.icon)
  if (icons.some((i) => i && !String(i).trim().startsWith('@'))) throw new Error('Actor icons from an address are not supported in diagrams here.')
}

async function render(source: string, scheme: Scheme): Promise<string> {
  if (source.length > MARKDOWN_LIMITS.diagramSource) throw new Error(`The diagram is longer than ${MARKDOWN_LIMITS.diagramSource} characters.`)
  if (diagramStatements(source) > MARKDOWN_LIMITS.diagramStatements) throw new Error(`The diagram has more than ${MARKDOWN_LIMITS.diagramStatements} statements.`)
  checkNesting(diagramNesting(source))
  checkSpaces(source)
  const id = `sm-mermaid-${++seq}`
  mermaid.initialize(mermaidConfig(scheme))
  await checkFeatures(source)
  try {
    const { svg } = await mermaid.render(id, source)
    return sanitizeSVG(svg)
  } finally {
    // mermaid renders in a temporary element and may leave it behind on errors.
    document.getElementById(id)?.remove()
    document.getElementById(`d${id}`)?.remove()
  }
}

/**
 * Renders one diagram to sanitized SVG markup. Renders run one at a time (mermaid's configuration is global, and the
 * theme is set per render). A render whose signal is aborted before its turn (its view is gone) is skipped and rejects
 * with an AbortError.
 */
export function renderMermaid(source: string, scheme: Scheme, signal?: AbortSignal): Promise<string> {
  const p = queue.then(async () => {
    // Give the page a turn between two renders: queued renders of already loaded kinds would otherwise run as one task.
    await new Promise<void>((resolve) => setTimeout(resolve))
    if (signal?.aborted) throw new DOMException('The diagram is no longer shown.', 'AbortError')
    return render(source, scheme)
  })
  queue = p.catch(() => undefined)
  return p
}
