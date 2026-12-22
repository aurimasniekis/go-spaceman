import { Alert, Button, Group, Radio, Stack, Text, TextInput } from '@mantine/core'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, unwrap, type Node } from '@/api/client'
import { keys } from '@/api/queries'
import { datetime } from '@/lib/format'
import { notifyError, notifyOk } from '@/lib/notify'

type Mode = NonNullable<Node['drain']>['mode']

const MODES: { value: Mode; label: string; description: string }[] = [
  { value: 'wait', label: 'Wait', description: 'Live runs go on until they end by themselves.' },
  { value: 'park', label: 'Park', description: 'Each run stops at its next idle point, or is interrupted after 10 minutes, and resumes when the drain is lifted.' },
  { value: 'stop', label: 'Stop', description: 'Live runs are stopped now and do not resume.' },
]

const count = (n: number) => `${n} live ${n === 1 ? 'run' : 'runs'}`

/** Empty a node on purpose, for example to restart its runner (ADR-0127): the drain, how many runs are left, and lifting it. */
export function NodeDrain({ node, admin }: { node: Node; admin: boolean }) {
  const qc = useQueryClient()
  const [mode, setMode] = useState<Mode>(node.drain?.mode ?? 'park')
  const [reason, setReason] = useState('')
  const [busy, setBusy] = useState(false)
  const act = async (call: () => Promise<unknown>, ok: string, failed: string) => {
    setBusy(true)
    try {
      await call()
      notifyOk(ok)
      setReason('')
    } catch (e) {
      notifyError(e, failed)
    } finally {
      await qc.invalidateQueries({ queryKey: keys.nodes })
      setBusy(false)
    }
  }
  const path = { node_id: node.id }
  const drain = () => act(async () => unwrap(await api.POST('/nodes/{node_id}/drain', { params: { path }, body: { mode, reason } })), `Draining ${node.name}`, 'Could not drain the node')
  const lift = () => act(async () => unwrap(await api.POST('/nodes/{node_id}/drain/lift', { params: { path } })), `Drain of ${node.name} lifted`, 'Could not lift the drain')
  const d = node.drain
  return (
    <Stack gap="xs" data-testid="node-drain">
      <Text fw={600} size="sm">Drain</Text>
      {d ? (
        <Alert color={node.live_runs === 0 ? 'owlGreen' : 'owlYellow'} variant="light" p="xs">
          <Text size="sm">
            {node.live_runs === 0 ? 'No live runs left: it is safe to restart the runner.' : `${count(node.live_runs)} left (${d.mode}).`}
          </Text>
          <Text size="xs" c="dimmed">
            No new run starts here. Draining since {datetime(d.started_at)}.
            {d.deadline && node.live_runs > 0 ? ` Runs still working at ${datetime(d.deadline)} are interrupted.` : ''}
          </Text>
        </Alert>
      ) : (
        <Text size="sm">Not draining. {count(node.live_runs)}.</Text>
      )}
      {admin && node.state !== 'revoked' && (
        <>
          <Radio.Group label={d ? 'Change the mode' : 'What happens to its live runs'} value={mode} onChange={(v) => setMode(v as Mode)}>
            <Stack gap={6} mt={4}>
              {MODES.map((m) => <Radio key={m.value} size="xs" value={m.value} label={m.label} description={m.description} />)}
            </Stack>
          </Radio.Group>
          <TextInput size="xs" label="Reason" description="Recorded in the audit log" maxLength={500} value={reason} onChange={(e) => setReason(e.currentTarget.value)} />
          <Group gap="xs">
            <Button size="xs" color={mode === 'stop' ? 'owlRed' : undefined} loading={busy} disabled={d?.mode === mode} onClick={() => void drain()}>
              {d ? 'Change drain' : 'Drain node'}
            </Button>
            {d && <Button size="xs" variant="default" disabled={busy} onClick={() => void lift()}>Lift drain</Button>}
          </Group>
        </>
      )}
    </Stack>
  )
}
