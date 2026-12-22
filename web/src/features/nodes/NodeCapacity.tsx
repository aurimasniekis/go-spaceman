import { Button, Group, NumberInput, Stack, Text } from '@mantine/core'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, ifMatch, unwrap, type Node } from '@/api/client'
import { keys } from '@/api/queries'
import { notifyError, notifyOk } from '@/lib/notify'

/** A node's worker capacity: what its agent reports, an admin's override and the value admission uses. */
export function NodeCapacity({ node, admin }: { node: Node; admin: boolean }) {
  const qc = useQueryClient()
  const [draft, setDraft] = useState<number | string | null>(null)
  const [busy, setBusy] = useState(false)
  const override = node.capacity_override ?? null
  const value = draft ?? override ?? ''
  const valid = typeof value === 'number' && Number.isInteger(value) && value >= 1 && value <= 256

  const save = async (next: number | null) => {
    setBusy(true)
    try {
      unwrap(await api.PUT('/nodes/{node_id}/capacity', {
        params: { path: { node_id: node.id }, header: { 'If-Match': ifMatch(node.version) } }, body: { capacity_override: next },
      }))
      setDraft(null)
      notifyOk(next === null ? `Capacity override of ${node.name} cleared` : `Capacity of ${node.name} set to ${next}`)
    } catch (err) {
      notifyError(err, 'Could not change the capacity')
    } finally {
      // Also after a failure: a version conflict needs the current node.
      await qc.invalidateQueries({ queryKey: keys.nodes })
      setBusy(false)
    }
  }
  const shown = (v: number) => (v > 0 ? String(v) : 'not reported yet')

  return (
    <Stack gap="xs" aria-label="Capacity" role="group">
      <Text fw={500}>Capacity</Text>
      <Text size="sm">Reported by the agent: {shown(node.reported_capacity)}</Text>
      <Text size="sm">Override: {override ?? 'none'}</Text>
      <Text size="sm">Effective: {shown(node.capacity)}</Text>
      {admin && (
        <form onSubmit={(e) => { e.preventDefault(); if (valid) void save(value) }}>
          <Group gap="xs" align="flex-end">
            <NumberInput label="Capacity override" min={1} max={256} allowDecimal={false} value={value} onChange={setDraft} />
            <Button type="submit" size="xs" loading={busy} disabled={!valid || value === override}>Save</Button>
            <Button size="xs" variant="default" disabled={busy || override === null} onClick={() => void save(null)}>Clear override</Button>
          </Group>
        </form>
      )}
      <Text size="xs" c="dimmed">Worker and diagnostic runs of every space on the node. Lowering it stops no running work; it only refuses new launches.</Text>
    </Stack>
  )
}
