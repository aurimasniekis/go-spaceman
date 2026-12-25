import { useState } from 'react'
import { ActionIcon, Button, Group, MultiSelect, Select, Stack, Text } from '@mantine/core'
import { IconPlus, IconTrash } from '@tabler/icons-react'
import type { Role, TokenGrantInput } from '@/api/client'
import { useSpaces } from '@/api/queries'
import { grantablePermissions } from '@/lib/permissions'

const ROLES: { value: Role; label: string }[] = [
  { value: 'viewer', label: 'Viewer' },
  { value: 'operator', label: 'Operator' },
  { value: 'admin', label: 'Admin' },
]

/** The API accepts at most this many permissions per grant (maxItems). */
export const MAX_GRANT_PERMISSIONS = 32

/** True when a grant is narrowed but names no permission: it must not be submitted (the API reads none as the whole role). */
export const hasEmptyNarrowing = (grants: TokenGrantInput[]) => grants.some((g) => g.permissions?.length === 0)

/**
 * Edits role grants: a role in one space, or in every space ("*"). With scoped, each grant can also be narrowed to some
 * permissions of its role (API tokens only, ADR-0117); none picked means the whole role. A grant whose picks were all dropped by a role or scope change stays
 * narrowed and empty (permissions: []) until the user picks again or chooses the whole role; hasEmptyNarrowing blocks submit.
 */
export function GrantsEditor({ value, onChange, scoped = false }: { value: TokenGrantInput[]; onChange: (g: TokenGrantInput[]) => void; scoped?: boolean }) {
  const spaces = useSpaces()
  const domains = [{ value: '*', label: 'All spaces (global)' }, ...(spaces.data ?? []).map((s) => ({ value: s.id, label: s.name }))]
  // Permissions dropped by the last role or scope change, per grant index.
  const [dropped, setDropped] = useState<Record<number, string[]>>({})
  const set = (i: number, g: Partial<TokenGrantInput>) => {
    if ('permissions' in g) setDropped((d) => ({ ...d, [i]: [] }))
    onChange(value.map((x, j) => {
      if (j !== i) return x
      const next = { ...x, ...g }
      // A changed role or scope can drop permissions the grant may no longer name.
      if (next.permissions?.length) {
        const ok = grantablePermissions(next.role, next.domain)
        const kept = next.permissions.filter((p) => ok.includes(p))
        const lost = next.permissions.filter((p) => !ok.includes(p))
        if (lost.length) setDropped((d) => ({ ...d, [i]: lost }))
        // Never fall back to undefined here: that would widen the grant to its whole role.
        next.permissions = kept
      }
      return next
    }))
  }
  return (
    <Stack gap={6}>
      <Text size="sm" fw={500}>Grants</Text>
      {value.map((g, i) => (
        <Stack key={i} gap={4}>
          <Group gap="xs" wrap="nowrap">
            <Select aria-label="Role" w={130} allowDeselect={false} data={ROLES} value={g.role} onChange={(v) => v && set(i, { role: v as Role })} />
            <Select aria-label="Scope" flex={1} allowDeselect={false} searchable data={domains} value={g.domain} onChange={(v) => v && set(i, { domain: v })} />
            <ActionIcon aria-label="Remove grant" onClick={() => { setDropped({}); onChange(value.filter((_, j) => j !== i)) }}><IconTrash size={14} /></ActionIcon>
          </Group>
          {scoped && (
            <Stack gap={2}>
              <MultiSelect label={`Permissions of grant ${i + 1}`} size="xs" maxValues={MAX_GRANT_PERMISSIONS}
                placeholder={g.permissions?.length ? undefined : g.permissions ? 'Pick permissions' : 'Whole role (pick permissions to narrow it)'} searchable clearable
                error={g.permissions?.length === 0 ? 'No permissions left: pick some, or use the whole role.' : undefined}
                data={grantablePermissions(g.role, g.domain)} value={g.permissions ?? []}
                onChange={(v) => set(i, { permissions: v.length ? v : g.permissions ? [] : undefined })} />
              {!!dropped[i]?.length && <Text size="xs" c="dimmed" role="status">Dropped (not allowed for this role or scope): {dropped[i].join(', ')}</Text>}
              {g.permissions?.length === 0 && (
                <Button variant="subtle" size="compact-xs" w="fit-content" onClick={() => set(i, { permissions: undefined })}>Use the whole role</Button>
              )}
            </Stack>
          )}
        </Stack>
      ))}
      <Button variant="subtle" size="compact-xs" w="fit-content" leftSection={<IconPlus size={12} />} onClick={() => onChange([...value, { role: 'viewer', domain: '*' }])}>Add grant</Button>
      <Text size="xs" c="dimmed">Operator and admin grants require multi-factor authentication.</Text>
    </Stack>
  )
}
