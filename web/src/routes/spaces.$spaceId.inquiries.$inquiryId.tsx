import { createFileRoute } from '@tanstack/react-router'
import { AnchorLink } from '@/components/AnchorLink'
import { InquiryReview } from '@/features/inquiries/InquiryReview'

export const Route = createFileRoute('/spaces/$spaceId/inquiries/$inquiryId')({ component: InquiryPage })

function InquiryPage() {
  const { spaceId, inquiryId } = Route.useParams()
  return (
    <>
      <AnchorLink to="/spaces/$spaceId/inquiries" params={{ spaceId }} size="sm">All inquiries</AnchorLink>
      {/* Keyed, so that nothing of one inquiry's dialog or notice carries over to another. */}
      <InquiryReview key={inquiryId} spaceId={spaceId} inquiryId={inquiryId} />
    </>
  )
}
