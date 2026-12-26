// The limits of gantt charts against the real mermaid: they depend on how it walks excluded days.
import mermaid from 'mermaid'
import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest'

import { renderMermaid } from './mermaid'

// Layout needs a real browser; everything before it runs as it is.
beforeAll(() => {
  vi.spyOn(mermaid, 'render').mockResolvedValue({ svg: '<svg></svg>', diagramType: 'gantt' })
})
afterAll(() => {
  vi.restoreAllMocks()
})

const gantt = (...lines: string[]) => ['gantt', ...lines].join('\n')
const iso = 'dateFormat YYYY-MM-DD'
const all = 'excludes monday,tuesday,wednesday,thursday,friday,saturday,sunday'
const tasks = (n: number) => Array.from({ length: n }, (_, i) => `t${i} :a${i}, 2000-01-01, 1d`)

describe('gantt charts with excluded dates', () => {
  it.each<[string, string]>([
    ['a task until another one', gantt(iso, 'excludes 1900-01-01', 'B :b, 9999-01-01, 1d', 'A :a, 1000-01-01, until b')],
    ['an end date not written YYYY-MM-DD', gantt('dateFormat YYYY/MM/DD', 'excludes 1900-01-01', 'A :a, 1000/01/01, 9999/01/01')],
    ['timestamps', gantt('dateFormat x', 'excludes foo', 'A :a, 0, 200000000000000')],
    ['task lengths', gantt(iso, 'excludes weekends', ...Array.from({ length: 10 }, (_, i) => `t${i} :a${i}, 2000-01-01, 6000d`))],
    ['every day excluded but an included one', gantt(iso, all, 'includes 2026-12-01', ...tasks(40))],
    ['other spellings', 'gantt\r\n dateFormat YYYY-MM-DD\r\n EXCLUDES Weekends\r\n A :a, 2000-01-01, 20000d\r\n B :b, 2000-01-01, 20000d'],
    ['front matter and directives', '---\ntitle: x\n---\n%%{init: {}}%%\n' + gantt(iso, 'excludes weekends', 'A :a, 2000-01-01, 20000d', 'B :b, 2000-01-01, 20000d')],
  ])('refuses %s that takes too many days', async (_, source) => {
    const start = performance.now()
    await expect(renderMermaid(source, 'light')).rejects.toThrow('more than 36500 days')
    expect(performance.now() - start).toBeLessThan(10_000)
  })

  // Mermaid works the dates out again on every ask, with the ones of the ask before: E's late end, then A's, then each D's.
  it('asks for the tasks once', async () => {
    const source = gantt(
      iso,
      'excludes 1900-01-01',
      'C :c, 2000-01-01, 1d',
      'A :a, after c e, 1d',
      ...Array.from({ length: 5 }, (_, i) => `D${i} :d${i}, 2000-01-01, until a`),
      'E :e, 2000-01-01, 9999-01-01',
    )
    const start = performance.now()
    await expect(renderMermaid(source, 'light')).resolves.toContain('<svg')
    expect(performance.now() - start).toBeLessThan(5_000)
  }, 120_000)

  it('refuses a long date format', async () => {
    await expect(renderMermaid(gantt('dateFormat ' + 'YYYY-'.repeat(20), 'A :a, 2000, 1d'), 'light')).rejects.toThrow('date format is longer than 64')
  })

  it.each<[string, string]>([
    ['ordinary tasks', gantt(iso, 'excludes weekends', 'includes 2026-01-10', 'Design :d, 2026-01-05, 30d', 'Build :b, after d, 12w', 'Test :t, 2026-01-05, until b')],
    ['a title with a number and a unit', gantt(iso, 'excludes weekends', 'Deploy build 12345678d :a, 2026-01-05, 2d', 'Retention policy 100y records :after a, 3d')],
    ['long tasks without excluded dates', gantt(iso, 'A :a, 1000-01-01, 9999-01-01')],
    ['a plain end date, which is not walked', gantt(iso, 'excludes weekends', 'A :a, 1000-01-01, 9999-01-01')],
    ['a commented line', gantt(iso, '%% excludes weekends', 'A :a, 2000-01-01, 90000d')],
  ])('draws %s', async (_, source) => {
    // A second time too: the check leaves nothing behind.
    for (let i = 0; i < 2; i++) await expect(renderMermaid(source, 'light')).resolves.toContain('<svg')
  })
})
