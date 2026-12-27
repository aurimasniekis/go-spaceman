import { Alert, Badge, Button, Card, Group, Modal, NumberInput, Select, SimpleGrid, Stack, Switch, Table, Text, TextInput, Title } from '@mantine/core'
import { useForm } from '@tanstack/react-form'
import { useQueryClient } from '@tanstack/react-query'
import { useNavigate } from '@tanstack/react-router'
import { useState, type ReactNode } from 'react'
import { api, check, ifMatch, unwrap, type WebhookGrant, type WebhookSecretOut, type WebhookSource } from '@/api/client'
import { keys, useSpaces, useWebhookDeliveries, useWebhookGrants, useWebhookRequests, useWebhookSource } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { errorMessage, ErrorAlert } from '@/components/ErrorAlert'
import { ago, datetime } from '@/lib/format'
import { fieldError, required } from '@/lib/form'
import { notifyError, notifyOk } from '@/lib/notify'
import { DeliveryTable } from './DeliveryTable'
import { NotInInbox, SetupSteps, useSetupProgress } from './SetupSteps'
import { AddressWarning, focusableScroll, TRUST_BOUNDARY, useReturnFocus } from './shared'
import { EditSourceModal, ModeModal, RotateModal, SecretReveal, useRefreshSources } from './SourceModals'
import { accepted, resultText, sourceStatus } from './status'

function Info({ label, children }: { label: string; children: ReactNode }) {
  return (
    <Stack gap={2}>
      <Text size="xs" c="dimmed" tt="uppercase" fw={600}>{label}</Text>
      <Text size="sm" component="div" style={{ wordBreak: 'break-word' }}>{children}</Text>
    </Stack>
  )
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <Stack gap="xs" component="section" aria-label={title}>
      <Title order={4} size="h5">{title}</Title>
      {children}
    </Stack>
  )
}

/** One webhook source, for installation administrators. */
export function SourceDetail({ sourceId }: { sourceId: string }) {
  const source = useWebhookSource(sourceId)
  return (
    <Stack gap="md">
      <AnchorLink to="/events" search={{ tab: 'webhooks' }} size="sm">← All GitLab sources</AnchorLink>
      <ErrorAlert error={source.error} />
      {source.isPending && <Text size="sm" c="dimmed" role="status">Loading the source…</Text>}
      {source.data && <Loaded source={source.data} />}
    </Stack>
  )
}

function Loaded({ source: s }: { source: WebhookSource }) {
  const qc = useQueryClient()
  const navigate = useNavigate()
  const refresh = useRefreshSources()
  const spaces = useSpaces()
  const requests = useWebhookRequests(s.id)
  const grants = useWebhookGrants(s.id, !s.space_id)
  const progress = useSetupProgress(s, requests.data ?? [], grants.data)
  const [unmatched, setUnmatched] = useState(false)
  const [steps, setSteps] = useState(false)
  const deliveries = useWebhookDeliveries(s.id, unmatched)
  const [dialog, setDialog] = useState<'edit' | 'rotate' | 'mode' | 'delete' | 'drop' | null>(null)
  const [reveal, setReveal] = useState<WebhookSecretOut | null>(null)
  const status = sourceStatus(s, requests.data)
  const close = () => setDialog(null)
  const done = (out: WebhookSecretOut) => {
    close()
    if (out.secret) setReveal(out)
    else notifyOk('Saved')
  }

  const setEnabled = async (enabled: boolean) => {
    try {
      const next = unwrap(await api.PUT('/webhook-sources/{source_id}', {
        params: { path: { source_id: s.id }, header: { 'If-Match': ifMatch(s.version) } },
        body: { name: s.name, gitlab_url: s.gitlab_url, enabled, allowed_projects: s.allowed_projects ?? [], allowed_addresses: s.allowed_addresses ?? [] },
      }))
      qc.setQueryData(keys.webhookSource(s.id), next)
      refresh()
      notifyOk(enabled ? 'Enabled' : 'Disabled')
    } catch (e) {
      notifyError(e)
    }
  }

  return (
    <>
      <Group justify="space-between" align="flex-start" wrap="wrap">
        <Group gap="xs">
          <Title order={3} className="mono">{s.name}</Title>
          <span role="status"><Badge color={status.color} variant="light">{status.label}</Badge></span>
        </Group>
        <Group gap="xs">
          <Switch label="Enabled" checked={s.enabled} onChange={(e) => void setEnabled(e.currentTarget.checked)} />
          <Button variant="default" onClick={() => setDialog('edit')}>Edit</Button>
          <Button variant="default" onClick={() => setDialog('rotate')}>Replace secret</Button>
          <Button variant="default" onClick={() => setDialog('mode')}>Change mode</Button>
          <Button variant="light" color="owlRed" onClick={() => setDialog('delete')}>Delete</Button>
        </Group>
      </Group>
      {status.detail && <Alert color={status.color === 'gray' ? 'gray' : status.color} variant="light">{status.detail}</Alert>}
      <AddressWarning url={s.url} />

      <Card>
        <SimpleGrid cols={{ base: 1, sm: 2 }}>
          <Info label="Owner">{s.space_id ? <>Space {spaces.data?.find((x) => x.id === s.space_id)?.name ?? s.space_id}</> : 'Installation'}</Info>
          <Info label="GitLab">{s.gitlab_url}</Info>
          <Info label="Authentication">{s.auth_mode === 'signing' ? 'Signing token' : 'Secret token (no replay protection)'}</Info>
          <Info label="Source key"><span className="mono">{s.source_key}</span></Info>
          <Info label="Last event">{s.last_event_at ? `${ago(s.last_event_at)} (${datetime(s.last_event_at)})` : 'none'}</Info>
          <Info label="Secret set">
            {datetime(s.secret_set_at)}
            {s.previous_secret_until && (
              <Group gap="xs" mt={4}>
                <Text size="xs" c="dimmed">The old secret is accepted until {datetime(s.previous_secret_until)}.</Text>
                <Button size="compact-xs" variant="light" color="owlRed" onClick={() => setDialog('drop')}>End now</Button>
              </Group>
            )}
          </Info>
          <Info label="Allowed addresses">{s.allowed_addresses?.length ? <span className="mono">{s.allowed_addresses.join(', ')}</span> : 'any'}</Info>
          <Info label="Allowed projects">{s.allowed_projects?.length ? <span className="mono">{s.allowed_projects.join(', ')}</span> : 'any'}</Info>
        </SimpleGrid>
      </Card>

      <Section title="Set up in GitLab">
        <Card>
          <Stack gap="sm" align="flex-start">
            {!progress.known ? <Text size="sm" c="dimmed" role="status">Checking how far the setup is…</Text> : (
              <>
                {/* Folded once an event reaches a subscription (nothing hidden stays focusable); it stays at hand for another webhook. */}
                {progress.reached && <Button variant="default" size="xs" aria-expanded={steps} onClick={() => setSteps(!steps)}>{steps ? 'Hide the steps' : 'Show the steps'}</Button>}
                {progress.reached && !steps && <NotInInbox progress={progress} />}
                {(!progress.reached || steps) && (
                  <>
                    <Text size="sm" c="dimmed">{TRUST_BOUNDARY}</Text>
                    <SetupSteps source={s} progress={progress} />
                  </>
                )}
              </>
            )}
          </Stack>
        </Card>
      </Section>

      {!s.space_id && <Grants sourceId={s.id} />}

      <Section title="Requests since central started">
        <ErrorAlert error={requests.error} />
        <Card p={0}>
          <Table.ScrollContainer minWidth={420} scrollAreaProps={focusableScroll}>
            <Table aria-label="Requests by result">
              <Table.Thead><Table.Tr><Table.Th>Result</Table.Th><Table.Th>Count</Table.Th><Table.Th>Last</Table.Th></Table.Tr></Table.Thead>
              <Table.Tbody>
                {(requests.data ?? []).map((r) => (
                  <Table.Tr key={r.result}>
                    <Table.Td><Text size="sm" c={accepted(r.result) ? undefined : 'owlRed'}>{resultText(r.result)}</Text></Table.Td>
                    <Table.Td>{r.count}</Table.Td>
                    <Table.Td><Text size="xs" c="dimmed">{datetime(r.last)}</Text></Table.Td>
                  </Table.Tr>
                ))}
                {requests.isSuccess && requests.data.length === 0 && <Table.Tr><Table.Td colSpan={3}><Text size="sm" c="dimmed" ta="center" p="md">No request has reached this source.</Text></Table.Td></Table.Tr>}
              </Table.Tbody>
            </Table>
          </Table.ScrollContainer>
        </Card>
      </Section>

      <Section title="Recent events">
        {!s.space_id && <Switch label="Only events no grant covers" checked={unmatched} onChange={(e) => setUnmatched(e.currentTarget.checked)} />}
        <ErrorAlert error={deliveries.error} />
        {deliveries.data && <DeliveryTable deliveries={deliveries.data} counts={!unmatched} empty={unmatched ? 'Every recent event is covered by a grant.' : 'No stored event.'} />}
      </Section>

      {dialog === 'edit' && <EditSourceModal source={s} onClose={close} />}
      {dialog === 'rotate' && <RotateModal source={s} onClose={close} onDone={done} />}
      {dialog === 'mode' && <ModeModal source={s} onClose={close} onDone={done} />}
      {dialog === 'delete' && (
        <Confirm title={`Delete ${s.name}?`} action="Delete source" onClose={close} run={async (version) => {
          check(await api.DELETE('/webhook-sources/{source_id}', { params: { path: { source_id: s.id }, header: { 'If-Match': ifMatch(version) } } }))
          refresh()
          notifyOk('Source deleted')
          void navigate({ to: '/events', search: { tab: 'webhooks' } })
        }} version={s.version}>
          Its address stops working, and its grants and stored events go with it. A source that a subscription uses cannot be deleted.
        </Confirm>
      )}
      {dialog === 'drop' && (
        <Confirm title="End the old secret now?" action="End old secret" onClose={close} version={s.version} run={async (version) => {
          unwrap(await api.DELETE('/webhook-sources/{source_id}/previous-secret', { params: { path: { source_id: s.id }, header: { 'If-Match': ifMatch(version) } } }))
          refresh()
          close()
        }}>
          Requests signed with the old secret are refused from now on.
        </Confirm>
      )}
      {reveal && <SecretReveal out={reveal} title="New secret" onClose={() => setReveal(null)} />}
    </>
  )
}

/** A confirmation that acts on the version it was opened on. */
function Confirm({ title, action, version, run, onClose, children }: {
  title: string; action: string; version: number; run: (version: number) => Promise<void>; onClose: () => void; children: ReactNode
}) {
  const [seen] = useState(version)
  useReturnFocus()
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  return (
    <Modal opened onClose={onClose} title={title} closeButtonProps={{ 'aria-label': 'Close' }}>
      <Stack gap="sm">
        <Text size="sm">{children}</Text>
        {error && <Text c="owlRed" size="sm" role="alert">{error}</Text>}
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <Button color="owlRed" loading={busy} onClick={() => {
            setBusy(true)
            setError('')
            run(seen).catch((e: unknown) => setError(errorMessage(e))).finally(() => setBusy(false))
          }}>{action}</Button>
        </Group>
      </Stack>
    </Modal>
  )
}

/** Which spaces receive which projects of an installation source. */
function Grants({ sourceId }: { sourceId: string }) {
  const qc = useQueryClient()
  const refresh = useRefreshSources()
  const spaces = useSpaces()
  const grants = useWebhookGrants(sourceId, true)
  const [error, setError] = useState('')
  const [revoking, setRevoking] = useState<WebhookGrant | null>(null)
  const changed = () => {
    void qc.invalidateQueries({ queryKey: keys.webhookGrants(sourceId) })
    refresh()
  }
  const spaceName = (id: string) => spaces.data?.find((s) => s.id === id)?.name ?? id
  const form = useForm({
    defaultValues: { space: '', path: '', project: '' as string | number },
    onSubmit: async ({ value }) => {
      setError('')
      try {
        unwrap(await api.POST('/webhook-sources/{source_id}/grants', {
          params: { path: { source_id: sourceId } },
          body: { space_id: value.space, path: value.path.trim(), project_id: value.project === '' ? undefined : Number(value.project) },
        }))
        form.reset()
        changed()
        notifyOk('Grant added')
      } catch (e) {
        setError(errorMessage(e))
      }
    },
  })
  return (
    <Section title="Grants">
      <Text size="sm" c="dimmed">A space receives events of this source only for the projects and groups granted to it.</Text>
      <ErrorAlert error={grants.error} />
      <Card p={0}>
        <Table.ScrollContainer minWidth={420} scrollAreaProps={focusableScroll}>
          <Table aria-label="Grants">
            <Table.Thead><Table.Tr><Table.Th>Space</Table.Th><Table.Th>Project or group</Table.Th><Table.Th>Project ID</Table.Th><Table.Th /></Table.Tr></Table.Thead>
            <Table.Tbody>
              {(grants.data ?? []).map((g) => (
                <Table.Tr key={g.id}>
                  <Table.Td>{spaceName(g.space_id)}</Table.Td>
                  <Table.Td><Text size="sm" className="mono">{g.path}</Text></Table.Td>
                  <Table.Td>{g.project_id || '—'}</Table.Td>
                  <Table.Td><Button size="compact-xs" variant="subtle" color="owlRed" aria-label={`Revoke ${g.path} from ${spaceName(g.space_id)}`} onClick={() => setRevoking(g)}>Revoke</Button></Table.Td>
                </Table.Tr>
              ))}
              {grants.isSuccess && grants.data.length === 0 && <Table.Tr><Table.Td colSpan={4}><Text size="sm" c="dimmed" ta="center" p="md">No grant: no space receives anything from this source.</Text></Table.Td></Table.Tr>}
            </Table.Tbody>
          </Table>
        </Table.ScrollContainer>
      </Card>
      <form onSubmit={(e) => { e.preventDefault(); void form.handleSubmit() }} noValidate aria-label="Add a grant">
        <SimpleGrid cols={{ base: 1, sm: 3 }}>
          <form.Field name="space" validators={{ onSubmit: required('Space') }}>
            {(f) => <Select label="Space" searchable value={f.state.value || null} onChange={(v) => f.handleChange(v ?? '')} error={fieldError(f.state.meta)} data={(spaces.data ?? []).map((s) => ({ value: s.id, label: s.name }))} />}
          </form.Field>
          <form.Field name="path" validators={{ onSubmit: required('Project or group') }}>
            {(f) => <TextInput label="Project or group" placeholder="example-group/ or example-group/tool" classNames={{ input: 'mono' }} value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} error={fieldError(f.state.meta)} />}
          </form.Field>
          <form.Field name="project">
            {(f) => <NumberInput label="Project ID (optional)" hideControls allowDecimal={false} allowNegative={false} value={f.state.value} onChange={f.handleChange} />}
          </form.Field>
        </SimpleGrid>
        <Group mt="xs" justify="space-between" wrap="wrap">
          <Text size="xs" c="dimmed">A project ID pins a project’s grant, so another project taking the same path gets nothing.</Text>
          <form.Subscribe selector={(s) => s.isSubmitting}>{(busy) => <Button type="submit" variant="light" loading={busy}>Add grant</Button>}</form.Subscribe>
        </Group>
        {error && <Text c="owlRed" size="sm" role="alert">{error}</Text>}
      </form>
      {revoking && (
        <Confirm title="Revoke this grant?" action="Revoke grant" version={0} onClose={() => setRevoking(null)} run={async () => {
          check(await api.DELETE('/webhook-sources/{source_id}/grants/{grant_id}', { params: { path: { source_id: sourceId, grant_id: revoking.id } } }))
          changed()
          setRevoking(null)
        }}>
          {spaceName(revoking.space_id)} stops receiving <span className="mono">{revoking.path}</span>, including events already waiting. Inbox items made so far stay.
        </Confirm>
      )}
    </Section>
  )
}
