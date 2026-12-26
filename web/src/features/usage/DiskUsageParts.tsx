import { Badge, Group, Text, Tooltip } from '@mantine/core'
import type { DiskCategory, SpaceDiskUsage } from '@/api/client'
import { ago, bytes, datetime } from '@/lib/format'
import { categoryColor, categoryLabel, orderCategories } from './disk'

/** A stacked bar of categories. The text legend and the figures next to it carry the same numbers; the colour only marks a segment. */
export function DiskBar({ categories, label }: { categories: DiskCategory[]; label: string }) {
  const cats = orderCategories(categories).filter((c) => c.bytes > 0)
  const total = cats.reduce((n, c) => n + c.bytes, 0)
  const desc = cats.map((c) => `${categoryLabel(c.name)} ${bytes(c.bytes)}`).join(', ')
  return (
    <div role="img" aria-label={`${label}: ${total > 0 ? desc : 'nothing measured'}`} style={{ display: 'flex', height: 12, borderRadius: 4, overflow: 'hidden', background: 'var(--mantine-color-default-border)', minWidth: 120 }}>
      {cats.map((c) => <span key={c.name} title={`${categoryLabel(c.name)}: ${bytes(c.bytes)}`} style={{ width: `${(c.bytes / total) * 100}%`, minWidth: 2, background: categoryColor(c.name), borderRight: '1px solid var(--mantine-color-body)' }} />)}
    </div>
  )
}

/** The legend of a bar: swatch, name, bytes. A category whose scan was cut short is marked as a lower bound. */
export function DiskLegend({ categories, label }: { categories: DiskCategory[]; label: string }) {
  const cats = orderCategories(categories)
  if (cats.length === 0) return null
  return (
    <ul aria-label={label} style={{ display: 'flex', flexWrap: 'wrap', gap: '2px 16px', listStyle: 'none', margin: '6px 0 0', padding: 0 }}>
      {cats.map((c) => (
        <li key={c.name} style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
          <span aria-hidden style={{ width: 10, height: 10, borderRadius: 2, background: categoryColor(c.name), display: 'inline-block' }} />
          <Text size="xs">{categoryLabel(c.name)} {bytes(c.bytes)}{c.complete ? '' : ' or more'}</Text>
        </li>
      ))}
    </ul>
  )
}

/** "measured 23m ago", the exact time on hover and focus. */
export function Measured({ at }: { at: string }) {
  return (
    <Tooltip label={datetime(at)} events={{ hover: true, focus: true, touch: true }}>
      <time dateTime={at} tabIndex={0} style={{ whiteSpace: 'nowrap', textDecoration: 'underline dotted', textUnderlineOffset: 2 }}>measured {ago(at)}</time>
    </Tooltip>
  )
}

/** The flags of a measurement: off, stale and incomplete. */
export function DiskFlags({ scan, complete }: { scan: SpaceDiskUsage['scan']; complete: boolean }) {
  return (
    <Group gap={4} wrap="wrap">
      {scan.off && <Badge color="gray" variant="light" data-testid="disk-off">off</Badge>}
      {!scan.off && scan.stale && <Badge color="owlYellow" variant="light" data-testid="disk-stale">stale</Badge>}
      {!scan.off && !complete && <Badge color="owlYellow" variant="outline" data-testid="disk-incomplete">incomplete</Badge>}
    </Group>
  )
}

export const OFF_TEXT = 'Disk usage measurement is off on this node.'
export const NONE_TEXT = 'No measurement yet. The node has not reported, or its agent is too old to report disk usage.'
