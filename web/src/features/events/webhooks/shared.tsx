import { ActionIcon, Alert, Code, CopyButton, Group, List, Stack, Text, Tooltip } from '@mantine/core'
import { IconCheck, IconCopy } from '@tabler/icons-react'
import { setWarning, useWarning } from './warnings'

/** Lets a keyboard user scroll a table that is wider than a phone. */
export const focusableScroll = { viewportProps: { tabIndex: 0 } }

export const nameRe = /^[a-z0-9][a-z0-9-]{1,62}$/

export const SIGNING_ADDRESSES =
  'Recommended: without an address list, someone who learns the hook ID can hold the source’s body slots and stop a sender that SpaceMan has not yet verified.'
export const SECRET_TOKEN_RISK =
  'Secret-token mode has no replay protection: whoever sees one request can resend it or forge others until the secret is replaced. Use it only for GitLab older than 19.0; it needs an https public address, and an allowed-addresses list is advised.'
export const TRUST_BOUNDARY =
  'One source is one trust boundary: whoever holds its secret can forge events for every project it covers. An installation source that feeds several spaces should have one webhook, on the group; give a project whose maintainers must not affect the others its own source.'
export const CONFIDENTIAL_RISK =
  'Confidential issues and confidential or internal comments become inbox items of this space, with their text, readable by everyone who can read the inbox and by its agents.'

/** A value to copy, with a named copy button. */
export function CopyField({ label, value }: { label: string; value: string }) {
  return (
    <Stack gap={2}>
      <Text size="sm" fw={500}>{label}</Text>
      <Group gap="xs" wrap="nowrap" align="flex-start">
        <Code block className="mono" style={{ flex: 1, minWidth: 0, wordBreak: 'break-all', whiteSpace: 'pre-wrap' }}>{value}</Code>
        <CopyButton value={value}>
          {({ copied, copy }) => (
            <Tooltip label={copied ? 'Copied' : 'Copy'}>
              <ActionIcon variant="light" size="lg" onClick={copy} aria-label={copied ? `${label} copied` : `Copy ${label}`}>
                {copied ? <IconCheck size={16} aria-hidden /> : <IconCopy size={16} aria-hidden />}
              </ActionIcon>
            </Tooltip>
          )}
        </CopyButton>
      </Group>
    </Stack>
  )
}

/** The address GitLab posts to, or which setting is missing for SpaceMan to know it. */
export function HookAddress({ url, hookId }: { url: string | null; hookId?: string }) {
  if (url) return <CopyField label="Webhook URL" value={url} />
  return (
    <Alert color="owlYellow" title="The full address is unknown">
      <Stack gap="xs">
        <Text size="sm">
          The central setting <Code>webhooks.public_base_url</Code> is not set. If GitLab reaches central at the address in{' '}
          <Code>public_url</Code>, use that address followed by the path below. Otherwise set <Code>webhooks.public_base_url</Code> first.
        </Text>
        <CopyField label="Webhook path" value={`/webhooks/gitlab/${hookId ?? ''}`} />
      </Stack>
    </Alert>
  )
}

/** The warning of a new source or mode, until it is dismissed. */
export function AddressWarning({ sourceId }: { sourceId: string }) {
  const warning = useWarning(sourceId)
  if (!warning) return null
  return (
    <Alert color="owlYellow" title="GitLab cannot post to this source safely" withCloseButton closeButtonLabel="Dismiss warning" onClose={() => setWarning(sourceId, undefined)}>
      {warning}
    </Alert>
  )
}

/** The steps that connect a GitLab webhook to a source, in the order an administrator follows them. */
export function SetupSteps({ url, hookId, authMode }: { url: string | null; hookId?: string; authMode: string }) {
  return (
    <List type="ordered" size="sm" spacing="sm" withPadding>
      <List.Item>
        In GitLab, open the group or project, then <b>Settings → Webhooks → Add new webhook</b>. Paste the address into <b>URL</b>.
        <Stack gap={4} mt={4}><HookAddress url={url} hookId={hookId} /></Stack>
      </List.Item>
      {authMode === 'signing' ? (
        <List.Item>
          Give GitLab and this source the same signing token, in one of two ways. In GitLab’s web form, press <b>Generate signing token</b>,
          copy it (GitLab shows it once) and paste it here with <b>Replace secret</b> (keep the old secret for no time). With GitLab’s API or
          Terraform, set <Code>signing_token</Code> to the secret SpaceMan showed when the source was made.
        </List.Item>
      ) : (
        <List.Item>
          Paste the secret SpaceMan showed when the source was made into <b>Secret token</b>. Lost it? Use <b>Replace secret</b> to get a new one.
        </List.Item>
      )}
      <List.Item>
        Under <b>Trigger</b>, tick <b>Merge request events</b>, <b>Comments</b>, <b>Work item events</b> (older GitLab: <b>Issues events</b>),{' '}
        <b>Releases events</b>, <b>Pipeline events</b>, <b>Job events</b> and <b>Deployment events</b>. Subscriptions keep only failed
        pipelines, jobs and deployments unless they ask for more. Tick <b>Push events</b> and <b>Tag push events</b> only for the push and tag
        templates, and <b>Confidential comments</b> and <b>Confidential work item events</b> only for a subscription that includes
        confidential events.
      </List.Item>
      <List.Item>
        Keep SSL verification on, and where GitLab offers it turn on <b>Log successful deliveries</b>, without which a lost event cannot be
        resent. Then save the webhook.
      </List.Item>
      <List.Item>
        Send a test with the webhook’s <b>Test</b> menu. This page shows the first verified event: GitLab’s own success mark does not prove
        that SpaceMan received it.
      </List.Item>
    </List>
  )
}
