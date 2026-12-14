import { Badge, Button, Group, Modal, Stack, Text } from '@mantine/core'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, ifMatch, unwrap } from '@/api/client'
import { keys } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { errorMessage } from '@/components/ErrorAlert'
import { LimitTime } from '@/features/limits/LimitTime'
import { notifyOk } from '@/lib/notify'
import { isOpenWait, timeLeft, waitOutcome, waitProgress, waitState, type EventWait } from './waits'

/**
 * One event wait: what it waits for, the note, the deadline, how far it has come and, for an open one, Cancel
 * (run:control). The label is built from constrained fields; the note is the agent's own text and shows as text only.
 */
export function WaitRow({ spaceId, wait: w, canCancel, covered, now = Date.now() }: {
  spaceId: string; wait: EventWait; canCancel: boolean; covered?: string[]; now?: number
}) {
  const qc = useQueryClient()
  const [asking, setAsking] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const st = waitState(w.state)
  const progress = waitProgress(w)
  const cancel = async () => {
    setBusy(true)
    setError('')
    try {
      unwrap(await api.POST('/spaces/{space_id}/event-waits/{wait_id}/cancel', { params: { path: { space_id: spaceId, wait_id: w.id }, header: { 'If-Match': ifMatch(w.version) } } }))
      await qc.invalidateQueries({ queryKey: keys.eventWaitsAll(spaceId) })
      await qc.invalidateQueries({ queryKey: keys.runs(spaceId) })
      notifyOk('Wait cancelled: the agent gets no result')
      setAsking(false)
    } catch (e) {
      setError(errorMessage(e))
    } finally {
      setBusy(false)
    }
  }
  return (
    <Group justify="space-between" align="flex-start" gap="xs" wrap="wrap" data-testid="event-wait">
      <Stack gap={2} style={{ minWidth: 0, flex: '1 1 14rem' }}>
        <Group gap={6} wrap="wrap">
          <Text size="sm" fw={500} className="mono" style={{ wordBreak: 'break-word' }}>{w.label}</Text>
          <Badge color={st.color} variant="light">{st.label}</Badge>
        </Group>
        {w.note && <Text size="xs" c="dimmed" style={{ wordBreak: 'break-word' }}>Then: {w.note}</Text>}
        {isOpenWait(w) ? (
          <Text size="xs" c="dimmed">Times out <LimitTime at={w.deadline} now={now} /> · {timeLeft(w.deadline, now)}</Text>
        ) : (
          <Text size="xs" c="dimmed">
            {waitOutcome(w)}{w.resolved_at && <> · <LimitTime at={w.resolved_at} now={now} /></>}
            {w.message_id && <> · <AnchorLink to="/spaces/$spaceId/messages" params={{ spaceId }} size="xs">result message</AnchorLink></>}
          </Text>
        )}
        {progress && <Text size="xs" c="dimmed">{progress}</Text>}
        {covered && covered.length > 0 && <Text size="xs" c="dimmed">Covered by {covered.join(', ')}</Text>}
      </Stack>
      {canCancel && isOpenWait(w) && (
        <Button size="xs" variant="light" color="owlRed" onClick={() => setAsking(true)}>Cancel wait</Button>
      )}
      {asking && (
        <Modal opened onClose={() => { setAsking(false); setError('') }} title="Cancel this wait?">
          <Stack gap="sm">
            <Text size="sm">The agent is not told: it gets no result message for this wait.</Text>
            {error && <Text c="owlRed" size="sm" role="alert">{error}</Text>}
            <Group justify="flex-end">
              <Button variant="default" onClick={() => { setAsking(false); setError('') }}>Keep waiting</Button>
              <Button color="owlRed" loading={busy} onClick={() => void cancel()}>Cancel wait</Button>
            </Group>
          </Stack>
        </Modal>
      )}
    </Group>
  )
}
