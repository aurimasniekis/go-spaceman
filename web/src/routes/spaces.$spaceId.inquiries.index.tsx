import { Button } from '@mantine/core'
import { IconSettings } from '@tabler/icons-react'
import { createFileRoute, Link } from '@tanstack/react-router'
import { useMe } from '@/api/queries'
import { InquiryList } from '@/features/inquiries/InquiryList'
import { SectionHeader } from '@/features/spaces/SpaceHeader'
import { hasGlobal } from '@/lib/access'

export const Route = createFileRoute('/spaces/$spaceId/inquiries/')({ component: InquiriesPage })

function InquiriesPage() {
  const { spaceId } = Route.useParams()
  const me = useMe().data
  return (
    <>
      <SectionHeader title="Inquiries" description="Questions asked from outside, answered by a model that can only read"
        actions={hasGlobal(me, 'admin') && (
          <Button variant="default" leftSection={<IconSettings size={14} />} renderRoot={(p) => <Link {...p} to="/spaces/$spaceId/inquiries/settings" params={{ spaceId }} />}>Settings</Button>
        )} />
      <InquiryList spaceId={spaceId} />
    </>
  )
}
