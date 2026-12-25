import { Accordion, ActionIcon, Alert, Badge, Box, Button, CopyButton, Group, Menu, ScrollArea, SegmentedControl, Stack, Text, Title, Tooltip } from '@mantine/core'
import {
  IconCheck, IconChevronDown, IconCopy, IconInbox, IconLayoutSidebarRightCollapse, IconLayoutSidebarRightExpand,
  IconPlayerStop, IconSend,
} from '@tabler/icons-react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useRouter } from '@tanstack/react-router'
import { useEffect, useState, type ReactNode } from 'react'
import { api, check, unwrap, type Run } from '@/api/client'
import { keys, useEventWaits, useHumanActions, useMe, useNodes, useQueue, useSpaceAccounts } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { useAppForm } from '@/components/form/appForm'
import { useCanCreateInboxItem, useNewInboxItem } from '@/features/inbox/useNewInboxItem'
import { holderRef, TakeoverPanel, useTakeoverInput } from '@/features/terminal/Takeover'
import { resizeBlocker } from '@/features/terminal/TerminalSize'
import { TerminalView } from '@/features/terminal/TerminalView'
import { atLeast, roleIn } from '@/lib/access'
import { useNarrow } from '@/lib/media'
import { datetime, isSet } from '@/lib/format'
import { notifications } from '@mantine/notifications'
import { changeListeners, type Change } from '@/api/watch'
import { closeButtonProps, notifyError, notifyOk } from '@/lib/notify'
import { RunLimitBadge } from '@/features/limits/LimitTime'
import { WaitRow } from '@/features/events/WaitRow'
import { isOpenWait } from '@/features/events/waits'
import { RunAccountBadge } from './RunAccountBadge'
import { RunDialogBadge } from './RunDialogBadge'
import { RestartMenu, RestartNeededNotice, RunRestartNotice } from './RunRestart'
import { harnessLabel, isBlockedOnDialog, isEnded, kindLabel, RunDot, runDuration, RunWaitsBadge, runStateText, agentMessageBody } from './runInfo'
import { type Dependency, dependencyText, runHarnessVersion } from './harnessVersion'

/** A clock that ticks every second, for live durations. */
export function useNow(ms = 1000): number {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), ms)
    return () => clearInterval(t)
  }, [ms])
  return now
}

function readInspector(): boolean {
  try {
    return localStorage.getItem('sm.inspector') !== 'closed'
  } catch {
    return true
  }
}

/**
 * One agent's workbench (UX review §4.2), used by the run page and the Terminals views: a header bar with who the agent
 * is and what it does, the terminal, the message box, and an inspector with its task, usage, placement and
 * configuration. Everything secondary is collapsed or one click away; the terminal gets the space.
 */
export function RunWorkbench({ spaceId, run: r, mode, onMode, crumbs, inspectorDefault }: {
  spaceId: string
  run: Run
  mode: 'live' | 'replay'
  onMode: (m: 'live' | 'replay') => void
  /** Shown left of the header (for example a link back to all terminals). */
  crumbs?: ReactNode
  /** Whether the inspector starts open (remembered per browser once toggled). */
  inspectorDefault?: boolean
}) {
  const qc = useQueryClient()
  const me = useMe().data
  const now = useNow()
  const operator = atLeast(roleIn(me, spaceId), 'operator')
  const canTakeOver = atLeast(roleIn(me, spaceId), 'admin') // terminal:takeover; the API enforces it
  const ended = isEnded(r)
  const narrow = useNarrow()
  const [inspector, setInspector] = useState(() => (inspectorDefault === undefined ? readInspector() : inspectorDefault))
  const toggle = () => {
    setInspector((v) => {
      try {
        localStorage.setItem('sm.inspector', v ? 'closed' : 'open')
      } catch {
        /* private mode: not remembered */
      }
      return !v
    })
  }
  const onKeys = useTakeoverInput(spaceId, r.id, r, me)
  // The node refused a message sent to this run (a busy or blocked program, a takeover): tell the operator (the reason is in the audit log).
  useEffect(() => {
    const runId = r.id
    const listener = (c: Change) => {
      if (c.resource_type === 'run_input_rejected' && c.resource_id === runId && Date.now() - c.at / 1000 < 60_000) { // `at` is microseconds; an older entry is a reconnect replay
        notifications.show({ color: 'owlRed', title: 'Message not delivered', message: 'The program did not take it (it may be busy, waiting on a prompt, or taken over). Send it again when it is ready.', closeButtonProps })
      }
    }
    changeListeners.add(listener)
    return () => { changeListeners.delete(listener) }
  }, [r.id])
  const stop = async (m: 'interrupt' | 'kill') => {
    try {
      qc.setQueryData(keys.run(spaceId, r.id), unwrap(await api.POST('/spaces/{space_id}/runs/{run_id}/stop', {
        params: { path: { space_id: spaceId, run_id: r.id } }, body: { mode: m, reason: 'stopped from the web UI' } })))
      notifyOk(m === 'kill' ? 'Stop requested' : 'Interrupt requested')
    } catch (e) {
      notifyError(e, 'Could not stop the run')
    }
  }
  const inputForm = useAppForm({
    defaultValues: { text: '' },
    onSubmit: async ({ value }) => {
      try {
        check(await api.POST('/spaces/{space_id}/runs/{run_id}/input', { params: { path: { space_id: spaceId, run_id: r.id } }, body: agentMessageBody(value.text) }))
        inputForm.reset()
        notifyOk('Queued for the agent')
      } catch (e) {
        notifyError(e, 'Could not send input')
      }
    },
  })
  // "New inbox item" and "Send as inbox item" (operator request, 2026-11-13): the Inbox page's permission, no takeover.
  const canAddItem = useCanCreateInboxItem(spaceId)
  const newItem = useNewInboxItem(spaceId)
  const router = useRouter()
  const sendAsItem = () => {
    const text = inputForm.state.values.text.trim()
    if (!text) return
    // The dialog opens prefilled (nothing is added by accident; a title, urgency or files can still be added), and the
    // message box clears only once the item is added. Nothing goes to the terminal.
    const href = router.buildLocation({ to: '/spaces/$spaceId/runs/$runId', params: { spaceId, runId: r.id } }).href
    const url = new URL(href, window.location.origin).href
    newItem.open({ body: `${text}\n\nFrom the terminal of [${r.role}](${url}) (run \`${r.id}\`).` }, { onCreated: () => inputForm.reset() })
  }
  const duration = runDuration(r, now)

  return (
    <Stack gap="xs" style={{ minWidth: 0 }}>
      {crumbs}
      {/* Who and what on the left, the actions on the right. The role name truncates first; the turn and the state never
          shrink. On a phone the actions move to a second row of icon buttons, and the left side wraps: the state of an ended
          run with its account chip is wider than the screen. */}
      <Group justify="space-between" wrap="wrap" gap="xs" data-testid="run-header">
        <Group gap="xs" wrap={narrow ? 'wrap' : 'nowrap'} data-testid="run-header-who" style={{ minWidth: 0, flex: '1 1 auto' }}>
          <Box style={{ flexShrink: 0, display: 'flex' }}><RunDot run={r} size={10} /></Box>
          <Title order={3} data-testid="run-header-role" style={{ minWidth: '4ch', flexShrink: 100, whiteSpace: 'nowrap', overflow: 'hidden', textOverflow: 'ellipsis' }}>{r.role}</Title>
          {!narrow && <Text size="sm" c="dimmed" truncate style={{ minWidth: 0, flexShrink: 1 }}>{kindLabel(r.kind)} · {harnessLabel(r.harness)}</Text>}
          {r.turn > 0 && <Badge variant="light" color="gray" data-testid="run-header-turn" style={{ flexShrink: 0, overflow: 'visible' }}>#{r.turn}</Badge>}
          {isBlockedOnDialog(r)
            ? <RunDialogBadge run={r} testId="run-header-state" />
            : <Text size="sm" data-testid="run-header-state" style={narrow ? { minWidth: 0, overflowWrap: 'anywhere' } : { flexShrink: 0, whiteSpace: 'nowrap' }}>{runStateText(r, now)}</Text>}
          <RunAccountBadge run={r} testId="run-header-account" />
          {!narrow && <RunLimitBadge run={r} now={now} />}
          {!narrow && <RunWaitsBadge run={r} />}
          {r.adopted && <Tooltip label="Adopted from the node after a restart"><Badge color="gray" variant="outline" style={{ flexShrink: 0 }}>adopted</Badge></Tooltip>}
        </Group>
        <Group gap="xs" wrap="nowrap" data-testid="run-header-actions" style={narrow ? { flexBasis: '100%' } : { flexShrink: 0, marginLeft: 'auto' }}>
          <SegmentedControl value={mode} onChange={(v) => onMode(v as 'live' | 'replay')} aria-label="Terminal view"
            data={[{ value: 'live', label: 'Live', disabled: ended }, { value: 'replay', label: 'Replay' }]} />
          <TakeoverPanel spaceId={spaceId} runId={r.id} run={r} me={me} canTakeOver={canTakeOver} ended={ended} part="button" compact={narrow} />
          {canAddItem && (narrow ? (
            <Tooltip label="New inbox item">
              <ActionIcon variant="default" aria-label="New inbox item" onClick={() => newItem.open()}><IconInbox size={16} /></ActionIcon>
            </Tooltip>
          ) : (
            <Tooltip label="Add an item to this space's inbox for control to triage">
              <Button size="xs" variant="default" leftSection={<IconInbox size={14} />} onClick={() => newItem.open()}>New inbox item</Button>
            </Tooltip>
          ))}
          {operator && !ended && r.desired === 'running' && r.kind !== 'kb' && r.kind !== 'dreamer' && <RestartMenu spaceId={spaceId} runId={r.id} />}
          {operator && !ended && (
            <Menu position="bottom-end">
              <Menu.Target>
                {narrow ? (
                  <ActionIcon color="owlRed" variant="light" aria-label="Stop"><IconPlayerStop size={16} /></ActionIcon>
                ) : (
                  <Button color="owlRed" variant="light" leftSection={<IconPlayerStop size={14} />} rightSection={<IconChevronDown size={12} />}>Stop</Button>
                )}
              </Menu.Target>
              <Menu.Dropdown>
                <Menu.Item onClick={() => void stop('interrupt')}>Interrupt (keeps the session resumable)</Menu.Item>
                <Menu.Item color="owlRed" onClick={() => void stop('kill')}>Stop the program</Menu.Item>
              </Menu.Dropdown>
            </Menu>
          )}
          <Tooltip label={inspector ? 'Hide details' : 'Show details'}>
            <ActionIcon variant="default" aria-label={inspector ? 'Hide details' : 'Show details'} onClick={toggle} ml={narrow ? 'auto' : undefined}>
              {inspector ? <IconLayoutSidebarRightCollapse size={16} /> : <IconLayoutSidebarRightExpand size={16} />}
            </ActionIcon>
          </Tooltip>
        </Group>
      </Group>

      {narrow && <Group gap="xs"><RunLimitBadge run={r} now={now} /><RunWaitsBadge run={r} /></Group>}
      <TakeoverPanel spaceId={spaceId} runId={r.id} run={r} me={me} canTakeOver={canTakeOver} ended={ended} part="banner" />
      <RestartNeededNotice reasons={ended ? undefined : r.restart_needed} />
      <RunRestartNotice spaceId={spaceId} runId={r.id} canControl={operator} />
      {r.error && <Alert color="owlRed" title="Run error" p="xs">{r.error}</Alert>}

      {/* On a phone the inspector goes below the terminal instead of beside it. */}
      <Box data-testid="run-body" style={{ display: 'grid', gridTemplateColumns: inspector && !narrow ? 'minmax(0, 1fr) 300px' : 'minmax(0, 1fr)', gap: 'var(--mantine-spacing-sm)', alignItems: 'start' }}>
        <Stack gap="xs" style={{ minWidth: 0 }}>
          <TerminalView key={`${r.id}:${mode}`} spaceId={spaceId} runId={r.id} mode={mode} onInput={mode === 'live' ? onKeys : null}
            resize={operator ? { run: r, blocker: resizeBlocker(r, canTakeOver, holderRef(me), ended) } : undefined} />
          {ended ? (
            <Group gap="xs" justify="space-between" p="xs" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 'var(--mantine-radius-sm)' }}>
              <Text size="sm" c="dimmed">
                Ended {isSet(r.ended_at) ? `${datetime(r.ended_at)}` : ''}{r.end_reason ? ` · ${r.end_reason}` : ''}
                {r.exit_code !== undefined ? ` · exit ${r.exit_code}` : ''}{duration ? ` · ran ${duration}` : ''}
              </Text>
              {mode !== 'replay' && <Button size="xs" variant="default" onClick={() => onMode('replay')}>Replay from start</Button>}
            </Group>
          ) : operator && !r.takeover && (
            // The safe-area padding has no effect yet: index.html has no viewport-fit=cover, so the page never extends under
            // the iPhone home indicator. It stays so the bar clears it once the viewport meta opts in.
            <form data-testid="run-message-bar" onSubmit={(e) => { e.preventDefault(); if (inputForm.state.values.text.trim()) void inputForm.handleSubmit() }}
              style={{ paddingBottom: 'env(safe-area-inset-bottom)' }}>
              <Group gap="xs" wrap="nowrap" align="flex-start">
                <inputForm.AppField name="text">
                  {(f) => <f.TextField flex={1} miw={0} size={narrow ? 'sm' : undefined}
                    // 16px on phones: iOS Safari zooms the page when an input with a smaller font gets focus.
                    styles={narrow ? { input: { fontSize: 16 } } : undefined}
                    placeholder={narrow ? `Message ${r.role}` : `Message ${r.role} (typed into its session at once; the agent acts on it when it can)`}
                    aria-label="Message the agent" />}
                </inputForm.AppField>
                <inputForm.Subscribe selector={(st) => st.values.text.trim() !== ''}>
                  {(has) => (
                    <>
                      {canAddItem && (
                        <Tooltip label="Add this text to the space's inbox instead of sending it to the agent">
                          {narrow ? (
                            <ActionIcon type="button" size="input-sm" variant="default" aria-label="Send as inbox item" disabled={!has} onClick={sendAsItem}>
                              <IconInbox size={16} />
                            </ActionIcon>
                          ) : (
                            <Button type="button" variant="default" leftSection={<IconInbox size={14} />} disabled={!has} onClick={sendAsItem}>Send as inbox item</Button>
                          )}
                        </Tooltip>
                      )}
                      {narrow ? (
                        <ActionIcon type="submit" size="input-sm" variant="filled" aria-label="Send" disabled={!has}>
                          <IconSend size={16} />
                        </ActionIcon>
                      ) : (
                        <Button type="submit" leftSection={<IconSend size={14} />} disabled={!has}>Send</Button>
                      )}
                    </>
                  )}
                </inputForm.Subscribe>
              </Group>
            </form>
          )}
        </Stack>
        {inspector && <Inspector spaceId={spaceId} run={r} now={now} />}
      </Box>
      {canAddItem && newItem.modal}
    </Stack>
  )
}

function Section({ title, children, right }: { title: string; children: ReactNode; right?: ReactNode }) {
  return (
    <Box py="xs" style={{ borderBottom: '1px solid var(--mantine-color-default-border)' }}>
      <Group justify="space-between" mb={4}>
        <Text size="xs" fw={600} c="dimmed" tt="uppercase">{title}</Text>
        {right}
      </Group>
      {children}
    </Box>
  )
}

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <Group gap="xs" wrap="nowrap" align="flex-start">
      <Text size="sm" c="dimmed" w={84} style={{ flexShrink: 0 }}>{label}</Text>
      <Box style={{ minWidth: 0, flex: 1 }}>{typeof children === 'string' ? <Text size="sm" style={{ wordBreak: 'break-word' }}>{children}</Text> : children}</Box>
    </Group>
  )
}

const n = (v: number) => v.toLocaleString('en-US')

/** The run's inspector: now, task, usage, placement, then the launch configuration and identifiers, collapsed. */
function Inspector({ spaceId, run: r, now }: { spaceId: string; run: Run; now: number }) {
  const queue = useQueue(spaceId)
  const nodes = useNodes()
  const accounts = useSpaceAccounts(spaceId)
  const human = useHumanActions(spaceId)
  const usage = useQuery({ queryKey: ['usage', spaceId, r.id], queryFn: async ({ signal }) =>
    unwrap(await api.GET('/spaces/{space_id}/runs/{run_id}/usage', { params: { path: { space_id: spaceId, run_id: r.id } }, signal })) })
  const task = (queue.data?.tasks ?? []).find((t) => t.assignee_run === r.id)
  const node = nodes.data?.find((x) => x.id === r.node_id)
  const account = (accounts.data ?? []).find((a) => a.account_id === r.launch.account_ref)
  const asking = (human.data?.items ?? []).filter((a) => a.requester_run === r.id && (a.status === 'open' || a.status === 'in_progress'))
  // Open waits come from their own state:'open' query (a space has at most 100, so it is complete); the unfiltered
  // listing is capped at the newest 500 and serves only the resolved ones.
  const openQuery = useEventWaits(spaceId, { state: 'open' })
  const eventWaits = useEventWaits(spaceId)
  const canControl = atLeast(roleIn(useMe().data, spaceId), 'operator') // run:control
  const openWaits = (openQuery.data ?? []).filter((w) => w.instance_id === r.instance_id)
  const resolvedWaits = (eventWaits.data ?? []).filter((w) => w.instance_id === r.instance_id && !isOpenWait(w))
  const u = usage.data
  const tokens = u?.known ? u.models.reduce((acc, m) => ({ inp: acc.inp + (m.input_tokens ?? 0), out: acc.out + (m.output_tokens ?? 0), cr: acc.cr + (m.cache_read_tokens ?? 0) }), { inp: 0, out: 0, cr: 0 }) : null
  const m = (r.manifest ?? {}) as Manifest
  return (
    <ScrollArea.Autosize mah="calc(100vh - 220px)" type="auto" style={{ border: '1px solid var(--mantine-color-default-border)', borderRadius: 'var(--mantine-radius-sm)' }}>
      <Box px="sm">
        <Section title="Now">
          <Stack gap={4}>
            <Row label="State">{runStateText(r, now)}</Row>
            {r.status && <Row label="Agent says">{r.status}{r.status_kind ? ` (${r.status_kind})` : ''}</Row>}
            <Row label="Turn">{r.turn > 0 ? String(r.turn) : 'none yet'}</Row>
            {runDuration(r, now) && <Row label={isEnded(r) ? 'Ran for' : 'Running'}>{runDuration(r, now)!}</Row>}
            {(asking.length > 0 || openWaits.length > 0) && (
              <Row label="Waiting">
                <Stack gap={6}>
                  {asking.length > 0 && <AnchorLink to="/spaces/$spaceId/human" params={{ spaceId }} size="sm" c="owlYellow">{asking.length} human action{asking.length > 1 ? 's' : ''} →</AnchorLink>}
                  {openWaits.map((w) => <WaitRow key={w.id} spaceId={spaceId} wait={w} canCancel={canControl} now={now} />)}
                </Stack>
              </Row>
            )}
            {resolvedWaits.length > 0 && (
              <Row label="Past waits">
                <Accordion variant="default" chevronPosition="right" styles={{ control: { paddingInline: 0 }, content: { paddingInline: 0 } }}>
                  <Accordion.Item value="waits">
                    <Accordion.Control><Text size="sm">{resolvedWaits.length} resolved</Text></Accordion.Control>
                    <Accordion.Panel>
                      <Stack gap={8} data-testid="resolved-waits">
                        {resolvedWaits.map((w) => <WaitRow key={w.id} spaceId={spaceId} wait={w} canCancel={false} now={now} />)}
                      </Stack>
                    </Accordion.Panel>
                  </Accordion.Item>
                </Accordion>
              </Row>
            )}
          </Stack>
        </Section>
        <Section title="Task">
          {task ? (
            <Stack gap={2}>
              <AnchorLink to="/spaces/$spaceId/queue" params={{ spaceId }} size="sm" fw={500}>{task.title}</AnchorLink>
              <Text size="xs" c="dimmed">{task.status} · {task.priority} priority · #{task.position} in the queue</Text>
            </Stack>
          ) : <Text size="sm" c="dimmed">No task: {r.kind === 'control' ? 'control coordinates the space' : `launched by ${r.created_by.replace(/^user:/, 'a user ')}`}.</Text>}
        </Section>
        <Section title="Usage" right={u?.known ? <Text size="xs" c="dimmed">{u.final ? 'from the transcript' : 'so far'}</Text> : undefined}>
          {!u ? <Text size="sm" c="dimmed">Loading…</Text> : !tokens ? <Text size="sm" c="dimmed">{u.note && !/no usage reported/i.test(u.note) ? `No usage reported yet: ${u.note}.` : 'No usage reported yet.'}</Text> : (
            <Stack gap={2}>
              <Text size="sm">{n(tokens.inp)} in · {n(tokens.out)} out</Text>
              <Text size="xs" c="dimmed">{n(tokens.cr)} cache read</Text>
              {u.estimate && <Text size="sm">≈ ${u.estimate.usd.toFixed(2)} <Text span size="xs" c="dimmed">estimate</Text></Text>}
            </Stack>
          )}
        </Section>
        <Section title="Placement">
          <Stack gap={4}>
            <Row label="Node">
              <AnchorLink to="/nodes" size="sm">{node?.name ?? r.node_id}</AnchorLink>
              {node && <Text span size="xs" c="dimmed"> · {node.connected ? 'connected' : 'offline'}</Text>}
            </Row>
            <Row label="Account">{account?.name ?? (r.launch.account_ref ? 'set at launch' : 'none')}</Row>
            {r.launch.worktree && (
              <Row label="Worktree">
                <Text size="sm" className="mono" style={{ wordBreak: 'break-all' }}>{r.launch.worktree.branch}</Text>
                <AnchorLink to="/spaces/$spaceId/repositories" params={{ spaceId }} size="xs">in {r.launch.worktree.repo}</AnchorLink>
              </Row>
            )}
            {r.launch.model && <Row label="Model">{r.launch.model}</Row>}
            {r.harness_version && <Row label="Version"><Text size="sm" className="mono">{runHarnessVersion(r)}</Text></Row>}
          </Stack>
        </Section>
        <Accordion variant="default" multiple chevronPosition="right" styles={{ control: { paddingInline: 0 }, content: { paddingInline: 0 } }}>
          <Accordion.Item value="launch">
            <Accordion.Control><Text size="xs" fw={600} c="dimmed" tt="uppercase">Launch and configuration</Text></Accordion.Control>
            <Accordion.Panel>
              <Stack gap={4}>
                <Row label="Launched by">{r.created_by}</Row>
                <Row label="Created">{datetime(r.created_at)}</Row>
                {isSet(r.started_at) && <Row label="Started">{datetime(r.started_at)}</Row>}
                {isSet(r.ended_at) && <Row label="Ended">{`${datetime(r.ended_at)}${r.end_reason ? ` (${r.end_reason})` : ''}`}</Row>}
                {isEnded(r) && r.exit_code !== undefined && <Row label="Exit code">{String(r.exit_code)}</Row>}
                {m.space_role && <Row label="Role">{`${m.space_role.name} r${m.space_role.revision}`}</Row>}
                {m.template && <Row label="Template">{`${m.template.slug} r${m.template.revision}`}</Row>}
                {m.profile && <Row label="Profile">{`${m.profile.slug} r${m.profile.revision}`}</Row>}
                {m.prompt && <Row label="Prompt">{`${m.prompt.slug} v${m.prompt.number}${m.prompt.pinned ? ' (pinned)' : ''}`}</Row>}
                {(m.skills?.length ?? 0) > 0 && <Row label="Skills">{m.skills!.map((s) => `${s.slug} v${s.number}`).join(', ')}</Row>}
                {(m.mcp_servers?.length ?? 0) > 0 && <Row label="MCP">{m.mcp_servers!.map((x) => x.slug).join(', ')}</Row>}
                {m.policy && <Row label="Permissions">{`up to ${m.policy.max_permission_mode}`}</Row>}
                {Object.entries(m.effective ?? {}).filter(([k]) => k !== 'system_text_sha256').map(([k, f]) => (
                  <Row key={k} label={k}><Text size="xs" className="mono" style={{ wordBreak: 'break-all' }}>{f.value} <Text span c="dimmed">({f.origin.replace('_', ' ')})</Text></Text></Row>
                ))}
                {m.dependencies && <Text size="xs" c="dimmed">{Object.entries(m.dependencies).filter(([, v]) => v !== '' && v !== undefined).map(([k, v]) => dependencyText(k, v)).join(' · ')}</Text>}
                {(m.skills_unavailable?.length ?? 0) > 0 && <Text size="xs" c="owlYellow">Not installed: {m.skills_unavailable!.join(', ')}</Text>}
              </Stack>
            </Accordion.Panel>
          </Accordion.Item>
          <Accordion.Item value="ids">
            <Accordion.Control><Text size="xs" fw={600} c="dimmed" tt="uppercase">Identifiers</Text></Accordion.Control>
            <Accordion.Panel>
              <Stack gap={4}>
                <Id label="Run" value={r.id} />
                <Id label="Instance" value={r.instance_id} />
                {r.session_id && <Id label="Session" value={r.session_id} />}
                {r.terminal_id && <Id label="Terminal" value={r.terminal_id} />}
                <Id label="Lease gen." value={String(r.generation)} />
              </Stack>
            </Accordion.Panel>
          </Accordion.Item>
        </Accordion>
      </Box>
    </ScrollArea.Autosize>
  )
}

function Id({ label, value }: { label: string; value: string }) {
  return (
    <Row label={label}>
      <Group gap={4} wrap="nowrap">
        <Text size="xs" className="mono" truncate>{value}</Text>
        <CopyButton value={value}>
          {({ copied, copy }) => (
            <ActionIcon size="sm" aria-label={`Copy ${label}`} onClick={copy}>{copied ? <IconCheck size={12} /> : <IconCopy size={12} />}</ActionIcon>
          )}
        </CopyButton>
      </Group>
    </Row>
  )
}

type Manifest = {
  effective?: Record<string, { value: string; origin: string }>
  prompt?: { slug: string; number: number; pinned: boolean; sha256: string }
  space_role?: { name: string; revision: number }
  template?: { slug: string; revision: number }
  profile?: { slug: string; revision: number }
  dependencies?: Record<string, Dependency>
  policy?: { version: number; max_permission_mode: string }
  skills?: { slug: string; number: number; pinned: boolean }[] | null
  skills_unavailable?: string[]
  mcp_servers?: { slug: string; version: number; tools?: string[] | null }[] | null
}
