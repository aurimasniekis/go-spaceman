import createClient from 'openapi-fetch'
import type { components, paths } from './schema.gen'
import { API_PREFIX, sessionMiddleware } from './session'

/** Typed API client; types are generated from api/openapi.json (make api). */
export const api = createClient<paths>({ baseUrl: API_PREFIX })
api.use(sessionMiddleware)

export type Schemas = components['schemas']
export type Me = Schemas['Me']
export type SystemInfo = Schemas['SystemInfo']
export type User = Schemas['AuthUser']
export type Grant = Schemas['AuthzGrant']
export type GrantInput = Schemas['AuthGrantInput']
export type TokenGrantInput = Schemas['AuthTokenGrantInput']
export type Role = GrantInput['role']
export type APIToken = Schemas['AuthAPIToken']
export type SessionInfo = Schemas['AuthSessionInfo']
export type Node = Schemas['FleetNode']
export type NodeSlots = Schemas['LimitsNodeSlots']
export type NodeSlotSpace = Schemas['LimitsNodeSlotSpace']
export type SpaceDiskUsage = Schemas['SpaceDiskUsage']
export type NodeDiskUsage = Schemas['NodeDiskUsage']
export type DiskCategory = Schemas['DiskCategory']
export type DiskUsageDay = Schemas['DiskUsageDay']
export type Space = Schemas['FleetSpace']
export type Run = Schemas['FleetRun']
export type LaunchInput = Schemas['FleetLaunchInput']
export type RecordingRecord = Schemas['RecordingRecord']
export type RecordingTail = Schemas['RecordingTail']
export type RecordingPage = Schemas['RecordingPage']
export type AuditRecord = Schemas['AuditRecord']
export type InboxItem = Schemas['InboxItem']
export type Attachment = Schemas['AttachmentsAttachment']
export type RequesterFile = Schemas['RequesterfilesFile']
export type Limits = Schemas['LimitsEffective']
export type Limit = Schemas['LimitsLimit']
export type Schedule = Schemas['Schedule']
export type ScheduleInput = Schemas['ScheduleInput']
export type Replay = Schemas['EventsReplay']
export type Repository = Schemas['Repository']
export type RepositoryInput = Schemas['ReposInput']
export type RepositoryStatus = Schemas['ReposStatus']
export type RepositoryOverview = Schemas['ReposOverview']
export type Inquiry = Schemas['InquiriesInquiry']
export type InquiryListItem = Schemas['InquiriesListItem']
export type InquiryReview = Schemas['InquiriesReview']
export type InquirySettings = Schemas['InquiriesSettings']
export type InquiryLimits = Schemas['InquiriesLimits']
export type InquiryAccountStatus = Schemas['InquiriesAccountStatus']
export type Relocation = Schemas['FleetRelocation']
export type RelocationIssue = Schemas['FleetIssue']

/** Problem details (RFC 9457) with SpaceMan's stable `code`. */
export interface Problem {
  title?: string
  status?: number
  detail?: string
  code?: string
  errors?: { field?: string; message?: string }[]
}

/** An API error with its HTTP status, stable code and field errors. */
export class ApiError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code: string = '',
    readonly fields: Record<string, string> = {},
  ) {
    super(message)
    this.name = 'ApiError'
  }
}

export function apiError(problem: unknown, status: number): ApiError {
  const p = (problem ?? {}) as Problem
  const msg = p.detail || p.title || `HTTP ${status}`
  const fields: Record<string, string> = {}
  for (const e of p.errors ?? []) if (e.field && e.message) fields[e.field] = e.message
  return new ApiError(msg, status, p.code ?? '', fields)
}

/** Unwraps an openapi-fetch result or throws an ApiError. */
export function unwrap<T>(res: { data?: T; error?: unknown; response: Response }): T {
  if (res.error !== undefined || res.data === undefined) throw apiError(res.error, res.response.status)
  return res.data
}

/** Throws an ApiError for a failed result without a body (204 endpoints). */
export function check(res: { error?: unknown; response: Response }): void {
  if (res.error !== undefined || !res.response.ok) throw apiError(res.error, res.response.status)
}

/** A fresh idempotency key for one create attempt (retries of the same attempt reuse it). */
export function idempotencyKey(): string {
  return crypto.randomUUID()
}

/** The If-Match value for a resource version. */
export function ifMatch(version: number): string {
  return `"${version}"`
}

export type AccountSwitch = Schemas['FleetAccountSwitch']
export type RolePool = Schemas['AccountsRolePool']
export type UsageSeries = Schemas['UsageSeriesPage']
export type UsageRow = Schemas['UsageRow']
export type AttentionItem = Schemas['AttentionItem']
export type GlobalUsageSeries = Schemas['GlobalUsageSeriesPage']
export type AccountState = Schemas['UsageAccountState']

export type EventConnection = Schemas['EventsConnection']
export type WebhookSource = Schemas['EventsWebhookSource']
export type SpaceWebhookSource = Schemas['EventsSpaceWebhookSource']
export type WebhookDelivery = Schemas['EventsWebhookDelivery']
export type WebhookGrant = Schemas['EventsWebhookGrant']
export type WebhookRequestCount = Schemas['WebhookRequestCount']
export type WebhookSecretOut = Schemas['WebhookSecretOut']
export type EventTemplate = Schemas['EventsTemplate']
export type TemplateVersion = Schemas['EventsTemplateVersion']
export type Definition = Schemas['TemplateDefinition']
export type Subscription = Schemas['EventsSubscription']
export type Delivery = Schemas['EventsDelivery']
export type QuarantineEntry = Schemas['EventsQuarantineEntry']
export type OutboundStatus = Schemas['OutboxStatus']
export type BackupStatus = Schemas['BackupStatus']
export type BackupItem = Schemas['BackupItem']
export type RestoreNotice = Schemas['RestoreNotice']
export type Cursor = Schemas['EventsCursor']
export type Task = Schemas['QueueTask']
export type QueuePolicy = Schemas['QueuePolicy']
export type Selection = Schemas['QueueSelection']
export type HumanAction = Schemas['HumanAction']
export type Message = Schemas['MessagesMessage']
export type OperatorMessage = Schemas['OperatorMessage']
export type Prompt = Schemas['CatalogPrompt']
export type PromptVersion = Schemas['CatalogPromptVersion']
export type Profile = Schemas['CatalogProfile']
export type RoleTemplate = Schemas['CatalogRoleTemplate']
export type SpaceRole = Schemas['CatalogSpaceRole']
export type RolePreview = Schemas['Preview']
export type Skill = Schemas['CatalogSkill']
export type McpServer = Schemas['GatewayServer']
export type Approval = Schemas['ApprovalsApproval']
export type MemoryCollection = Schemas['MemoryCollection']
export type KnowledgeBase = Schemas['KbKB']
export type DreamConfig = Schemas['DreamConfig']
export type KBDetail = Schemas['KbDetail']
export type XSpaceRequest = Schemas['XspaceRequest']
export type XSpacePeer = Schemas['XspacePeer']
export type XSpacePeerInput = Schemas['XspacePeerInput']
export type XSpaceSettings = Schemas['XspaceSettings']
export type ApprovalPolicy = Schemas['ApprovalsPolicy']
export type McpGrant = Schemas['GatewayGrant']
export type McpDiscovered = Schemas['GatewayDiscovered']
export type SkillVersion = Schemas['CatalogSkillVersion']
export type Account = Schemas['AccountsAccount']
export type GitKey = Schemas['GitkeysKey']
export type GitKeyInput = Schemas['GitkeysInput']
export type HarborPilotConnection = Schemas['HarborpilotConnection']
export type HarborPilotConnectionInput = Schemas['HarborpilotConnectionInput']
export type SpaceHarborPilot = Schemas['HarborpilotSpaceSettings']
export type SpaceHarborPilotInput = Schemas['HarborpilotSpaceInput']
export type HarborPilotStatus = Schemas['HarborpilotSpaceStatus']
export type HarborPilotBudget = Schemas['HarborpilotCovering']
export type HarborPilotGateway = Schemas['HarborpilotGatewayInfo']
export type AccountKind = Schemas['AccountsKind']
export type AccountBinding = Schemas['AccountsBinding']
export type HumanType = HumanAction['type']
export type SpaceHumanType = Schemas['HumanSpaceType']
export type CatalogHumanType = Schemas['HumanType']
export type HumanTypeVersion = Schemas['HumanTypeVersion']
export type HumanPolicy = Schemas['HumanPolicy']
export type HumanPolicyFields = Schemas['HumanPolicyFields']
export type HumanNotification = Schemas['HumanNotification']
export type OidcProvider = Schemas['OidcProvider']
export type OidcProviderInput = Schemas['OidcProviderInput']
export type OidcMapping = Schemas['OidcMapping']
export type OidcIdentity = Schemas['OidcIdentity']
export type OidcTestResult = Schemas['OidcTestResult']
export type SignInProvider = Schemas['OidcPublicProvider']
export type SignInSettings = Schemas['OidcSignInSettings']
