import { Card, Group, Select, Stack, Text } from '@mantine/core'
import { useState } from 'react'
import { useEventWaits, useMe, useRuns, useSubscriptions } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { ErrorAlert } from '@/components/ErrorAlert'
import { runTitle } from '@/features/runs/runInfo'
import { atLeast, roleIn } from '@/lib/access'
import { WaitRow } from './WaitRow'
import { waitState, WAIT_STATES, type WaitState } from './waits'

/** The Waits tab of a space's Events page: open waits and the last 30 days of resolved ones, filtered by run and state (ADR-0123 §10). */
export function WaitsTab({ spaceId }: { spaceId: string }) {
  const [state, setState] = useState<WaitState | ''>('')
  const [runId, setRunId] = useState('')
  const waits = useEventWaits(spaceId, { state: state || undefined, run_id: runId || undefined })
  const runs = useRuns(spaceId)
  const subs = useSubscriptions(spaceId)
  const me = useMe().data
  const canCancel = atLeast(roleIn(me, spaceId), 'operator') // run:control
  const subName = (id: string) => subs.data?.find((s) => s.id === id)?.name ?? id
  const runOf = (id: string) => (runs.data ?? []).find((r) => r.id === id)
  const items = waits.data ?? []
  return (
    <Stack gap="sm" data-testid="waits-tab">
      <Group gap="sm" align="flex-end">
        <Select label="State" size="xs" w={180} clearable placeholder="Any state" value={state || null}
          data={WAIT_STATES.map((s) => ({ value: s, label: waitState(s).label }))} onChange={(v) => setState((v as WaitState | null) ?? '')} />
        <Select label="Run" size="xs" w={240} clearable searchable placeholder="Any run" value={runId || null}
          data={(runs.data ?? []).map((r) => ({ value: r.id, label: `${runTitle(r)} · ${r.id}` }))} onChange={(v) => setRunId(v ?? '')} />
      </Group>
      <ErrorAlert error={waits.error} />
      <Card p="sm" withBorder>
        <Stack gap="md">
          {items.map((w) => (
            <Stack key={w.id} gap={2}>
              <WaitRow spaceId={spaceId} wait={w} canCancel={canCancel} covered={w.covered_by.map(subName)} />
              <Text size="xs" c="dimmed">
                Asked by {runOf(w.created_run_id) ? <AnchorLink to="/spaces/$spaceId/runs/$runId" params={{ spaceId, runId: w.created_run_id }} size="xs">{runTitle(runOf(w.created_run_id)!)}</AnchorLink> : w.created_run_id}
              </Text>
            </Stack>
          ))}
          {waits.isSuccess && items.length === 0 && <Text size="sm" c="dimmed" ta="center">No event waits{state || runId ? ' match these filters' : ''}. An agent waits for CI or another event with spaceman_wait_for.</Text>}
        </Stack>
      </Card>
    </Stack>
  )
}
