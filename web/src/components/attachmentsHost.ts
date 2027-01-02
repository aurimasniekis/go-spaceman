import { createContext, useContext } from 'react'
import type { AttachmentResolver } from '@/lib/markdown'

/**
 * How a page other than the web app loads the attachments a Markdown body references (the Telegram Mini App: blob images
 * behind a visibility gate, signed downloads). Absent in the web app, which uses the content URLs and its cookie.
 */
export interface AttachmentsHost {
  /** The resolver the renderer uses for a space (stable per space, so a body renders once). */
  resolver(spaceId: string): AttachmentResolver
  /** Loads an attachment's image into a URL an <img> can show (a blob: URL); null when it cannot be shown. */
  load(spaceId: string, id: string): Promise<string | null>
  /** The attachment a URL the resolver produced stands for. */
  refOf(url: string): { spaceId: string; id: string } | undefined
  /** Requests an attachment's content (for the Markdown viewer, which reads it as text). */
  content(spaceId: string, id: string, signal?: AbortSignal): Promise<Response>
  /** Saves an attachment to the device. */
  download(spaceId: string, id: string, name: string): Promise<void>
  /** Wires a rendered body's images and links; returns the cleanup. */
  watch(root: HTMLElement): () => void
}

const Ctx = createContext<AttachmentsHost | null>(null)
export const AttachmentsHostProvider = Ctx.Provider
export const useAttachmentsHost = () => useContext(Ctx)
