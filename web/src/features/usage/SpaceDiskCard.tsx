import { Card, Group, Stack, Text, Title } from '@mantine/core'
import { useMemo } from 'react'
import { useNodes, useSpaceDiskHistory, useSpaceDiskUsage } from '@/api/queries'
import { ErrorAlert } from '@/components/ErrorAlert'
import { bytes } from '@/lib/format'
import { dailyTotals } from './disk'
import { DiskBar, DiskFlags, DiskLegend, Measured, NONE_TEXT, OFF_TEXT } from './DiskUsageParts'

const day = (iso: string) => new Date(iso).toLocaleDateString('en-US', { month: 'short', day: 'numeric', timeZone: 'UTC' })

/** The trend of a space's daily total: a line with a summary for assistive technology. Needs two days to draw a line. */
function Trend({ points }: { points: { day: string; bytes: number }[] }) {
  if (points.length < 2) return null
  const W = 360, H = 60, P = 4
  const max = Math.max(...points.map((p) => p.bytes), 1)
  const x = (i: number) => P + (i / (points.length - 1)) * (W - 2 * P)
  const y = (v: number) => H - P - (v / max) * (H - 2 * P)
  const first = points[0]!, last = points[points.length - 1]!
  return (
    <div data-testid="disk-trend">
      <svg role="img" viewBox={`0 0 ${W} ${H}`} width="100%" height={H} preserveAspectRatio="none" aria-label={`Daily total, ${day(first.day)} to ${day(last.day)}: from ${bytes(first.bytes)} to ${bytes(last.bytes)}, peak ${bytes(max)}`}>
        <polyline fill="none" stroke="light-dark(#2a78d6, #3987e5)" strokeWidth={2} vectorEffect="non-scaling-stroke" points={points.map((p, i) => `${x(i)},${y(p.bytes)}`).join(' ')} />
      </svg>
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
        <Trend points={points} />
      </Stack>
      <Text size="xs" c="dimmed" mt="xs">Disk blocks in use, from each node's periodic scan: figures are up to one scan interval old, not live. The trend keeps one total per day for 90 days.</Text>
    </Card>
  )
}
