import { Card, Text, Title } from '@mantine/core'
import type { Limits } from '@/api/client'
import { placeText } from '@/features/nodes/NodeSlots'

/** The space's own part of its node's worker slots: it names no other space (ADR-0131). */
export function NodeSlotsCard({ s }: { s: NonNullable<Limits['node_slots']> }) {
  return (
    <Card>
      <Title order={5} mb="xs">Worker slots on this space's node</Title>
      <Text size="sm">
        {s.in_use} in use by this space{s.reserved > 0 ? `, ${s.reserved} reserved for it` : ''}. The node's capacity is listed under “Set elsewhere”.
      </Text>
      <Text size="sm" mt={4}>{placeText(s) || 'This space is not waiting for a slot.'}</Text>
    </Card>
  )
}
