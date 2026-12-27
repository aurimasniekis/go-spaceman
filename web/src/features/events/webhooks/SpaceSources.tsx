import { Alert, Badge, Button, Card, Code, Group, Stack, Table, Text, Title } from '@mantine/core'
import { useState } from 'react'
import type { SpaceWebhookSource } from '@/api/client'
import { useMe, useSpaceWebhookDeliveries, useSpaceWebhookSource, useSpaceWebhookSources } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { ErrorAlert } from '@/components/ErrorAlert'
import { SubscriptionModal } from '@/features/events/SubscriptionModal'
import { atLeast, hasGlobal, roleIn } from '@/lib/access'
import { ago, datetime } from '@/lib/format'
import { DeliveryTable } from './DeliveryTable'
import { focusableScroll } from './shared'

/** Enabled or not; of a space's own source also its last event. A granted source tells nothing of its events. */
function SourceBadge({ s }: { s: SpaceWebhookSource }) {
  return <Badge variant="light" color={s.enabled ? 'owlGreen' : 'gray'}>{s.enabled ? 'enabled' : 'disabled'}</Badge>
}

const lastEvent = (s: SpaceWebhookSource) =>
  !s.owned ? 'not shown for a granted source' : s.last_event_at ? `${ago(s.last_event_at)} (${datetime(s.last_event_at)})` : 'no event to show'

/** The webhook sources a space may use, read-only. */
export function SpaceSourcesTab({ spaceId }: { spaceId: string }) {
  const sources = useSpaceWebhookSources(spaceId)
  const admin = hasGlobal(useMe().data, 'admin')
  return (
    <Stack gap="sm">
      <Text size="sm" c="dimmed">GitLab webhook sources this space can subscribe to. Installation administrators create and change them.</Text>
      {admin && <AnchorLink to="/events" search={{ tab: 'webhooks' }} size="sm">Manage GitLab sources</AnchorLink>}
      <ErrorAlert error={sources.error} />
      {sources.isPending && <Text size="sm" c="dimmed" role="status">Loading sources…</Text>}
      {sources.isSuccess && (
        <Card p={0}>
          <Table.ScrollContainer minWidth={480} scrollAreaProps={focusableScroll}>
            <Table aria-label="GitLab webhook sources">
              <Table.Thead><Table.Tr><Table.Th>Name</Table.Th><Table.Th>Kind</Table.Th><Table.Th>State</Table.Th><Table.Th>Last event</Table.Th></Table.Tr></Table.Thead>
              <Table.Tbody>
                {sources.data.map((s) => (
                  <Table.Tr key={s.id}>
                    <Table.Td><AnchorLink to="/spaces/$spaceId/events/webhooks/$sourceId" params={{ spaceId, sourceId: s.id }} className="mono" size="sm" fw={500}>{s.name}</AnchorLink></Table.Td>
                    <Table.Td>{s.owned ? "This space's" : 'Granted'}</Table.Td>
                    <Table.Td><SourceBadge s={s} /></Table.Td>
                    <Table.Td><Text size="xs" c="dimmed">{!s.owned ? '—' : s.last_event_at ? ago(s.last_event_at) : 'no event to show'}</Text></Table.Td>
                  </Table.Tr>
                ))}
                {sources.data.length === 0 && <Table.Tr><Table.Td colSpan={4}><Text size="sm" c="dimmed" ta="center" p="md">No GitLab source reaches this space. An installation administrator creates one, or grants this space projects of one.</Text></Table.Td></Table.Tr>}
              </Table.Tbody>
            </Table>
          </Table.ScrollContainer>
        </Card>
      )}
    </Stack>
  )
}

/** One source as a space sees it. */
export function SpaceSourceDetail({ spaceId, sourceId }: { spaceId: string; sourceId: string }) {
  const source = useSpaceWebhookSource(spaceId, sourceId)
  const me = useMe().data
  const s = source.data
  const deliveries = useSpaceWebhookDeliveries(spaceId, sourceId, s?.owned === true)
  const [subscribing, setSubscribing] = useState(false)
  return (
    <Stack gap="md">
      <AnchorLink to="/spaces/$spaceId/events" params={{ spaceId }} search={{ tab: 'webhooks' }} size="sm">← All GitLab sources</AnchorLink>
      <ErrorAlert error={source.error} />
      {source.isPending && <Text size="sm" c="dimmed" role="status">Loading the source…</Text>}
      {s && !source.error && (
        <>
          <Group justify="space-between" wrap="wrap">
            <Group gap="xs"><Title order={3} className="mono">{s.name}</Title><SourceBadge s={s} /></Group>
            <Group gap="xs">
              {hasGlobal(me, 'admin') && <AnchorLink to="/events/webhooks/$sourceId" params={{ sourceId }} size="sm">Manage this source</AnchorLink>}
              {atLeast(roleIn(me, spaceId), 'operator') && s.enabled && <Button onClick={() => setSubscribing(true)}>Subscribe</Button>}
            </Group>
          </Group>
          {!s.enabled && <Alert color="gray" variant="light">This source is disabled: it accepts nothing from GitLab.</Alert>}
          <Card>
            <Stack gap="xs">
              <Text size="sm">GitLab: <span className="mono">{s.gitlab_url}</span></Text>
              <Text size="sm">Subscriptions use subjects that start with <Code>evt.gitlab.{s.source_key}.webhook.</Code></Text>
              <Text size="sm">Last event: {lastEvent(s)}</Text>
              {s.owned ? (
                <>
                  <Text size="sm">Authentication: {s.auth_mode === 'signing' ? 'signing token' : 'secret token (no replay protection)'}</Text>
                  <Text size="sm">Secret set: {datetime(s.secret_set_at)}{s.previous_secret_until ? `; the old one is accepted until ${datetime(s.previous_secret_until)}` : ''}</Text>
                  <Text size="sm">Allowed projects: {s.allowed_projects?.length ? <span className="mono">{s.allowed_projects.join(', ')}</span> : 'any'}</Text>
                  <Text size="sm">Allowed addresses: {s.allowed_addresses?.length ? <span className="mono">{s.allowed_addresses.join(', ')}</span> : 'any'}</Text>
                </>
              ) : (
                <Text size="sm">
                  Granted to this space: {(s.grants ?? []).map((g) => <Code key={g.path} mr={4}>{g.path}</Code>)}
                </Text>
              )}
            </Stack>
          </Card>
          {s.owned ? (
            <Stack gap="xs" component="section" aria-label="Recent events">
              <Title order={4} size="h5">Recent events</Title>
              <Text size="xs" c="dimmed">Confidential events are not listed here.</Text>
              <ErrorAlert error={deliveries.error} />
              {deliveries.data && <DeliveryTable deliveries={deliveries.data} counts empty="No event to show." />}
            </Stack>
          ) : (
            <Text size="sm" c="dimmed">The events of a granted source are listed per subscription, under its deliveries.</Text>
          )}
          {subscribing && <SubscriptionModal spaceId={spaceId} opened onClose={() => setSubscribing(false)} initialConnection={s.id} />}
        </>
      )}
    </Stack>
  )
}
