import { ActionIcon, Group, Indicator, Popover, Stack, Text, UnstyledButton } from '@mantine/core'
import { IconBell } from '@tabler/icons-react'
import { useState } from 'react'
import { AnchorLink } from '@/components/AnchorLink'
import { useHumanPending, useSpaces } from '@/api/queries'
import { isPending, TypeBadge } from '@/features/human/badges'
import { ago } from '@/lib/format'
import { useNeedsDrawer } from './needsDrawer'

const SHOWN = 8

/**
 * The top bar's bell: the number of human actions waiting for a person and, on click, the newest of them. An item opens
 * in the side drawer over the current page; the footer link goes to the full Needs you page. It reads the same data, and
 * so gets the same live updates, as the Needs you badge in the sidebar.
 */
export function NeedsYouBell() {
  const [opened, setOpened] = useState(false)
  const pending = useHumanPending().data
  const spaces = useSpaces().data
  const drawer = useNeedsDrawer()
  const total = pending?.total ?? 0
  const items = [...(pending?.items ?? [])].filter(isPending).sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at))
  const names = new Map((spaces ?? []).map((s) => [s.id, s.name]))
  const label = total > 0 ? `Needs you, ${total} pending` : 'Needs you, nothing pending'
  // The count is in the button's name; the visual badge is hidden from assistive technology so it is not read twice.
  return (
    <Indicator label={<span aria-hidden>{total > 99 ? '99+' : total}</span>} size={16} color="owlYellow" disabled={total === 0} offset={3} inline>
    <Popover opened={opened} onChange={setOpened} position="bottom-end" width={360} shadow="md" trapFocus returnFocus withArrow>
      <Popover.Target>
        <ActionIcon onClick={() => setOpened((o) => !o)} aria-label={label} aria-expanded={opened} aria-haspopup="dialog">
          <IconBell size={16} />
        </ActionIcon>
      </Popover.Target>
      <Popover.Dropdown aria-label="Needs you" p="xs">
        {items.length === 0 ? (
          <Text size="sm" c="dimmed" ta="center" p="sm">Nothing is waiting for you.</Text>
        ) : (
          <Stack gap={2} role="list" aria-label="Needs you items">
            {items.slice(0, SHOWN).map((a) => (
              <UnstyledButton key={a.id} role="listitem" p={6} style={{ borderRadius: 4 }} aria-label={`${a.title}, ${names.get(a.space_id) ?? a.space_id}`}
                onClick={() => { setOpened(false); drawer.open(a.space_id, a.id) }}>
                <Group gap="xs" wrap="nowrap" align="flex-start">
                  <TypeBadge type={a.type} slug={a.type_slug} />
                  <div style={{ flex: 1, minWidth: 0 }}>
                    <Text size="sm" truncate>{a.title}</Text>
                    <Text size="xs" c="dimmed" truncate>{names.get(a.space_id) ?? a.space_id} · {ago(a.created_at)}</Text>
                  </div>
                </Group>
              </UnstyledButton>
            ))}
          </Stack>
        )}
        <Group justify="space-between" mt="xs" px={6}>
          {total > SHOWN && <Text size="xs" c="dimmed">{total - SHOWN} more</Text>}
          <AnchorLink to="/human" size="sm" ml="auto" onClick={() => setOpened(false)}>All in Needs you</AnchorLink>
        </Group>
      </Popover.Dropdown>
    </Popover>
    </Indicator>
  )
}
