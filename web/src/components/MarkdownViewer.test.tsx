import { Drawer, MantineProvider } from '@mantine/core'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { Attachment } from '@/api/client'
import { MARKDOWN_FILE_LIMIT } from '@/lib/markdownFile'
import { AttachmentBlobs } from '@/tg/attachments'
import { createAttachmentsHost } from '@/tg/watchAttachments'
import { AttachmentList } from './AttachmentList'
import { type AttachmentsHost, AttachmentsHostProvider } from './attachmentsHost'
import { MarkdownView } from './MarkdownView'

window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia

const id = (n: string) => `att_${n.repeat(26)}`
const att = (n: string, name: string, mime = 'text/plain; charset=utf-8', size = 100) => ({ id: id(n), name, mime, size, inline: false }) as Attachment
const url = (n: string) => `/api/v1/spaces/spc_1/attachments/${id(n)}/content`

const wrap = (ui: React.ReactNode, host: AttachmentsHost | null = null) =>
  render(<MantineProvider><AttachmentsHostProvider value={host}>{ui}</AttachmentsHostProvider></MantineProvider>)

const serve = (body: BodyInit, init?: ResponseInit) => {
  const f = vi.fn(async () => new Response(body, { headers: { 'Content-Type': 'application/octet-stream' }, ...init }))
  vi.stubGlobal('fetch', f)
  return f
}
const dialog = (name: string) => screen.findByRole('dialog', { name })
const press = (key: string) => fireEvent.keyDown(document.activeElement ?? document.body, { key })
const gone = () => waitFor(() => expect(document.querySelector('.sm-viewer')).toBeNull())
const open = (name: string) => fireEvent.click(screen.getByRole('button', { name: `Open ${name}` }))

afterEach(() => vi.unstubAllGlobals())

describe('Markdown viewer from an attachment list', () => {
  it('fetches on opening only, renders the file and keeps the downloads', async () => {
    const f = serve('# Proposal\n\n| a | b |\n|---|---|\n| 1 | žą |\n')
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', 'proposal.md'), att('b', 'NOTES.MARKDOWN', 'text/markdown')]} />)
    expect(screen.getByRole('button', { name: 'Open NOTES.MARKDOWN' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Download proposal.md' })).toHaveAttribute('href', url('a'))
    expect(f).not.toHaveBeenCalled()
    open('proposal.md')
    await dialog('proposal.md')
    expect(await screen.findByRole('heading', { name: /Proposal/ })).toBeInTheDocument()
    expect(screen.getByRole('cell', { name: 'žą' })).toBeInTheDocument()
    expect(f).toHaveBeenCalledWith(url('a'), expect.objectContaining({ credentials: 'same-origin' }))
    expect(screen.getByRole('link', { name: 'Download' })).toHaveAttribute('download', 'proposal.md')
  })

  it('offers no viewer for a file that is not text, or not named as Markdown', () => {
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', 'program.md', 'application/octet-stream'), att('b', 'notes.txt')]} />)
    expect(screen.queryByRole('button', { name: /^Open/ })).toBeNull()
    expect(screen.getByRole('link', { name: 'Download program.md' })).toBeInTheDocument()
  })

  it('keeps hostile content harmless', async () => {
    serve('<script>window.pwned = 1</script>\n<img src=x onerror="window.pwned = 2">\n<iframe src="https://example.com"></iframe>\n\n[go](javascript:alert(1))\n\n![t](https://example.com/pixel.png)\n\n<form><input type="password"></form>\n')
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', 'evil.md', 'text/html; charset=utf-8')]} />)
    open('evil.md')
    await waitFor(() => expect(document.querySelector('.sm-markdown')).not.toBeNull())
    const body = document.querySelector('.sm-markdown')!
    expect(body.querySelector('script, iframe, form, img, input, [onerror]')).toBeNull()
    expect(body.innerHTML).not.toContain('javascript:')
  })

  it.each([
    ['a file listed as larger than the limit', MARKDOWN_FILE_LIMIT + 1, () => serve('x'), 'This file is too large to show', 0],
    ['a response that declares more than the limit', 10, () => serve('x', { headers: { 'Content-Length': String(MARKDOWN_FILE_LIMIT + 1) } }), 'This file is too large to show', 1],
    ['a body longer than the limit', 10, () => serve('x'.repeat(MARKDOWN_FILE_LIMIT + 1)), 'This file is too large to show', 1],
    ['binary content', 10, () => serve(new Uint8Array([0x89, 0x50, 0, 1])), "This file isn't text", 1],
    ['a refusal', 10, () => serve('no', { status: 404 }), "This file couldn't be loaded", 1],
    ['a network failure', 10, () => {
      const f = vi.fn(async () => Promise.reject(new TypeError('offline')))
      vi.stubGlobal('fetch', f)
      return f
    }, "This file couldn't be loaded", 1],
  ])('says so for %s, and keeps the download', async (_, size, stub, title, fetches) => {
    const f = stub()
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', 'big.md', 'text/plain', size)]} />)
    open('big.md')
    expect(await screen.findByText(title)).toBeInTheDocument()
    expect(f).toHaveBeenCalledTimes(fetches)
    expect(screen.getByRole('link', { name: 'Download' })).toHaveAttribute('href', url('a'))
  })

  it('shows that it is loading', async () => {
    vi.stubGlobal('fetch', () => new Promise(() => {}))
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', 'a.md')]} />)
    open('a.md')
    await dialog('a.md')
    expect(screen.getByRole('status', { name: 'Loading document' })).toBeInTheDocument()
  })

  it('closes only itself on Escape inside a drawer and returns the focus', async () => {
    serve('text')
    const onClose = vi.fn()
    wrap(<Drawer opened onClose={onClose} title="Task"><AttachmentList spaceId="spc_1" list={[att('a', 'a.md')]} /></Drawer>)
    const button = await screen.findByRole('button', { name: 'Open a.md' })
    fireEvent.click(button)
    await dialog('a.md')
    await screen.findByText('text')
    await waitFor(() => expect(screen.getByRole('group', { name: 'Document' })).toHaveFocus())
    press('Escape')
    await gone()
    expect(onClose).not.toHaveBeenCalled()
    await waitFor(() => expect(button).toHaveFocus())
    press('Escape')
    expect(onClose).toHaveBeenCalledOnce()
  })

  const slow = () => {
    let arrive!: (body: string) => void
    vi.stubGlobal('fetch', () => new Promise<Response>((done) => (arrive = (body) => done(new Response(body)))))
    return (body: string) => arrive(body)
  }

  it('gives the document the focus for the scroll keys, also when it loads after the viewer has opened', async () => {
    const arrive = slow()
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', 'a.md')]} />)
    open('a.md')
    await dialog('a.md')
    const doc = screen.getByRole('group', { name: 'Document' })
    await waitFor(() => expect(doc).toHaveFocus())
    arrive('# Arrived')
    await screen.findByRole('heading', { name: /Arrived/ })
    expect(doc).toHaveFocus()
  })

  it('leaves the focus where the person has moved it while the document loaded', async () => {
    const arrive = slow()
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', 'a.md')]} />)
    open('a.md')
    await dialog('a.md')
    await waitFor(() => expect(screen.getByRole('group', { name: 'Document' })).toHaveFocus())
    const download = screen.getByRole('link', { name: 'Download' })
    download.focus()
    arrive('# Arrived')
    await screen.findByRole('heading', { name: /Arrived/ })
    expect(download).toHaveFocus()
  })

  it('keeps an in-document link of a nested viewer in that viewer', async () => {
    const text = '[top](#setup) and a note[^1]\n\n## Setup\n\n[^1]: The note.\n'
    vi.stubGlobal('fetch', async (u: string) => new Response(u === url('a') ? `[other.md](spaceman://attachment/${id('b')})\n\n${text}` : text))
    const scroll = vi.fn()
    Element.prototype.scrollIntoView = scroll
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', 'proposal.md')]} />)
    open('proposal.md')
    fireEvent.click(await screen.findByRole('link', { name: 'other.md' }))
    const inner = within(await dialog('other.md'))
    const heading = await inner.findByRole('heading', { name: /Setup/ })
    fireEvent.click(inner.getByRole('link', { name: 'top' }))
    expect(heading).toHaveFocus()
    fireEvent.click(inner.getByRole('link', { name: '1' }))
    expect(inner.getByRole('group', { name: 'Document' })).toContainElement(document.activeElement as HTMLElement)
    expect(scroll).toHaveBeenCalledTimes(2)
    delete (Element.prototype as Partial<Element>).scrollIntoView
  })

  it('scrolls to in-document links without changing the address', async () => {
    serve('[top](#a--b) and a note[^1]\n\n## A & B\n\n[^1]: The note.\n')
    const scroll = vi.fn()
    Element.prototype.scrollIntoView = scroll
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', 'toc.md')]} />)
    open('toc.md')
    const heading = await screen.findByRole('heading', { name: /A & B/ })
    const before = window.location.href
    expect(fireEvent.click(screen.getByRole('link', { name: 'top' }))).toBe(false)
    expect(heading).toHaveFocus()
    expect(fireEvent.click(screen.getByRole('link', { name: '1' }))).toBe(false)
    expect(document.activeElement).toHaveTextContent('The note.')
    expect(scroll).toHaveBeenCalledTimes(2)
    expect(window.location.href).toBe(before)
    delete (Element.prototype as Partial<Element>).scrollIntoView
  })
})

describe('Markdown viewer from a link in a body', () => {
  const body = `[proposal.md](spaceman://attachment/${id('a')}) [the data](spaceman://attachment/${id('b')}) [other.md](https://example.com/other.md)`

  it('opens a link named like a Markdown file and leaves other links alone', async () => {
    const f = serve('# Inside')
    wrap(<MarkdownView source={body} spaceId="spc_1" />)
    for (const name of ['the data', 'other.md']) expect(screen.getByRole('link', { name })).not.toHaveAttribute('aria-haspopup')
    const link = screen.getByRole('link', { name: 'proposal.md' })
    // A modified click stays the browser's.
    expect(fireEvent.click(link, { ctrlKey: true })).toBe(true)
    expect(f).not.toHaveBeenCalled()
    expect(fireEvent.click(link)).toBe(false)
    await dialog('proposal.md')
    expect(await screen.findByRole('heading', { name: /Inside/ })).toBeInTheDocument()
    await waitFor(() => expect(document.querySelector('.sm-viewer')).toContainElement(document.activeElement as HTMLElement))
    press('Escape')
    await gone()
    await waitFor(() => expect(link).toHaveFocus())
  })

  it("loads through the Mini App's host, which does not also download the link", async () => {
    const f = vi.fn(async () => new Response('# Inside'))
    const host = createAttachmentsHost(new AttachmentBlobs(f as unknown as typeof fetch))
    const download = vi.spyOn(host, 'download')
    const plain = vi.fn()
    vi.stubGlobal('fetch', plain)
    // Each attachment needs a placeholder of its own.
    let n = 0
    URL.createObjectURL = vi.fn(() => `blob:placeholder-${n++}`)
    wrap(<MarkdownView source={body} spaceId="spc_1" />, host)
    fireEvent.click(screen.getByRole('link', { name: 'proposal.md' }))
    expect(await screen.findByRole('heading', { name: /Inside/ })).toBeInTheDocument()
    expect(f).toHaveBeenCalledWith(url('a'), expect.objectContaining({ credentials: 'omit' }))
    expect(plain).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: 'Download' }))
    expect(download).toHaveBeenCalledWith('spc_1', id('a'), 'proposal.md')
  })
})
