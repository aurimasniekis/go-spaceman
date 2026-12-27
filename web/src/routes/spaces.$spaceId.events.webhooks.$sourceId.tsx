import { createFileRoute } from '@tanstack/react-router'
import { SpaceSourceDetail } from '@/features/events/webhooks/SpaceSources'

export const Route = createFileRoute('/spaces/$spaceId/events/webhooks/$sourceId')({ component: SpaceWebhookSourcePage })

function SpaceWebhookSourcePage() {
  const { spaceId, sourceId } = Route.useParams()
  return <SpaceSourceDetail key={`${spaceId}/${sourceId}`} spaceId={spaceId} sourceId={sourceId} />
}
