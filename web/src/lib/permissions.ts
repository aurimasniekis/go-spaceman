import type { Role } from '@/api/client'

/**
 * The permission catalog a scoped token grant can name (ADR-0117): "object:action", the lowest role that holds it and
 * whether it is only effective in "*". It mirrors internal/authz/policy.go; TestWebPermissionCatalogMatches keeps
 * the two in step. This only decides what the picker offers: the API refuses anything the role does not hold.
 */
const CATALOG: [name: string, role: Role, globalOnly?: true][] = [
  ['space:read', 'viewer'],
  ['space:write', 'operator'],
  ['space:create', 'admin', true],
  ['space:purge', 'admin', true],
  ['space:relocate', 'admin', true],
  ['space:export', 'admin'],
  ['node:read', 'viewer', true],
  ['node:write', 'admin', true],
  ['node:enroll', 'admin', true],
  ['run:read', 'viewer'],
  ['run:control', 'operator'],
  ['run:diagnose', 'operator'],
  ['terminal:watch', 'operator'],
  ['terminal:takeover', 'admin'],
  ['recording:read', 'operator'],
  ['recording:delete', 'admin'],
  ['inbox:read', 'viewer'],
  ['inbox:write', 'operator'],
  ['inbox:read_own', 'viewer'],
  ['queue:read', 'viewer'],
  ['queue:read_own', 'viewer'],
  ['queue:write', 'operator'],
  ['message:read', 'viewer'],
  ['message:write', 'operator'],
  ['human_action:read', 'viewer'],
  ['human_action:respond', 'operator'],
  ['approval:decide', 'operator'],
  ['approval_policy:read', 'viewer'],
  ['approval_policy:write', 'admin', true],
  ['attachment:read', 'viewer'],
  ['attachment:write', 'operator'],
  ['subscription:read', 'viewer'],
  ['subscription:write', 'operator'],
  ['replay:execute', 'operator'],
  ['kb:read', 'viewer'],
  ['kb:write', 'operator'],
  ['memory:read', 'viewer'],
  ['memory:write', 'operator'],
  ['space_config:read', 'viewer'],
  ['space_config:write', 'operator'],
  ['retention:write', 'admin'],
  ['space_role_rename:admin', 'admin'],
  ['telegram_group:write', 'admin'],
  ['xspace:read', 'viewer'],
  ['xspace:write', 'operator'],
  ['secret:write', 'admin'],
  ['template:read', 'viewer'],
  ['template:write', 'admin', true],
  ['human_type_permission:write', 'admin'],
  ['human_type:read', 'viewer'],
  ['human_type:write', 'admin', true],
  ['prompt:read', 'viewer'],
  ['prompt:write', 'admin', true],
  ['mcp:read', 'viewer'],
  ['mcp:write', 'admin', true],
  ['skill:read', 'viewer'],
  ['skill:write', 'admin', true],
  ['account:read', 'admin', true],
  ['account:write', 'admin', true],
  ['event_connection:read', 'operator', true],
  ['event_connection:write', 'admin', true],
  ['user:read', 'admin', true],
  ['user:write', 'admin', true],
  ['token:admin', 'admin', true],
  ['audit:read', 'admin', true],
  ['backup:run', 'admin', true],
  ['system:read', 'admin', true],
  ['system:write', 'admin', true],
]

const RANK: Record<Role, number> = { viewer: 0, operator: 1, admin: 2 }

/** The permissions a grant of role in domain can be narrowed to: those the role holds, global-only ones only in "*". */
export function grantablePermissions(role: Role, domain: string): string[] {
  return CATALOG.filter(([, min, globalOnly]) => RANK[min] <= RANK[role] && (!globalOnly || domain === '*')).map(([n]) => n)
}
