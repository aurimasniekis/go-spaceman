import { Alert, Badge, Button, Card, Group, Select, Stack, Table, Text } from '@mantine/core'
import { IconInfoCircle } from '@tabler/icons-react'
import { useInfiniteQuery } from '@tanstack/react-query'
import { useState } from 'react'
import { api, unwrap } from '@/api/client'
import { keys, useMe } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { ErrorAlert } from '@/components/ErrorAlert'
import { ago, datetime } from '@/lib/format'
import { InquiryStateBadge, LEVELS, STATES, type InquiryState } from './common'

const PAGE = 50
const LIST_REFRESH_MS = 15_000

/** A space's inquiries, newest first. None of their text is here. */
export function InquiryList({ spaceId }: { spaceId: string }) {
  const me = useMe().data
  const [state, setState] = useState<InquiryState | ''>('')
  const q = useInfiniteQuery({
    queryKey: keys.inquiryList(spaceId, state),
    initialPageParam: '',
    queryFn: async ({ signal, pageParam }) => unwrap(await api.GET('/spaces/{space_id}/inquiries', {
      params: { path: { space_id: spaceId }, query: { state: state || undefined, cursor: pageParam || undefined, limit: PAGE } }, signal })),
    getNextPageParam: (last) => last.next_cursor || undefined,
    staleTime: 0,
    refetchInterval: LIST_REFRESH_MS,
  })
  const items = q.data?.pages.flatMap((p) => p.items) ?? []
  return (
    <Stack gap="sm">
      <ErrorAlert error={q.error} />
      <Select aria-label="State" w={220} value={state} allowDeselect={false} onChange={(v) => setState((v ?? '') as InquiryState | '')}
        data={[{ value: '', label: 'Every state' }, ...Object.entries(STATES).map(([value, s]) => ({ value, label: s.label }))]} />
      {q.data && items.length === 0 ? (
        <Alert color="gray" icon={<IconInfoCircle size={16} />}>
          {state ? 'No inquiry is in this state.' : 'Nobody has asked this space anything. Inquiries are off until an installation administrator turns them on.'}
        </Alert>
      ) : items.length > 0 && (
        <Card p={0} style={{ overflowX: 'auto' }}>
          <Table aria-label="Inquiries" verticalSpacing="xs">
            <Table.Thead>
              <Table.Tr><Table.Th>Inquiry</Table.Th><Table.Th>State</Table.Th><Table.Th>Asked by</Table.Th><Table.Th>Age</Table.Th><Table.Th>Level</Table.Th></Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {items.map((i) => (
                <Table.Tr key={i.id}>
                  <Table.Td><AnchorLink to="/spaces/$spaceId/inquiries/$inquiryId" params={{ spaceId, inquiryId: i.id }} size="sm" className="mono">{i.id}</AnchorLink></Table.Td>
                  <Table.Td><InquiryStateBadge state={i.state} /></Table.Td>
                  <Table.Td>
                    {i.user_id ? (
                      <Group gap={6} wrap="nowrap">
                        <Text size="sm" className="mono">{i.user_id === me?.user?.id ? 'you' : i.user_id}</Text>
                        {i.token_id && <Badge size="xs" variant="outline" color="gray">API token</Badge>}
                      </Group>
                    ) : <Text size="sm" c="dimmed">—</Text>}
                  </Table.Td>
                  <Table.Td><Text size="sm" title={datetime(i.created_at)} style={{ whiteSpace: 'nowrap' }}>{ago(i.created_at)}</Text></Table.Td>
                  <Table.Td><Text size="sm">{LEVELS[i.effective_level]}</Text></Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </Card>
      )}
      {q.hasNextPage && <Group justify="center"><Button variant="default" loading={q.isFetchingNextPage} onClick={() => void q.fetchNextPage()}>Load more</Button></Group>}
    </Stack>
  )
}
