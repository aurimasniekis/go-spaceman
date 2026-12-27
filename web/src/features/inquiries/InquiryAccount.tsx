import { Alert, Button, Card, Checkbox, Select, Stack, Text, Title } from '@mantine/core'
import { IconAlertTriangle, IconCheck, IconInfoCircle } from '@tabler/icons-react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { api, unwrap } from '@/api/client'
import { keys, useAccounts, useNodes } from '@/api/queries'
import { errorMessage, ErrorAlert } from '@/components/ErrorAlert'
import { datetime } from '@/lib/format'
import { notifyOk } from '@/lib/notify'

/** The account a space's inquiries run on: chosen and confirmed by an installation administrator (ADR-0130). */
export function InquiryAccount({ spaceId }: { spaceId: string }) {
  const qc = useQueryClient()
  const q = useQuery({
    queryKey: keys.inquiryAccount(spaceId),
    queryFn: async ({ signal }) => unwrap(await api.GET('/spaces/{space_id}/inquiry-account', { params: { path: { space_id: spaceId } }, signal })),
    staleTime: 0,
  })
  const accounts = (useAccounts().data ?? []).filter((a) => a.kind === 'claude_oauth_token')
  const node = useNodes().data?.find((n) => n.id === q.data?.node_id)
  const [account, setAccount] = useState<string | null>(null)
  const [shared, setShared] = useState(false)
  const [checked, setChecked] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const a = q.data
  const name = (id: string) => accounts.find((x) => x.id === id)?.name ?? id

  const run = async (act: () => Promise<void>) => {
    setBusy(true)
    setError('')
    try {
      await act()
      await qc.invalidateQueries({ queryKey: keys.inquiryAccount(spaceId) })
    } catch (e) {
      setError(errorMessage(e))
    } finally {
      setBusy(false)
    }
  }
  const confirm = () => run(async () => {
    const next = unwrap(await api.PUT('/spaces/{space_id}/inquiry-account', { params: { path: { space_id: spaceId } },
      body: { account_id: account!, node_id: a!.node_id, harness_version: a!.harness_version, shared, checked } }))
    qc.setQueryData(keys.inquiryAccount(spaceId), next)
    setChecked(false)
    notifyOk('Account confirmed')
  })
  const unblock = () => run(async () => {
    const res = await api.DELETE('/accounts/{account_id}/inquiry-block', { params: { path: { account_id: a!.confirmed!.account_id } } })
    if (res.error !== undefined) unwrap(res)
    notifyOk('Account unblocked')
  })

  return (
    <Card withBorder>
      <Title order={5} mb={4}>Account</Title>
      <ErrorAlert error={q.error} />
      {a && (
        <Stack gap="sm">
          {a.confirmed ? (
            <Text size="sm">
              <b>{name(a.confirmed.account_id)}</b> was confirmed {datetime(a.confirmed_at)} by <span className="mono">{a.confirmed_by}</span> for
              Claude Code {a.confirmed.harness_version}{a.confirmed.shared ? '. It also serves normal work, whose usage limit inquiries can use up' : ''}.
            </Text>
          ) : <Text size="sm">No account is confirmed.</Text>}
          {a.problem && <Alert color="owlYellow" icon={<IconInfoCircle size={16} />}>Inquiries can't run now: {a.problem}</Alert>}
          {a.blocked && (
            <Alert color="owlRed" icon={<IconAlertTriangle size={16} />} title="The account is blocked for inquiries">
              <Text size="sm" mb="xs">{a.blocked}. Look at the settings of the account's organisation before you unblock it.</Text>
              <Button size="xs" variant="default" loading={busy} onClick={() => void unblock()}>Unblock the account</Button>
            </Alert>
          )}
          {a.harness_version === '' ? (
            <Text size="sm">The space's node has no Claude Code version that can run inquiries, so no account can be confirmed.</Text>
          ) : (
            <>
              <Text size="sm">
                Before confirming, run the check with the real account that the harness contract describes (docs/contracts/harnesses.md, "Locked
                inquiry launch") on node <b>{node?.name ?? a.node_id}</b> with Claude Code {a.harness_version}.
              </Text>
              <Select label="Claude subscription" placeholder="Choose an account" value={account} onChange={setAccount}
                data={accounts.map((x) => ({ value: x.id, label: x.name }))} />
              <Checkbox label="The account may also serve normal work" checked={shared} onChange={(e) => setShared(e.currentTarget.checked)}
                description="Inquiries can then use up the usage limit that normal runs share" />
              <Checkbox label="The check passed for this account, node and version, and the account's organisation has no managed settings"
                checked={checked} onChange={(e) => setChecked(e.currentTarget.checked)} />
              <div>
                <Button leftSection={<IconCheck size={14} />} disabled={!account || !checked} loading={busy} onClick={() => void confirm()}>Confirm the account</Button>
              </div>
            </>
          )}
          {error && <Alert color="owlRed" icon={<IconAlertTriangle size={16} />} role="alert">{error}</Alert>}
        </Stack>
      )}
    </Card>
  )
}
