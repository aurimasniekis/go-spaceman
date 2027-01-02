import { Anchor, Card, Group, Image, SimpleGrid, Stack, Text, UnstyledButton } from '@mantine/core'
import { IconDownload, IconFileText, IconPaperclip } from '@tabler/icons-react'
import { type ReactNode, useEffect, useRef, useState } from 'react'
import type { Attachment } from '@/api/client'
import { useAttachmentsHost } from '@/components/attachmentsHost'
import { formatBytes } from '@/components/composer/upload'
import { ImageViewer } from '@/components/ImageViewer'
import { MarkdownViewer } from '@/components/MarkdownViewer'
import { attachmentURL } from '@/lib/markdown'
import { isMarkdownFile } from '@/lib/markdownFile'

export type ListedFile = Pick<Attachment, 'id' | 'name' | 'size' | 'mime' | 'inline'>

/**
 * An item's attachments (SM-ATT-001): raster images as previews that open in the image viewer, Markdown files open rendered,
 * other files as downloads. Content is served by the
 * attachment route with the space's attachment permission and a sandboxing CSP (SM-ATT-004).
 */
export function AttachmentList<T extends ListedFile = Attachment>({ spaceId, list, title = 'Attachments', cols = { base: 2, sm: 4 }, note, footer }: {
  spaceId: string; list: T[]; title?: string; cols?: { base: number; sm: number }
  /** Shown under the title, above the files. */
  note?: ReactNode
  /** More about one file, under its size and type. */
  footer?: (file: T) => ReactNode
}) {
  // The Mini App (no cookie) loads previews as blobs behind a visibility gate and downloads through signed links.
  const host = useAttachmentsHost()
  const ref = useRef<HTMLDivElement>(null)
  const empty = list.length === 0
  const [viewing, setViewing] = useState<number | null>(null)
  const [reading, setReading] = useState<string | null>(null)
  useEffect(() => (host && ref.current && !empty ? host.watch(ref.current) : undefined), [host, empty, list])
  if (empty) return null
  const urlOf = (id: string) => (host ? host.resolver(spaceId)(id) : attachmentURL(spaceId, id))
  const images = list.filter((a) => a.inline).map((a) => ({ spaceId, id: a.id, name: a.name, src: urlOf(a.id) }))
  const read = list.find((a) => a.id === reading)
  return (
    <Stack gap={6} ref={ref}>
      <Text size="sm" fw={600}>{title}</Text>
      {note}
      <SimpleGrid cols={cols} spacing="xs">
        {list.map((a) => (
          <Card key={a.id} p="xs">
            {a.inline ? (
              <UnstyledButton
                className="sm-preview"
                aria-label={`Open ${a.name}`}
                aria-haspopup="dialog"
                onClick={(e) => {
                  // Safari does not focus a clicked button, and the viewer returns the focus to what had it.
                  e.currentTarget.focus()
                  setViewing(images.findIndex((i) => i.id === a.id))
                }}
              >
                <Image src={urlOf(a.id)} alt={a.name} h={90} fit="contain" radius="sm" />
              </UnstyledButton>
            ) : isMarkdownFile(a) ? (
              <UnstyledButton
                className="sm-open-document"
                aria-label={`Open ${a.name}`}
                aria-haspopup="dialog"
                onClick={(e) => {
                  e.currentTarget.focus()
                  setReading(a.id)
                }}
              >
                <IconFileText size={24} aria-hidden />
                <Text size="xs" span>Open</Text>
              </UnstyledButton>
            ) : <IconPaperclip size={24} aria-hidden />}
            <Group justify="space-between" wrap="nowrap" mt={4}>
              <Text size="xs" truncate title={a.name}>{a.name}</Text>
              <Anchor href={urlOf(a.id)} download={a.name} aria-label={`Download ${a.name}`}><IconDownload size={14} /></Anchor>
            </Group>
            <Text size="xs" c="dimmed">{formatBytes(a.size)} · {a.mime}</Text>
            {footer?.(a)}
          </Card>
        ))}
      </SimpleGrid>
      {images.length > 0 && <ImageViewer images={images} index={viewing} onIndex={setViewing} onClose={() => setViewing(null)} />}
      {list.some(isMarkdownFile) && <MarkdownViewer file={read ? { spaceId, id: read.id, name: read.name, size: read.size } : null} onClose={() => setReading(null)} />}
    </Stack>
  )
}
