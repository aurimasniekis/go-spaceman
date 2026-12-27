import type { WebhookRequestCount, WebhookSource } from '@/api/client'

/** The reason central gives for a source it disabled after a restore (ADR-0129). */
export const RESTORED_REASON = 'restored from a backup'

/** The source with the reason central may give for having disabled it itself. */
export type SourceWithReason = WebhookSource & { disabled_reason?: string }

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

export interface Status {
  label: string
  color: string
  detail?: string
}

/**
 * What an administrator is told about a source. A missing last_event_at alone does not mean "waiting": the source can be
 * disabled, its requests refused, or what arrived may be of a kind that is not stored. The counts start at zero when
 * central starts.
 */
export function sourceStatus(s: SourceWithReason, requests: WebhookRequestCount[] = []): Status {
  if (!s.enabled) {
    if (s.disabled_reason === RESTORED_REASON) {
      return { label: 'restored from a backup', color: 'owlYellow', detail: 'SpaceMan disabled this source after a restore. Review its grants, allowed lists and secret, then enable it.' }
    }
    return { label: 'disabled', color: 'gray', detail: s.disabled_reason ? `SpaceMan disabled this source: ${s.disabled_reason}` : 'Requests to this source are refused.' }
  }
  if (s.last_event_at) return { label: 'receiving', color: 'owlGreen' }
  if (requests.some((r) => accepted(r.result))) {
    return { label: 'no stored event', color: 'owlYellow', detail: 'Verified requests arrived, but none holds an event SpaceMan stores. See what became of the requests below.' }
  }
  if (requests.length > 0) {
    return { label: 'requests refused', color: 'owlRed', detail: 'Requests arrived, but none was accepted. See what became of them below.' }
  }
  return { label: 'waiting for the first event', color: 'owlBlue', detail: 'No verified event has arrived yet.' }
}
