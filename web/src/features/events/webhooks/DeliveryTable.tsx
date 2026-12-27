import { Badge, Card, Group, Table, Text } from '@mantine/core'
import type { WebhookDelivery } from '@/api/client'
import { datetime } from '@/lib/format'
import { focusableScroll } from './shared'

/** A source's recent events, without content. `counts` shows what the subscriptions made of each. */
export function DeliveryTable({ deliveries, counts, empty }: { deliveries: WebhookDelivery[]; counts: boolean; empty: string }) {
  return (
    <Card p={0}>
      <Table.ScrollContainer minWidth={520} scrollAreaProps={focusableScroll}>
        <Table aria-label="Recent events">
          <Table.Thead>
            <Table.Tr><Table.Th>Received</Table.Th><Table.Th>Event</Table.Th><Table.Th>Project</Table.Th>{counts && <Table.Th>Subscriptions</Table.Th>}</Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {deliveries.map((d) => (
              <Table.Tr key={d.id}>
                <Table.Td><Text size="xs">{datetime(d.received_at)}</Text></Table.Td>
                <Table.Td>
                  <Group gap={4} wrap="wrap">
                    <Text size="xs" className="mono">{d.event}{d.action ? ` · ${d.action}` : ''}</Text>
                    {d.confidential && <Badge size="xs" color="owlYellow" variant="light">confidential</Badge>}
                    {d.unmatched && <Badge size="xs" color="owlRed" variant="light">no grant</Badge>}
                  </Group>
                </Table.Td>
                <Table.Td><Text size="xs" className="mono">{d.project || '—'}</Text></Table.Td>
                {counts && (
                  <Table.Td>
                    <Text size="xs" c="dimmed">{d.done + d.waiting + d.expired === 0 ? 'none' : `${d.done} handled, ${d.waiting} waiting, ${d.expired} expired`}</Text>
                  </Table.Td>
                )}
              </Table.Tr>
            ))}
            {deliveries.length === 0 && <Table.Tr><Table.Td colSpan={counts ? 4 : 3}><Text size="sm" c="dimmed" ta="center" p="md">{empty}</Text></Table.Td></Table.Tr>}
          </Table.Tbody>
        </Table>
      </Table.ScrollContainer>
    </Card>
  )
}
