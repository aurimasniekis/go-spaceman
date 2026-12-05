import { Alert, Badge, Card, CloseButton, Group, Loader, SegmentedControl, Stack, Table, Text, Title, Anchor } from '@mantine/core'
import { useMemo } from 'react'
import type { NodeDiskUsage, SpaceDiskUsage } from '@/api/client'
import { useDiskUsage, useNodes, useSpaces } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { ErrorAlert } from '@/components/ErrorAlert'
import { bytes } from '@/lib/format'
import { csv, sortDisk, type DiskSort } from './disk'
import { DiskBar, DiskFlags, DiskLegend, Measured, NONE_TEXT, OFF_TEXT } from './DiskUsageParts'

/** What the URL holds for the Disk view: the sort and the node and space filters (comma-separated). */
export interface DiskSearch { sort?: DiskSort; node?: string; space?: string }

export function parseDiskSearch(s: Record<string, unknown>): DiskSearch {
  const out: DiskSearch = {}
  if (s.sort === 'space' || s.sort === 'node') out.sort = s.sort
  for (const k of ['node', 'space'] as const) { const l = csv(typeof s[k] === 'string' ? (s[k] as string) : undefined); if (l.length) out[k] = l.join(',') }
  return out
}

const toggle = (list: string[], v: string) => (list.includes(v) ? list.filter((x) => x !== v) : [...list, v])

/**
 * The Disk view of the Usage page (ADR-0121): one row per (space, node) with the categories as a stacked bar, how old the
 * measurement is, and its flags. Below, for a caller with node:read, one card per node. Figures come from each node's
 * periodic scan and are never live; the page says so.
 */
export function DiskUsageView({ search, onSearch }: { search: DiskSearch; onSearch: (next: DiskSearch) => void }) {
  const disk = useDiskUsage()
  const spaces = useSpaces()
  const nodes = useNodes()
  const spaceNames = useMemo(() => Object.fromEntries((spaces.data ?? []).map((s) => [s.id, s.name])), [spaces.data])
  const nodeNames = useMemo(() => Object.fromEntries((nodes.data ?? []).map((x) => [x.id, x.name])), [nodes.data])
  const spaceName = (id: string) => spaceNames[id] ?? id
  const nodeName = (id: string) => nodeNames[id] ?? id
  const sort: DiskSort = search.sort ?? 'total'
  const fSpace = csv(search.space)
  const fNode = csv(search.node)
  const set = (next: DiskSearch) => onSearch({ ...(next.sort && next.sort !== 'total' ? { sort: next.sort } : {}), ...(next.node ? { node: next.node } : {}), ...(next.space ? { space: next.space } : {}) })
  const setList = (k: 'node' | 'space', list: string[]) => set({ ...search, [k]: list.join(',') || undefined })

  const items = disk.data?.items ?? []
  const rows = sortDisk(items.filter((r) => (!fSpace.length || fSpace.includes(r.space_id)) && (!fNode.length || fNode.includes(r.node_id))), sort, spaceName, nodeName)
  const nodeCards = (disk.data?.nodes ?? []).filter((x) => !fNode.length || fNode.includes(x.node_id))
  const active = [...fSpace.map((v) => ({ k: 'space' as const, v, text: spaceName(v) })), ...fNode.map((v) => ({ k: 'node' as const, v, text: nodeName(v) }))]

  return (
    <Stack gap="md" data-testid="disk-usage">
      <Group>
        <SegmentedControl aria-label="Sort by" value={sort} onChange={(v) => set({ ...search, sort: v as DiskSort })} data={[{ value: 'total', label: 'Total' }, { value: 'space', label: 'Space' }, { value: 'node', label: 'Node' }]} />
      </Group>
      {active.length > 0 ? (
        <Group gap="xs" role="list" aria-label="Filters" data-testid="disk-filters">
          {active.map(({ k, v, text }) => (
            <Badge key={k + v} role="listitem" variant="light" size="lg" tt="none" rightSection={<CloseButton size="xs" aria-label={`Remove filter ${k === 'space' ? 'Space' : 'Node'} ${text}`} onClick={() => setList(k, toggle(k === 'space' ? fSpace : fNode, v))} />}>
              {k === 'space' ? 'Space' : 'Node'}: {text}
            </Badge>
          ))}
        </Group>
      ) : <Text size="xs" c="dimmed">Select a space or node in the table to filter by it.</Text>}
      <ErrorAlert error={disk.error} />
      {disk.isLoading && <Group gap="xs" role="status"><Loader size="xs" /><Text size="sm" c="dimmed">Loading disk usage…</Text></Group>}
      {disk.data && rows.length === 0 && (
        <Card><Text size="sm" c="dimmed" data-testid="disk-empty">{items.length === 0 ? NONE_TEXT : 'No measurement matches these filters.'}</Text></Card>
      )}
      {rows.length > 0 && (
        <Card p={0}>
          <Table.ScrollContainer minWidth={720} scrollAreaProps={{ viewportProps: { tabIndex: 0, role: 'region', 'aria-label': 'Disk usage, table' } }}>
            <Table verticalSpacing="xs" aria-label="Disk usage by space and node">
              <Table.Thead>
                <Table.Tr><Table.Th>Space</Table.Th><Table.Th>Node</Table.Th><Table.Th ta="right">Total</Table.Th><Table.Th>Categories</Table.Th><Table.Th>Measured</Table.Th></Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {rows.map((r) => <DiskRow key={r.space_id + r.node_id} r={r} spaceName={spaceName(r.space_id)} nodeName={nodeName(r.node_id)}
                  onSpace={() => setList('space', toggle(fSpace, r.space_id))} onNode={() => setList('node', toggle(fNode, r.node_id))} />)}
              </Table.Tbody>
            </Table>
          </Table.ScrollContainer>
        </Card>
      )}
      <Text size="xs" c="dimmed">Disk blocks in use, from each node's periodic scan: figures are up to one scan interval old, not live.</Text>
      {nodeCards.map((x) => <NodeCard key={x.node_id} node={x} name={nodeName(x.node_id)} items={items.filter((r) => r.node_id === x.node_id)} />)}
    </Stack>
  )
}

function DiskRow({ r, spaceName, nodeName, onSpace, onNode }: { r: SpaceDiskUsage; spaceName: string; nodeName: string; onSpace: () => void; onNode: () => void }) {
  return (
    <Table.Tr data-testid="disk-row">
      <Table.Td>
        <Group gap={6} wrap="nowrap">
          <Anchor component="button" type="button" size="sm" onClick={onSpace} aria-label={`Filter by space ${spaceName}`}>{spaceName}</Anchor>
          <AnchorLink to="/spaces/$spaceId/usage" params={{ spaceId: r.space_id }} size="xs" aria-label={`Usage of ${spaceName}`}>usage</AnchorLink>
        </Group>
      </Table.Td>
      <Table.Td><Anchor component="button" type="button" size="sm" onClick={onNode} aria-label={`Filter by node ${nodeName}`}>{nodeName}</Anchor></Table.Td>
      <Table.Td ta="right" fw={600} style={{ whiteSpace: 'nowrap' }}>{bytes(r.total_bytes)}</Table.Td>
      <Table.Td miw={220}>
        {r.scan.off ? <Text size="sm" c="dimmed">{OFF_TEXT}</Text> : <DiskBar categories={r.categories} label={`${spaceName} on ${nodeName}`} />}
        {!r.scan.off && <DiskLegend categories={r.categories.filter((c) => c.bytes > 0)} label={`${spaceName} on ${nodeName}, categories`} />}
      </Table.Td>
      <Table.Td>
        <Stack gap={4}><Text size="sm"><Measured at={r.scan.finished_at} /></Text><DiskFlags scan={r.scan} complete={r.complete} /></Stack>
      </Table.Td>
    </Table.Tr>
  )
}

/** A node's card (node:read): file system, node-level categories, the sum over spaces and the last scan's duration. */
function NodeCard({ node, name, items }: { node: NodeDiskUsage; name: string; items: SpaceDiskUsage[] }) {
  const scan = node.scan
  const lvl = scan?.node_level
  const perSpace = node.spaces ?? []
  const sum = perSpace.length ? perSpace.reduce((n, s) => n + s.total_bytes, 0) : items.reduce((n, r) => n + r.total_bytes, 0)
  const secs = scan ? Math.max(0, Math.round((Date.parse(scan.finished_at) - Date.parse(scan.started_at)) / 1000)) : 0
  return (
    <Card data-testid="disk-node" aria-label={`Node ${name}`}>
      <Group justify="space-between" align="flex-start" wrap="wrap" mb={4}>
        <Title order={5}>{name}</Title>
        {scan && <Group gap="xs"><Text size="xs"><Measured at={scan.finished_at} /></Text><DiskFlags scan={scan} complete={scan.complete} /></Group>}
      </Group>
      {!node.reported || !scan ? <Text size="sm" c="dimmed">{NONE_TEXT}</Text> : scan.off ? <Text size="sm" c="dimmed">{OFF_TEXT}</Text> : (
        <Stack gap="xs">
          {lvl && lvl.fs_total_bytes > 0 && (
            <Text size="sm">File system: {bytes(lvl.fs_total_bytes - lvl.fs_free_bytes)} used, {bytes(lvl.fs_free_bytes)} free of {bytes(lvl.fs_total_bytes)}</Text>
          )}
          <Text size="sm">Spaces together: {bytes(sum)}. Last scan took {secs} s{lvl ? `, ${lvl.entries.toLocaleString('en-US')} entries` : ''}.</Text>
          <DiskBar categories={node.categories} label={`${name}, node-level`} />
          <DiskLegend categories={node.categories} label={`${name}, node-level categories`} />
          {perSpace.length > 0 && (
            <ul aria-label={`${name}, per space`} style={{ listStyle: 'none', margin: 0, padding: 0 }}>
              {perSpace.map((s, i) => <li key={s.other ? 'other' : s.space_id + i}><Text size="xs">{s.other ? 'Other spaces' : (s.name || s.space_id)} {bytes(s.total_bytes)}{s.complete ? '' : ' or more'}</Text></li>)}
            </ul>
          )}
        </Stack>
      )}
    </Card>
  )
}

export function DiskNotice({ children }: { children: React.ReactNode }) {
  return <Alert color="owlBlue" variant="light">{children}</Alert>
}
