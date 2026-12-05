import type { DiskCategory, DiskUsageDay, SpaceDiskUsage } from '@/api/client'
import { OTHER_SLOT, SLOTS } from './UsageChart'

/** Space categories in a fixed order, so a colour follows its category. */
export const SPACE_CATEGORIES = ['repositories', 'worktrees', 'work', 'sessions', 'harness', 'attachments', 'memory', 'runs'] as const
/** Node-level categories (not owned by one space), in a fixed order. */
export const NODE_CATEGORIES = ['harness_versions', 'journal', 'retained', 'relocations', 'tmp', 'unattributed', 'other'] as const

const LABELS: Record<string, string> = {
  repositories: 'Repositories', worktrees: 'Worktrees', work: 'Work', sessions: 'Sessions', harness: 'Harness', attachments: 'Attachments', memory: 'Memory', runs: 'Runs',
  harness_versions: 'Harness versions', journal: 'Journal', retained: 'Retained copies', relocations: 'Relocations', tmp: 'Temporary files', unattributed: 'Unattributed', other: 'Other',
}
export const categoryLabel = (name: string) => LABELS[name] ?? name

/** Runs sit past the shared slots, so they get a colour of their own, apart from the neutral one of an unknown category. 4.2:1 on the light and 7.5:1 on the dark surface. */
export const RUNS_SLOT = ['#00859b', '#2bb5cc'] as const

/** The colour of a category by its place in the fixed order; a category the page does not know is neutral. The legend always names it. */
export function categoryColor(name: string): string {
  const i = (SPACE_CATEGORIES as readonly string[]).includes(name) ? (SPACE_CATEGORIES as readonly string[]).indexOf(name) : (NODE_CATEGORIES as readonly string[]).indexOf(name)
  const [l, d] = name === 'runs' ? RUNS_SLOT : i < 0 || i >= SLOTS.length ? OTHER_SLOT : SLOTS[i]
  return `light-dark(${l}, ${d})`
}

/** Categories in their fixed order, then any the page does not know, with a zero-byte category left out of the bar. */
export function orderCategories(cats: DiskCategory[]): DiskCategory[] {
  const order = [...SPACE_CATEGORIES, ...NODE_CATEGORIES] as string[]
  const rank = (n: string) => { const i = order.indexOf(n); return i < 0 ? order.length : i }
  return [...cats].sort((a, b) => rank(a.name) - rank(b.name) || a.name.localeCompare(b.name))
}

export type DiskSort = 'total' | 'space' | 'node'

/** Rows biggest first by default; ties and the name sorts fall back to the space then node name, so the order is stable. */
export function sortDisk(rows: SpaceDiskUsage[], sort: DiskSort, spaceName: (id: string) => string, nodeName: (id: string) => string): SpaceDiskUsage[] {
  const by = (a: SpaceDiskUsage, b: SpaceDiskUsage) => spaceName(a.space_id).localeCompare(spaceName(b.space_id)) || nodeName(a.node_id).localeCompare(nodeName(b.node_id))
  return [...rows].sort((a, b) => {
    if (sort === 'space') return by(a, b)
    if (sort === 'node') return nodeName(a.node_id).localeCompare(nodeName(b.node_id)) || by(a, b)
    return b.total_bytes - a.total_bytes || by(a, b)
  })
}

const DAY_MS = 86_400_000

/**
 * The daily totals of a space summed over its nodes, one point per day, oldest first. A day on which a node that reported
 * both before and after it is missing is marked incomplete: its sum would dip by that node's share, so it is not drawn.
 */
export function dailyTotals(days: DiskUsageDay[]): { day: string; bytes: number; complete: boolean }[] {
  const m = new Map<string, number>()
  const byNode = new Map<string, Set<string>>()
  for (const d of days) {
    m.set(d.day, (m.get(d.day) ?? 0) + d.total_bytes)
    const s = byNode.get(d.node_id) ?? new Set<string>()
    s.add(d.day)
    byNode.set(d.node_id, s)
  }
  const spans = [...byNode.values()].map((s) => { const l = [...s].map((x) => Date.parse(x)); return { s, lo: Math.min(...l), hi: Math.max(...l) } })
  return [...m.entries()].sort((a, b) => a[0].localeCompare(b[0])).map(([day, bytes]) => {
    const t = Date.parse(day)
    return { day, bytes, complete: spans.every((n) => t < n.lo || t > n.hi || n.s.has(day)) }
  })
}

/** Runs of consecutive calendar days that are complete: a missing or incomplete day ends a run, so the line has a gap there. */
export function trendSegments(points: { day: string; bytes: number; complete: boolean }[]): { day: string; bytes: number }[][] {
  const out: { day: string; bytes: number }[][] = []
  let prev: number | null = null
  for (const p of points) {
    if (!p.complete) { prev = null; continue }
    const t = Date.parse(p.day)
    if (prev === null || t - prev > DAY_MS * 1.5) out.push([])
    out[out.length - 1]!.push(p)
    prev = t
  }
  return out
}

/** Parses a comma-separated search list. */
export const csv = (v: string | undefined): string[] => (v ? [...new Set(v.split(',').map((x) => x.trim()).filter(Boolean))].slice(0, 50) : [])
