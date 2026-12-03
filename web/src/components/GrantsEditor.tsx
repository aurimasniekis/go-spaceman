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

/**
 * Edits role grants: a role in one space, or in every space ("*"). With scoped, each grant can also be narrowed to some
 * permissions of its role (API tokens only, ADR-0117); none picked means the whole role.
 */
export function GrantsEditor({ value, onChange, scoped = false }: { value: TokenGrantInput[]; onChange: (g: TokenGrantInput[]) => void; scoped?: boolean }) {
  const spaces = useSpaces()
  const domains = [{ value: '*', label: 'All spaces (global)' }, ...(spaces.data ?? []).map((s) => ({ value: s.id, label: s.name }))]
  const set = (i: number, g: Partial<TokenGrantInput>) =>
    onChange(value.map((x, j) => {
      if (j !== i) return x
      const next = { ...x, ...g }
      // A changed role or scope can drop permissions the grant may no longer name.
      if (next.permissions?.length) {
        const ok = grantablePermissions(next.role, next.domain)
        const kept = next.permissions.filter((p) => ok.includes(p))
        next.permissions = kept.length ? kept : undefined
      }
      return next
    }))
  return (
    <Stack gap={6}>
      <Text size="sm" fw={500}>Grants</Text>
      {value.map((g, i) => (
        <Stack key={i} gap={4}>
          <Group gap="xs" wrap="nowrap">
            <Select aria-label="Role" w={130} allowDeselect={false} data={ROLES} value={g.role} onChange={(v) => v && set(i, { role: v as Role })} />
            <Select aria-label="Scope" flex={1} allowDeselect={false} searchable data={domains} value={g.domain} onChange={(v) => v && set(i, { domain: v })} />
            <ActionIcon aria-label="Remove grant" onClick={() => onChange(value.filter((_, j) => j !== i))}><IconTrash size={14} /></ActionIcon>
          </Group>
          {scoped && (
            <MultiSelect aria-label={`Permissions of grant ${i + 1}`} placeholder={g.permissions?.length ? undefined : 'Whole role (pick permissions to narrow it)'} searchable clearable
              data={grantablePermissions(g.role, g.domain)} value={g.permissions ?? []} onChange={(v) => set(i, { permissions: v.length ? v : undefined })} />
          )}
        </Stack>
      ))}
      <Button variant="subtle" size="compact-xs" w="fit-content" leftSection={<IconPlus size={12} />} onClick={() => onChange([...value, { role: 'viewer', domain: '*' }])}>Add grant</Button>
      <Text size="xs" c="dimmed">Operator and admin grants require multi-factor authentication.</Text>
    </Stack>
  )
}
