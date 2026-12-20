import { ActionIcon, Alert, AppShell, Badge, Button, Group, Menu, NavLink, ScrollArea, Stack, Text, Tooltip, UnstyledButton, useComputedColorScheme, useMantineColorScheme, VisuallyHidden } from '@mantine/core'
import { useDisclosure, useLocalStorage } from '@mantine/hooks'
import { IconLayoutSidebarLeftCollapse, IconLayoutSidebarLeftExpand, IconLogout, IconMoon, IconSun, IconUserCircle } from '@tabler/icons-react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useRouterState } from '@tanstack/react-router'
import { lazy, Suspense, type ReactNode } from 'react'
import { api, check, unwrap } from '@/api/client'
import { useHumanPending, useMe, useSystem } from '@/api/queries'
import { useWatch } from '@/api/watch'
import { useNeedsDrawer } from '@/features/attention/needsDrawer'
import { NeedsYouBell } from '@/features/attention/NeedsYouBell'
import { RestoreBanner } from '@/features/backup/RestoreBanner'
import { NotificationWatcher } from '@/features/notifications/NotificationWatcher'
import { hasGlobal } from '@/lib/access'
import { datetime } from '@/lib/format'
import { onPath, visibleHubs, visibleNav } from '@/lib/nav'
import { notifyError } from '@/lib/notify'
import { signOut } from '@/lib/signout'
import { Logo } from './Logo'

// The drawer pulls in the whole human action detail (and the Markdown renderer): load it only once an item is opened.
const NeedsDrawer = lazy(() => import('@/features/attention/NeedsDrawer').then((m) => ({ default: m.NeedsDrawer })))

function LiveIndicator() {
  const state = useWatch(true)
  const color = state === 'live' ? 'owlGreen' : state === 'connecting' ? 'owlYellow' : 'owlRed'
  const label = state === 'live' ? 'Live updates connected' : state === 'connecting' ? 'Connecting to live updates…' : 'Live updates offline'
  return (
    <Tooltip label={label}>
      <Badge color={color} variant="dot" size="sm" aria-label={label}>{state}</Badge>
    </Tooltip>
  )
}

/**
 * Raised after a break-glass recovery login (`spaceman admin recover`) until an administrator acknowledges it, so an
 * unexpected recovery cannot go unnoticed.
 */
function BreakGlassBanner() {
  const qc = useQueryClient()
  const status = useQuery({ queryKey: ['break-glass'], queryFn: async ({ signal }) => unwrap(await api.GET('/admin/break-glass', { signal })), refetchInterval: 60_000 })
  if (!status.data?.alert) return null
  const ack = async () => {
    try {
      check(await api.POST('/admin/break-glass/acknowledge'))
      void qc.invalidateQueries({ queryKey: ['break-glass'] })
    } catch (e) {
      notifyError(e)
    }
  }
  return (
    <Alert color="owlRed" title="Break-glass recovery was used" mb="md">
      <Group justify="space-between" wrap="nowrap">
        <span>An account was recovered with <code>spaceman admin recover</code> at {datetime(status.data.at)}. Check the audit log (<code>breakglass.login</code>), then acknowledge.</span>
        <Button color="owlRed" variant="light" onClick={() => void ack()}>Acknowledge</Button>
      </Group>
    </Alert>
  )
}

function UserMenu() {
  const me = useMe().data
  const version = useSystem().data?.version
  const qc = useQueryClient()
  const name = me?.root ? 'root token' : (me?.user?.display_name ?? '—')
  return (
    <Menu position="bottom-end" width={200}>
      <Menu.Target>
        <UnstyledButton aria-label={`${name}, account menu`}>
          <Group gap={6} wrap="nowrap">
            <IconUserCircle size={18} />
            <Text size="sm" visibleFrom="sm">{name}</Text>
          </Group>
        </UnstyledButton>
      </Menu.Target>
      <Menu.Dropdown>
        <Menu.Label>{me?.user?.email ?? name}</Menu.Label>
        <Menu.Item component={Link} to="/account" leftSection={<IconUserCircle size={14} />}>Account</Menu.Item>
        <Menu.Item
          leftSection={<IconLogout size={14} />}
          onClick={() => void signOut(qc)}
        >
          Sign out
        </Menu.Item>
        {version && (
          <>
            <Menu.Divider />
            {/* The version is public (/system/info); administrators find the rest on the System page. */}
            <Menu.Label data-testid="app-version">SpaceMan <span className="mono">{version}</span></Menu.Label>
          </>
        )}
      </Menu.Dropdown>
    </Menu>
  )
}

export function AppLayout({ children }: { children: ReactNode }) {
  const [collapsed, setCollapsed] = useLocalStorage({ key: 'spaceman.sidebar.collapsed', defaultValue: false })
  const [mobileOpen, { toggle: toggleMobile, close: closeMobile }] = useDisclosure(false)
  const { setColorScheme } = useMantineColorScheme()
  const scheme = useComputedColorScheme('dark')
  const path = useRouterState({ select: (s) => s.location.pathname })
  const me = useMe().data
  const items = visibleNav(me)
  const hubItems = visibleHubs(me)
  const pending = useHumanPending(!!me && !me.limited).data?.total ?? 0
  const width = collapsed ? 52 : 200
  const needsOpen = useNeedsDrawer().current !== null

  return (
    <AppShell header={{ height: 40 }} navbar={{ width, breakpoint: 'sm', collapsed: { mobile: !mobileOpen } }} padding="md">
      <AppShell.Header px="sm">
        <Group h="100%" justify="space-between" wrap="nowrap">
          <Group gap="xs" wrap="nowrap">
            <ActionIcon hiddenFrom="sm" onClick={toggleMobile} aria-label="Toggle navigation">
              <IconLayoutSidebarLeftExpand size={16} />
            </ActionIcon>
            <Logo />
            {/* On a phone the logo alone names the app: the page's own header (a space called SpaceMan, say) is right below. */}
            <Text fw={600} size="md" visibleFrom="sm">SpaceMan</Text>
            <VisuallyHidden hiddenFrom="sm">SpaceMan</VisuallyHidden>
          </Group>
          <Group gap="sm" wrap="nowrap">
            <LiveIndicator />
            {me && !me.limited && <NeedsYouBell />}
            <Tooltip label={scheme === 'dark' ? 'Light Owl' : 'Night Owl'}>
              <ActionIcon onClick={() => setColorScheme(scheme === 'dark' ? 'light' : 'dark')} aria-label="Toggle color scheme">
                {scheme === 'dark' ? <IconSun size={16} /> : <IconMoon size={16} />}
              </ActionIcon>
            </Tooltip>
            <UserMenu />
          </Group>
        </Group>
      </AppShell.Header>

      <AppShell.Navbar p={6} aria-label="Main navigation">
        <AppShell.Section grow component={ScrollArea}>
          <Stack gap={8}>
            <Stack gap={1}>
              {!collapsed && <Text size="xs" c="dimmed" fw={600} tt="uppercase" px={8} pt={4}>Work</Text>}
              {items.map((n) => {
                const link = (
                  <NavLink key={n.to} component={Link} to={n.to} active={onPath(path, n.to)} label={collapsed ? undefined : n.label}
                    leftSection={<n.icon size={16} stroke={1.6} />} onClick={closeMobile}
                    // Collapsed links show no text, so they are named; expanded ones are named by their visible text (axe).
                    aria-label={collapsed ? (n.pendingBadge && pending > 0 ? `${n.label}, ${pending} pending` : n.label) : undefined}
                    rightSection={n.pendingBadge && pending > 0 && !collapsed ? <Badge size="xs" color="owlYellow" circle={pending < 10}>{pending}<VisuallyHidden> pending</VisuallyHidden></Badge> : undefined} />
                )
                return collapsed ? <Tooltip key={n.to} label={n.label} position="right">{link}</Tooltip> : link
              })}
            </Stack>
            {hubItems.length > 0 && (
              <Stack gap={1}>
                {!collapsed && <Text size="xs" c="dimmed" fw={600} tt="uppercase" px={8} pt={4}>Settings</Text>}
                {hubItems.map((h) => {
                  // A hub is active on any of its pages; it opens on the first tab the user may see.
                  const link = (
                    <NavLink key={h.key} component={Link} to={h.tabs[0].to} active={h.tabs.some((t) => onPath(path, t.to))} label={collapsed ? undefined : h.label}
                      leftSection={<h.icon size={16} stroke={1.6} />} onClick={closeMobile} aria-label={collapsed ? h.label : undefined} />
                  )
                  return collapsed ? <Tooltip key={h.key} label={h.label} position="right">{link}</Tooltip> : link
                })}
              </Stack>
            )}
          </Stack>
        </AppShell.Section>
        <AppShell.Section visibleFrom="sm">
          <NavLink onClick={() => setCollapsed(!collapsed)} label={collapsed ? undefined : 'Collapse'} aria-label={collapsed ? 'Expand sidebar' : 'Collapse sidebar'}
            leftSection={collapsed ? <IconLayoutSidebarLeftExpand size={16} /> : <IconLayoutSidebarLeftCollapse size={16} />} />
        </AppShell.Section>
      </AppShell.Navbar>

      <AppShell.Main>
        {hasGlobal(me, 'admin') && <BreakGlassBanner />}
        {me && <RestoreBanner canAcknowledge={hasGlobal(me, 'admin')} />}
        {me?.user && !me.limited && <NotificationWatcher />}
        {children}
        {me && !me.limited && needsOpen && <Suspense fallback={null}><NeedsDrawer /></Suspense>}
      </AppShell.Main>
    </AppShell>
  )
}
