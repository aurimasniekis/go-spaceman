/**
 * Mermaid diagrams from untrusted sources. Loaded lazily (only when a diagram is shown): mermaid is large.
 * Same mermaid version as the documentation site (site/package.json), which uses mermaid's defaults; here the
 * security level is pinned to 'strict' (labels are sanitized, no click handlers or links run scripts), the input size
 * and edge count are capped, and the SVG mermaid returns is sanitized once more before it reaches the DOM.
 */
import DOMPurify from 'dompurify'
import mermaid, { type MermaidConfig } from 'mermaid'
import { diagramStatements, MARKDOWN_LIMITS } from '@/lib/markdown'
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

// Statements whose arguments mermaid applies as CSS, which dompurifyConfig never sees: to the end of the line, and for
// C4's (their arguments can span lines) to the end of the diagram.
const STYLE_STATEMENT = /(?:^|[\n\r;{}])\s*(?:style|classDef|linkStyle|todayMarker)\s[^\n\r]*/gi
const C4_STYLE = /Update\w*Style[\s\S]*/i

/**
 * Whether CSS could fetch something: any url() other than a reference to an element of the same document, the other
 * functions and at-rules that take an address, or an escape that could spell one of them.
 */
function cssFetches(css: string): boolean {
  return /url\s*\(|image-set\s*\(|image\s*\(|src\s*\(|@import|\\/i.test(css.replace(/url\(\s*(["']?)#[\w.:-]*\1\s*\)/gi, ''))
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

/** The parts of mermaid's parsed diagrams that name an image (flowchart shapes, sequence actors). */
interface ImageSources {
  getVertices?: () => Map<string, { img?: unknown }>
  getActors?: () => { values: () => Iterable<unknown> }
}

/**
 * Refuses the diagram features that would fetch a resource and that dompurifyConfig doesn't govern; the view then shows
 * the reason and the source. It looks at what mermaid parsed (after it dropped comments and directives).
 */
async function checkFeatures(source: string): Promise<void> {
  const diagram = await mermaid.mermaidAPI.getDiagramFromText(source)
  const db = diagram.db as ImageSources
  if (Array.from(db.getVertices?.().values() ?? []).some((v) => v.img)) throw new Error('Image shapes are not supported in diagrams here.')
  // An icon starting with @ names a symbol of the diagram itself.
  const actors = Array.from(db.getActors?.().values() ?? [])
  const icons = actors.map((a) => (a as { properties?: { icon?: unknown } }).properties?.icon)
  if (icons.some((i) => i && !String(i).trim().startsWith('@'))) throw new Error('Actor icons from an address are not supported in diagrams here.')
  const styles = [...(diagram.text.match(STYLE_STATEMENT) ?? []), ...(diagram.text.match(C4_STYLE) ?? [])]
  if (styles.some(cssFetches)) throw new Error('Styles that load a resource are not supported in diagrams here.')
}

async function render(source: string, scheme: Scheme): Promise<string> {
  if (source.length > MARKDOWN_LIMITS.diagramSource) throw new Error(`The diagram is longer than ${MARKDOWN_LIMITS.diagramSource} characters.`)
  if (diagramStatements(source) > MARKDOWN_LIMITS.diagramStatements) throw new Error(`The diagram has more than ${MARKDOWN_LIMITS.diagramStatements} statements.`)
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
