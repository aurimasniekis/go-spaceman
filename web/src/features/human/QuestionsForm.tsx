import { Badge, Button, Card, Checkbox, Group, Radio, Stack, Text, Textarea } from '@mantine/core'
import { IconCheck } from '@tabler/icons-react'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, ifMatch, unwrap, type HumanAction } from '@/api/client'
import { keys } from '@/api/queries'
import { errorMessage } from '@/components/ErrorAlert'
import { MarkdownView } from '@/components/MarkdownView'
import type { QuestionAnswer, QuestionItem, QuestionsReq, Resp } from './badges'

const hasOptions = (q: QuestionItem) => (q.options ?? []).length > 0
const acceptsText = (q: QuestionItem) => !hasOptions(q) || !!q.allow_text

/** A prompt as one plain line (its first non-empty line, Markdown marks dropped, cut short): the accessible name of its answer field. */
const plainPrompt = (p: string) => {
  const line = (p.split('\n').find((l) => l.trim() !== '') ?? '').replace(/[#*_`>[\]]/g, '').replace(/^\s*[-+]\s+/, '').trim()
  return line.length > 80 ? `${line.slice(0, 80)}…` : line
}

type Draft = Record<string, { choices: string[]; text: string }>

/** The starting answers: each question's default (the prefilled text of a free-text question). */
const initial = (qs: QuestionItem[]): Draft =>
  Object.fromEntries(qs.map((q) => [q.id, hasOptions(q) ? { choices: q.default ?? [], text: '' } : { choices: [], text: q.default?.[0] ?? '' }]))

const answered = (d: Draft[string] | undefined) => !!d && (d.choices.length > 0 || d.text.trim() !== '')

/**
 * The response form of a questions action: every question with radio buttons (one choice) or checkboxes (multi), an
 * optional text field and one submit. Required questions must be answered before the submit is enabled; the server
 * validates the answers against the request again.
 */
export function QuestionsForm({ action, onDone }: { action: HumanAction; onDone?: (a: HumanAction) => void }) {
  const qc = useQueryClient()
  const qs = ((action.request ?? {}) as QuestionsReq).questions ?? []
  const [draft, setDraft] = useState<Draft>(() => initial(qs))
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const set = (id: string, patch: Partial<Draft[string]>) => setDraft((d) => ({ ...d, [id]: { ...d[id], ...patch } }))
  const missing = qs.filter((q) => q.required && !answered(draft[q.id]))
  const any = qs.some((q) => answered(draft[q.id]))

  const submit = async () => {
    setError('')
    setBusy(true)
    const answers: Record<string, QuestionAnswer> = {}
    for (const q of qs) {
      const d = draft[q.id]
      if (!answered(d)) continue
      answers[q.id] = { choices: d.choices.length > 0 ? d.choices : undefined, text: d.text.trim() || undefined }
    }
    try {
      const next = unwrap(await api.POST('/spaces/{space_id}/human-actions/{action_id}/respond', {
        params: { path: { space_id: action.space_id, action_id: action.id }, header: { 'If-Match': ifMatch(action.version) } },
        body: { outcome: 'answered', answers },
      }))
      void qc.invalidateQueries({ queryKey: keys.human(action.space_id) })
      void qc.invalidateQueries({ queryKey: keys.humanPending })
      onDone?.(next)
    } catch (e) {
      setError(errorMessage(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form onSubmit={(e) => { e.preventDefault(); void submit() }} data-testid="questions-form">
      <Stack gap="md">
        {qs.map((q, i) => {
          const d = draft[q.id] ?? { choices: [], text: '' }
          const label = (
            <Group gap={6} wrap="nowrap" align="flex-start">
              <Text size="sm" fw={600}>{i + 1}.</Text>
              <div style={{ minWidth: 0, flex: 1 }}><MarkdownView source={q.prompt} spaceId={action.space_id} /></div>
              {q.required && <Badge size="xs" variant="light" color="owlRed">required</Badge>}
            </Group>
          )
          return (
            <Stack key={q.id} gap={6} data-testid={`question-${q.id}`}>
              {hasOptions(q) && (q.multi ? (
                <Checkbox.Group label={label} labelElement="div" value={d.choices} onChange={(v) => set(q.id, { choices: v })}>
                  <Stack gap={6} mt={6}>{(q.options ?? []).map((o) => <Checkbox key={o} value={o} label={o} />)}</Stack>
                </Checkbox.Group>
              ) : (
                <Radio.Group label={label} labelElement="div" value={d.choices[0] ?? ''} onChange={(v) => set(q.id, { choices: [v] })}>
                  <Stack gap={6} mt={6}>{(q.options ?? []).map((o) => <Radio key={o} value={o} label={o} />)}</Stack>
                </Radio.Group>
              ))}
              {hasOptions(q) && !q.multi && !q.required && d.choices.length > 0 && (
                <Button variant="subtle" size="compact-xs" style={{ alignSelf: 'flex-start' }} onClick={() => set(q.id, { choices: [] })}>
                  {`Clear the choice for question ${i + 1}`}
                </Button>
              )}
              {!hasOptions(q) && label}
              {acceptsText(q) && (
                <Textarea aria-label={`${hasOptions(q) ? 'Or write an answer to' : 'Answer to'} question ${i + 1}: ${plainPrompt(q.prompt)}`} autosize minRows={hasOptions(q) ? 1 : 2}
                  placeholder={hasOptions(q) ? 'Or write an answer' : 'Your answer'} value={d.text} onChange={(e) => set(q.id, { text: e.currentTarget.value })} />
              )}
            </Stack>
          )
        })}
        {error && <Text c="owlRed" size="sm" role="alert">{error}</Text>}
        <Group justify="space-between">
          <Text size="xs" c="dimmed">{missing.length > 0 ? `${missing.length} required ${missing.length === 1 ? 'question' : 'questions'} left` : 'Unanswered optional questions are left out.'}</Text>
          <Button type="submit" loading={busy} disabled={missing.length > 0 || !any} leftSection={<IconCheck size={14} />}>Send answers</Button>
        </Group>
      </Stack>
    </form>
  )
}

/** The recorded answers of a questions action: every question with its answer. */
export function QuestionsAnswers({ action }: { action: HumanAction }) {
  const qs = ((action.request ?? {}) as QuestionsReq).questions ?? []
  const answers = ((action.response ?? {}) as Resp).answers ?? {}
  if (qs.length === 0) return null
  return (
    <Stack gap="xs" mt="xs" data-testid="questions-answers">
      {qs.map((q, i) => {
        const a = answers[q.id]
        return (
          <Card key={q.id} withBorder padding="xs" data-testid={`answer-${q.id}`}>
            <Group gap={6} wrap="nowrap" align="flex-start">
              <Text size="sm" fw={600}>{i + 1}.</Text>
              <div style={{ minWidth: 0, flex: 1 }}><MarkdownView source={q.prompt} spaceId={action.space_id} /></div>
            </Group>
            {a && (a.choices ?? []).length > 0 && <Text size="sm">{(a.choices ?? []).join(', ')}</Text>}
            {a?.text && <Text size="sm" style={{ whiteSpace: 'pre-wrap' }}>{a.text}</Text>}
            {!a && <Text size="sm" c="dimmed">{q.required ? 'No answer' : 'Not answered'}</Text>}
          </Card>
        )
      })}
    </Stack>
  )
}
