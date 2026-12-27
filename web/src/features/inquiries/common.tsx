import { Badge, Box, Text } from '@mantine/core'
import type { Inquiry } from '@/api/client'

export type InquiryState = Inquiry['state']
export type Level = Inquiry['effective_level']

export const STATES: Record<InquiryState, { label: string; color: string }> = {
  queued: { label: 'Queued', color: 'gray' },
  running: { label: 'Running', color: 'owlBlue' },
  awaiting_review: { label: 'Waits for a person', color: 'owlYellow' },
  answered: { label: 'Answered', color: 'owlGreen' },
  declined: { label: 'Declined', color: 'gray' },
  failed: { label: 'Failed', color: 'owlRed' },
  expired: { label: 'Expired', color: 'gray' },
  cancelled: { label: 'Cancelled', color: 'gray' },
}

export const LEVELS: Record<Level, string> = {
  project_summary: 'Project summary',
  documentation: 'Documentation',
  technical_read_only: 'Technical (source code)',
}

export const isOpen = (s: InquiryState) => s === 'queued' || s === 'running' || s === 'awaiting_review'

export function InquiryStateBadge({ state }: { state: InquiryState }) {
  return <Badge variant="light" color={STATES[state]?.color}>{STATES[state]?.label ?? state}</Badge>
}

// Characters that show nothing (variation selectors and fillers among them, and the blank Braille pattern) or reorder the
// text around them: a reader must see that they are there. Tabs and line breaks stay as they are.
const HIDDEN = /(?![\t\n\r])[\p{Cc}\p{Cf}\p{Zl}\p{Zp}\p{Default_Ignorable_Code_Point}\u{2800}]/gu

export const visible = (s: string) => s.replace(HIDDEN, (c) => `⟨U+${c.codePointAt(0)!.toString(16).toUpperCase().padStart(4, '0')}⟩`)

/**
 * Text from outside or from a model that read it: shown as it is, never as Markdown, HTML or a link, with invisible and
 * reordering characters named (SM-INQ-022).
 */
export function PlainText({ text, label }: { text: string; label: string }) {
  return (
    <Box role="group" aria-label={label}>
      <Text component="div" size="sm" dir="auto" style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere', unicodeBidi: 'isolate' }}>{visible(text)}</Text>
    </Box>
  )
}
