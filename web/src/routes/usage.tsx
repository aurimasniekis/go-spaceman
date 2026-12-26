import { SegmentedControl, Stack } from '@mantine/core'
import { createFileRoute } from '@tanstack/react-router'
import { LocalErrorAlert } from '@/components/LocalErrorBoundary'
import { PageHeader } from '@/components/PageHeader'
import { DiskUsageView, parseDiskSearch, type DiskSearch } from '@/features/usage/DiskUsage'
import { parseUsageSearch, type UsageSearch } from '@/features/usage/state'
import { UsageExplorer } from '@/features/usage/UsageExplorer'

type Search = UsageSearch & DiskSearch & { view?: 'disk' }

/**
 * Token usage across every space the caller can read, with the rate-limit windows of their accounts, and the Disk view
 * (`view=disk`, ADR-0121). The range, grouping, filters and view are search parameters, so a view can be linked to and
 * survives a reload.
 */
export const Route = createFileRoute('/usage')({
  validateSearch: (s: Record<string, unknown>): Search => (s.view === 'disk' ? { view: 'disk', ...parseDiskSearch(s) } : parseUsageSearch(s)),
  component: UsagePage,
  errorComponent: ({ error, reset }) => <LocalErrorAlert error={error} title="Usage could not be shown" reset={reset} />,
})

function UsagePage() {
  const search = Route.useSearch()
  const navigate = Route.useNavigate()
  const disk = search.view === 'disk'
  return (
    <Stack gap="md">
      <PageHeader
        title="Usage"
        description={disk ? 'Disk space the spaces use on each node, measured by the node itself on a schedule' : "Tokens the runs of every space you can see used, over time. Cost is the harness's own list-price estimate, not a bill"}
      />
      <SegmentedControl aria-label="Usage view" value={disk ? 'disk' : 'tokens'} data={[{ value: 'tokens', label: 'Tokens' }, { value: 'disk', label: 'Disk' }]}
        onChange={(v) => void navigate({ search: v === 'disk' ? { view: 'disk' } : {}, replace: true })} />
      {disk ? <DiskUsageView search={search} onSearch={(next) => void navigate({ search: { view: 'disk', ...next }, replace: true })} />
        : <UsageExplorer search={search} onSearch={(next) => void navigate({ search: next, replace: true })} />}
    </Stack>
  )
}
