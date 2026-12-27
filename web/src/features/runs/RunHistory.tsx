import { Button, Card, Group, Stack, Table, Text, Tooltip } from '@mantine/core'
import { useInfiniteQuery } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { api, unwrap } from '@/api/client'
import { keys, RUNS_PAGE, useRuns } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { ErrorAlert } from '@/components/ErrorAlert'
import { RunState } from '@/components/StatusBadge'
import { ago, datetime, isSet } from '@/lib/format'
import { harnessLabel, kindLabel, RunDot, runTitle, sortRuns } from './runInfo'

/**
 * A space's run history: the run list every view shares (the newest runs and every live one), and on request the older
 * runs page by page. The older pages are only loaded once asked for, so a space with a long history costs nothing more.
 */
export function RunHistory({ spaceId }: { spaceId: string }) {
  const runs = useRuns(spaceId)
  const [open, setOpen] = useState(false)
  // Under the run list's key, so a run change refreshes the pages too.
  const older = useInfiniteQuery({
    queryKey: [...keys.runs(spaceId), 'history'],
    enabled: open,
    initialPageParam: '',
    queryFn: async ({ signal, pageParam }) =>
      unwrap(await api.GET('/spaces/{space_id}/runs', { params: { path: { space_id: spaceId }, query: { limit: RUNS_PAGE, cursor: pageParam || undefined } }, signal })),
    getNextPageParam: (last) => last.next_cursor || undefined,
  })
  // The first page repeats the shared list: the older runs start with the second.
  const { hasNextPage, isFetching, isError, fetchNextPage } = older
  const first = older.data?.pages.length === 1
  useEffect(() => {
    if (open && first && hasNextPage && !isFetching && !isError) void fetchNextPage()
  }, [open, first, hasNextPage, isFetching, isError, fetchNextPage])
  const byId = new Map(older.data?.pages.flatMap((p) => p.items).map((r) => [r.id, r]))
  for (const r of runs.data ?? []) byId.set(r.id, r)
  const all = sortRuns([...byId.values()])
  // A list shorter than a page is the whole history.
  const more = open ? hasNextPage || isError || !older.data : (runs.data?.length ?? 0) >= RUNS_PAGE
  return (
    <Stack gap="xs">
      <ErrorAlert error={runs.error ?? older.error} />
      <Card p={0}>
        <Table>
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Agent</Table.Th>
              <Table.Th>Kind</Table.Th>
              <Table.Th>State</Table.Th>
              <Table.Th>Started</Table.Th>
              <Table.Th>Run</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {all.map((r) => (
              <Table.Tr key={r.id}>
                <Table.Td>
                  <Group gap={8} wrap="nowrap">
                    <RunDot run={r} />
                    <AnchorLink to="/spaces/$spaceId/runs/$runId" params={{ spaceId, runId: r.id }} size="sm">{runTitle(r)}</AnchorLink>
                  </Group>
                </Table.Td>
                <Table.Td><Text size="sm" c="dimmed">{kindLabel(r.kind)} · {harnessLabel(r.harness)}</Text></Table.Td>
                <Table.Td><RunState run={r} /></Table.Td>
                <Table.Td><Tooltip label={datetime(r.started_at ?? r.created_at)}><Text size="sm" c="dimmed">{ago(isSet(r.started_at) ? r.started_at : r.created_at)}</Text></Tooltip></Table.Td>
                <Table.Td><Text size="xs" c="dimmed" className="mono">{r.id}</Text></Table.Td>
              </Table.Tr>
            ))}
            {runs.isSuccess && all.length === 0 && (
              <Table.Tr><Table.Td colSpan={5}><Text size="sm" c="dimmed" ta="center" p="md">No runs yet.</Text></Table.Td></Table.Tr>
            )}
          </Table.Tbody>
        </Table>
      </Card>
      {more && (
        <Group justify="center">
          <Button variant="default" size="xs" loading={open && isFetching} onClick={() => {
            if (!open) setOpen(true)
            else if (older.data) void fetchNextPage()
            else void older.refetch()
          }}>
            Show older runs
          </Button>
        </Group>
      )}
    </Stack>
  )
}
