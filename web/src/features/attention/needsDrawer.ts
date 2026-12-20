import { useRouter, useRouterState } from '@tanstack/react-router'
import { useCallback } from 'react'

/** The search parameter that holds the open Needs you item: `<space id>:<action id>`. The route itself never changes. */
export const NEEDS_PARAM = 'needs'

/** Splits a `needs` value into its space and action IDs; null for anything malformed. */
export function parseNeeds(v: unknown): { spaceId: string; actionId: string } | null {
  if (typeof v !== 'string') return null
  const i = v.indexOf(':')
  if (i <= 0 || i === v.length - 1) return null
  return { spaceId: v.slice(0, i), actionId: v.slice(i + 1) }
}

export const needsValue = (spaceId: string, actionId: string) => `${spaceId}:${actionId}`

/**
 * The Needs you drawer's state, kept in the `needs` search parameter so it can be linked and back/forward work. Opening
 * and closing only change the search string: the page underneath stays where it is.
 */
export function useNeedsDrawer() {
  const router = useRouter()
  const raw = useRouterState({ select: (s) => (s.location.search as Record<string, unknown>)[NEEDS_PARAM] })
  const current = parseNeeds(raw)
  const set = useCallback((value: string | undefined) => {
    void router.navigate({ search: ((prev: Record<string, unknown>) => ({ ...prev, [NEEDS_PARAM]: value })) as never })
  }, [router])
  const open = useCallback((spaceId: string, actionId: string) => set(needsValue(spaceId, actionId)), [set])
  const close = useCallback(() => set(undefined), [set])
  return { current, open, close }
}
