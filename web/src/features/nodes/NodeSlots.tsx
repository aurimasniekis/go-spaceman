import { Alert, Button, Group, NumberInput, Select, Stack, Table, Text } from '@mantine/core'
import { useQueryClient } from '@tanstack/react-query'
import { useRef, useState } from 'react'
import { api, ifMatch, unwrap, type Node, type NodeSlots as Slots, type NodeSlotSpace } from '@/api/client'
import { keys, useNodeSlots, useSpaces } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { ErrorAlert } from '@/components/ErrorAlert'
import { datetime } from '@/lib/format'
import { notifyError, notifyOk } from '@/lib/notify'

/** How a space's place for a worker slot reads: held, or waiting with the number of spaces before it or the reservations in its way. */
export function placeText(s: { waiting_since?: string; spaces_ahead?: number; hold_until?: string; reserved_for_others?: 'free' | 'all' }): string {
  if (s.hold_until) return `Slot held until ${datetime(s.hold_until)}`
  if (!s.waiting_since) return ''
  const ahead = s.spaces_ahead ?? 0
  const turn = s.reserved_for_others === 'all' ? 'all slots are reserved for other spaces'
    : s.reserved_for_others === 'free' ? 'the free slots are reserved for other spaces'
      : ahead === 0 ? 'next in line' : `${ahead} ${ahead === 1 ? 'space' : 'spaces'} ahead`
  return `Waiting since ${datetime(s.waiting_since)}, ${turn}`
}

const valid = (v: number | string): v is number => typeof v === 'number' && Number.isInteger(v) && v >= 0 && v <= 256

/** A node's worker slots and, for an administrator, the slots reserved per space (ADR-0131). */
export function NodeSlots({ node, admin }: { node: Node; admin: boolean }) {
  const qc = useQueryClient()
  const slots = useNodeSlots(node.id)
  const [busy, setBusy] = useState(false)
  const s = slots.data

  const reserve = async (space: { id: string; name: string }, count: number) => {
    setBusy(true)
    try {
      const next = unwrap(await api.PUT('/nodes/{node_id}/slots/{space_id}', {
        params: { path: { node_id: node.id, space_id: space.id }, header: { 'If-Match': ifMatch(s!.version) } }, body: { reserved_slots: count },
      }))
      qc.setQueryData(keys.nodeSlots(node.id), next)
      notifyOk(count === 0 ? `Reservation of ${space.name} removed` : `${count} ${count === 1 ? 'slot' : 'slots'} reserved for ${space.name}`)
      return true
    } catch (err) {
      notifyError(err, 'Could not change the reservation')
      return false
    } finally {
      // Also after a failure: a version conflict needs the current node.
      await Promise.all([qc.invalidateQueries({ queryKey: keys.nodes }), qc.invalidateQueries({ queryKey: keys.nodeSlots(node.id) })])
      setBusy(false)
    }
  }

  return (
    <Stack gap="xs" aria-label="Worker slots" role="group">
      <Text fw={500}>Worker slots</Text>
      <ErrorAlert error={slots.error} />
      {s && (<>
        <Text size="sm">
          {s.capacity > 0
            ? `${s.used} in use, ${s.held} held, ${s.moving} kept for restarting runs, ${s.reserved} reserved and unused, ${s.free} free (capacity ${s.capacity}).`
            : `${s.used} in use. The capacity is not known, so slots are not shared or reserved.`}
        </Text>
        <Warnings s={s} />
        {s.spaces.length > 0 && (
          // The place is under the space's name: a column of its own would be out of sight on a phone.
          <Table verticalSpacing={4} horizontalSpacing={6}>
            <Table.Thead>
              <Table.Tr><Table.Th>Space</Table.Th><Table.Th>In use</Table.Th><Table.Th>Reserved</Table.Th></Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {s.spaces.map((r) => (
                <Table.Tr key={r.space_id}>
                  <Table.Td style={{ overflowWrap: 'anywhere' }}>
                    <AnchorLink to="/spaces/$spaceId/limits" params={{ spaceId: r.space_id }} size="sm">{r.name}</AnchorLink>
                    {placeText(r) && <Text size="xs">{placeText(r)}</Text>}
                  </Table.Td>
                  <Table.Td>{r.in_use}</Table.Td>
                  <Table.Td>
                    {admin
                      ? <Reservation row={r} busy={busy} save={(n) => reserve({ id: r.space_id, name: r.name }, n)} />
                      : r.reserved_slots}
                    {r.reserved_slots > 0 && !r.reservation_counts && <Text size="xs" c="dimmed">does not count: not an active space of this node</Text>}
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
        {admin && <AddReservation node={node.id} listed={s.spaces} busy={busy} save={reserve} />}
        <Text size="xs" c="dimmed">
          When the node is full, a freed slot goes to the waiting space with the fewest in use. Reserved slots are the exception to a single busy
          space using everything: unused, they stay empty. Reserving stops no running work.
        </Text>
      </>)}
    </Stack>
  )
}

function Warnings({ s }: { s: Slots }) {
  if (s.capacity <= 0 || s.reserved_total < s.capacity) return null
  return (
    <Alert color="owlYellow" variant="light" title={s.reserved_total > s.capacity ? 'Reservations exceed the capacity' : 'The whole capacity is reserved'}>
      <Text size="sm">
        {s.reserved_total > s.capacity
          ? `${s.reserved_total} slots are reserved on a node that takes ${s.capacity}. Not all reservations can be kept.`
          : 'Spaces without a reservation can\'t start workers here.'}
      </Text>
    </Alert>
  )
}

function Reservation({ row, busy, save }: { row: NodeSlotSpace; busy: boolean; save: (count: number) => Promise<boolean> }) {
  const [draft, setDraft] = useState<number | string>(row.reserved_slots)
  const [stored, setStored] = useState(row.reserved_slots)
  const input = useRef<HTMLInputElement>(null)
  if (stored !== row.reserved_slots) {
    setStored(row.reserved_slots)
    setDraft(row.reserved_slots)
  }
  const submit = async (count: number) => {
    const form = input.current?.form
    // A refused number doesn't stay in the field: it shows what is stored.
    if (!await save(count)) setDraft(row.reserved_slots)
    // The button is disabled while saving, which drops the focus: take it back, unless it has moved elsewhere.
    const at = document.activeElement
    if (at === document.body || form?.contains(at)) input.current?.focus()
  }
  return (
    <form onSubmit={(e) => { e.preventDefault(); if (valid(draft)) void submit(draft) }}>
      <Group gap={4} wrap="nowrap">
        <NumberInput ref={input} aria-label={`Reserved slots for ${row.name}`} w={70} size="xs" min={0} max={256} allowDecimal={false} value={draft} onChange={setDraft} />
        <Button type="submit" size="compact-xs" variant="default" disabled={busy || !valid(draft) || draft === row.reserved_slots}
          aria-label={`Save the reservation of ${row.name}`}>Save</Button>
      </Group>
    </form>
  )
}

/** Reserves slots for a space of the node that has none in use, reserved or waited for. */
function AddReservation({ node, listed, busy, save }: {
  node: string; listed: NodeSlotSpace[]; busy: boolean; save: (space: { id: string; name: string }, count: number) => Promise<boolean>
}) {
  const spaces = useSpaces()
  const [space, setSpace] = useState<string | null>(null)
  const [count, setCount] = useState<number | string>(1)
  const others = (spaces.data ?? []).filter((x) => x.node_id === node && x.state !== 'archived' && !listed.some((r) => r.space_id === x.id))
  if (others.length === 0) return null
  const picked = others.find((x) => x.id === space)
  return (
    <form onSubmit={(e) => {
      e.preventDefault()
      if (picked && valid(count)) void save({ id: picked.id, name: picked.name }, count).then((ok) => ok && setSpace(null))
    }}>
      <Group gap="xs" align="flex-end">
        <Select label="Reserve for a space" placeholder="Space" data={others.map((x) => ({ value: x.id, label: x.name }))} value={space} onChange={setSpace} />
        <NumberInput label="Slots" w={80} min={1} max={256} allowDecimal={false} value={count} onChange={setCount} />
        <Button type="submit" size="sm" loading={busy} disabled={!picked || !valid(count) || count === 0}>Reserve</Button>
      </Group>
    </form>
  )
}
