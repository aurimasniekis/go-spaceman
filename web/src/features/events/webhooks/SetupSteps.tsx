import { Badge, Code, Group, List, Stack, Text } from '@mantine/core'
import type { Delivery, Subscription, WebhookGrant, WebhookRequestCount, WebhookSource } from '@/api/client'
import { useSpaceDeliveriesList, useSpaces, useSpaceSubscriptionsList } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { HookAddress } from './shared'
import { accepted } from './status'

const ARRIVED = new Set<Delivery['outcome']>(['accepted', 'duplicate', 'replayed'])

export interface Progress {
  /** False until what the steps depend on has been read. */
  known: boolean
  requested: boolean
  granted: boolean
  spaces: string[]
  subscriptions: Subscription[]
  /** A subscription an event reached, whatever its filters then did. */
  reached?: Subscription
  /** The subscription one of its latest events reached the inbox through. */
  inboxed?: Subscription
  filtered: boolean
  quarantined: boolean
}

/** How far a source is set up, from what the API says. */
export function useSetupProgress(source: WebhookSource, requests: WebhookRequestCount[], grants: WebhookGrant[] | undefined): Progress {
  const spaces = source.space_id ? [source.space_id] : [...new Set((grants ?? []).map((g) => g.space_id))]
  const lists = useSpaceSubscriptionsList(spaces)
  const subscriptions = lists.flatMap((l) => l.data ?? []).filter((s) => s.connection_id === source.id)
  const deliveries = useSpaceDeliveriesList(subscriptions)
  const outcomes = deliveries.flatMap((d) => d.data ?? []).map((d) => d.outcome)
  // Delivery rows are limited and removed after a while, so "reached" rests on the subscription's own time. An event in
  // quarantine does not set that time, but it has a row.
  const reached = subscriptions.find((s, i) => !!s.last_event_at || !!deliveries[i]?.data?.length)
  const inboxed = subscriptions.find((_, i) => deliveries[i]?.data?.some((d) => ARRIVED.has(d.outcome)))
  return {
    known: (!!source.space_id || grants !== undefined) && [...lists, ...deliveries].every((q) => !q.isPending),
    requested: !!source.last_event_at || requests.some((r) => accepted(r.result)),
    granted: spaces.length > 0,
    spaces,
    subscriptions,
    reached,
    inboxed,
    filtered: !inboxed && outcomes.includes('filtered'),
    quarantined: !inboxed && outcomes.includes('quarantined'),
  }
}

/** Why none of the latest events reached the inbox, where the deliveries say so. */
export function NotInInbox({ progress: p }: { progress: Progress }) {
  if (p.filtered) {
    return (
      <Text size="sm">
        An event reached the subscription, but its filters left it out. GitLab’s test repeats your latest item, whose action
        the template may not keep: open or comment on a merge request instead.
      </Text>
    )
  }
  if (p.quarantined) return <Text size="sm">An event reached the subscription but is in its quarantine. Open the subscription to see why.</Text>
  return null
}

function Step({ title, done, children }: { title: string; done: boolean; children: React.ReactNode }) {
  return (
    <List.Item>
      <Group gap="xs" component="span">
        <Text size="sm" fw={600} component="span">{title}</Text>
        <Badge size="sm" variant="light" color={done ? 'owlGreen' : 'gray'}>{done ? 'done' : 'to do'}</Badge>
      </Group>
      <Stack gap={4} mt={4}>{children}</Stack>
    </List.Item>
  )
}

/** The steps from a new source to a space that receives its events, in the order an administrator follows them. */
export function SetupSteps({ source, progress: p }: { source: WebhookSource; progress: Progress }) {
  const spaces = useSpaces()
  const spaceName = (id: string) => spaces.data?.find((s) => s.id === id)?.name ?? id
  return (
    <List type="ordered" size="sm" spacing="md" withPadding>
      <Step title="Add the webhook in GitLab" done={p.requested}>
        <Text size="sm">
          In GitLab, open the group or project, then <b>Settings → Webhooks → Add new webhook</b>, or go back to the form you
          already have open. Paste the address into <b>URL</b>.
        </Text>
        <HookAddress url={source.url} hookId={source.hook_id} />
        {source.auth_mode === 'signing' ? (
          <Text size="sm">
            The webhook must sign with this source’s token. A token you generated in this form and pasted here is already in
            place. A secret that SpaceMan generated cannot be entered in the form: set it as <Code>signing_token</Code> with
            GitLab’s API or Terraform.
          </Text>
        ) : (
          <Text size="sm">
            Paste the secret SpaceMan showed into <b>Secret token</b>. Lost it? Use <b>Replace secret</b> to get a new one.
          </Text>
        )}
        <Text size="sm">
          Under <b>Trigger</b>, tick <b>Merge request events</b>, <b>Comments</b>, <b>Work item events</b> (older GitLab:{' '}
          <b>Issues events</b>), <b>Releases events</b>, <b>Pipeline events</b>, <b>Job events</b> and <b>Deployment events</b>.
          Subscriptions keep only failed pipelines, jobs and deployments unless they ask for more. Tick <b>Push events</b> and{' '}
          <b>Tag push events</b> only for the push and tag templates, and <b>Confidential comments</b> and{' '}
          <b>Confidential work item events</b> only for a subscription that includes confidential events.
        </Text>
        <Text size="sm">
          Keep SSL verification on, and where GitLab offers it turn on <b>Log successful deliveries</b>, without which a lost
          event cannot be resent. Then save the webhook.
        </Text>
      </Step>
      {!source.space_id && (
        <Step title="Grant a project or group to a space" done={p.granted}>
          <Text size="sm">No space receives anything from this source without a grant. Add one under <b>Grants</b> below.</Text>
        </Step>
      )}
      <Step title="Subscribe in that space" done={p.subscriptions.length > 0}>
        <Text size="sm">Open the source in the space and press <b>Subscribe</b>.</Text>
        {p.spaces.map((id) => (
          <AnchorLink key={id} to="/spaces/$spaceId/events/webhooks/$sourceId" params={{ spaceId: id, sourceId: source.id }} size="sm">
            Subscribe in {spaceName(id)}
          </AnchorLink>
        ))}
      </Step>
      <Step title="Send a test event" done={p.requested}>
        <Text size="sm">
          Use the webhook’s <b>Test</b> menu in GitLab. GitLab’s own success mark does not prove that SpaceMan received it.
        </Text>
      </Step>
      <Step title="The event reaches the subscription" done={!!p.reached}>
        <NotInInbox progress={p} />
        {p.inboxed ? (
          <AnchorLink to="/spaces/$spaceId/events/$subscriptionId" params={{ spaceId: p.inboxed.space_id, subscriptionId: p.inboxed.id }} size="sm">
            See what arrived through {p.inboxed.name}
          </AnchorLink>
        ) : p.reached ? (
          <AnchorLink to="/spaces/$spaceId/events/$subscriptionId" params={{ spaceId: p.reached.space_id, subscriptionId: p.reached.id }} size="sm">
            Open {p.reached.name}
          </AnchorLink>
        ) : !p.filtered && !p.quarantined && (
          <Text size="sm">
            What its filters keep appears in the space’s inbox. An event sent before the grant and the subscription existed
            is not delivered later: send another. Confidential issues and comments are left out unless the subscription
            includes them.
          </Text>
        )}
      </Step>
    </List>
  )
}
