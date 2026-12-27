import { createFileRoute } from '@tanstack/react-router'
import { useMe } from '@/api/queries'
import { AnchorLink } from '@/components/AnchorLink'
import { InquirySettingsPage } from '@/features/inquiries/InquirySettings'
import { SectionHeader } from '@/features/spaces/SpaceHeader'
import { hasGlobal } from '@/lib/access'

export const Route = createFileRoute('/spaces/$spaceId/inquiries/settings')({ component: Page })

function Page() {
  const { spaceId } = Route.useParams()
  const me = useMe().data
  return (
    <>
      <AnchorLink to="/spaces/$spaceId/inquiries" params={{ spaceId }} size="sm">All inquiries</AnchorLink>
      <SectionHeader title="Inquiry settings" description="What a model may read to answer questions from outside, and what may leave" />
      {!me ? null : hasGlobal(me, 'admin') ? <InquirySettingsPage spaceId={spaceId} />
        : <p>Only installation administrators set inquiries up.</p>}
    </>
  )
}
