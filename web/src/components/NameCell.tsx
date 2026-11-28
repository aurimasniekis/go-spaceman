import { Group, Text } from '@mantine/core'
import type { ReactNode } from 'react'

/** The widest a name + description cell grows, so a long description never decides the other columns' widths. */
export const NAME_CELL_MAX = '32rem'

/** For the narrow columns next to a NameCell (slug, state, node, time): they keep their natural width on one line. */
export const NOWRAP = { whiteSpace: 'nowrap', minWidth: 'max-content' } as const

/**
 * The first cell of a list table: a name (or link) over a dimmed description. `name` may be left out for a description-only cell. The cell has a maximum width and the
 * description is clamped to two lines with its full text in the title, so a very long description cannot push the
 * other columns into wrapping or truncating (an auto-layout table sizes a column by its widest content).
 */
export function NameCell({ name, badge, description, children }: { name?: ReactNode; badge?: ReactNode; description?: string | null; children?: ReactNode }) {
  return (
    <div data-testid="name-cell" style={{ maxWidth: NAME_CELL_MAX, minWidth: 0 }}>
      {badge ? <Group gap={6}>{name}{badge}</Group> : name}
      {description ? <Text size="xs" c="dimmed" lineClamp={2} title={description} data-testid="name-cell-description" style={{ overflowWrap: 'anywhere' }}>{description}</Text> : null}
      {children}
    </div>
  )
}
