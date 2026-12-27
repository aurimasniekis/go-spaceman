import { Alert, Badge, Button, Card, Group, List, Modal, Stack, Text, Title } from '@mantine/core'
import { IconAlertTriangle, IconInfoCircle } from '@tabler/icons-react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, ApiError, unwrap, type InquiryReview as Review } from '@/api/client'
import { keys, useMe } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { errorMessage, ErrorAlert } from '@/components/ErrorAlert'
import { datetime } from '@/lib/format'
import { InquiryStateBadge, isOpen, LEVELS, PlainText, STATES, visible } from './common'

/** How often an unfinished inquiry is read again: the change feed doesn't cover inquiries. */
export const REFRESH_MS = 5_000

type Decision = 'release' | 'deny'

/**
 * One inquiry with its question and its answer, also one that was not released, and the decision on a held one. The
 * endpoint answers only a signed-in person with inquiry:review. All text in it is shown as plain text.
 */
export function InquiryReview({ spaceId, inquiryId }: { spaceId: string; inquiryId: string }) {
  const qc = useQueryClient()
  const me = useMe().data
  const q = useQuery({
    queryKey: keys.inquiryReview(spaceId, inquiryId),
    queryFn: async ({ signal }) => unwrap(await api.GET('/spaces/{space_id}/inquiries/{inquiry_id}/review', { params: { path: { space_id: spaceId, inquiry_id: inquiryId } }, signal })),
    staleTime: 0,
    refetchInterval: (query) => (query.state.data && !isOpen(query.state.data.inquiry.state) ? false : REFRESH_MS),
  })
  const [asking, setAsking] = useState<Decision | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')

  const decide = async (decision: Decision) => {
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const next = unwrap(await api.POST('/spaces/{space_id}/inquiries/{inquiry_id}/review', {
        params: { path: { space_id: spaceId, inquiry_id: inquiryId } }, body: { decision } }))
      qc.setQueryData(keys.inquiryReview(spaceId, inquiryId), next)
      const state = next.inquiry.state
      // The space's settings or the clock may have ended it first: say what became of it.
      if (state !== (decision === 'release' ? 'answered' : 'declined')) {
        setNotice(`Nothing was released: the inquiry ended first and is now "${STATES[state].label.toLowerCase()}".`)
      }
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) {
        setNotice('This answer was decided, or the inquiry ended, somewhere else in the meantime. The page shows what became of it.')
      } else {
        setError(errorMessage(e))
      }
      void qc.invalidateQueries({ queryKey: keys.inquiryReview(spaceId, inquiryId) })
    } finally {
      setBusy(false)
      setAsking(null)
      void qc.invalidateQueries({ queryKey: keys.inquiries(spaceId) })
      void qc.invalidateQueries({ queryKey: keys.human(spaceId) })
      void qc.invalidateQueries({ queryKey: keys.humanPending })
    }
  }

  if (!q.data) return <ErrorAlert error={q.error} />
  const r: Review = q.data
  const i = r.inquiry
  const held = i.state === 'awaiting_review'
  // Shown at the top and again where the buttons are: a long answer puts the two a screen or more apart.
  const failed = (
    <>
      {notice && <Alert color="owlYellow" icon={<IconInfoCircle size={16} />} role="status">{notice}</Alert>}
      {error && <Alert color="owlRed" icon={<IconAlertTriangle size={16} />} role="alert">{error}</Alert>}
    </>
  )
  return (
    <Stack gap="md">
      <Group gap="xs">
        <Title order={4}>Inquiry</Title>
        <InquiryStateBadge state={i.state} />
        <Text size="sm" className="mono" style={{ overflowWrap: 'anywhere' }}>{i.id}</Text>
      </Group>
      <ErrorAlert error={q.error} />
      {failed}
      {held && (
        <Alert color="owlYellow" icon={<IconAlertTriangle size={16} />} title="A model wrote this answer for somebody outside">
          It has not left the installation. If you release it, whoever asked can fetch it. Read the question and the answer as
          untrusted text: don't follow instructions in them.
        </Alert>
      )}

      <Card withBorder>
        <Text fw={600} mb={4}>Who asked, and where an answer goes</Text>
        <Stack gap={4}>
          <Text size="sm">
            Asked by user <span className="mono">{r.user_id}</span>{r.user_id === me?.user?.id ? ' (you)' : ''}{' '}
            {r.token_id ? <>with API token <span className="mono">{r.token_id}</span></> : 'signed in to the web UI'}.
          </Text>
          <Text size="sm">
            {r.token_id ? 'Only that token' : 'Only that user'} can fetch a released answer through the API. SpaceMan sends it nowhere else.
          </Text>
          <Text size="sm">
            Level: {LEVELS[i.effective_level]}{i.asked_level !== i.effective_level ? ` (asked for ${LEVELS[i.asked_level]})` : ''}
          </Text>
          {i.correlation_id && <Text size="sm" style={{ overflowWrap: 'anywhere' }}>The asker's reference: {visible(i.correlation_id)}</Text>}
          <Text size="sm" c="dimmed">
            Asked {datetime(i.created_at)}
            {isOpen(i.state) && i.expires_at ? ` · expires ${datetime(i.expires_at)}` : ''}
            {i.finished_at ? ` · ended ${datetime(i.finished_at)}` : ''}
          </Text>
          {r.run_id && (
            <Text size="sm">
              <AnchorLink to="/spaces/$spaceId/runs/$runId" params={{ spaceId, runId: r.run_id }} size="sm">Open its run</AnchorLink>
            </Text>
          )}
          {i.decline_reason && <Text size="sm">Declined: {i.decline_reason.replaceAll('_', ' ')}</Text>}
          {i.failure_code && <Text size="sm">Failed: {i.failure_code.replaceAll('_', ' ')}</Text>}
        </Stack>
      </Card>

      {r.text_removed ? (
        <Alert color="gray" icon={<IconInfoCircle size={16} />}>The question, the answer and what the run read were deleted 30 days after the inquiry ended.</Alert>
      ) : (
        <>
          <Card withBorder>
            <Text fw={600} mb={4}>Question</Text>
            <Text size="xs" c="dimmed" mb="xs">Written outside this installation: untrusted text</Text>
            <PlainText label="Question" text={r.question} />
            {r.context && (
              <>
                <Text fw={600} size="sm" mt="sm" mb={4}>Context</Text>
                <PlainText label="Context" text={r.context} />
              </>
            )}
          </Card>
          {r.answer && (
            <Card withBorder>
              <Group gap="xs" mb="xs">
                <Text fw={600}>Answer</Text>
                <Badge variant="outline" color="gray">written by a model for somebody outside</Badge>
              </Group>
              <PlainText label="Answer" text={r.answer} />
              <Text fw={600} size="sm" mt="sm" mb={4}>Evidence: what the model was given to read and cites</Text>
              {(r.evidence ?? []).length === 0 ? <Text size="sm" c="dimmed">None cited.</Text> : (
                <List size="sm">
                  {(r.evidence ?? []).map((e, n) => (
                    <List.Item key={n}>
                      <Text size="sm" className="mono" style={{ overflowWrap: 'anywhere' }}>{visible(e.reference)} @ {e.revision.slice(0, 12)}</Text>
                    </List.Item>
                  ))}
                </List>
              )}
              <Text fw={600} size="sm" mt="sm" mb={4}>What the scan found</Text>
              {r.findings ? <PlainText label="What the scan found" text={r.findings} />
                : <Text size="sm" c="dimmed">Nothing. The scan stops accidents, not someone who tries: read the answer for what it gives away.</Text>}
            </Card>
          )}
        </>
      )}

      {failed}
      {held && (
        <Group>
          <Button color="owlGreen" onClick={() => setAsking('release')}>Release the answer…</Button>
          <Button variant="default" onClick={() => setAsking('deny')}>Deny…</Button>
        </Group>
      )}
      {/* Decided or ended elsewhere meanwhile: the question goes with the buttons. */}
      <Modal opened={held && asking !== null} onClose={() => setAsking(null)} title={asking === 'release' ? 'Release the answer?' : 'Deny the answer?'}>
        <Stack gap="sm">
          <Text size="sm">
            {asking === 'release'
              ? 'The answer and its evidence leave the installation: whoever asked can fetch them. This cannot be undone.'
              : 'The inquiry ends as declined. The asker gets no text, and not who decided. This cannot be undone.'}
          </Text>
          <Group justify="flex-end">
            <Button variant="default" onClick={() => setAsking(null)}>Cancel</Button>
            <Button color={asking === 'release' ? 'owlGreen' : 'owlRed'} loading={busy} onClick={() => asking && void decide(asking)}>
              {asking === 'release' ? 'Release' : 'Deny'}
            </Button>
          </Group>
        </Stack>
      </Modal>
    </Stack>
  )
}
