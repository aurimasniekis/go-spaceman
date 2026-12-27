import { ActionIcon, Alert, Code, CopyButton, Group, Stack, Text, Tooltip } from '@mantine/core'
import { IconCheck, IconCopy } from '@tabler/icons-react'
import { useEffect, useState } from 'react'

/** Lets a keyboard user scroll a table that is wider than a phone. */
export const focusableScroll = { viewportProps: { tabIndex: 0 } }

export const nameRe = /^[a-z0-9][a-z0-9-]{1,62}$/

export const SIGNING_ADDRESSES =
  'Recommended: the IP addresses or ranges your GitLab sends from. Requests from elsewhere are refused. Press Enter after each.'
export const SECRET_TOKEN_RISK =
  'Secret-token mode has no replay protection: whoever sees one request can resend it or forge others until the secret is replaced. Use it only for GitLab older than 19.0; it needs an https public address, and an allowed-addresses list is advised.'
export const TRUST_BOUNDARY =
  'Anyone who has this source’s secret can send events for every project it covers. Use one webhook on the group, or a separate source for a project whose maintainers should not affect the others.'
export const CONFIDENTIAL_RISK =
  'Confidential issues and confidential or internal comments become inbox items of this space, with their text, readable by everyone who can read the inbox and by its agents.'

/** Gives the focus back to what had it when a dialog was opened: the dialogs are unmounted, not only closed. */
export function useReturnFocus() {
  const [from] = useState(() => document.activeElement as HTMLElement | null)
  useEffect(() => () => {
    setTimeout(() => { if (from?.isConnected) from.focus() }, 20)
  }, [from])
}

/** A value to copy, with a named copy button. `autoFocus` puts a dialog's first focus on the button. */
export function CopyField({ label, value, autoFocus }: { label: string; value: string; autoFocus?: boolean }) {
  return (
    <Stack gap={2}>
      <Text size="sm" fw={500}>{label}</Text>
      <Group gap="xs" wrap="nowrap" align="flex-start">
        <Code block className="mono" style={{ flex: 1, minWidth: 0, wordBreak: 'break-all', whiteSpace: 'pre-wrap' }}>{value}</Code>
        <CopyButton value={value}>
          {({ copied, copy }) => (
            <Tooltip label={copied ? 'Copied' : 'Copy'}>
              <ActionIcon variant="light" size="lg" data-autofocus={autoFocus || undefined} onClick={copy} aria-label={copied ? `${label} copied` : `Copy ${label}`}>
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
          <Code>public_url</Code>, use that address followed by the path below. Otherwise set <Code>webhooks.public_base_url</Code> first. It must be an
          https address.
        </Text>
        <CopyField label="Webhook path" value={`/webhooks/gitlab/${hookId ?? ''}`} />
      </Stack>
    </Alert>
  )
}

/** Shown while the source's address is not https. */
export function AddressWarning({ url }: { url: string | null }) {
  if (!url || url.startsWith('https:')) return null
  return (
    <Alert color="owlYellow" title="Events may arrive unencrypted">
      The webhook address does not use https. Set <Code>webhooks.public_base_url</Code> (or <Code>public_url</Code>) to an https address.
    </Alert>
  )
}
