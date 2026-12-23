import { ActionIcon, Alert, Button, Group, Menu, Text, Tooltip } from '@mantine/core'
import { IconInfoCircle, IconRefresh } from '@tabler/icons-react'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, unwrap, type Run } from '@/api/client'
import { keys, useLimitWaits } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { LimitTime } from '@/features/limits/LimitTime'
import { isActiveWait, isArmedRestart, waitReason, type LimitWait } from '@/features/limits/usageLimit'
import { notifyError, notifyOk } from '@/lib/notify'

/** The planned restart that stops a run, and the one that started it (ADR-0127). */
export function restartsOfRun(waits: LimitWait[], runId: string): { from?: LimitWait; into?: LimitWait } {
  const planned = waits.filter((w) => w.cause === 'planned_restart')
  return { from: planned.find((w) => w.run_id === runId), into: planned.find((w) => w.new_run_id === runId) }
}

/** Restart a live run on purpose: at its next idle point, or now. */
export function RestartMenu({ spaceId, runId }: { spaceId: string; runId: string }) {
  const qc = useQueryClient()
  const [busy, setBusy] = useState(false)
  const restart = async (when: 'idle' | 'now') => {
    setBusy(true)
    try {
      const w = unwrap(await api.POST('/spaces/{space_id}/runs/{run_id}/restart', {
        params: { path: { space_id: spaceId, run_id: runId } }, body: { when, reason: 'restarted from the web UI' } }))
      // Restart now on a waiting restart gives it up when the run's task finished meanwhile.
      notifyOk(w.state === 'cancelled' ? 'Not restarted: its task is finished' : isArmedRestart(w) ? 'Restarts at its next idle point' : 'Restarting')
      await qc.invalidateQueries({ queryKey: keys.limitWaits(spaceId) })
    } catch (e) {
      notifyError(e, 'Could not restart the run')
    } finally {
      setBusy(false)
    }
  }
  return (
    <Menu position="bottom-end">
      <Menu.Target>
        <Tooltip label="Restart this run; it continues as a new run with its session, worktree and task">
          <ActionIcon variant="default" aria-label="Restart" loading={busy}><IconRefresh size={16} /></ActionIcon>
        </Tooltip>
      </Menu.Target>
      <Menu.Dropdown>
        <Menu.Item onClick={() => void restart('idle')}>Restart when idle (interrupts it after 10 minutes)</Menu.Item>
        <Menu.Item color="owlRed" onClick={() => void restart('now')}>Restart now (interrupts its turn)</Menu.Item>
      </Menu.Dropdown>
    </Menu>
  )
}

const NEEDED_LABELS: Record<NonNullable<Run['restart_needed']>[number], string> = {
  harness_version: 'harness version', model: 'model', settings: 'settings', prompt: 'prompt', skills: 'skills', mcp: 'MCP servers', account: 'account credential',
}

/** What a restart of a live run would change. It only informs: SpaceMan never restarts a run for it (ADR-0127). */
export function RestartNeededNotice({ reasons }: { reasons: Run['restart_needed'] }) {
  if (!reasons?.length) return null
  return (
    <Alert color="yellow" variant="light" p="xs" icon={<IconInfoCircle size={16} />} data-testid="run-restart-needed">
      <Text size="sm">Changed since this run started: {reasons.map((r) => NEEDED_LABELS[r]).join(', ')}. A restart picks it up; SpaceMan does not restart the run by itself.</Text>
    </Alert>
  )
}

/** Where a run's planned restart stands: waiting for the idle point (it can be cancelled), restarting, or the other run. */
export function RunRestartNotice({ spaceId, runId, canControl }: { spaceId: string; runId: string; canControl: boolean }) {
  const qc = useQueryClient()
  const [busy, setBusy] = useState(false)
  const { from, into } = restartsOfRun(useLimitWaits(spaceId).data ?? [], runId)
  const cancel = async (w: LimitWait) => {
    setBusy(true)
    try {
      unwrap(await api.POST('/spaces/{space_id}/runs/{run_id}/restart/cancel', { params: { path: { space_id: spaceId, run_id: w.run_id } } }))
      notifyOk('Restart cancelled')
    } catch (e) {
      notifyError(e, 'Could not cancel the restart')
    } finally {
      // Also after a refusal: the run may be restarting by now.
      await qc.invalidateQueries({ queryKey: keys.limitWaits(spaceId) })
      setBusy(false)
    }
  }
  const link = (id: string, text: string) => <AnchorLink to="/spaces/$spaceId/runs/$runId" params={{ spaceId, runId: id }} size="sm">{text}</AnchorLink>
  if (!from && !into) return null
  return (
    <Alert color="owlBlue" variant="light" p="xs" icon={<IconRefresh size={16} />} data-testid="run-restart">
      {from && (
        <Group justify="space-between" gap="xs">
          <Text size="sm">
            {isArmedRestart(from) ? <>Restarts at its next idle point; interrupted at <LimitTime at={from.resume_at} /> if it is still working.</>
              : from.new_run_id ? <>Restarted as {link(from.new_run_id, 'a new run')}.</>
                : isActiveWait(from) ? <>Restarting: a new run continues its session{from.last_error ? ` (waiting because ${waitReason(from.last_error)})` : ''}.</>
                  : <>Its restart ended without a new run{from.last_error ? ` (${waitReason(from.last_error)})` : ''}.</>}
          </Text>
          {canControl && isArmedRestart(from) && <Button size="compact-xs" variant="default" loading={busy} onClick={() => void cancel(from)}>Cancel restart</Button>}
        </Group>
      )}
      {into && <Text size="sm">Restarted from {link(into.run_id, 'an earlier run')}.</Text>}
    </Alert>
  )
}
