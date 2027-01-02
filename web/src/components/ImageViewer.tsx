import { ActionIcon, Alert, Anchor, Box, Button, Center, Group, Loader, Modal, Text, getDefaultZIndex } from '@mantine/core'
import { useMediaQuery } from '@mantine/hooks'
import { IconChevronLeft, IconChevronRight, IconDownload, IconExternalLink, IconZoomIn, IconZoomOut } from '@tabler/icons-react'
import { useCallback, useEffect, useRef, useState } from 'react'
import { useAttachmentsHost } from '@/components/attachmentsHost'
import './ImageViewer.css'

export interface ViewerImage {
  /** The content URL; in the Mini App the preview's, which the viewer does not rely on. */
  src: string
  name: string
  /** The attachment, when known: a page with an AttachmentsHost loads and downloads it through the host. */
  spaceId?: string
  id?: string
}

/** The open viewers' close functions, the topmost last. */
const openViewers: Array<() => void> = []

// A drawer or modal underneath listens for Escape in the capture phase of the window too, and listeners there run in the
// order they were added: this one is added when the module loads, before any of them mounts, so Escape closes only the
// viewer.
window.addEventListener(
  'keydown',
  (ev) => {
    const close = openViewers[openViewers.length - 1]
    if (!close || ev.key !== 'Escape' || ev.isComposing) return
    ev.stopImmediatePropagation()
    ev.preventDefault()
    close()
  },
  true,
)

/** Escape closes this viewer while it is the topmost open one, and nothing underneath it. */
export function useViewerEscape(open: boolean, close: () => void) {
  const latest = useRef(close)
  latest.current = close
  useEffect(() => {
    if (!open) return
    const onEscape = () => latest.current()
    openViewers.push(onEscape)
    return () => {
      openViewers.splice(openViewers.indexOf(onEscape), 1)
    }
  }, [open])
}

/**
 * What had the focus can be gone when the viewer closes (the text rendered again, or its view left): the focus then goes
 * to the nearest element around it that is still there (the text, or the drawer), never to the page behind.
 */
export function useFocusFallback(open: boolean) {
  useEffect(() => {
    if (!open) return
    const opener = document.activeElement
    const around: HTMLElement[] = []
    for (let el = opener?.parentElement; el && el !== document.body; el = el.parentElement) around.push(el)
    return () => {
      // After the dialog's own return of the focus (10 ms), which cannot reach an element that is gone.
      window.setTimeout(() => {
        if (!opener || opener.isConnected) return
        // Something else took the focus meanwhile (a field of the view that replaced this one): leave it there.
        const focused = document.activeElement
        if (focused && focused !== document.body && !focused.closest('.sm-viewer')) return
        const el = around.find((e) => e.isConnected)
        if (!el) return
        if (!el.hasAttribute('tabindex')) el.setAttribute('tabindex', '-1')
        el.focus({ preventScroll: true })
      }, 20)
    }
  }, [open])
}

/**
 * Shows one image of a list as large as the window allows (never larger than it is), or at its actual size with
 * scrolling. It stacks above the drawer or modal it was opened from, and focus returns to what opened it (or near it, when
 * that is gone). Keep it mounted while closed (index null): that is what returns the focus.
 */
export function ImageViewer({ images, index, onIndex, onClose }: { images: ViewerImage[]; index: number | null; onIndex: (i: number) => void; onClose: () => void }) {
  const narrow = useMediaQuery('(max-width: 48em)')
  const host = useAttachmentsHost()
  const image = index === null ? undefined : images[index]
  const open = !!image
  const many = images.length > 1
  const [zoomed, setZoomed] = useState(false)
  // Only an image the window shrinks has another size to switch to.
  const [scaled, setScaled] = useState(false)
  const reset = () => {
    setZoomed(false)
    setScaled(false)
  }
  const step = (d: number) => {
    if (index === null) return
    reset()
    // The image area is replaced with its image: a focus in it moves to the dialog rather than to the page.
    const area = document.activeElement?.closest('.sm-viewer-stage')
    area?.closest<HTMLElement>('.sm-viewer')?.focus()
    onIndex((index + d + images.length) % images.length)
  }
  const close = () => {
    reset()
    onClose()
  }
  const latest = useRef({ step })
  latest.current = { step }
  useFocusFallback(open)
  useViewerEscape(open, close)

  useEffect(() => {
    if (!open || !many) return
    const onKey = (ev: KeyboardEvent) => {
      if (ev.altKey || ev.ctrlKey || ev.metaKey || ev.shiftKey || (ev.key !== 'ArrowLeft' && ev.key !== 'ArrowRight')) return
      // At actual size the arrows scroll the focused image area instead.
      if ((ev.target as Element | null)?.closest?.('[data-zoomed]')) return
      ev.preventDefault()
      latest.current.step(ev.key === 'ArrowLeft' ? -1 : 1)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [open, many])

  const hosted = !!(host && image?.id && image.spaceId)
  return (
    <Modal
      opened={open}
      onClose={close}
      // A long name (a Markdown image's alt text) must not push the image out.
      title={<Text component="span" inherit lineClamp={3}>{image?.name}</Text>}
      size="100%"
      fullScreen={narrow}
      centered
      closeOnEscape={false}
      zIndex={getDefaultZIndex('popover')}
      classNames={{ content: 'sm-viewer', header: 'sm-viewer-header', title: 'sm-viewer-title', body: 'sm-viewer-body' }}
    >
      {image && (
        <>
          <Picture
            key={`${index} ${image.id ?? image.src}`}
            image={image}
            zoomed={zoomed}
            zoomable={scaled || zoomed}
            onToggle={() => setZoomed((z) => !z)}
            onScaled={setScaled}
            onClose={close}
          />
          <Group justify="space-between" gap="xs">
            <Group gap="xs">
              {many && (
                <>
                  <ActionIcon variant="default" aria-label="Previous image" onClick={() => step(-1)}><IconChevronLeft size={16} /></ActionIcon>
                  <Text size="sm" aria-live="polite">{index! + 1} of {images.length}</Text>
                  <ActionIcon variant="default" aria-label="Next image" onClick={() => step(1)}><IconChevronRight size={16} /></ActionIcon>
                </>
              )}
            </Group>
            <Group gap="xs">
              <Button variant="default" disabled={!scaled && !zoomed} aria-pressed={zoomed} leftSection={zoomed ? <IconZoomOut size={14} /> : <IconZoomIn size={14} />} onClick={() => setZoomed((z) => !z)}>
                Actual size
              </Button>
              {hosted ? (
                <Button variant="default" leftSection={<IconDownload size={14} />} onClick={() => void host!.download(image.spaceId!, image.id!, image.name)}>Download</Button>
              ) : (
                <>
                  {/* A blob: URL does not open from Telegram's web view, so a page with a host has no new tab. */}
                  {!host && (
                    <Anchor size="sm" href={image.src} target="_blank" rel="noopener noreferrer">
                      <Group component="span" gap={4} wrap="nowrap"><IconExternalLink size={14} />Open in new tab</Group>
                    </Anchor>
                  )}
                  <Button component="a" variant="default" href={image.src} download={image.name} leftSection={<IconDownload size={14} />}>Download</Button>
                </>
              )}
            </Group>
          </Group>
        </>
      )}
    </Modal>
  )
}

/** One image: fitted to the window, or at actual size in a scrolling box. */
function Picture({ image, zoomed, zoomable, onToggle, onScaled, onClose }: {
  image: ViewerImage; zoomed: boolean; zoomable: boolean; onToggle: () => void; onScaled: (scaled: boolean) => void; onClose: () => void
}) {
  const host = useAttachmentsHost()
  const hosted = !!(host && image.spaceId && image.id)
  // The host may release a preview's blob once it leaves the view, so the viewer asks for the image itself.
  const [src, setSrc] = useState<string | null>(hosted ? null : image.src)
  const [failed, setFailed] = useState(false)
  const stage = useRef<HTMLDivElement>(null)
  const img = useRef<HTMLImageElement>(null)
  // At actual size the arrow keys scroll the image area, so it takes the focus.
  useEffect(() => {
    if (zoomed) stage.current?.focus({ preventScroll: true })
  }, [zoomed])
  const measure = useCallback(() => {
    const el = img.current
    if (el && el.naturalWidth && !zoomed) onScaled(el.naturalWidth > el.clientWidth || el.naturalHeight > el.clientHeight)
  }, [zoomed, onScaled])
  // Whether the window shrinks the image changes with its size and orientation.
  useEffect(() => {
    if (!img.current || typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(measure)
    observer.observe(img.current)
    return () => observer.disconnect()
  }, [measure, src, failed])
  useEffect(() => {
    if (!host || !image.spaceId || !image.id) return
    let live = true
    void host.load(image.spaceId, image.id).then((url) => {
      if (!live) return
      if (url) setSrc(url)
      else setFailed(true)
    })
    return () => {
      live = false
    }
  }, [host, image.spaceId, image.id])

  if (failed) {
    return (
      <Box className="sm-viewer-stage">
        <Alert color="owlRed" variant="light" title="This image couldn't be loaded" m="auto">Close the viewer and try again, or download the file.</Alert>
      </Box>
    )
  }
  if (!src) return <Center className="sm-viewer-stage"><Loader aria-label="Loading image" /></Center>
  return (
    <Box
      ref={stage}
      className="sm-viewer-stage"
      data-zoomed={zoomed || undefined}
      // Focusable at both sizes: removing tabindex from the focused area would drop the focus to the page.
      tabIndex={zoomed ? 0 : -1}
      role={zoomed ? 'group' : undefined}
      aria-label={zoomed ? 'Image at actual size, scrollable' : undefined}
      // The empty space around the image is outside it: a click there closes, as one outside the dialog does.
      onClick={(e) => e.target === e.currentTarget && !zoomed && onClose()}
    >
      <img
        ref={img}
        src={src}
        alt={image.name}
        data-zoomable={zoomable || undefined}
        onClick={zoomable ? onToggle : undefined}
        onError={() => setFailed(true)}
        onLoad={measure}
      />
    </Box>
  )
}
