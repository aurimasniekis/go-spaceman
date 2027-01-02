import { Alert, Box, Button, Center, Group, Loader, Modal, Text, getDefaultZIndex } from '@mantine/core'
import { useMediaQuery } from '@mantine/hooks'
import { IconDownload } from '@tabler/icons-react'
import { type MouseEvent, useEffect, useState } from 'react'
import { useAttachmentsHost } from '@/components/attachmentsHost'
import { formatBytes } from '@/components/composer/upload'
import { useFocusFallback, useViewerEscape } from '@/components/ImageViewer'
import { MarkdownView } from '@/components/MarkdownView'
import { attachmentURL } from '@/lib/markdown'
import { MARKDOWN_FILE_LIMIT } from '@/lib/markdownFile'
import './ImageViewer.css'

export interface ViewerDocument {
  spaceId: string
  id: string
  name: string
  /** Bytes, when known: a larger file than the limit is not fetched at all. */
  size?: number
}

type Loaded = { state: 'loading' } | { state: 'text'; text: string } | { state: 'large' } | { state: 'binary' } | { state: 'failed' }

/** The response's body as UTF-8 text, reading no further than the limit. */
async function readText(res: Response): Promise<Loaded> {
  if (Number(res.headers.get('Content-Length') ?? 0) > MARKDOWN_FILE_LIMIT) {
    await res.body?.cancel()
    return { state: 'large' }
  }
  const reader = res.body?.getReader()
  const decoder = new TextDecoder()
  let text = ''
  let size = 0
  while (reader) {
    const { done, value } = await reader.read()
    if (done) break
    size += value.byteLength
    if (size > MARKDOWN_FILE_LIMIT) {
      await reader.cancel()
      return { state: 'large' }
    }
    text += decoder.decode(value, { stream: true })
  }
  text += decoder.decode()
  // No text file holds a NUL: this is something else under a Markdown name.
  return text.includes('\0') ? { state: 'binary' } : { state: 'text', text }
}

/** Scrolls to the target of an in-document link, inside the viewer: the page's address stays as it is. */
function followAnchor(ev: MouseEvent<HTMLElement>) {
  if (ev.button !== 0 || ev.altKey || ev.ctrlKey || ev.metaKey || ev.shiftKey) return
  // A viewer opened from a link in this document is a portal: React passes its clicks up to here, but they are its own.
  if (!ev.currentTarget.contains(ev.target as Node)) return
  const href = (ev.target as Element).closest('a')?.getAttribute('href')
  if (!href?.startsWith('#')) return
  ev.preventDefault()
  let target = href.slice(1)
  const ids = Array.from(ev.currentTarget.querySelectorAll<HTMLElement>('[id]'))
  let el = ids.find((e) => e.id === target)
  try {
    target = decodeURIComponent(target)
  } catch {
    // Not percent-encoded: compared as written.
  }
  // A link the author wrote ("#setup") names a heading without the view's prefix, and may follow GitHub's doubled
  // hyphens.
  const own = (s: string) => s.toLowerCase().replace(/^user-content-[0-9a-z]+-/, '').replace(/-+/g, '-')
  el ??= ids.find((e) => e.id === target) ?? ids.find((e) => own(e.id) === own(target))
  if (!el) return
  if (!el.hasAttribute('tabindex')) el.setAttribute('tabindex', '-1')
  el.focus({ preventScroll: true })
  el.scrollIntoView?.({ block: 'start' })
}

/**
 * Shows an attached Markdown file rendered (by MarkdownView, as a body is), with its download. It stacks above the drawer
 * or modal it was opened from and below the image viewer of its own images. Keep it mounted while closed (file null): that
 * is what returns the focus.
 */
export function MarkdownViewer({ file, onClose }: { file: ViewerDocument | null; onClose: () => void }) {
  const narrow = useMediaQuery('(max-width: 48em)')
  const host = useAttachmentsHost()
  const open = !!file
  useFocusFallback(open)
  useViewerEscape(open, onClose)
  return (
    <Modal
      opened={open}
      onClose={onClose}
      title={<Text component="span" inherit lineClamp={3}>{file?.name}</Text>}
      size="60rem"
      fullScreen={narrow}
      centered
      closeOnEscape={false}
      zIndex={getDefaultZIndex('popover') - 1}
      classNames={{ content: 'sm-viewer', header: 'sm-viewer-header', title: 'sm-viewer-title', body: 'sm-viewer-body' }}
    >
      {file && (
        <>
          <Document key={`${file.spaceId} ${file.id}`} file={file} />
          <Group justify="flex-end">
            {host ? (
              <Button variant="default" leftSection={<IconDownload size={14} />} onClick={() => void host.download(file.spaceId, file.id, file.name)}>Download</Button>
            ) : (
              <Button component="a" variant="default" href={attachmentURL(file.spaceId, file.id)} download={file.name} leftSection={<IconDownload size={14} />}>Download</Button>
            )}
          </Group>
        </>
      )}
    </Modal>
  )
}

/** The file's text, fetched when the viewer opens. */
function Document({ file }: { file: ViewerDocument }) {
  const host = useAttachmentsHost()
  const large = (file.size ?? 0) > MARKDOWN_FILE_LIMIT
  const [loaded, setLoaded] = useState<Loaded>({ state: large ? 'large' : 'loading' })
  useEffect(() => {
    if (large) return
    const abort = new AbortController()
    const request = host
      ? host.content(file.spaceId, file.id, abort.signal)
      : fetch(attachmentURL(file.spaceId, file.id), { credentials: 'same-origin', signal: abort.signal })
    request
      .then((res) => (res.ok ? readText(res) : ({ state: 'failed' } as const)))
      .catch(() => ({ state: 'failed' }) as const)
      .then((next) => {
        if (!abort.signal.aborted) setLoaded(next)
      })
    return () => abort.abort()
  }, [host, file.spaceId, file.id, large])

  return (
    // Mounted while loading too, so the viewer's opening focus lands here and the arrow and page keys scroll the
    // document once it has arrived. It is never moved later: a focus the person has moved stays where they put it.
    <Box className="sm-viewer-document" tabIndex={0} data-autofocus role="group" aria-label="Document" onClick={followAnchor}>
      {loaded.state === 'text' ? <MarkdownView source={loaded.text} spaceId={file.spaceId} /> : <Center h="100%"><Status state={loaded.state} /></Center>}
    </Box>
  )
}

function Status({ state }: { state: Exclude<Loaded['state'], 'text'> }) {
  if (state === 'loading') return <Loader role="status" aria-label="Loading document" />
  const [title, text] = {
    large: ['This file is too large to show', `Files up to ${formatBytes(MARKDOWN_FILE_LIMIT)} open here. Download it to read it.`],
    binary: ["This file isn't text", 'Download it instead.'],
    failed: ["This file couldn't be loaded", 'Close the viewer and try again, or download the file.'],
  }[state]
  return <Alert color={state === 'failed' ? 'owlRed' : 'gray'} variant="light" title={title} m="auto">{text}</Alert>
}
