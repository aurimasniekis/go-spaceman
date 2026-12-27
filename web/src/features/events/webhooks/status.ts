import type { WebhookRequestCount, WebhookSource } from '@/api/client'
import { datetime } from '@/lib/format'

/** The reason central gives for a source it disabled after a restore (ADR-0129). */
export const RESTORED_REASON = 'restored from a backup'

/** What became of one request, in words. An unknown result shows as central names it. */
const RESULTS: Record<string, string> = {
  stored: 'Accepted and stored',
  repeat: 'Accepted: a repeat of a stored event',
  unsupported: 'Accepted, but of a type SpaceMan does not handle',
  no_project: 'Accepted, but it names no project',
  inactive: 'Refused: the source is disabled or its space is archived',
  bad_method: 'Refused: not a POST request',
  bad_type: 'Refused: not application/json',
  bad_address: 'Refused: the sender is not on the allowed address list',
  bad_headers: 'Refused: the signature or token headers are missing or malformed (check the mode and the token in GitLab)',
  bad_timestamp: "Refused: the signed time is more than 5 minutes off (check the clocks of GitLab and central)",
  bad_credentials: 'Refused: the signature or token does not match the secret',
  too_large: 'Refused: the body is larger than 4 MiB',
  bad_read: 'Refused: the body did not arrive in time',
  bad_message_id: 'Refused: the message ID has an unexpected form',
  bad_body: 'Refused: not a GitLab event',
  rate_limited: 'Refused: more requests a minute than one source may send',
  busy: 'Refused: central was busy',
  store_full: 'Refused: the store of waiting events is full',
  error: 'Failed: an internal error in central',
}

const ACCEPTED = new Set(['stored', 'repeat', 'unsupported', 'no_project'])

export const resultText = (result: string) => RESULTS[result] ?? result
export const accepted = (result: string) => ACCEPTED.has(result)

/** What an administrator does about a refused request. */
function advice(result: string, authMode: string): string {
  switch (result) {
    case 'bad_credentials':
    case 'bad_headers':
      return authMode === 'signing'
        ? 'The webhook in GitLab signs with another token, or with none. Generate a signing token in GitLab, paste it here with Replace secret, and save the webhook.'
        : 'The webhook in GitLab sends another secret token, or none. Replace the secret here and paste the new one into the webhook in GitLab.'
    case 'bad_timestamp':
      return 'Set the clocks of GitLab and central right.'
    case 'bad_address':
      return 'Add the address GitLab sends from to the allowed addresses (Edit).'
    case 'inactive':
      return 'Restore the archived space, or use a source of another space.'
    case 'bad_method':
    case 'bad_type':
    case 'bad_body':
    case 'bad_message_id':
      return 'Check that the webhook in GitLab sends JSON and that nothing else posts to this address.'
    case 'too_large':
    case 'rate_limited':
      return 'Tick fewer triggers on the webhook, or send fewer projects to this source.'
    default:
      return 'Check central’s log and metrics.'
  }
}

export interface Status {
  label: string
  color: string
  detail?: string
}

const time = (v: string | undefined) => (v ? Date.parse(v) : 0)

/**
 * What an administrator is told about a source. The newest result decides: after a refused request it is not
 * "receiving", whatever arrived before. A missing last_event_at alone does not mean "waiting". The counts start at zero
 * when central starts.
 */
export function sourceStatus(s: WebhookSource, requests: WebhookRequestCount[] = []): Status {
  if (!s.enabled) {
    if (s.disabled_reason === RESTORED_REASON) {
      return { label: 'restored from a backup', color: 'owlYellow', detail: 'SpaceMan disabled this source after a restore. Review its grants, allowed lists and secret, then enable it.' }
    }
    return { label: 'disabled', color: 'gray', detail: s.disabled_reason ? `SpaceMan disabled this source: ${s.disabled_reason}` : 'Requests to this source are refused.' }
  }
  const newest = (list: WebhookRequestCount[]) => list.reduce<WebhookRequestCount | undefined>((a, b) => (!a || time(b.last) > time(a.last) ? b : a), undefined)
  const refused = newest(requests.filter((r) => !accepted(r.result)))
  const lastOK = [s.last_event_at, newest(requests.filter((r) => accepted(r.result)))?.last]
    .reduce<string | undefined>((a, b) => (time(b) > time(a) ? b : a), undefined)
  if (refused && time(refused.last) > time(lastOK)) {
    const since = lastOK ? `No request has been accepted since ${datetime(lastOK)}` : 'No request has been accepted since central started'
    return {
      label: 'requests refused',
      color: 'owlRed',
      detail: `SpaceMan is refusing GitLab’s requests. ${since}; the latest was refused at ${datetime(refused.last)}. ${resultText(refused.result)}. ${advice(refused.result, s.auth_mode)} Then send a test from GitLab; events refused meanwhile can be resent from the webhook’s recent events.`,
    }
  }
  if (s.last_event_at) return { label: 'receiving', color: 'owlGreen' }
  if (requests.length > 0) {
    return { label: 'no stored event', color: 'owlYellow', detail: 'Verified requests arrived, but none holds an event SpaceMan stores. See what became of the requests below.' }
  }
  return { label: 'waiting for the first event', color: 'owlBlue', detail: 'No verified event has arrived yet.' }
}
