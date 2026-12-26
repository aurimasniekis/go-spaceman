import { Card, Group, Loader, Stack, Text, Title } from '@mantine/core'
import { useMemo } from 'react'
import { useNodes, useSpaceDiskHistory, useSpaceDiskUsage } from '@/api/queries'
import { ErrorAlert } from '@/components/ErrorAlert'
import { bytes } from '@/lib/format'
import { dailyTotals, trendSegments } from './disk'
import { DiskBar, DiskFlags, DiskLegend, Measured, NONE_TEXT, OFF_TEXT } from './DiskUsageParts'

const DAY_MS = 86_400_000
const day = (iso: string) => new Date(iso).toLocaleDateString('en-US', { month: 'short', day: 'numeric', timeZone: 'UTC' })

/**
 * The trend of a space's daily total: a line on a date axis with a summary for assistive technology. A day without a
 * measurement, or one a node is missing from, is a gap in the line, not a dip. Needs two drawable days.
 */
export function Trend({ points }: { points: { day: string; bytes: number; complete: boolean }[] }) {
  const drawn = points.filter((p) => p.complete)
  if (drawn.length < 2) return null
  const W = 360, H = 60, P = 4
  const t0 = Date.parse(drawn[0]!.day), t1 = Date.parse(drawn[drawn.length - 1]!.day)
  const max = Math.max(...drawn.map((p) => p.bytes), 1)
  const x = (d: string) => P + ((Date.parse(d) - t0) / Math.max(t1 - t0, DAY_MS)) * (W - 2 * P)
  const y = (v: number) => H - P - (v / max) * (H - 2 * P)
  const first = drawn[0]!, last = drawn[drawn.length - 1]!
  const mid = new Date((t0 + t1) / 2).toISOString()
  return (
    <div data-testid="disk-trend">
      <svg role="img" viewBox={`0 0 ${W} ${H}`} width="100%" height={H} preserveAspectRatio="none" aria-label={`Daily total, ${day(first.day)} to ${day(last.day)}: from ${bytes(first.bytes)} to ${bytes(last.bytes)}, peak ${bytes(max)}`}>
        {trendSegments(points).map((seg) => (
          <polyline key={seg[0]!.day} data-testid="disk-trend-segment" fill="none" stroke="light-dark(#2a78d6, #3987e5)" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" vectorEffect="non-scaling-stroke"
            points={(seg.length === 1 ? [seg[0]!, seg[0]!] : seg).map((p) => `${x(p.day)},${y(p.bytes)}`).join(' ')} />
        ))}
      </svg>
      <Group justify="space-between" aria-hidden data-testid="disk-trend-axis"><Text size="xs" c="dimmed">{day(first.day)}</Text><Text size="xs" c="dimmed">{day(mid)}</Text><Text size="xs" c="dimmed">{day(last.day)}</Text></Group>
      <Text size="xs" c="dimmed">Daily total, {day(first.day)} to {day(last.day)}: {bytes(first.bytes)} to {bytes(last.bytes)}</Text>
    </div>
  )
}

/** The Disk card of a space's Usage page: one block per node that reported, with the breakdown, the age and the trend. */
export function SpaceDiskCard({ spaceId }: { spaceId: string }) {
  const disk = useSpaceDiskUsage(spaceId)
  const history = useSpaceDiskHistory(spaceId)
  const nodes = useNodes()
  const names = useMemo(() => Object.fromEntries((nodes.data ?? []).map((n) => [n.id, n.name])), [nodes.data])
  const points = useMemo(() => dailyTotals(history.data ?? []), [history.data])
  const items = disk.data ?? []
  return (
    <Card data-testid="space-disk">
      <Title order={5} mb={4}>Disk</Title>
      <ErrorAlert error={disk.error} />
      {disk.isLoading && <Group gap="xs" role="status"><Loader size="xs" /><Text size="sm" c="dimmed">Loading disk usage…</Text></Group>}
      {disk.data && items.length === 0 && <Text size="sm" c="dimmed" data-testid="disk-empty">{NONE_TEXT}</Text>}
      <Stack gap="md">
        {items.map((r) => {
          const name = names[r.node_id] ?? r.node_id
          return (
            <Stack key={r.node_id} gap={4} data-testid="space-disk-node">
              <Group justify="space-between" wrap="wrap">
                <Text fw={600} size="sm">{name}{r.scan.off ? '' : ` · ${bytes(r.total_bytes)}`}</Text>
                <Group gap="xs"><Text size="xs"><Measured at={r.scan.finished_at} /></Text><DiskFlags scan={r.scan} complete={r.complete} /></Group>
              </Group>
              {r.scan.off ? <Text size="sm" c="dimmed">{OFF_TEXT}</Text> : (
                <>
                  <DiskBar categories={r.categories} label={`This space on ${name}`} />
                  <DiskLegend categories={r.categories.filter((c) => c.bytes > 0)} label={`This space on ${name}, categories`} />
                </>
              )}
            </Stack>
          )
        })}
        {history.error ? <div data-testid="disk-history-error"><ErrorAlert error={history.error} /></div> : history.isLoading ? <Text size="xs" c="dimmed" role="status">Loading the trend…</Text> : <Trend points={points} />}
      </Stack>
      <Text size="xs" c="dimmed" mt="xs">Disk blocks in use, from each node's periodic scan: figures are up to one scan interval old, not live. The trend keeps one total per day for 90 days.</Text>
    </Card>
  )
}
