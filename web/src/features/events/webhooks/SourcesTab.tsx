import { Badge, Button, Card, Group, Table, Text } from '@mantine/core'
import { IconPlus } from '@tabler/icons-react'
import { useNavigate } from '@tanstack/react-router'
import { useState } from 'react'
import type { WebhookSecretOut } from '@/api/client'
import { useSpaces, useWebhookRequestsList, useWebhookSources } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { ErrorAlert } from '@/components/ErrorAlert'
import { ago, datetime } from '@/lib/format'
import { CreateSourceModal, SecretReveal } from './SourceModals'
import { sourceStatus } from './status'
import { focusableScroll } from './shared'

/** Every webhook source of the installation, for installation administrators. */
export function SourcesTab() {
  const sources = useWebhookSources()
  const spaces = useSpaces()
  const requests = useWebhookRequestsList((sources.data ?? []).map((s) => s.id))
  const navigate = useNavigate()
  const [creating, setCreating] = useState(false)
  const [reveal, setReveal] = useState<WebhookSecretOut | null>(null)
  const open = (id: string) => void navigate({ to: '/events/webhooks/$sourceId', params: { sourceId: id } })
  const spaceName = (id: string) => spaces.data?.find((s) => s.id === id)?.name ?? id
  return (
    <>
      <Group justify="space-between" mb="sm" wrap="wrap">
        <Text size="sm" c="dimmed" style={{ flex: '1 1 260px' }}>GitLab posts its events to a source; spaces subscribe to them with the GitLab templates.</Text>
        <Button leftSection={<IconPlus size={14} aria-hidden />} onClick={() => setCreating(true)}>Add GitLab source</Button>
      </Group>
      <ErrorAlert error={sources.error} />
      {sources.isPending && <Text size="sm" c="dimmed" role="status">Loading sources…</Text>}
      {sources.isSuccess && (
        <Card p={0}>
          <Table.ScrollContainer minWidth={620} scrollAreaProps={focusableScroll}>
            <Table aria-label="GitLab webhook sources">
              <Table.Thead>
                <Table.Tr><Table.Th>Name</Table.Th><Table.Th>Owner</Table.Th><Table.Th>GitLab</Table.Th><Table.Th>Status</Table.Th><Table.Th>Last event</Table.Th></Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {sources.data.map((s, i) => {
                  const status = sourceStatus(s, requests[i]?.data)
                  const label = status.label === 'waiting for the first event' ? 'no event yet' : status.label
                  return (
                    <Table.Tr key={s.id}>
                      <Table.Td><AnchorLink to="/events/webhooks/$sourceId" params={{ sourceId: s.id }} className="mono" size="sm" fw={500}>{s.name}</AnchorLink></Table.Td>
                      <Table.Td>{s.space_id ? spaceName(s.space_id) : 'Installation'}</Table.Td>
                      <Table.Td><Text size="xs" className="mono">{s.gitlab_url}</Text></Table.Td>
                      <Table.Td><Badge color={status.color} variant="light">{label}</Badge></Table.Td>
                      <Table.Td><Text size="xs" c="dimmed">{s.last_event_at ? <span title={datetime(s.last_event_at)}>{ago(s.last_event_at)}</span> : '—'}</Text></Table.Td>
                    </Table.Tr>
                  )
                })}
                {sources.data.length === 0 && <Table.Tr><Table.Td colSpan={5}><Text size="sm" c="dimmed" ta="center" p="md">No GitLab source yet. Add one, then add its address to a webhook in GitLab.</Text></Table.Td></Table.Tr>}
              </Table.Tbody>
            </Table>
          </Table.ScrollContainer>
        </Card>
      )}
      {creating && <CreateSourceModal onClose={() => setCreating(false)} onCreated={(out) => {
        setCreating(false)
        if (out.secret) setReveal(out)
        else if (out.source) open(out.source.id)
      }} />}
      {reveal && <SecretReveal out={reveal} title="Source created" onClose={() => { const id = reveal.source?.id; setReveal(null); if (id) open(id) }} />}
    </>
  )
}
