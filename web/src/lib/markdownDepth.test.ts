import { describe, expect, it } from 'vitest'
import { nestsTooDeeply } from './markdownDepth'

const times = (s: string, n = 200) => s.repeat(n)
const opening = (f: (i: number) => string, n: number) => Array.from({ length: n }, (_, i) => f(i)).join('')

describe('nestsTooDeeply', () => {
  it('allows up to 100 open elements', () => {
    expect(nestsTooDeeply(times('<div>', 100))).toBe(false)
    expect(nestsTooDeeply(times('<div>', 101))).toBe(true)
  })

  it.each([
    ['closed elements', times('<div><b>x</b></div>')],
    ['many links in one bold', `<b>${times('<a href="#">x</a>', 2_000)}</b>`],
    ['void elements', times('<br><img src="x"><hr/><input>')],
    ['elements the next one closes', `<ul>${times('<li><p>x')}</ul><table>${times('<tr><td>x')}</table>`],
    ['unclosed anchors and options', times('<a name="x">') + times('<option>')],
    ['tags in comments and attribute values', times('<!-- <div> --><span title="<div>">x</span><!--><!---->')],
    ['tags in text-only elements', `<textarea>${times('<div>')}</textarea><style>${times('<div>')}</style>`],
    ['inline SVG shapes', `<svg><g>${times('<path d="M0"/>')}</g></svg>`],
    ['escaped tags', times('&lt;div&gt;')],
    ['list items the next one closes', `<ul>${times('<li>x')}</ul><ol>${times('<li><a href="#">x</a></li>')}</ol><dl>${times('<dt>a<dd>b')}</dl>`],
    ['lists closed without closing their items', times('<ul><li>x</ul><dl><dt>a</dl>')],
    ['paragraphs left open in blocks', times('<div><p>x</div><section><p><b>y</b></section>')],
    ['paragraphs around and inside inline elements', times('<p><span>x</span></p><span><p>y</p></span><a href="#"><p></a></p>')],
    ['self-closed drawings', times('<svg/><math/>')],
    ['an unfinished tag', times('<div ', 1_000)],
    ['an unfinished comment', `<!--${times('<div>')}`],
  ])('does not count %s', (_, html) => {
    expect(nestsTooDeeply(html)).toBe(false)
  })

  it.each([
    ['unclosed tables', times('<table><tr><td>')],
    ['closing tags that close nothing', times('<div><table></div>')],
    ['closing tags in a comment', times('<div><!--</div>-->')],
    ['closing tags in an attribute value', times('<div><i title="</div>"></i>')],
    ['closing tags in text', times('<div><textarea></div></textarea>')],
    ['a comment opened in text', `<textarea><!--</textarea>${times('<div>')}`],
    ['a quote opened in text', `<title><i a="</title>${times('<div>')}`],
    ['self-closing HTML elements', times('<div/>')],
    ['self-closing shapes outside SVG', `<svg></svg>${times('<path/>')}`],
    ['self-closing shapes after SVG was left', `<svg><div></div>${times('<path/>')}`],
    ['elements that nest in SVG', `<svg>${times('<td>')}`],
    ['markup in a text element of SVG', `<svg><style>${times('<g>')}`],
    ['end tags ignored over an open paragraph', times('<span><p></span></p>')],
    ['list items of two kinds', times('<li><dd>')],
    ['terms and list items', times('<dt><li>')],
    ['tags after a text element the parser may skip in a template', `<div><template><col><textarea></template>${times('<b>')}`],
    ['templates after a text element the parser may skip', `<div><template><col><textarea>${times('<template>')}`],
    ['tags after a text element the parser may skip in a frameset', `<frameset><textarea>${times('<frameset>')}`],
    ['self-closing shapes after an end tag that left SVG', `<div><svg><g></svg>${times('<path/>')}`],
    ['links in SVG', `<svg>${times('<a>')}`],
    ['self-closing shapes after a self-closed drawing', `<svg/>${times('<path/>')}`],
    ['formatting opened again in every block', opening((i) => `<b id="x${i}">`, 60) + times('<p>x', 3_000)],
  ])('counts %s', (_, html) => {
    expect(nestsTooDeeply(html)).toBe(true)
  })
})
