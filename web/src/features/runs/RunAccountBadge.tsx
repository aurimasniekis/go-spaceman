import { Badge, Tooltip } from '@mantine/core'
import type { Run } from '@/api/client'
import { useSpaceAccounts } from '@/api/queries'

/**
 * The Claude account this run is on, by its display name, in the run header. A run that is not on the space's default
 * account for its harness (a failover or switch stand-in) says so. A failover or switch does not move a run to another
 * account: it parks the run and starts a new run on the target account, so each run's chip keeps the account that run
 * is on, and the new run shows the new account. Nothing shows for another harness, a run with no named account (a gateway
 * run), or a viewer who can't read the space's account names (the binding list is config-gated); an account name is never
 * guessed from its ID. A rename of the account updates the chip.
 */
export function RunAccountBadge({ run, testId }: { run: Run; testId?: string }) {
  const accounts = useSpaceAccounts(run.space_id)
  const ref = run.launch.account_ref
  if (run.harness !== 'claude-code' || !ref) return null
  const account = (accounts.data ?? []).find((a) => a.account_id === ref)
  if (!account?.name) return null
  const fallback = (accounts.data ?? []).some((a) => a.default && a.account_id !== ref && a.harness === run.harness)
  return (
    <Tooltip label={fallback ? `Claude account: ${account.name}, a stand-in: not the space's default account` : `Claude account: ${account.name}`}
      events={{ hover: true, focus: true, touch: true }}>
      <Badge variant={fallback ? 'outline' : 'light'} color="gray" tabIndex={0} data-testid={testId ?? 'run-account-badge'} data-fallback={fallback || undefined}
        style={{ flexShrink: 1, minWidth: 0, maxWidth: '100%', overflow: 'hidden', textOverflow: 'ellipsis', textTransform: 'none', whiteSpace: 'nowrap' }}
        styles={{ label: { overflow: 'hidden', textOverflow: 'ellipsis' } }}>
        {account.name}{fallback ? ' · stand-in' : ''}
      </Badge>
    </Tooltip>
  )
}
