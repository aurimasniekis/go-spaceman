import { Badge, Tooltip } from '@mantine/core'
import type { Run } from '@/api/client'
import { useSpaceAccounts } from '@/api/queries'

/**
 * The Claude account the run is on now, by its display name, in the run header. A run that is not on the space's
 * default account for its harness (a failover or switch stand-in) says so. Nothing shows for another harness, a run
 * with no named account (a gateway run), or a viewer who can't read the space's account names (the binding list is
 * config-gated); an account name is never guessed from its ID. The run row changes on a switch and the run and account
 * changes invalidate the queries, so the chip follows without a reload.
 */
export function RunAccountBadge({ run, testId }: { run: Run; testId?: string }) {
  const accounts = useSpaceAccounts(run.space_id)
  const ref = run.launch.account_ref
  if (run.harness !== 'claude-code' || !ref) return null
  const account = (accounts.data ?? []).find((a) => a.account_id === ref)
  if (!account?.name) return null
  const fallback = (accounts.data ?? []).some((a) => a.default && a.account_id !== ref && a.harness === run.harness)
  return (
    <Tooltip label={fallback ? `Running on ${account.name}, a stand-in: not the space's default account` : `Claude account: ${account.name}`}
      events={{ hover: true, focus: true, touch: true }}>
      <Badge variant={fallback ? 'outline' : 'light'} color="gray" tabIndex={0} data-testid={testId ?? 'run-account-badge'} data-fallback={fallback || undefined}
        style={{ flexShrink: 0, overflow: 'visible', textTransform: 'none', whiteSpace: 'nowrap' }}>
        {account.name}{fallback ? ' · stand-in' : ''}
      </Badge>
    </Tooltip>
  )
}
