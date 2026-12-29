import { Alert, Button, Stack, Text } from '@mantine/core'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, check, type RequesterFile } from '@/api/client'
import { keys } from '@/api/queries'
import { isMiniApp } from '@/api/session'
import { AnchorLink } from '@/components/AnchorLink'
import { AttachmentList } from '@/components/AttachmentList'
import { datetime } from '@/lib/format'
import { notifyError, notifyOk } from '@/lib/notify'

/** The raster types the content route serves inline (internal/attachments, ADR-0013). */
const INLINE = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp'])

/**
 * The files agents handed to the requester of a task (ADR-0132), apart from the attachments the task or item was created
 * with. With canWrite a person can take a hand-over back; the Mini App only shows them.
 */
export function RequesterFiles({ spaceId, files, canWrite, cols }: {
  spaceId: string; files: RequesterFile[]; canWrite: boolean; cols?: { base: number; sm: number }
}) {
  const qc = useQueryClient()
  const [busy, setBusy] = useState('')
  const mini = isMiniApp()
  const takeBack = async (f: RequesterFile) => {
    if (!window.confirm(`Take back "${f.name}"? The requester can no longer see or download it through SpaceMan. Copies already downloaded stay with whoever has them. The file stays in this space, and only control can hand it over for this task again.`)) return
    setBusy(f.attachment_id)
    try {
      check(await api.DELETE('/spaces/{space_id}/tasks/{task_id}/requester-files/{attachment_id}', {
        params: { path: { space_id: spaceId, task_id: f.task_id, attachment_id: f.attachment_id } },
      }))
      // The task and every inbox item linked to it list the file.
      void qc.invalidateQueries({ queryKey: keys.queue(spaceId) })
      void qc.invalidateQueries({ queryKey: ['inbox-item', spaceId] })
      notifyOk(`Took back ${f.name}`)
    } catch (e) {
      notifyError(e, 'Could not take the file back')
    } finally {
      setBusy('')
    }
  }
  const list = files.map((f) => ({ ...f, id: f.attachment_id, inline: INLINE.has(f.mime) }))
  return (
    <AttachmentList
      spaceId={spaceId}
      list={list}
      cols={cols}
      title="Handed to the requester"
      note={<Alert color="owlYellow" variant="light" p="xs">People outside this space may be able to read these files.</Alert>}
      footer={(f) => (
        <Stack gap={4} mt={4}>
          {f.caption && <Text size="xs" style={{ overflowWrap: 'anywhere' }}>{f.caption}</Text>}
          <Text size="xs" c="dimmed">
            Handed over {datetime(f.handed_over_at)}
            {f.handed_over_by && (
              <>
                {' by run '}
                {mini
                  ? <span className="mono">{f.handed_over_by}</span>
                  : <AnchorLink to="/spaces/$spaceId/runs/$runId" params={{ spaceId, runId: f.handed_over_by }} size="xs" className="mono">{f.handed_over_by}</AnchorLink>}
              </>
            )}
          </Text>
          {canWrite && !mini && (
            <Button size="compact-xs" color="owlRed" variant="light" w="fit-content" loading={busy === f.attachment_id} disabled={!!busy}
              aria-label={`Take back ${f.name}`} onClick={() => void takeBack(f)}>Take back</Button>
          )}
        </Stack>
      )}
    />
  )
}
