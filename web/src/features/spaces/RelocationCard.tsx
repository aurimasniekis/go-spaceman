import { Alert, Badge, Button, Card, Group, List, Stack, Table, Text, Tooltip } from '@mantine/core'
import { useQueryClient } from '@tanstack/react-query'
import { api, unwrap, type Relocation } from '@/api/client'
import { keys, useNodes, useRelocation, useRelocations, useSpace } from '@/api/queries'
import { ago, datetime } from '@/lib/format'
import { notifyError, notifyOk } from '@/lib/notify'

const STEPS = ['draining', 'checking', 'exporting', 'preparing_destination', 'finalizing', 'done'] as const

const stateColor: Record<Relocation['state'], string> = {
  requested: 'gray',
  draining: 'owlYellow',
  checking: 'owlYellow',
  blocked: 'owlRed',
  exporting: 'owlYellow',
  preparing_destination: 'owlYellow',
  finalizing: 'owlYellow',
  done: 'owlGreen',
  checked: 'owlBlue',
  failed: 'owlRed',
  cancelled: 'gray',
}

export const relocationLabel = (s: Relocation['state']) => s.replace('_', ' ')

/** What is not carried (ADR-0037), said before anything moves: the inspection reads what Git lists, never ignored files. */
export function RelocationNotChecked() {
  return (
    <Text size="sm">
      Not checked and not carried: files Git ignores, and Git repositories inside ignored folders (a check names the ones it finds). They stay in
      the source folder and are deleted with it.
    </Text>
  )
}

/** The source's inspection: what a clean relocation would lose (exportable) and what stops it. */
export function RelocationReport({ r }: { r: Relocation }) {
  const repos = r.report?.repositories ?? []
  return (
    <Stack gap="xs">
      <Group gap="xs">
        <Text size="sm" fw={500}>Precheck</Text>
        {r.report && <Text size="xs" c="dimmed">inspected {ago(r.report.checked_at)}</Text>}
        {r.report && <Badge variant="outline" color={r.report.flushed ? 'owlGreen' : 'owlYellow'}>{r.report.flushed ? 'memory and uploads synced' : 'sync incomplete'}</Badge>}
      </Group>
      {repos.length > 0 && (
        <Table withTableBorder>
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Repository</Table.Th>
              <Table.Th>Branch</Table.Th>
              <Table.Th>Changed</Table.Th>
              <Table.Th>Untracked</Table.Th>
              <Table.Th>Unpushed</Table.Th>
              <Table.Th>Stashes</Table.Th>
              <Table.Th>Worktrees</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {repos.map((x) => (
              <Table.Tr key={x.path}>
                <Table.Td className="mono">{x.path}</Table.Td>
                <Table.Td className="mono">{x.branch || (x.head ? `${x.head.slice(0, 8)} (detached)` : '—')}</Table.Td>
                <Table.Td>{x.dirty}</Table.Td>
                <Table.Td>{x.untracked}</Table.Td>
                <Table.Td>{(x.branches ?? []).reduce((n, b) => n + b.unpushed, 0) + x.detached_unpushed}</Table.Td>
                <Table.Td>{x.stashes}</Table.Td>
                <Table.Td>{(x.worktrees ?? []).length}</Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      )}
      {r.report && repos.length === 0 && <Text size="sm" c="dimmed">No repositories in the space folder.</Text>}
      {r.report && r.issues.every((i) => i.note) && <Text size="sm" c="owlGreen">Clean: everything the check covers is pushed and synced.</Text>}
      {r.issues.length > 0 && (
        <List size="sm" spacing={2}>
          {r.issues.map((i, n) => (
            <List.Item key={n}>
              <Badge size="xs" mr={6} color={i.note ? 'gray' : i.exportable ? 'owlYellow' : 'owlRed'}>{i.code.replace('_', ' ')}</Badge>
              {i.path && <Text span className="mono" size="sm">{i.path}: </Text>}
              {i.detail}
              {!i.exportable && !i.note && <Text span size="xs" c="dimmed"> (blocks until resolved)</Text>}
            </List.Item>
          ))}
        </List>
      )}
      {r.report && <RelocationNotChecked />}
      {(r.report?.instances ?? []).length > 0 && (
        <Text size="xs" c="dimmed">{r.report!.instances.length} native harness session folder(s) stay on the source: fresh session, project continuity only.</Text>
      )}
    </Stack>
  )
}

/** Problems the destination hit that did not stop the preparation (for example Git LFS files left as pointers), per repository. */
export function RelocationWarnings({ r }: { r: Relocation }) {
  const items = (r.prepared?.repos ?? []).flatMap((x) => (x.warnings ?? []).map((text) => ({ path: x.path, text })))
  if (items.length === 0) return null
  return (
    <Stack gap={2} role="alert" aria-label="Relocation warnings">
      <Badge size="xs" color="owlYellow" w="fit-content">warnings</Badge>
      <List size="sm" spacing={2}>
        {items.map((i, n) => (
          <List.Item key={n}>
            <Text span className="mono" size="sm">{i.path}: </Text>
            <Text span size="sm" style={{ whiteSpace: 'pre-wrap' }}>{i.text}</Text>
          </List.Item>
        ))}
      </List>
    </Stack>
  )
}

/** Source states with a folder or a retained copy that can still be deleted. */
const releasable = ['retained', 'pending', 'unreachable']

/** Asks for a source folder to be released and refreshes what shows it. */
function useReleaseSource(spaceId: string) {
  const qc = useQueryClient()
  return async (id: string, done: string, failed = 'Could not delete the source folder') => {
    try {
      unwrap(await api.POST('/spaces/{space_id}/relocation/release', { params: { path: { space_id: spaceId }, query: { relocation_id: id } } }))
      notifyOk(done)
    } catch (e) {
      notifyError(e, failed)
    }
    void qc.invalidateQueries({ queryKey: keys.relocation(spaceId) })  }
}

const askAgain = ' Ask the node again to clear this entry; only a retained copy of that move is deleted.'

/** What a release will do: after a restore of central, a folder that was never moved aside is not touched. */
const releaseNotice = (r: Relocation) =>
  r.restored_since && r.source_state !== 'retained' ? 'Central was restored since that move, so only a retained copy is deleted' : 'The source folder will be deleted'

/** A source folder the node left in place: where it is and what to do, which depends on whether the space came back. */
function KeptSource({ spaceId, r, canMove }: { spaceId: string; r: Relocation; canMove: boolean }) {
  const space = useSpace(spaceId).data
  const all = useRelocations(spaceId).data
  const node = useNodes().data?.find((n) => n.id === r.source_node_id)?.name ?? r.source_node_id
  const release = useReleaseSource(spaceId)
  // Central's own rule (CountLaterReturns): after a return, asking again touches only the retained copy.
  const cameBack = all?.items?.some((l) => l.state === 'done' && l.destination_node_id === r.source_node_id && (l.generation_after ?? 0) > (r.generation_after ?? 0))
  const thereNow = space?.node_id === r.source_node_id || space?.desired_node_id === r.source_node_id
  return (
    <Stack gap={4}>
      <Text size="sm">
        {node}: kept, moved {ago(r.finished_at ?? r.created_at)}. The node left the source folder in place.
      </Text>
      {space && all && (
        <>
          <Text size="xs" c="dimmed">
            Under the node agent's data directory: <span className="mono">spaces/{space.workdir}</span>, <span className="mono">memory/{space.id}</span>,{' '}
            <span className="mono">automemory/{space.id}</span>
          </Text>
          <Text size="xs" c="dimmed">
            {cameBack
              ? `The space came back to this node after that move, so don't delete these folders by hand: they may hold newer work.${canMove ? askAgain : ''}`
              : thereNow
                ? "The space is on this node, or on its way there: don't delete these folders."
                : r.restored_since
                  ? `Central was restored from a backup after that move, so the space may have come back to this node since without central knowing. Look into these folders on the node before you delete anything: they may hold newer work.${canMove ? askAgain : ''}`
                  : `The node can't tell that they are the copy this move left. If you need nothing from them, delete them on the node by hand${canMove ? ', then ask the node again to clear this entry' : ''}.`}
          </Text>
        </>
      )}
      {canMove && (
        <Button size="xs" variant="default" w="fit-content" onClick={() => void release(r.id, 'The node was asked again', 'Could not ask the node again')}>Ask the node again</Button>
      )}
    </Stack>
  )
}

/** A relocation that a restore of central ended: both nodes keep their folders, and either may hold the newest work. */
const endedByRestore = (r: Relocation) => r.state === 'cancelled' && r.source_state === 'kept'

function RestoredFolders({ spaceId, r, canMove }: { spaceId: string; r: Relocation; canMove: boolean }) {
  const space = useSpace(spaceId).data
  const nodes = useNodes().data
  const release = useReleaseSource(spaceId)
  const name = (id: string) => nodes?.find((n) => n.id === id)?.name ?? id
  const newer = space?.newer_node_ids?.[0]
  return (
    <Stack gap={4}>
      <Text size="sm">
        {name(r.source_node_id)} → {name(r.destination_node_id)}: ended by a restore, requested {ago(r.created_at)}. Both nodes keep their folders.
      </Text>
      {space && (
        <>
          <Text size="xs" c="dimmed">
            Under each node agent's data directory: <span className="mono">spaces/{space.workdir}</span>, <span className="mono">memory/{space.id}</span>,{' '}
            <span className="mono">automemory/{space.id}</span>, and copies under <span className="mono">retained/</span> whose names start with{' '}
            <span className="mono">{space.workdir}</span>
          </Text>
          <Text size="xs" c="dimmed">
            Central was restored from a backup taken during this relocation, so it doesn't know how the move ended or what came after it.{' '}
            {newer ? `${name(newer)} had the space last before the restore. ` : ''}
            Look into the folders on both nodes before you delete anything: either may hold the newest work.
          </Text>
        </>
      )}
      {canMove && (
        <Button size="xs" variant="default" w="fit-content" onClick={() => void release(r.id, 'Entry cleared; no folder was touched', 'Could not clear the entry')}>
          I looked into them: clear this entry
        </Button>
      )}
    </Stack>
  )
}

/** Says which other nodes than the space's own probably hold newer work, as they reported after a restore. */
export function NewerNodeAlert({ spaceId, canMove }: { spaceId: string; canMove: boolean }) {
  const space = useSpace(spaceId).data
  const nodes = useNodes().data
  const qc = useQueryClient()
  const ids = space?.newer_node_ids ?? []
  if (!space || ids.length === 0) return null
  const name = (id: string) => nodes?.find((n) => n.id === id)?.name ?? id
  const newer = ids.map(name).join(' or ')
  const dismiss = async (id: string) => {
    try {
      unwrap(await api.POST('/spaces/{space_id}/newer-work/dismiss', { params: { path: { space_id: spaceId } }, body: { node_ids: [id] } }))
      notifyOk('Note dismissed; no folder was touched')
    } catch (e) {
      notifyError(e, 'Could not dismiss the note')
    }
    void qc.invalidateQueries({ queryKey: keys.space(spaceId) })
  }
  return (
    <Alert color="owlRed" title={`Newer work is probably on ${newer}`}>
      Central was restored from a backup, and {newer} had this space after that backup was taken{ids.length > 1 && ` (${name(ids[0]!)} reports having had it last)`}. The
      space is on {name(space.node_id)} now, as in the backup. Before you resume it, look into <span className="mono">spaces/{space.workdir}</span> under
      the data directory of that node's agent, and push or copy what you need. A relocation to that node doesn't use that folder: it puts it aside
      under <span className="mono">retained/</span>.
      {canMove && ids.map((id) => (
        <Button key={id} size="xs" variant="default" display="block" mt="xs" onClick={() => void dismiss(id)}>
          {ids.length > 1 ? `I have what I need from ${name(id)}: dismiss` : 'I have what I need: dismiss'}
        </Button>
      ))}
    </Alert>
  )
}

/** Source folders that earlier relocations left and that are still there: a newer relocation or a precheck doesn't hide them. */
export function EarlierSources({ spaceId, canMove }: { spaceId: string; canMove: boolean }) {
  const all = useRelocations(spaceId)
  const latest = useRelocation(spaceId).data
  const nodes = useNodes()
  const release = useReleaseSource(spaceId)
  const shown = latest?.mode === 'precheck' ? undefined : latest?.id // the card shows no precheck
  const left = (all.data?.items ?? []).filter((r) => r.id !== shown && (endedByRestore(r) || (r.state === 'done' && [...releasable, 'kept'].includes(r.source_state ?? ''))))
  if (left.length === 0) return null
  return (
    <Card mb="md" withBorder>
      <Stack gap="xs">
        <Text fw={600}>Folders left by earlier relocations</Text>
        {left.map((r) => endedByRestore(r) ? <RestoredFolders key={r.id} spaceId={spaceId} r={r} canMove={canMove} /> : r.source_state === 'kept' ? <KeptSource key={r.id} spaceId={spaceId} r={r} canMove={canMove} /> : (
          <Group key={r.id} justify="space-between">
            <Text size="sm">
              {nodes.data?.find((n) => n.id === r.source_node_id)?.name ?? r.source_node_id}: {r.source_state}
              {r.retain_until ? ` until ${datetime(r.retain_until)}` : ''}, moved {ago(r.finished_at ?? r.created_at)}
            </Text>
            {canMove && <Button size="xs" variant="default" onClick={() => void release(r.id, releaseNotice(r))}>Delete this source folder</Button>}
          </Group>
        ))}
      </Stack>
    </Card>
  )
}

/** The space's relocation in progress or its latest one, with progress, the report and the operator's choices. */
export function RelocationCard({ spaceId, canMove }: { spaceId: string; canMove: boolean }) {
  const qc = useQueryClient()
  const rel = useRelocation(spaceId)
  const nodes = useNodes()
  const r = rel.data
  if (!r || r.mode === 'precheck') return null
  const name = (id: string) => nodes.data?.find((n) => n.id === id)?.name ?? id
  const active = !['done', 'failed', 'cancelled', 'checked'].includes(r.state)
  const act = async (what: 'retry' | 'cancel' | 'release', body?: { dirty_state?: 'refuse' | 'export' }) => {
    try {
      const params = { path: { space_id: spaceId } }
      const next =
        what === 'retry'
          ? unwrap(await api.POST('/spaces/{space_id}/relocation/retry', { params, body: { ...body, version: r.version } }))
          : what === 'cancel'
            ? unwrap(await api.POST('/spaces/{space_id}/relocation/cancel', { params }))
            : unwrap(await api.POST('/spaces/{space_id}/relocation/release', { params: { ...params, query: { relocation_id: r.id } } }))
      qc.setQueryData(keys.relocation(spaceId), next)
      notifyOk(what === 'cancel' ? 'Relocation cancelled' : what === 'release' ? releaseNotice(r) : 'Relocation resumed')
    } catch (e) {
      notifyError(e, 'Could not change the relocation')
      void qc.invalidateQueries({ queryKey: keys.relocation(spaceId) })
    }
  }
  const step = STEPS.indexOf(r.state as (typeof STEPS)[number])
  return (
    <Card mb="md" withBorder>
      <Stack gap="xs">
        <Group justify="space-between">
          <Group gap="xs">
            <Text fw={600}>Relocation</Text>
            <Badge color={stateColor[r.state]}>{relocationLabel(r.state)}</Badge>
            {r.mode === 'source_unavailable' && <Badge color="owlRed" variant="outline">source unavailable</Badge>}
            <Text size="sm">{name(r.source_node_id)} → {name(r.destination_node_id)}</Text>
            <Tooltip label={datetime(r.created_at)}><Text size="xs" c="dimmed">requested {ago(r.created_at)}</Text></Tooltip>
          </Group>
          {canMove && (
            <Group gap="xs">
              {r.state === 'blocked' && r.dirty_state === 'refuse' && r.issues.some((i) => i.exportable) && !r.issues.some((i) => !i.exportable && !i.note) && (
                <Button size="xs" onClick={() => void act('retry', { dirty_state: 'export' })}>Export and continue</Button>
              )}
              {r.state === 'blocked' && <Button size="xs" variant="default" onClick={() => void act('retry')}>Retry</Button>}
              {active && r.state !== 'finalizing' && <Button size="xs" variant="default" color="owlRed" onClick={() => void act('cancel')}>Cancel</Button>}
              {r.state === 'done' && releasable.includes(r.source_state ?? '') && (
                <Button size="xs" variant="default" onClick={() => void act('release')}>Delete the retained source folder</Button>
              )}
            </Group>
          )}
        </Group>
        {active && step >= 0 && (
          <Group gap={4}>
            {STEPS.map((s, i) => (
              <Badge key={s} size="xs" variant={i <= step ? 'filled' : 'outline'} color={i < step ? 'owlGreen' : i === step ? 'owlYellow' : 'gray'}>{relocationLabel(s)}</Badge>
            ))}
          </Group>
        )}
        {r.error && <Text size="sm" c={r.state === 'done' ? undefined : 'owlRed'}>{r.error}</Text>}
        <RelocationWarnings r={r} />
        {r.mode === 'clean' && (r.report || r.issues.length > 0) && <RelocationReport r={r} />}
        {r.loss && (
          <Stack gap={2}>
            <Text size="sm">{r.loss.statement}</Text>
            <List size="xs">
              {r.loss.unknown.map((u) => <List.Item key={u}>{u}</List.Item>)}
              {r.loss.memory.filter((m) => m.pending || m.local_commits > 0 || m.uncheckpointed > 0).map((m) => (
                <List.Item key={m.role}>memory {m.role}: {m.local_commits} commit(s) and {m.uncheckpointed} file(s) not acknowledged at the last report</List.Item>
              ))}
              {r.loss.runs.length > 0 && <List.Item>{r.loss.runs.length} run(s) on the source marked lost</List.Item>}
            </List>
            {r.acknowledgement && <Text size="xs" c="dimmed">Acknowledged: “{r.acknowledgement}”</Text>}
          </Stack>
        )}
        {r.state === 'done' && (
          <Text size="xs" c="dimmed">
            Lease generation {r.generation_before} → {r.generation_after}. Source folder: {r.source_state || 'pending'}
            {r.retain_until ? ` until ${datetime(r.retain_until)}` : ''}. {r.continuity.label}.
          </Text>
        )}
        {endedByRestore(r) && <RestoredFolders spaceId={spaceId} r={r} canMove={canMove} />}
        {r.state === 'done' && r.source_state === 'kept' && <KeptSource spaceId={spaceId} r={r} canMove={canMove} />}
      </Stack>
    </Card>
  )
}
