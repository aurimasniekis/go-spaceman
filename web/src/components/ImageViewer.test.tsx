import { Drawer, MantineProvider } from '@mantine/core'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { describe, expect, it, vi } from 'vitest'
import type { Attachment } from '@/api/client'
import { AttachmentList } from './AttachmentList'
import { type AttachmentsHost, AttachmentsHostProvider } from './attachmentsHost'
import { MarkdownView } from './MarkdownView'

window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia

const id = (n: string) => `att_${n.repeat(26)}`
const att = (n: string, name: string, inline = true) => ({ id: id(n), name, inline, size: 10, mime: inline ? 'image/png' : 'text/plain' }) as Attachment
const list = [att('a', 'one.png'), att('b', 'notes.txt', false), att('c', 'two.png')]

const wrap = (ui: React.ReactNode, host: AttachmentsHost | null = null) =>
  render(<MantineProvider><AttachmentsHostProvider value={host}>{ui}</AttachmentsHostProvider></MantineProvider>)

const dialog = (name: string) => screen.findByRole('dialog', { name })
const shown = () => document.querySelector<HTMLImageElement>('.sm-viewer-stage > img')
const press = (key: string, target: Element = document.activeElement ?? document.body) => fireEvent.keyDown(target, { key })
const gone = () => waitFor(() => expect(document.querySelector('.sm-viewer')).toBeNull())

describe('image viewer from an attachment list', () => {
  it('opens from the preview button, steps through the images and leaves other files alone', async () => {
    wrap(<AttachmentList spaceId="spc_1" list={list} />)
    expect(screen.queryByRole('button', { name: 'Open notes.txt' })).toBeNull()
    expect(screen.getByRole('link', { name: 'Download notes.txt' })).toHaveAttribute('download', 'notes.txt')
    expect(screen.getByRole('link', { name: 'Download one.png' })).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: 'Open one.png' }))
    await dialog('one.png')
    const url = `/api/v1/spaces/spc_1/attachments/${id('a')}/content`
    expect(shown()).toHaveAttribute('src', url)
    expect(screen.getByRole('link', { name: 'Open in new tab' })).toHaveAttribute('href', url)
    expect(screen.getByRole('link', { name: 'Download' })).toHaveAttribute('download', 'one.png')
    expect(screen.getByText('1 of 2')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: 'Next image' }))
    await dialog('two.png')
    press('ArrowRight')
    await dialog('one.png')
    press('ArrowLeft')
    await dialog('two.png')
    fireEvent.click(screen.getByRole('button', { name: 'Previous image' }))
    await dialog('one.png')
    // The theme names it "Close dialog"; this provider has no theme.
    fireEvent.click(document.querySelector('.sm-viewer .mantine-Modal-close')!)
    await gone()
  })

  it('switches a shrunk image to actual size and back, and closes on a click beside it', async () => {
    wrap(<AttachmentList spaceId="spc_1" list={[list[0]]} />)
    fireEvent.click(screen.getByRole('button', { name: 'Open one.png' }))
    await dialog('one.png')
    expect(screen.queryByRole('button', { name: 'Next image' })).toBeNull()
    const toggle = screen.getByRole('button', { name: 'Actual size' })
    expect(toggle).toBeDisabled()
    Object.defineProperty(shown()!, 'naturalWidth', { value: 3000 })
    fireEvent.load(shown()!)
    fireEvent.click(shown()!)
    expect(toggle).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('group', { name: /actual size/ })).toHaveAttribute('tabindex', '0')
    fireEvent.click(toggle)
    expect(toggle).toHaveAttribute('aria-pressed', 'false')
    fireEvent.click(document.querySelector('.sm-viewer-stage')!)
    await gone()
  })

  it('clamps a long name in the title', async () => {
    const name = 'a very long name '.repeat(400).trim()
    wrap(<AttachmentList spaceId="spc_1" list={[att('a', name)]} />)
    fireEvent.click(screen.getByRole('button', { name: `Open ${name}` }))
    await dialog(name)
    expect(document.querySelector('.sm-viewer-title [data-line-clamp]')).toHaveTextContent(name)
  })

  it('offers actual size again when the window shrinks the image, and takes it back when it fits', async () => {
    const observers: (() => void)[] = []
    vi.stubGlobal('ResizeObserver', class {
      constructor(private cb: () => void) {}
      observe(el: Element) {
        if (el.tagName === 'IMG') observers.push(this.cb)
      }
      unobserve() {}
      disconnect() {}
    })
    try {
      wrap(<AttachmentList spaceId="spc_1" list={[list[0]]} />)
      fireEvent.click(screen.getByRole('button', { name: 'Open one.png' }))
      await dialog('one.png')
      let width = 800
      Object.defineProperty(shown()!, 'naturalWidth', { value: 800 })
      Object.defineProperty(shown()!, 'clientWidth', { get: () => width })
      fireEvent.load(shown()!)
      const toggle = screen.getByRole('button', { name: 'Actual size' })
      expect(toggle).toBeDisabled()
      width = 400
      act(() => observers.at(-1)!())
      expect(toggle).toBeEnabled()
      width = 800
      act(() => observers.at(-1)!())
      expect(toggle).toBeDisabled()
    } finally {
      vi.unstubAllGlobals()
    }
  })

  it('focuses the image area at actual size and keeps the focus in the dialog after it', async () => {
    wrap(<AttachmentList spaceId="spc_1" list={list} />)
    fireEvent.click(screen.getByRole('button', { name: 'Open one.png' }))
    await dialog('one.png')
    Object.defineProperty(shown()!, 'naturalWidth', { value: 3000 })
    fireEvent.load(shown()!)
    fireEvent.click(shown()!)
    const area = screen.getByRole('group', { name: /actual size/ })
    expect(area).toHaveFocus()
    // The arrows scroll there; they do not step.
    press('ArrowRight')
    expect(screen.getByRole('dialog', { name: 'one.png' })).toBeInTheDocument()
    fireEvent.click(shown()!)
    expect(area).toHaveFocus()
    press('ArrowRight')
    await dialog('two.png')
    expect(document.querySelector('.sm-viewer')).toContainElement(document.activeElement as HTMLElement)
    Object.defineProperty(shown()!, 'naturalWidth', { value: 3000 })
    fireEvent.load(shown()!)
    fireEvent.click(shown()!)
    expect(screen.getByRole('group', { name: /actual size/ })).toHaveFocus()
    press('Escape')
    await gone()
  })

  it('says when an image cannot be loaded', async () => {
    wrap(<AttachmentList spaceId="spc_1" list={[list[0]]} />)
    fireEvent.click(screen.getByRole('button', { name: 'Open one.png' }))
    await dialog('one.png')
    fireEvent.error(shown()!)
    expect(screen.getByText("This image couldn't be loaded")).toBeInTheDocument()
  })

  it('closes only the viewer on Escape inside a drawer and returns the focus to the preview', async () => {
    const onClose = vi.fn()
    wrap(<Drawer opened onClose={onClose} title="Task"><AttachmentList spaceId="spc_1" list={list} /></Drawer>)
    const preview = await screen.findByRole('button', { name: 'Open one.png' })
    fireEvent.click(preview)
    await dialog('one.png')
    await waitFor(() => expect(document.querySelector('.sm-viewer')).toContainElement(document.activeElement as HTMLElement))
    press('Escape')
    await gone()
    expect(onClose).not.toHaveBeenCalled()
    await waitFor(() => expect(preview).toHaveFocus())
    // With the viewer closed, Escape is the drawer's again.
    press('Escape')
    expect(onClose).toHaveBeenCalledOnce()
  })
})

describe('image viewer from a Markdown body', () => {
  const body = `![chart](spaceman://attachment/${id('a')})\n\n![](spaceman://attachment/${id('c')})\n\n[![linked](spaceman://attachment/${id('b')})](https://example.com/)`

  it('opens by click and keyboard, steps between the images and leaves a linked image to its link', async () => {
    wrap(<MarkdownView source={body} spaceId="spc_1" />)
    const linked = screen.getByRole('img', { name: 'linked' })
    expect(linked).not.toHaveAttribute('tabindex')
    expect(linked.closest('a')).toHaveAttribute('href', 'https://example.com/')
    fireEvent.click(linked)
    expect(screen.queryByRole('dialog')).toBeNull()

    const chart = screen.getByRole('button', { name: 'Open chart' })
    expect(chart).toHaveAttribute('tabindex', '0')
    fireEvent.click(chart)
    await dialog('chart')
    expect(screen.getByText('1 of 2')).toBeInTheDocument()
    press('ArrowRight')
    await dialog('image')
    press('Escape')
    await gone()
    for (const key of ['Enter', ' ']) {
      press(key, chart)
      await dialog('chart')
      press('Escape')
      await gone()
      await waitFor(() => expect(chart).toHaveFocus())
    }
    // Opening and closing did not render the body again.
    expect(chart.isConnected).toBe(true)
  })
})

describe('image viewer when the text renders again', () => {
  const view = (source: string) => (
    <MantineProvider>
      <Drawer opened onClose={() => {}} title="Task">
        {source && <section><MarkdownView source={source} spaceId="spc_1" /></section>}
      </Drawer>
    </MantineProvider>
  )
  const chart = `![chart](spaceman://attachment/${id('a')})`

  it.each([
    ['without the image', 'No chart any more.', () => document.querySelector('.sm-markdown')!],
    ['with another image', `![other](spaceman://attachment/${id('b')})`, () => document.querySelector('.sm-markdown')!],
    ['not at all', '', () => document.querySelector('.mantine-Drawer-body')!],
  ])('moves the focus to the text or the drawer when it renders %s', async (_, next, target) => {
    const r = render(view(chart))
    fireEvent.click(await screen.findByRole('button', { name: 'Open chart' }))
    await dialog('chart')
    await waitFor(() => expect(document.querySelector('.sm-viewer')).toContainElement(document.activeElement as HTMLElement))
    r.rerender(view(next))
    await gone()
    await waitFor(() => expect(target()).toHaveFocus())
  })

  it('leaves the focus on a field the new view focused itself', async () => {
    const r = render(view(chart))
    fireEvent.click(await screen.findByRole('button', { name: 'Open chart' }))
    await dialog('chart')
    await waitFor(() => expect(document.querySelector('.sm-viewer')).toContainElement(document.activeElement as HTMLElement))
    r.rerender(
      <MantineProvider>
        <Drawer opened onClose={() => {}} title="Task">
          <input aria-label="Reason" ref={(el) => el?.focus()} />
        </Drawer>
      </MantineProvider>,
    )
    await gone()
    await act(() => new Promise((done) => setTimeout(done, 100))) // past the 20 ms the fallback waits
    expect(screen.getByRole('textbox', { name: 'Reason' })).toHaveFocus()
  })
})

describe('image viewer with an attachments host (Mini App)', () => {
  const host = (load: AttachmentsHost['load']): AttachmentsHost => {
    const resolvers = new Map<string, (i: string) => string>()
    return {
      resolver: (s) => resolvers.get(s) ?? resolvers.set(s, (i) => `blob:preview/${i}`).get(s)!,
      load: vi.fn(load),
      refOf: (u) => (u.startsWith('blob:preview/') ? { spaceId: 'spc_1', id: u.slice('blob:preview/'.length) } : undefined),
      content: vi.fn(async () => new Response('')),
      download: vi.fn(async () => {}),
      watch: () => () => {},
    }
  }

  it('shows the image the host loads, downloads through it and offers no new tab', async () => {
    for (const ui of [<AttachmentList spaceId="spc_1" list={[list[0]]} />, <MarkdownView source={`![one.png](spaceman://attachment/${id('a')})`} spaceId="spc_1" />]) {
      const h = host(async () => 'blob:full')
      const view = wrap(ui, h)
      fireEvent.click(screen.getByRole('button', { name: 'Open one.png' }))
      await dialog('one.png')
      await waitFor(() => expect(shown()).toHaveAttribute('src', 'blob:full'))
      expect(h.load).toHaveBeenCalledWith('spc_1', id('a'))
      expect(screen.queryByRole('link', { name: 'Open in new tab' })).toBeNull()
      fireEvent.click(screen.getByRole('button', { name: 'Download' }))
      expect(h.download).toHaveBeenCalledWith('spc_1', id('a'), 'one.png')
      view.unmount()
    }
  })

  it('says when the host cannot load the image', async () => {
    wrap(<AttachmentList spaceId="spc_1" list={[list[0]]} />, host(async () => null))
    fireEvent.click(screen.getByRole('button', { name: 'Open one.png' }))
    expect(await screen.findByText("This image couldn't be loaded")).toBeInTheDocument()
  })
})
