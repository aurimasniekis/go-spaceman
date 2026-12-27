import { createFileRoute } from '@tanstack/react-router'
import { SourceDetail } from '@/features/events/webhooks/SourceDetail'

export const Route = createFileRoute('/events/webhooks/$sourceId')({ component: WebhookSourcePage })

function WebhookSourcePage() {
  const { sourceId } = Route.useParams()
  return <SourceDetail key={sourceId} sourceId={sourceId} />
}
