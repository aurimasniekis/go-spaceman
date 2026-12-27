import { Alert, Button, Card, Group, Modal, Stack, Switch, Text } from '@mantine/core'
import { useState } from 'react'
import type { Subscription } from '@/api/client'
import { useSpaceWebhookSources, useTemplates } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { ago } from '@/lib/format'
import { CONFIDENTIAL_RISK, useReturnFocus } from './shared'

export interface Change {
  include_confidential?: boolean
  template_version_id?: string
}

/** Writes one change of the subscription on top of the given version (If-Match). */
export type ApplyChange = (change: Change, message: string, version: number) => Promise<void>

/** What a subscription on a GitLab source says about it, and its confidential setting. */
export function WebhookState({ spaceId, sub, canWrite, admin, apply }: { spaceId: string; sub: Subscription; canWrite: boolean; admin: boolean; apply: ApplyChange }) {
  const sources = useSpaceWebhookSources(spaceId)
  const source = sources.data?.find((s) => s.id === sub.connection_id)
  // The version the administrator confirmed on, so a change made meanwhile is refused.
  const [confirming, setConfirming] = useState<number | null>(null)
  const hook = sub.webhook
  if (!hook) return null
  // Turning it on needs an installation administrator; turning it off needs write access only.
  const canChange = sub.include_confidential ? canWrite : admin
  return (
    <Stack gap="sm">
      {!hook.access && (
        <Alert color="owlRed" title="This space may not use the source any more">The grant was removed, so this subscription receives nothing.</Alert>
      )}
      <Card>
        <Stack gap="xs">
          <Text size="sm">
            GitLab source: {source
              ? <AnchorLink to="/spaces/$spaceId/events/webhooks/$sourceId" params={{ spaceId, sourceId: source.id }} className="mono" size="sm">{source.name}</AnchorLink>
              : 'not available to this space'}
          </Text>
          {hook.access && (
            <Text size="sm">
              {hook.waiting} waiting to be processed, {hook.expired} expired unprocessed{hook.last_expired_at ? ` (last ${ago(hook.last_expired_at)})` : ''}
            </Text>
          )}
          {canChange ? (
            <Switch label="Include confidential issues and comments" checked={sub.include_confidential}
              onChange={(e) => {
                if (e.currentTarget.checked) setConfirming(sub.version)
                else void apply({ include_confidential: false }, 'Confidential events are left out now', sub.version)
              }} />
          ) : (
            <Text size="sm">Confidential issues and comments: {sub.include_confidential ? 'included' : 'left out'}</Text>
          )}
        </Stack>
      </Card>
      {confirming !== null && (
        <ConfirmConfidential onClose={() => setConfirming(null)} onConfirm={() => { setConfirming(null); void apply({ include_confidential: true }, 'Confidential events are included now', confirming) }} />
      )}
    </Stack>
  )
}

/**
 * A following subscription with confidential events is held at its version when a newer one is published, until an
 * installation administrator moves it. The administrator moves it to exactly the version shown, on top of the
 * subscription version shown.
 */
export function VersionWaiting({ sub, admin, apply }: { sub: Subscription; admin: boolean; apply: ApplyChange }) {
  const templates = useTemplates()
  const [seen, setSeen] = useState<{ version: number; id: string; etag: number } | null>(null)
  const waiting = sub.version_waiting_for_admin
  const target = templates.data?.find((t) => t.id === sub.template?.template_id)?.versions.find((v) => v.version === waiting && v.status === 'published')
  if (!waiting) return null
  return (
    <Alert color="owlYellow" title={`Version ${waiting} waits for an installation administrator`}>
      <Stack gap="xs" align="flex-start">
        <Text size="sm">
          This subscription includes confidential events, so it does not follow new template versions by itself. An installation
          administrator can move it to the new version.
        </Text>
        {admin && target && <Button size="xs" variant="default" onClick={() => setSeen({ version: waiting, id: target.id, etag: sub.version })}>Move to version {waiting}</Button>}
      </Stack>
      {seen && (
        <ConfirmMove version={seen.version} slug={sub.template?.template_slug} onClose={() => setSeen(null)}
          onMove={() => { setSeen(null); void apply({ template_version_id: seen.id }, `Moved to version ${seen.version}`, seen.etag) }} />
      )}
    </Alert>
  )
}

function ConfirmConfidential({ onClose, onConfirm }: { onClose: () => void; onConfirm: () => void }) {
  useReturnFocus()
  return (
    <Modal opened onClose={onClose} title="Include confidential events?" closeButtonProps={{ 'aria-label': 'Close' }}>
      <Stack gap="sm">
        <Alert color="owlRed" title="Confidential content will reach this space">{CONFIDENTIAL_RISK}</Alert>
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button color="owlRed" onClick={onConfirm}>Include them</Button>
        </Group>
      </Stack>
    </Modal>
  )
}

function ConfirmMove({ version, slug, onClose, onMove }: { version: number; slug?: string; onClose: () => void; onMove: () => void }) {
  useReturnFocus()
  return (
    <Modal opened onClose={onClose} title={`Move to version ${version}?`} closeButtonProps={{ 'aria-label': 'Close' }}>
      <Stack gap="sm">
        <Text size="sm">
          The subscription then uses version {version} of <span className="mono">{slug}</span>, with confidential events still included.
          Check what that version puts into the inbox first.
        </Text>
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button onClick={onMove}>Move</Button>
        </Group>
      </Stack>
    </Modal>
  )
}
