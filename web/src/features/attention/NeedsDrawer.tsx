import { Drawer } from '@mantine/core'
import { useQuery } from '@tanstack/react-query'
import { api, unwrap } from '@/api/client'
import { keys, useSpaces } from '@/api/queries'
import { ErrorAlert } from '@/components/ErrorAlert'
import { ActionDetail } from '@/features/human/ActionDetail'
import { useNeedsDrawer } from './needsDrawer'

/**
 * The side drawer that shows one Needs you item over whatever page is open, with the same detail and controls as the
 * human action pages. Mantine's Drawer traps focus, closes on Esc and returns focus to what opened it.
 */
export function NeedsDrawer() {
  const { current, close } = useNeedsDrawer()
  const spaces = useSpaces().data
  const q = useQuery({
    queryKey: [...keys.humanAction(current?.spaceId ?? '', current?.actionId ?? ''), 'drawer'],
    enabled: !!current,
    queryFn: async ({ signal }) => unwrap(await api.GET('/spaces/{space_id}/human-actions/{action_id}', { params: { path: { space_id: current!.spaceId, action_id: current!.actionId } }, signal })),
  })
  return (
    <Drawer opened={!!current} onClose={close} position="right" size="lg" title="Needs you" trapFocus closeOnEscape>
      <ErrorAlert error={q.error} />
      {q.data && <ActionDetail key={`${q.data.space_id}:${q.data.id}`} action={q.data} spaceName={spaces?.find((s) => s.id === q.data.space_id)?.name} />}
    </Drawer>
  )
}
