import { Accordion, Alert, Button, Group, JsonInput, Modal, SegmentedControl, Select, SimpleGrid, Stack, Switch, Text, TextInput } from '@mantine/core'
import { useForm } from '@tanstack/react-form'
import { useQueryClient } from '@tanstack/react-query'
import { useNavigate } from '@tanstack/react-router'
import { useState } from 'react'
import { api, unwrap, type Cursor, type Definition, type Subscription } from '@/api/client'
import { keys, useConnections, useMe, useSpaceWebhookSources, useTemplates } from '@/api/queries'
import { errorMessage } from '@/components/ErrorAlert'
import { fieldError, required } from '@/lib/form'
import { coreExplanation, whilePausedOptions } from './badges'
import { definitionError, definitionText, parseDefinition, starterDefinition } from './definition'
import { PreviewPanel } from './PreviewPanel'
import { CONFIDENTIAL_RISK } from './webhooks/shared'
import { hasGlobal } from '@/lib/access'
import { placeholderHelp } from './TemplateEditor'

type Variable = Definition['variables'][number]

const varError = (v: Variable) => ({ value }: { value: string | undefined }) =>
  v.required && !value ? `${v.name} is required` : v.pattern && value && !new RegExp(`^(?:${v.pattern})$`).test(value) ? `Must match ${v.pattern}` : undefined

const FORM_ID = 'subscription-form'

/**
 * Subscribes a space to a published template version or to a custom definition (SM-EVT-005, SM-EVT-017). Variable
 * fields come from the template or the custom definition; the server binds and validates everything before the
 * subscription starts. A custom definition is checked as it is typed (structure only) and can be tested against a sample
 * event through the preview API, which runs the server's validation. By default only new events are delivered.
 * Delivery is a JetStream durable or, for sources that publish without JetStream, a non-durable core NATS subscription
 * (ADR-0042). A GitLab webhook source (ADR-0129) offers the GitLab templates; it delivers new events only and its source
 * key fills the source_key variable.
 */
export function SubscriptionModal({ spaceId, opened, onClose, initialConnection }: { spaceId: string; opened: boolean; onClose: () => void; initialConnection?: string }) {
  const qc = useQueryClient()
  const navigate = useNavigate()
  const templates = useTemplates()
  const conns = useConnections()
  const hooks = useSpaceWebhookSources(spaceId, opened)
  const admin = hasGlobal(useMe().data, 'admin')
  const hookOf = (id: string) => (hooks.data ?? []).find((s) => s.id === id)
  const [error, setError] = useState('')
  const published = (templates.data ?? []).flatMap((t) => t.versions.filter((v) => v.status === 'published').map((v) => ({ t, v })))

  const form = useForm({
    defaultValues: { name: '', connection: initialConnection ?? '', confidential: false, source: 'template' as 'template' | 'custom', version: '', custom: definitionText(starterDefinition), follow: false, vars: {} as Record<string, string>, policy: 'new' as Cursor['policy'], time: '', seq: '',
      delivery: 'durable' as 'durable' | 'core', whilePaused: 'defer' as Subscription['while_paused'] },
    onSubmit: async ({ value }) => {
      setError('')
      try {
        const hook = hookOf(value.connection)
        const core = !hook && value.delivery === 'core'
        const start: Cursor = { policy: core || hook ? 'new' : value.policy, replay: false, generation: 0 }
        if (hook) {
          // Webhook sources keep no history to start from.
        } else if (!core && value.policy === 'time') start.time = new Date(value.time).toISOString()
        else if (!core && value.policy === 'seq') start.seq = Number(value.seq)
        const source = value.source === 'custom'
          ? { custom: parseDefinition(value.custom).def as Definition }
          : { template_version_id: value.version, follow: value.follow ? ('latest' as const) : ('pinned' as const) }
        const def = value.source === 'custom' ? parseDefinition(value.custom).def : published.find((p) => p.v.id === value.version)?.v.definition
        const vars = hook && def?.variables?.some((v) => v?.name === 'source_key') ? { ...value.vars, source_key: hook.source_key } : value.vars
        const sub = unwrap(await api.POST('/spaces/{space_id}/subscriptions', {
          params: { path: { space_id: spaceId } },
          body: { name: value.name, connection_id: value.connection, ...source, vars, start, delivery: hook ? 'durable' : value.delivery, while_paused: value.whilePaused,
            include_confidential: hook && admin && value.confidential ? true : undefined },
        }))
        void qc.invalidateQueries({ queryKey: keys.subscriptions(spaceId) })
        form.reset()
        onClose()
        void navigate({ to: '/spaces/$spaceId/events/$subscriptionId', params: { spaceId, subscriptionId: sub.id } })
      } catch (e) {
        setError(errorMessage(e))
      }
    },
  })

  // Variables belong to one definition: when it changes, drop their values and validation state.
  // With keep, only the variables no longer defined are dropped (the custom definition is being edited).
  const clearVars = (keep?: string[]) => {
    for (const k of Object.keys(form.state.fieldMeta)) if (k.startsWith('vars.') && !keep?.includes(k.slice(5))) form.deleteField(k as `vars.${string}`)
    if (!keep) form.setFieldValue('vars', {})
  }

  return (
    <Modal opened={opened} onClose={onClose} title="Subscribe to events" size="lg">
      <form id={FORM_ID} onSubmit={(e) => { e.preventDefault(); void form.handleSubmit() }}>
        <Stack gap="sm">
          {conns.isSuccess && conns.data.length === 0 && hooks.isSuccess && hooks.data.length === 0 && <Alert color="owlYellow">No connection exists yet. An administrator adds a Pulse connection or a GitLab source under Events.</Alert>}
          <SimpleGrid cols={{ base: 1, sm: 2 }}>
            <form.Field name="name" validators={{ onBlur: required('Name') }}>
              {(f) => <TextInput label="Name" value={f.state.value} onBlur={f.handleBlur} onChange={(e) => f.handleChange(e.target.value)} error={fieldError(f.state.meta)} />}
            </form.Field>
            <form.Field name="connection" validators={{ onSubmit: required('Connection') }}>
              {(f) => <Select label="Connection" value={f.state.value || null} error={f.state.meta.errors[0] ? String(f.state.meta.errors[0]) : undefined}
                onChange={(v) => {
                  const next = v ?? ''
                  // A GitLab source and a Pulse connection take different templates.
                  if (Boolean(hookOf(next)) !== Boolean(hookOf(f.state.value))) {
                    form.setFieldValue('version', '')
                    clearVars()
                  }
                  f.handleChange(next)
                }}
                data={[
                  ...(conns.data?.length ? [{ group: 'Pulse', items: conns.data.map((c) => ({ value: c.id, label: c.name, disabled: !c.enabled })) }] : []),
                  ...(hooks.data?.length ? [{ group: 'GitLab webhooks', items: hooks.data.map((s) => ({ value: s.id, label: s.name, disabled: !s.enabled })) }] : []),
                ]} />}
            </form.Field>
          </SimpleGrid>
          <form.Field name="source">
            {(f) => (
              <Stack gap={4}>
                <Text size="sm" fw={500} id="subscription-source-label">Definition</Text>
                <SegmentedControl value={f.state.value} aria-labelledby="subscription-source-label"
                  onChange={(v) => { f.handleChange(v as 'template' | 'custom'); clearVars(); void form.validateField('custom', 'change') }}
                  data={[{ value: 'template', label: 'Published template' }, { value: 'custom', label: 'Custom definition' }]} />
              </Stack>
            )}
          </form.Field>
          <form.Subscribe selector={(s) => ({ source: s.values.source, connection: s.values.connection })}>
            {({ source, connection }) => {
              const hook = hookOf(connection)
              const offered = published.filter((p) => p.v.definition.subject.startsWith('evt.gitlab.') === Boolean(hook))
              return source === 'custom' ? (
              <Stack gap="xs">
                {hook && <Text size="xs">Its subject must start with <span className="mono">evt.gitlab.{hook.source_key}.webhook.</span></Text>}
                <Text size="xs" c="dimmed">A custom definition belongs to this subscription only: it is not in the template catalog and has no versions. It is validated by the server like a template version before the subscription starts.</Text>
                <Select label="Copy from a template" description="Optional: start from a published template's definition (replaces the editor's content)" searchable clearable
                  value={null} onChange={(vid) => {
                    const sel = published.find((p) => p.v.id === vid)
                    if (!sel) return
                    form.setFieldValue('custom', definitionText(sel.v.definition))
                    clearVars()
                  }}
                  data={offered.map(({ t, v }) => ({ value: v.id, label: `${t.name} · v${v.version}` }))} />
                <form.Field name="custom" validators={{
                  onChange: ({ value, fieldApi }) => (fieldApi.form.getFieldValue('source') === 'custom' ? definitionError({ value }) : undefined),
                  onSubmit: ({ value, fieldApi }) => (fieldApi.form.getFieldValue('source') === 'custom' ? definitionError({ value }) : undefined),
                }}>
                  {(f) => <JsonInput label="Custom definition" description={placeholderHelp} required autosize minRows={10} maxRows={22} classNames={{ input: 'mono' }}
                    value={f.state.value} onBlur={f.handleBlur} error={fieldError(f.state.meta)}
                    onChange={(v) => {
                      f.handleChange(v)
                      const names = (parseDefinition(v).def?.variables ?? []).map((x) => x?.name).filter((n): n is string => typeof n === 'string')
                      clearVars(names)
                    }} />}
                </form.Field>
              </Stack>
            ) : (
              <form.Field name="version" validators={{ onSubmit: ({ value, fieldApi }) => (fieldApi.form.getFieldValue('source') === 'template' ? required('Template')({ value }) : undefined) }}>
                {(f) => (
                  <Select label="Template" value={f.state.value || null} searchable error={f.state.meta.errors[0] ? String(f.state.meta.errors[0]) : undefined}
                    onChange={(v) => { f.handleChange(v ?? ''); clearVars() }}
                    data={offered.map(({ t, v }) => ({ value: v.id, label: `${t.name} · v${v.version}` }))} />
                )}
              </form.Field>
            )
            }}
          </form.Subscribe>
          <form.Subscribe selector={(s) => ({ source: s.values.source, vid: s.values.version, custom: s.values.custom, connection: s.values.connection })}>
            {({ source, vid, custom, connection }) => {
              const hook = hookOf(connection)
              const sel = published.find((p) => p.v.id === vid)
              const def = source === 'custom' ? parseDefinition(custom).def : sel?.v.definition
              if (!def) return null
              return (
                <Stack gap="xs">
                  <Text size="xs" c="dimmed">Subject <span className="mono">{hook ? def.subject.replaceAll('{{vars.source_key}}', hook.source_key) : def.subject}</span></Text>
                  <SimpleGrid cols={{ base: 1, sm: 2 }}>
                    {(def.variables ?? []).filter((v) => typeof v?.name === 'string' && !(hook && v.name === 'source_key')).map((v) => (
                      <form.Field key={`${source}-${v.name}`} name={`vars.${v.name}` as `vars.${string}`} validators={{ onBlur: varError(v), onSubmit: varError(v) }}>
                        {(f) => <TextInput label={v.name} description={v.description} placeholder={v.example} classNames={{ input: 'mono' }} value={f.state.value ?? ''}
                          onBlur={f.handleBlur} onChange={(e) => f.handleChange(e.target.value)} error={fieldError(f.state.meta)} />}
                      </form.Field>
                    ))}
                  </SimpleGrid>
                  {source === 'template' && (
                    <form.Field name="follow">
                      {(f) => <Switch label="Follow new published versions of this template (when they keep the same subject)" checked={f.state.value} onChange={(e) => f.handleChange(e.currentTarget.checked)} />}
                    </form.Field>
                  )}
                </Stack>
              )
            }}
          </form.Subscribe>
          <form.Subscribe selector={(s) => s.values.connection}>
            {(connection) => hookOf(connection) ? (
              <Stack gap="xs">
                <Text size="xs" c="dimmed">New events only: a webhook source keeps no history to replay. An event is redelivered until its item is stored.</Text>
                {admin && (
                  <form.Field name="confidential">
                    {(f) => <Switch label="Include confidential issues and comments" checked={f.state.value} onChange={(e) => f.handleChange(e.currentTarget.checked)} />}
                  </form.Field>
                )}
                <form.Subscribe selector={(s) => s.values.confidential}>
                  {(on) => admin && on && <Alert color="owlRed" title="Confidential content will reach this space">{CONFIDENTIAL_RISK}</Alert>}
                </form.Subscribe>
              </Stack>
            ) : (
              <Stack gap="sm">
          <form.Field name="delivery">
            {(f) => (
              <Stack gap={4}>
                <Text size="sm" fw={500}>Delivery</Text>
                <SegmentedControl value={f.state.value} onChange={(v) => f.handleChange(v as 'durable' | 'core')} aria-label="Delivery"
                  data={[{ value: 'durable', label: 'Durable (JetStream)' }, { value: 'core', label: 'Core NATS (non-durable)' }]} />
                {f.state.value === 'core'
                  ? <Alert color="owlYellow" title="Non-durable subscription">{coreExplanation} Use it only for sources that publish without JetStream. It needs the Pulse grant subscribe:&lt;subject&gt; and receives new messages only.</Alert>
                  : <Text size="xs" c="dimmed">Its own JetStream durable consumer: an event is acknowledged only after its item is stored, redelivered after failures, and can be replayed.</Text>}
              </Stack>
            )}
          </form.Field>
          <form.Subscribe selector={(s) => s.values.delivery}>
            {(delivery) => delivery === 'core' ? null : (
              <form.Field name="policy">
                {(f) => (
                  <Stack gap={4}>
                    <Text size="sm" fw={500}>Start with</Text>
                    <SegmentedControl value={f.state.value} onChange={(v) => f.handleChange(v as Cursor['policy'])} aria-label="Start with"
                      data={[{ value: 'new', label: 'New events only' }, { value: 'all', label: 'Everything retained' }, { value: 'time', label: 'From a time' }, { value: 'seq', label: 'From a sequence' }]} />
                    {f.state.value !== 'new' && <Text size="xs" c="owlYellow">Delivering history is a replay: it is audited and needs the replay permission.</Text>}
                  </Stack>
                )}
              </form.Field>
            )}
          </form.Subscribe>
          <form.Subscribe selector={(s) => (s.values.delivery === 'core' ? 'new' : s.values.policy)}>
            {(p) => p === 'time' ? (
              <form.Field name="time">{(f) => <TextInput type="datetime-local" label="From" value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} />}</form.Field>
            ) : p === 'seq' ? (
              <form.Field name="seq">{(f) => <TextInput label="Stream sequence" value={f.state.value} onChange={(e) => f.handleChange(e.target.value.replace(/\D/g, ''))} />}</form.Field>
            ) : null}
          </form.Subscribe>
              </Stack>
            )}
          </form.Subscribe>
          <form.Field name="whilePaused">
            {(f) => (
              <Select label="While the space is paused" allowDeselect={false} value={f.state.value} onChange={(v) => f.handleChange((v ?? 'defer') as Subscription['while_paused'])}
                description={whilePausedOptions.find((o) => o.value === f.state.value)?.description}
                data={whilePausedOptions.map((o) => ({ value: o.value, label: o.label }))} />
            )}
          </form.Field>
        </Stack>
      </form>
      <Stack gap="sm" mt="sm">
        <form.Subscribe selector={(s) => ({ source: s.values.source, custom: s.values.custom, vars: s.values.vars })}>
          {({ source, custom, vars }) => {
            if (source !== 'custom') return null
            const parsed = parseDefinition(custom)
            return (
              <Accordion variant="contained">
                <Accordion.Item value="preview">
                  <Accordion.Control>Test against a sample event</Accordion.Control>
                  <Accordion.Panel>
                    {parsed.def && parsed.errors.length === 0
                      ? <PreviewPanel key={custom} def={parsed.def} vars={vars} />
                      : <Text size="sm" c="dimmed">Fix the definition first: {parsed.errors[0]}</Text>}
                  </Accordion.Panel>
                </Accordion.Item>
              </Accordion>
            )
          }}
        </form.Subscribe>
        {error && <Text c="owlRed" size="sm" role="alert" style={{ whiteSpace: 'pre-wrap' }}>{error}</Text>}
        <Group justify="flex-end">
          <Button variant="default" onClick={onClose}>Cancel</Button>
          <form.Subscribe selector={(s) => s.isSubmitting}>{(busy) => <Button type="submit" form={FORM_ID} loading={busy}>Subscribe</Button>}</form.Subscribe>
        </Group>
      </Stack>
    </Modal>
  )
}
