import { Alert, Button, Card, Checkbox, Group, NumberInput, Select, SimpleGrid, Stack, Switch, Text, Textarea, TextInput, Title } from '@mantine/core'
import { IconAlertTriangle, IconInfoCircle } from '@tabler/icons-react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, ifMatch, unwrap, type InquiryLimits, type InquirySettings, type Repository } from '@/api/client'
import { keys, useRepositories, useSpace } from '@/api/queries'
import { errorMessage, ErrorAlert } from '@/components/ErrorAlert'
import { notifyOk } from '@/lib/notify'
import { InquiryAccount } from './InquiryAccount'
import { LEVELS, type Level } from './common'

const LIMITS: { key: keyof InquiryLimits; label: string; description?: string }[] = [
  { key: 'daily_tokens', label: 'Tokens per day', description: 'Has to be set to turn inquiries on. Usage arrives late, so it is applied late. 0: not set' },
  { key: 'running', label: 'Running at once' },
  { key: 'unfinished', label: 'Unfinished at once' },
  { key: 'held', label: 'Waiting for a person' },
  { key: 'held_per_token', label: 'Waiting for a person, per token' },
  { key: 'hourly_per_token', label: 'New per hour, per token' },
  { key: 'daily', label: 'New per day' },
  { key: 'run_minutes', label: 'Run time, minutes' },
  { key: 'open_minutes', label: 'Time to start and finish, minutes' },
  { key: 'review_hours', label: 'Time to review, hours' },
  { key: 'reads', label: 'Reads per inquiry' },
  { key: 'read_bytes', label: 'Bytes read per inquiry' },
]

const rank = (l: Level) => Object.keys(LEVELS).indexOf(l)

const lines = (s: string) => s.split('\n').map((l) => l.trim()).filter(Boolean)

/** A list of entries, one per line. The text is kept as typed; the entries are what is saved. */
function LinesField({ label, description, value, onChange }: { label: string; description: string; value: string[]; onChange: (v: string[]) => void }) {
  const [text, setText] = useState(value.join('\n'))
  return <Textarea label={label} description={description} autosize minRows={2} value={text}
    onChange={(e) => { setText(e.currentTarget.value); onChange(lines(e.currentTarget.value)) }} />
}

/** Reads a space's inquiry settings and its form. Only installation administrators may. */
export function InquirySettingsPage({ spaceId }: { spaceId: string }) {
  const settings = useQuery({
    queryKey: keys.inquirySettings(spaceId),
    queryFn: async ({ signal }) => unwrap(await api.GET('/spaces/{space_id}/inquiry-settings', { params: { path: { space_id: spaceId } }, signal })),
  })
  const repos = useRepositories(spaceId)
  const space = useSpace(spaceId)
  return (
    <Stack gap="md">
      <ErrorAlert error={settings.error ?? repos.error} />
      <Alert color="owlYellow" icon={<IconAlertTriangle size={16} />} title="What turning inquiries on means">
        <Stack gap={4}>
          <Text size="sm">Answers leave this installation. By default no person looks at one first: SpaceMan's scan holds the ones it finds suspicious. The scan stops accidents, not someone who tries.</Text>
          <Text size="sm">Inquiries use up the chosen subscription's normal limits.</Text>
          <Text size="sm">Other workers on the same machine could read or interfere with an inquiry's files.</Text>
          <Text size="sm">Existing operator API tokens that aren't narrowed to certain permissions can ask and read inquiries too.</Text>
        </Stack>
      </Alert>
      {settings.data && repos.data && (
        <Form key={spaceId} spaceId={spaceId} saved={settings.data} repos={repos.data.items} spaceName={space.data?.name ?? ''} />
      )}
      <InquiryAccount spaceId={spaceId} />
    </Stack>
  )
}

function Form({ spaceId, saved, repos, spaceName }: { spaceId: string; saved: InquirySettings; repos: Repository[]; spaceName: string }) {
  const qc = useQueryClient()
  // The form edits a copy of the settings as they were read (base). Newer ones replace an untouched copy at once, and a
  // changed one only when asked to: somebody else's save doesn't drop what is typed here. revision remounts the fields.
  const [{ base, s, revision }, setForm] = useState({ base: saved, s: saved, revision: 0 })
  const load = (next: InquirySettings) => setForm((cur) => ({ base: next, s: next, revision: cur.revision + 1 }))
  const stale = saved.version !== base.version
  if (stale && JSON.stringify(s) === JSON.stringify(base)) load(saved)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const set = <K extends keyof InquirySettings>(k: K, v: InquirySettings[K]) => setForm((cur) => ({ ...cur, s: { ...cur.s, [k]: v } }))

  // What saving closes (ADR-0130). Turning inquiries off and a further denied path close every held answer; a lower
  // level those above it; a repository that is removed, moved to another branch or read with a listed path less closes
  // those that could read it, which only central knows.
  const off = saved.enabled && !s.enabled
  const denies = s.denied_paths.some((p) => !saved.denied_paths.includes(p))
  const narrows = saved.repositories.some((c) => !s.repositories.some((n) => n.repository_id === c.repository_id && n.branch === c.branch &&
    (c.summary_paths ?? []).every((p) => (n.summary_paths ?? []).includes(p))))
  const lowers = rank(s.max_level) < rank(saved.max_level)
  const closes = off || denies || narrows || lowers
  const held = useQuery({
    queryKey: keys.inquiryList(spaceId, 'awaiting_review'),
    enabled: closes,
    staleTime: 0,
    refetchInterval: 10_000,
    queryFn: async ({ signal }) => unwrap(await api.GET('/spaces/{space_id}/inquiries', {
      params: { path: { space_id: spaceId }, query: { state: 'awaiting_review', limit: 100 } }, signal })),
  })
  const every = off || denies
  const affected = held.data?.items.filter((i) => every || narrows || rank(i.effective_level) > rank(s.max_level)).length ?? 0
  const more = !!held.data?.next_cursor
  const answers = `${affected}${more ? ' or more' : ''} held ${affected === 1 && !more ? 'answer' : 'answers'}`
  const why = off ? 'turning inquiries off ends every unfinished one.'
    : denies ? 'a denied path may be in any repository, so none of them is released after that. Running inquiries end too.'
    : narrows ? 'only those that could read what you remove. Running inquiries end too.'
    : 'those above the new level. Running ones above it end too.'

  const named = spaceName === '' || s.public_names.some((n) => n.toLowerCase() === spaceName.toLowerCase())
  const gone = s.repositories.filter((r) => !repos.some((x) => x.id === r.repository_id))

  const save = async () => {
    setBusy(true)
    setError('')
    const { space_id: _, version, ...rest } = s as InquirySettings & { $schema?: string }
    const { $schema: __, ...body } = rest as typeof rest & { $schema?: string }
    try {
      const next = unwrap(await api.PUT('/spaces/{space_id}/inquiry-settings', {
        params: { path: { space_id: spaceId }, header: { 'If-Match': ifMatch(version) } },
        body: { ...body, repositories: body.repositories.filter((r) => repos.some((x) => x.id === r.repository_id)) } }))
      load(next)
      qc.setQueryData(keys.inquirySettings(spaceId), next)
      void qc.invalidateQueries({ queryKey: keys.inquiries(spaceId) })
      void qc.invalidateQueries({ queryKey: keys.human(spaceId) })
      notifyOk('Inquiry settings saved')
    } catch (e) {
      setError(errorMessage(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form onSubmit={(e) => { e.preventDefault(); void save() }} aria-label="Inquiry settings">
      <Stack gap="md" key={revision}>
        {stale && (
          <Alert color="owlYellow" icon={<IconInfoCircle size={16} />} role="status" title="Somebody else saved these settings">
            What you typed is kept, but saving it is refused.{' '}
            <Button size="compact-sm" variant="default" onClick={() => load(saved)}>Load theirs and drop mine</Button>
          </Alert>
        )}
        <Card withBorder>
          <Stack gap="sm">
            <Switch label="Inquiries are on" checked={s.enabled} onChange={(e) => set('enabled', e.currentTarget.checked)}
              description="Off by default. Turning them off ends every unfinished inquiry" />
            <SimpleGrid cols={{ base: 1, sm: 3 }}>
              <Select label="Highest level" allowDeselect={false} value={s.max_level} onChange={(v) => v && set('max_level', v as Level)}
                data={Object.entries(LEVELS).map(([value, label]) => ({ value, label }))} description="Limits which files can be read" />
              <Select label="A person reviews" allowDeselect={false} value={s.review_mode} onChange={(v) => v && set('review_mode', v as InquirySettings['review_mode'])}
                data={[{ value: 'held', label: 'Answers the scan holds' }, { value: 'every', label: 'Every answer' }]} description="Before an answer leaves" />
              <TextInput label="Model" value={s.model} onChange={(e) => set('model', e.currentTarget.value)} description="The Claude model; needed to turn them on" />
            </SimpleGrid>
          </Stack>
        </Card>

        <Card withBorder>
          <Title order={5} mb={4}>Repositories that may be read</Title>
          <Text size="sm" c="dimmed" mb="sm">
            Paths are written from the top of the repository: a file or a folder, * for any characters and ? for one within a name. No ** and no […].
            A folder stands for everything in it, so listing one opens the configuration files in it too, except those always denied (keys, .env, credentials, agent instructions and the like).
          </Text>
          <Stack gap="sm">
            {repos.length === 0 && <Text size="sm">The space has no repositories.</Text>}
            {repos.map((r) => {
              const chosen = s.repositories.find((x) => x.repository_id === r.id)
              const change = (patch: Partial<InquirySettings['repositories'][number]>) =>
                set('repositories', s.repositories.map((x) => (x.repository_id === r.id ? { ...x, ...patch } : x)))
              return (
                <Stack key={r.id} gap={6}>
                  <Checkbox label={r.name} checked={!!chosen} disabled={!r.url && !chosen}
                    description={r.url ? undefined : "Cloned by hand (no clone URL): inquiries can't read it, and an inquiry of a space that lists it fails"}
                    onChange={(e) => set('repositories', e.currentTarget.checked
                      ? [...s.repositories, { repository_id: r.id, branch: r.default_branch, public_label: '', summary_paths: [] }]
                      : s.repositories.filter((x) => x.repository_id !== r.id))} />
                  {chosen && (
                    <Stack gap={6} pl="xl">
                      <SimpleGrid cols={{ base: 1, sm: 2 }}>
                        <TextInput label={`Branch of ${r.name}`} value={chosen.branch} onChange={(e) => change({ branch: e.currentTarget.value })} />
                        <TextInput label={`Public label of ${r.name}`} description="The name answers and evidence use instead of the repository's"
                          value={chosen.public_label} onChange={(e) => change({ public_label: e.currentTarget.value })} />
                      </SimpleGrid>
                      <LinesField label={`Paths of ${r.name} readable at every level`} description="One per line; README files are always readable"
                        value={chosen.summary_paths} onChange={(v) => change({ summary_paths: v })} />
                    </Stack>
                  )}
                </Stack>
              )
            })}
            {gone.length > 0 && <Text size="sm">A listed repository is no longer in the space; saving drops it.</Text>}
          </Stack>
        </Card>

        <Card withBorder>
          <Stack gap="sm">
            <LinesField label="Denied paths" description="Never readable, at any level. One per line; a single name counts at any depth unless it starts with /" value={s.denied_paths} onChange={(v) => set('denied_paths', v)} />
            <LinesField label="Public names" description="Real names that don't hold an answer, such as the space's or a repository's. One per line" value={s.public_names} onChange={(v) => set('public_names', v)} />
            {!named && (
              <Alert color="owlYellow" icon={<IconInfoCircle size={16} />}>
                The space's name, {spaceName}, is not listed as public: an answer that says it is held for a person.
              </Alert>
            )}
            <LinesField label="Link hosts" description="Host names an answer may link to, such as docs.example.com. One per line" value={s.link_hosts} onChange={(v) => set('link_hosts', v)} />
            <Textarea label="Text for the model" description="What it is told about the project, written for outsiders: an answer can repeat it" autosize minRows={3}
              maxLength={8000} value={s.extra_text} onChange={(e) => set('extra_text', e.currentTarget.value)} />
          </Stack>
        </Card>

        <Card withBorder>
          <Title order={5} mb="xs">Limits</Title>
          <SimpleGrid cols={{ base: 1, sm: 3 }}>
            {LIMITS.map((l) => (
              <NumberInput key={l.key} label={l.label} description={l.description} min={l.key === 'daily_tokens' ? 0 : 1} allowDecimal={false} allowNegative={false}
                thousandSeparator="," value={s.limits[l.key]} onChange={(v) => set('limits', { ...s.limits, [l.key]: typeof v === 'number' ? v : 0 })} />
            ))}
          </SimpleGrid>
        </Card>
        {closes && held.data && (affected > 0 ? (
          <Alert color="owlYellow" icon={<IconInfoCircle size={16} />} role="status">
            Saving closes {narrows && !every ? 'up to ' : ''}{answers}: {why}
          </Alert>
        ) : <Text size="sm" c="dimmed">No held answer is closed by this. {every || narrows ? 'Running inquiries end.' : 'Running ones above the new level end.'}</Text>)}
        {error && <Alert color="owlRed" icon={<IconAlertTriangle size={16} />} role="alert" title="Not saved">{error}</Alert>}
        <Group justify="flex-end"><Button type="submit" loading={busy}>Save settings</Button></Group>
      </Stack>
    </form>
  )
}
