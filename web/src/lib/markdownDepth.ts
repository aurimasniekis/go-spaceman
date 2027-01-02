/**
 * Whether raw HTML nests too deeply to sanitize and show: HTML parsing and sanitizing slow down steeply with the number
 * of elements left open, so 200 KB of them can block the tab for seconds. It reads the tags as the HTML tokenizer does,
 * without building a tree, so it estimates what the parser does. Where in doubt it leans towards counting more open
 * elements (a closing tag only closes the element opened last), but it is not the parser and unusual markup may be
 * counted as shallower than it is. It decides only whether a body shows as plain text; sanitizing is what makes it safe.
 */

const MAX_OPEN = 100
/**
 * Open formatting elements (b, i, a, …) are opened again by the parser after each block that ends without closing them,
 * which multiplies the elements: this bounds their number summed over all the tags that follow.
 */
const MAX_REOPENED = 100_000

const set = (names: string) => new Set(names.split(' '))
const VOID = set('area base basefont bgsound br col embed frame hr image img input keygen link meta param source track wbr')
// Elements whose end tag is usually left out, because the next one closes them. Inside SVG and MathML they do nest.
const OPTIONAL_END = set('body caption colgroup head html option p tbody td tfoot th thead tr')
// List items are counted: a new one replaces an open one of its own kind only, so items of two kinds nest.
const ITEMS: Record<string, string> = { li: 'li', dd: 'dd', dt: 'dd' }
const LISTS = set('ul ol dl menu')
// The end tags that also close a paragraph left open inside. The parser ignores the others while one is there.
const CLOSES_PARAGRAPH = set('address applet article aside blockquote button center dd details dialog dir div dl dt fieldset figcaption figure footer h1 h2 h3 h4 h5 h6 header hgroup li listing main marquee menu nav object ol pre search section select summary table template ul')
const FORMATTING = set('a b big code em font i nobr s small strike strong tt u')
// The elements whose content is text, not markup.
const TEXT_ONLY = set('iframe noembed noframes plaintext script style textarea title xmp')
// Self-closing shapes of an inline SVG drawing open nothing, as long as nothing in the drawing leads back to HTML.
const SHAPES = set('circle ellipse line path polygon polyline rect stop use')
const LEAVES_SVG = set('annotation-xml b big blockquote body br center code dd desc div dl dt em embed font foreignobject h1 h2 h3 h4 h5 h6 head hr i img li listing menu meta mi mn mo ms mtext nobr ol p pre ruby s small span strike strong sub sup table title tt u ul var')

// A tag name, and one attribute or the end of the tag. HTML's white space is narrower than \s.
const TAG = /<(\/?)([a-zA-Z][^\t\n\f\r />]*)/y
const ATTRIBUTE = /[\t\n\f\r /]*(?:(>)|[^\t\n\f\r />][^\t\n\f\r />=]*(?:[\t\n\f\r ]*=[\t\n\f\r ]*(?:"[^"]*(?:"|$)|'[^']*(?:'|$)|[^\t\n\f\r >]*))?)/y
const COMMENT_END = /--!?>/g

export function nestsTooDeeply(html: string): boolean {
  const open: string[] = []
  let formatting = 0
  let reopened = 0
  /** Open svg and math elements. */
  let foreign = 0
  /** Set once the text-only rules of HTML may not hold (SVG, MathML, select, template, frameset). */
  let unsure = false
  let leftSVG = false
  /** Open elements below the paragraph opened last, while it may still be open. */
  let paragraph = -1
  for (let at = html.indexOf('<'); at >= 0; at = html.indexOf('<', at)) {
    TAG.lastIndex = at
    const tag = TAG.exec(html)
    if (!tag) {
      const next = html[at + 1]
      if (html.startsWith('<!--', at)) {
        // "<!-->" is a whole comment.
        COMMENT_END.lastIndex = at + 2
        if (!COMMENT_END.test(html)) break
        at = COMMENT_END.lastIndex
      } else if (unsure && html.startsWith('<![CDATA[', at)) {
        // Text in SVG and MathML, a comment up to the first ">" elsewhere.
        const end = html.indexOf(']]>', at)
        const text = html.slice(at + 9, end < 0 ? undefined : end)
        if (/[<>]/.test(text)) return true
        at += 9
      } else if (next === '!' || next === '?' || next === '/') {
        const end = html.indexOf('>', at)
        if (end < 0) break
        at = end + 1
      } else at++
      continue
    }
    const closing = tag[1] === '/'
    const name = tag[2].toLowerCase()
    ATTRIBUTE.lastIndex = TAG.lastIndex
    let attr = ATTRIBUTE.exec(html)
    while (attr && !attr[1]) attr = ATTRIBUTE.exec(html)
    // A tag the input ends in is dropped.
    if (!attr) break
    // The last match starts with the "/" of "<x />".
    const selfClosing = attr[0].endsWith('/>')
    at = ATTRIBUTE.lastIndex
    // Not by their own tags: a link in bold is no reason to open anything again.
    if (!FORMATTING.has(name)) reopened += formatting
    if (reopened > MAX_REOPENED) return true
    const drawing = name === 'svg' || name === 'math'
    if (closing) {
      // The end of a list also closes its last item.
      if (LISTS.has(name) && open.at(-2) === name && Object.hasOwn(ITEMS, open.at(-1)!)) open.pop()
      if (name === 'p') paragraph = -1
      // Formatting elements close around a paragraph too.
      if (open.at(-1) === name && (paragraph !== open.length || CLOSES_PARAGRAPH.has(name) || FORMATTING.has(name))) {
        open.pop()
        if (paragraph > open.length) paragraph = -1
        if (FORMATTING.has(name)) formatting--
        if (drawing) foreign--
        // An end tag that does not match here may still have left SVG or MathML.
      } else if (drawing || (foreign && (name === 'p' || name === 'br'))) leftSVG = true
      continue
    }
    if (drawing || name === 'select' || name === 'template' || name === 'frameset') unsure = true
    if (name === 'p') paragraph = open.length
    // <svg/> and <math/> open nothing.
    if (drawing && selfClosing) continue
    if (foreign) {
      if (LEAVES_SVG.has(name)) leftSVG = true
      if (selfClosing && !leftSVG && SHAPES.has(name)) continue
    } else if (VOID.has(name) || OPTIONAL_END.has(name)) continue
    if (TEXT_ONLY.has(name)) {
      const end = new RegExp(`</${name}(?=[\\t\\n\\f\\r />])`, 'gi')
      end.lastIndex = at
      const found = name === 'plaintext' ? null : end.exec(html)
      const text = html.slice(at, found?.index)
      // Where it may be markup after all, and in a script that hides its own end tag, count the body as too deep.
      if ((unsure && text.includes('<')) || (name === 'script' && text.includes('<!--'))) return true
      if (!found) break
      at = found.index
      open.push(name)
      continue
    }
    // In HTML, a link or nobr closes the one it directly follows.
    if (!foreign && (name === 'a' || name === 'nobr') && open.at(-1) === name) continue
    if (Object.hasOwn(ITEMS, name) && Object.hasOwn(ITEMS, open.at(-1) ?? '') && ITEMS[open.at(-1)!] === ITEMS[name]) {
      open[open.length - 1] = name
      continue
    }
    open.push(name)
    if (open.length > MAX_OPEN) return true
    if (FORMATTING.has(name)) formatting++
    if (drawing) foreign++
  }
  return false
}
