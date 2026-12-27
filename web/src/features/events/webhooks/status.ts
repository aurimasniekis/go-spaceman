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
  inactive: 'Refused: the source was disabled or its space archived',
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

/** What an administrator does about a refused request. `inactive` is told apart in sourceStatus. */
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
      return 'Only if the refused sender is your GitLab, add its address to the allowed addresses (Edit).'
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
 * "receiving", whatever arrived before. SpaceMan cannot tell who sent a request that failed verification, so only a
 * source that never accepted one is called broken. A missing last_event_at alone does not mean "waiting". The counts
 * start at zero when central starts.
 */
export function sourceStatus(s: WebhookSource, requests: WebhookRequestCount[] = []): Status {
  if (!s.enabled) {
    if (s.disabled_reason === RESTORED_REASON) {
      return { label: 'restored from a backup', color: 'owlYellow', detail: 'SpaceMan disabled this source after a restore. Review its grants, allowed lists and secret, then enable it.' }
    }
    return { label: 'disabled', color: 'gray', detail: s.disabled_reason ? `SpaceMan disabled this source: ${s.disabled_reason}` : 'Requests to this source are refused.' }
  }
  const newest = (list: WebhookRequestCount[]) => list.reduce<WebhookRequestCount | undefined>((a, b) => (!a || time(b.last) > time(a.last) ? b : a), undefined)
  const ok = requests.filter((r) => accepted(r.result))
  const refused = newest(requests.filter((r) => !accepted(r.result)))
  const lastOK = [s.last_event_at, newest(ok)?.last]
    .reduce<string | undefined>((a, b) => (time(b) > time(a) ? b : a), undefined)
  if (refused && time(refused.last) > time(lastOK)) return refusedStatus(s.auth_mode, refused, lastOK)
  // Central also sets last_event_at for a request that stores nothing.
  if (ok.length > 0 && ok.every((r) => r.result === 'unsupported' || r.result === 'no_project')) {
    return { label: 'nothing stored since start', color: 'owlYellow', detail: 'Verified requests arrived since central started, but none held an event SpaceMan stores. See what became of the requests below.' }
  }
  if (s.last_event_at) return { label: 'receiving', color: 'owlGreen' }
  return { label: 'waiting for the first event', color: 'owlBlue', detail: 'No verified event has arrived yet.' }
}

function refusedStatus(authMode: string, refused: WebhookRequestCount, lastOK: string | undefined): Status {
  const history = lastOK ? `The last accepted request was at ${datetime(lastOK)}.` : 'No request has been accepted.'
  const latest = `The newest, at ${datetime(refused.last)}, was refused: ${resultText(refused.result).replace(/^(Refused|Failed): /, '')}.`
  let next: string
  if (refused.result === 'inactive') {
    // The source is enabled now: the reason belongs to the time the request arrived.
    next = 'It was so when the request arrived. Send a test from GitLab; if that is refused too, check whether the source’s space is archived.'
  } else if (lastOK) {
    next = `It may come from GitLab, from a second webhook with this address, or from anyone else who knows it. Look at the webhook’s recent events in GitLab. If failed ones are listed there: ${advice(refused.result, authMode)} Then send a test; the failed events can be resent from that list. Otherwise this source needs no change.`
  } else {
    next = `${advice(refused.result, authMode)} Then send a test from GitLab; events refused meanwhile can be resent from the webhook’s recent events.`
  }
  return {
    label: lastOK ? 'latest request refused' : 'requests refused',
    color: lastOK ? 'owlYellow' : 'owlRed',
    detail: `${history} ${latest} ${next}`,
  }
}
