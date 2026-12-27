import { Alert, Button, Group, Modal, PasswordInput, Radio, SegmentedControl, Select, Stack, Switch, TagsInput, Text, TextInput } from '@mantine/core'
import { useForm, useStore } from '@tanstack/react-form'
import { useQueryClient } from '@tanstack/react-query'
import { useBlocker } from '@tanstack/react-router'
import { useRef, useState, type ReactNode } from 'react'
import { api, ifMatch, unwrap, type WebhookSecretOut, type WebhookSource } from '@/api/client'
import { keys, useSpaces } from '@/api/queries'
import { errorMessage } from '@/components/ErrorAlert'
import { fieldError, required } from '@/lib/form'
import { AddressWarning, CopyField, HookAddress, nameRe, SECRET_TOKEN_RISK, SIGNING_ADDRESSES, TRUST_BOUNDARY, useReturnFocus } from './shared'

export type AuthMode = 'signing' | 'secret_token'

const MODES = [{ value: 'signing', label: 'Signing token (recommended)' }, { value: 'secret_token', label: 'Secret token' }]

const INSTALLATION = 'installation'

export function useRefreshSources() {
  const qc = useQueryClient()
  return () => {
    void qc.invalidateQueries({ queryKey: keys.webhookSources })
    void qc.invalidateQueries({ queryKey: ['space-webhook-sources'] })
  }
}

function Failure({ error }: { error: string }) {
  return error ? <Text c="owlRed" size="sm" role="alert">{error}</Text> : null
}

function Actions({ onClose, busy, children, disabled }: { onClose: () => void; busy: boolean; children: ReactNode; disabled?: boolean }) {
  return (
    <Group justify="flex-end">
      <Button variant="default" onClick={onClose}>Cancel</Button>
      <Button type="submit" loading={busy} disabled={disabled}>{children}</Button>
    </Group>
  )
}

/** Who makes the signing token. GitLab does by default: its web form cannot take a secret made elsewhere. */
export type TokenSource = 'gitlab' | 'spaceman'

const TOKEN_REQUIRED = 'Paste the token GitLab generated, or choose that SpaceMan generates it'
const needToken = ({ value }: { value: string }) => (value.trim() ? undefined : TOKEN_REQUIRED)

function TokenSourceChoice({ value, onChange }: { value: TokenSource; onChange: (v: TokenSource) => void }) {
  return (
    <Radio.Group label="Signing token" value={value} onChange={(v) => onChange(v as TokenSource)}>
      <Stack gap={6} mt={4}>
        <Radio value="gitlab" label="GitLab generates it (recommended)" />
        <Radio value="spaceman" label="SpaceMan generates it" description="For a webhook made with GitLab’s API or Terraform: GitLab’s web form cannot take it. It is shown once." />
      </Stack>
    </Radio.Group>
  )
}

function TokenField({ how, value, error, onChange }: { how: string; value: string; error?: string; onChange: (v: string) => void }) {
  return (
    <PasswordInput label="Signing token from GitLab" required autoComplete="off" classNames={{ input: 'mono' }}
      description={`${how} It starts with whsec_.`} error={error} value={value} onChange={(e) => onChange(e.currentTarget.value)} />
  )
}

const HOW_NEW = 'In GitLab, open the group or project, then Settings → Webhooks → Add new webhook. Press Generate signing token, copy it and paste it here. Keep that form open: this source’s address goes into it next.'
const HOW_EDIT = 'In GitLab, edit the webhook, press Generate signing token, copy it and paste it here; then save the webhook in GitLab.'

/** A save refused because the source changed meanwhile would fail again: the dialog holds the version it opened with. */
function saveError(e: unknown): string {
  const msg = errorMessage(e)
  return msg.includes('changed since version') ? `${msg}. Close this dialog and open it again to see the current values.` : msg
}

function ListFields({ projects, addresses, onProjects, onAddresses, mode }: {
  projects: string[]; addresses: string[]; onProjects: (v: string[]) => void; onAddresses: (v: string[]) => void; mode: string
}) {
  return (
    <>
      <TagsInput label="Allowed addresses" description={mode === 'signing' ? SIGNING_ADDRESSES : 'IP addresses or CIDR ranges GitLab sends from. Press Enter after each.'}
        placeholder="203.0.113.0/24" splitChars={[',', ' ']} value={addresses} onChange={onAddresses} />
      <TagsInput label="Allowed projects (optional)" description="Projects (group/project) or groups (group/) this source accepts; empty accepts any. Press Enter after each."
        placeholder="example-group/" splitChars={[',', ' ']} value={projects} onChange={onProjects} />
    </>
  )
}

/** Creates a source (installation administrators only; central asks for a fresh sign-in). */
export function CreateSourceModal({ onClose, onCreated }: { onClose: () => void; onCreated: (out: WebhookSecretOut) => void }) {
  const refresh = useRefreshSources()
  const spaces = useSpaces()
  const [error, setError] = useState('')
  useReturnFocus()
  const form = useForm({
    defaultValues: { name: '', gitlab_url: '', owner: INSTALLATION, mode: 'signing' as AuthMode, tokenSource: 'gitlab' as TokenSource, token: '', projects: [] as string[], addresses: [] as string[] },
    onSubmit: async ({ value }) => {
      setError('')
      try {
        const out = unwrap(await api.POST('/webhook-sources', {
          body: {
            name: value.name, gitlab_url: value.gitlab_url, auth_mode: value.mode, space_id: value.owner === INSTALLATION ? undefined : value.owner,
            signing_token: value.mode === 'signing' && value.tokenSource === 'gitlab' ? value.token.trim() : undefined,
            allowed_projects: value.projects, allowed_addresses: value.addresses,
          },
        }))
        refresh()
        onCreated(out)
      } catch (e) {
        setError(saveError(e))
      }
    },
  })
  // While a save waits (also for a fresh sign-in, whose prompt takes its own Escape) the typed values stay.
  const saving = useStore(form.store, (s) => s.isSubmitting)
  return (
    <Modal opened onClose={onClose} title="Add a GitLab webhook source" size="lg" closeButtonProps={{ 'aria-label': 'Close' }} closeOnEscape={!saving} closeOnClickOutside={!saving}>
      <form onSubmit={(e) => { e.preventDefault(); void form.handleSubmit() }} noValidate>
        <Stack gap="sm">
          <Alert color="owlBlue" variant="light">{TRUST_BOUNDARY}</Alert>
          <form.Field name="name" validators={{ onBlur: ({ value }) => (!nameRe.test(value) ? 'Lowercase letters, digits and dashes (2–63)' : undefined), onSubmit: ({ value }) => (!nameRe.test(value) ? 'Lowercase letters, digits and dashes (2–63)' : undefined) }}>
            {(f) => <TextInput label="Name" required classNames={{ input: 'mono' }} value={f.state.value} onBlur={f.handleBlur} onChange={(e) => f.handleChange(e.target.value)} error={fieldError(f.state.meta)} data-autofocus />}
          </form.Field>
          <form.Field name="gitlab_url" validators={{ onBlur: required('GitLab address'), onSubmit: required('GitLab address') }}>
            {(f) => <TextInput label="GitLab address" required description="Links to other hosts are dropped from events" placeholder="https://gitlab.example.com" classNames={{ input: 'mono' }} value={f.state.value} onBlur={f.handleBlur} onChange={(e) => f.handleChange(e.target.value)} error={fieldError(f.state.meta)} />}
          </form.Field>
          <form.Field name="owner">
            {(f) => (
              <Select label="Owner" description="The installation's sources reach spaces through grants; a space's source serves that space only. It cannot change later." allowDeselect={false} searchable
                value={f.state.value} onChange={(v) => f.handleChange(v ?? INSTALLATION)}
                data={[{ value: INSTALLATION, label: 'Installation' }, ...(spaces.data ?? []).map((s) => ({ value: s.id, label: `Space: ${s.name}` }))]} />
            )}
          </form.Field>
          <form.Field name="mode">
            {(f) => (
              <Stack gap={4}>
                <Text size="sm" fw={500} id="webhook-mode-label">Authentication</Text>
                <SegmentedControl aria-labelledby="webhook-mode-label" value={f.state.value} onChange={(v) => f.handleChange(v as AuthMode)} data={MODES} />
              </Stack>
            )}
          </form.Field>
          <form.Subscribe selector={(s) => [s.values.mode, s.values.tokenSource] as const}>
            {([mode, tokenSource]) => mode === 'signing' ? (
              <>
                <form.Field name="tokenSource">{(f) => <TokenSourceChoice value={f.state.value} onChange={f.handleChange} />}</form.Field>
                {tokenSource === 'gitlab' && (
                  <form.Field name="token" validators={{ onSubmit: needToken }}>
                    {(f) => <TokenField how={HOW_NEW} value={f.state.value} error={fieldError(f.state.meta)} onChange={f.handleChange} />}
                  </form.Field>
                )}
              </>
            ) : <Alert color="owlYellow" title="Weaker than a signing token">{SECRET_TOKEN_RISK}</Alert>}
          </form.Subscribe>
          <form.Subscribe selector={(s) => s.values}>
            {(v) => <ListFields mode={v.mode} projects={v.projects} addresses={v.addresses} onProjects={(x) => form.setFieldValue('projects', x)} onAddresses={(x) => form.setFieldValue('addresses', x)} />}
          </form.Subscribe>
          <Failure error={error} />
          <form.Subscribe selector={(s) => s.isSubmitting}>{(busy) => <Actions onClose={onClose} busy={busy}>Create source</Actions>}</form.Subscribe>
        </Stack>
      </form>
    </Modal>
  )
}

/** Changes a source's name, address and lists. Every field is sent: an omitted list would lift a restriction. */
export function EditSourceModal({ source, onClose }: { source: WebhookSource; onClose: () => void }) {
  const refresh = useRefreshSources()
  const [error, setError] = useState('')
  useReturnFocus()
  // The version the form was filled from: a change made elsewhere meanwhile is refused, not overwritten.
  const [version] = useState(source.version)
  const form = useForm({
    defaultValues: { name: source.name, gitlab_url: source.gitlab_url, projects: source.allowed_projects ?? [], addresses: source.allowed_addresses ?? [] },
    onSubmit: async ({ value }) => {
      setError('')
      try {
        unwrap(await api.PUT('/webhook-sources/{source_id}', {
          params: { path: { source_id: source.id }, header: { 'If-Match': ifMatch(version) } },
          body: { name: value.name, gitlab_url: value.gitlab_url, enabled: source.enabled, allowed_projects: value.projects, allowed_addresses: value.addresses },
        }))
        refresh()
        onClose()
      } catch (e) {
        setError(saveError(e))
      }
    },
  })
  const saving = useStore(form.store, (s) => s.isSubmitting)
  return (
    <Modal opened onClose={onClose} title={`Edit ${source.name}`} size="lg" closeButtonProps={{ 'aria-label': 'Close' }} closeOnEscape={!saving} closeOnClickOutside={!saving}>
      <form onSubmit={(e) => { e.preventDefault(); void form.handleSubmit() }} noValidate>
        <Stack gap="sm">
          <form.Field name="name">{(f) => <TextInput label="Name" classNames={{ input: 'mono' }} value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} />}</form.Field>
          <form.Field name="gitlab_url">{(f) => <TextInput label="GitLab address" classNames={{ input: 'mono' }} value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} />}</form.Field>
          <form.Subscribe selector={(s) => s.values}>
            {(v) => <ListFields mode={source.auth_mode} projects={v.projects} addresses={v.addresses} onProjects={(x) => form.setFieldValue('projects', x)} onAddresses={(x) => form.setFieldValue('addresses', x)} />}
          </form.Subscribe>
          <Failure error={error} />
          <form.Subscribe selector={(s) => s.isSubmitting}>{(busy) => <Actions onClose={onClose} busy={busy}>Save</Actions>}</form.Subscribe>
        </Stack>
      </form>
    </Modal>
  )
}

const OVERLAPS = [
  { value: '86400', label: 'For 24 hours (default)' },
  { value: '3600', label: 'For 1 hour' },
  { value: '604800', label: 'For 7 days' },
  { value: '0', label: 'Not at all (the secret leaked, or GitLab already signs with the new one)' },
]

/** Replaces the secret within the source's mode. */
export function RotateModal({ source, onClose, onDone }: { source: WebhookSource; onClose: () => void; onDone: (out: WebhookSecretOut) => void }) {
  const refresh = useRefreshSources()
  const [error, setError] = useState('')
  const [version] = useState(source.version)
  useReturnFocus()
  const form = useForm({
    defaultValues: { tokenSource: 'gitlab' as TokenSource, token: '', overlap: '86400' },
    onSubmit: async ({ value }) => {
      setError('')
      try {
        const out = unwrap(await api.POST('/webhook-sources/{source_id}/rotate-secret', {
          params: { path: { source_id: source.id }, header: { 'If-Match': ifMatch(version) } },
          body: { signing_token: source.auth_mode === 'signing' && value.tokenSource === 'gitlab' ? value.token.trim() : undefined, overlap_seconds: Number(value.overlap) },
        }))
        refresh()
        onDone(out)
      } catch (e) {
        setError(saveError(e))
      }
    },
  })
  const saving = useStore(form.store, (s) => s.isSubmitting)
  return (
    <Modal opened onClose={onClose} title={`Replace the secret of ${source.name}`} size="lg" closeButtonProps={{ 'aria-label': 'Close' }} closeOnEscape={!saving} closeOnClickOutside={!saving}>
      <form onSubmit={(e) => { e.preventDefault(); void form.handleSubmit() }}>
        <Stack gap="sm">
          {source.auth_mode === 'signing' && (
            <>
              <form.Field name="tokenSource">{(f) => <TokenSourceChoice value={f.state.value} onChange={f.handleChange} />}</form.Field>
              <form.Subscribe selector={(s) => s.values.tokenSource}>
                {(tokenSource) => tokenSource === 'gitlab' && (
                  <form.Field name="token" validators={{ onSubmit: needToken }}>
                    {(f) => <TokenField how={HOW_EDIT} value={f.state.value} error={fieldError(f.state.meta)} onChange={f.handleChange} />}
                  </form.Field>
                )}
              </form.Subscribe>
            </>
          )}
          <form.Field name="overlap">
            {(f) => <Select label="Keep accepting the old secret" allowDeselect={false} value={f.state.value} onChange={(v) => v && f.handleChange(v)} data={OVERLAPS} />}
          </form.Field>
          <Failure error={error} />
          <form.Subscribe selector={(s) => s.isSubmitting}>{(busy) => <Actions onClose={onClose} busy={busy}>Replace secret</Actions>}</form.Subscribe>
        </Stack>
      </form>
    </Modal>
  )
}

/** Moves a source to the other authentication mode: the old secret ends at once. */
export function ModeModal({ source, onClose, onDone }: { source: WebhookSource; onClose: () => void; onDone: (out: WebhookSecretOut) => void }) {
  const refresh = useRefreshSources()
  const [error, setError] = useState('')
  const [version] = useState(source.version)
  const mode: AuthMode = source.auth_mode === 'signing' ? 'secret_token' : 'signing'
  useReturnFocus()
  const form = useForm({
    defaultValues: { tokenSource: 'gitlab' as TokenSource, token: '' },
    onSubmit: async ({ value }) => {
      setError('')
      try {
        const out = unwrap(await api.POST('/webhook-sources/{source_id}/auth-mode', {
          params: { path: { source_id: source.id }, header: { 'If-Match': ifMatch(version) } },
          body: { auth_mode: mode, signing_token: mode === 'signing' && value.tokenSource === 'gitlab' ? value.token.trim() : undefined },
        }))
        refresh()
        onDone(out)
      } catch (e) {
        setError(saveError(e))
      }
    },
  })
  const saving = useStore(form.store, (s) => s.isSubmitting)
  return (
    <Modal opened onClose={onClose} title={mode === 'signing' ? 'Change to a signing token' : 'Change to a secret token'} size="lg" closeButtonProps={{ 'aria-label': 'Close' }} closeOnEscape={!saving} closeOnClickOutside={!saving}>
      <form onSubmit={(e) => { e.preventDefault(); void form.handleSubmit() }}>
        <Stack gap="sm">
          <Alert color="owlYellow" title="The current secret ends at once">
            {mode === 'signing'
              ? 'To lose no event, first add the signing token to the webhook in GitLab, then change the mode here, then remove the secret token in GitLab.'
              : SECRET_TOKEN_RISK}
          </Alert>
          {mode === 'signing' && (
            <>
              <form.Field name="tokenSource">{(f) => <TokenSourceChoice value={f.state.value} onChange={f.handleChange} />}</form.Field>
              <form.Subscribe selector={(s) => s.values.tokenSource}>
                {(tokenSource) => tokenSource === 'gitlab' && (
                  <form.Field name="token" validators={{ onSubmit: needToken }}>
                    {(f) => <TokenField how={HOW_EDIT} value={f.state.value} error={fieldError(f.state.meta)} onChange={f.handleChange} />}
                  </form.Field>
                )}
              </form.Subscribe>
            </>
          )}
          <Failure error={error} />
          <form.Subscribe selector={(s) => s.isSubmitting}>{(busy) => <Actions onClose={onClose} busy={busy}>Change mode</Actions>}</form.Subscribe>
        </Stack>
      </form>
    </Modal>
  )
}

/**
 * Shows the secret SpaceMan generated, exactly once. It lives only in the props of this dialog: closing drops it. Only
 * the button closes it, so a stray Escape or click cannot lose the secret, and leaving the page asks first.
 */
export function SecretReveal({ out, title, onClose }: { out: WebhookSecretOut; title: string; onClose: () => void }) {
  if (!out.source || !out.secret) return null
  return <Reveal source={out.source} secret={out.secret} title={title} onClose={onClose} />
}

function Reveal({ source, secret, title, onClose }: { source: WebhookSource; secret: string; title: string; onClose: () => void }) {
  const [copiedOk, setCopiedOk] = useState(false)
  // Set before onClose: what the caller does next (opening the source's page) is not leaving the secret behind.
  const done = useRef(false)
  useBlocker({
    shouldBlockFn: () => !done.current && !window.confirm('The secret is shown only once. Leave this page?'),
    enableBeforeUnload: () => !done.current,
  })
  useReturnFocus()
  return (
    <Modal opened onClose={onClose} title={title} size="lg" closeOnClickOutside={false} closeOnEscape={false} withCloseButton={false}>
      <Stack gap="sm">
        <Alert color="owlYellow" title="This secret is shown only once">Copy it now. SpaceMan cannot show it again; if it is lost, replace it.</Alert>
        <AddressWarning url={source.url} />
        <HookAddress url={source.url} hookId={source.hook_id} />
        <CopyField label={source.auth_mode === 'signing' ? 'Signing token' : 'Secret token'} value={secret} autoFocus />
        <Text size="sm" c="dimmed">The next steps in GitLab are listed on the source’s page.</Text>
        <Switch label="I have copied the secret" checked={copiedOk} onChange={(e) => setCopiedOk(e.currentTarget.checked)} />
        <Group justify="flex-end"><Button onClick={() => { done.current = true; onClose() }} disabled={!copiedOk}>Done</Button></Group>
      </Stack>
    </Modal>
  )
}
