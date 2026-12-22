import { QueryClient, QueryObserver } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api } from './client'
import { keys, runsQuery } from './queries'
import { applyChange, INVALIDATE_WINDOW_MS, refresh, USAGE_SERIES_WINDOW_MS } from './watch'

const runChange = (space: string, i: number) => ({ seq: i, at: 0, space_id: space, resource_type: 'run', resource_id: `run_${i}`, action: 'updated' })

describe('change-feed invalidation', () => {
  beforeEach(() => vi.useFakeTimers())
  afterEach(() => {
    vi.useRealTimers()
  })

  // A rotated secret or a new harness version on a node changes a run's restart_needed without a run change.
  it.each(['account', 'node'])('refreshes a run after a change of the %s', async (resource_type) => {
    const qc = new QueryClient()
    qc.setQueryData(keys.run('spc_a', 'run_1'), {})
    applyChange(qc, { seq: 1, at: 0, resource_type, resource_id: 'x', action: 'updated' })
    await vi.advanceTimersByTimeAsync(INVALIDATE_WINDOW_MS)
    expect(qc.getQueryState(keys.run('spc_a', 'run_1'))?.isInvalidated).toBe(true)
  })

  // Incident regression: a node reconnecting re-reported hundreds of runs; each change refetched the space's runs list
  // and cancelled the previous fetch without aborting its request, so a browser tab held hundreds of them open.
  it('refetches a watched runs list once for a burst of changes, never cancelling the fetch in flight', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 0 } } })
    let fetches = 0
    let inFlight = 0
    let maxInFlight = 0
    const queryFn = () => {
      fetches++
      inFlight++
      maxInFlight = Math.max(maxInFlight, inFlight)
      return new Promise<string[]>((resolve) => setTimeout(() => {
        inFlight--
        resolve([])
      }, 400))
    }
    const unsub = new QueryObserver(qc, { queryKey: keys.runs('spc_a'), queryFn }).subscribe(() => {})
    await vi.advanceTimersByTimeAsync(500)
    expect(fetches).toBe(1)

    for (let i = 0; i < 1000; i++) applyChange(qc, runChange('spc_a', i))
    expect(fetches).toBe(1) // nothing yet: the window collects them
    await vi.advanceTimersByTimeAsync(INVALIDATE_WINDOW_MS)
    expect(fetches).toBe(2)
    // More changes while that refetch is in flight reuse it instead of starting another request.
    for (let i = 0; i < 1000; i++) applyChange(qc, runChange('spc_a', i))
    await vi.advanceTimersByTimeAsync(INVALIDATE_WINDOW_MS)
    expect(maxInFlight).toBe(1)
    await vi.advanceTimersByTimeAsync(2000)
    expect(fetches).toBeLessThanOrEqual(3)
    unsub()
  })

  // Review B1: a change while the list's refetch is in flight must not be lost. That fetch may have read the server
  // before the change, and its success would mark the old data fresh; the query is refetched once more after it.
  it('never caches data read before a change that arrived while it was being fetched', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 60_000 } } })
    let server = 0 // the runs list as the server has it
    let fetches = 0
    let inFlight = 0
    let maxInFlight = 0
    const queryFn = () => {
      const read = server // what this request reads, when it starts
      fetches++
      inFlight++
      maxInFlight = Math.max(maxInFlight, inFlight)
      return new Promise<number>((resolve) => setTimeout(() => {
        inFlight--
        resolve(read)
      }, 400))
    }
    const obs = new QueryObserver(qc, { queryKey: keys.runs('spc_a'), queryFn })
    const unsub = obs.subscribe(() => {})
    await vi.advanceTimersByTimeAsync(500)
    expect(obs.getCurrentResult().data).toBe(0)

    server = 1 // the run goes idle
    applyChange(qc, runChange('spc_a', 1))
    await vi.advanceTimersByTimeAsync(INVALIDATE_WINDOW_MS + 50) // that refetch is in flight, it read 1
    server = 2 // the run exits
    applyChange(qc, runChange('spc_a', 2))
    await vi.advanceTimersByTimeAsync(5000)
    expect(obs.getCurrentResult().data).toBe(2)
    expect(maxInFlight).toBe(1)
    expect(fetches).toBeLessThanOrEqual(4)
    unsub()
  })

  it('the position refresh also refetches a query that was in flight when it arrived', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 60_000 } } })
    let server = 0
    const queryFn = () => {
      const read = server
      return new Promise<number>((resolve) => setTimeout(() => resolve(read), 400))
    }
    const obs = new QueryObserver(qc, { queryKey: keys.spaces, queryFn })
    const unsub = obs.subscribe(() => {})
    await vi.advanceTimersByTimeAsync(100) // the first load is in flight, it read 0
    server = 1 // changed before the feed's position
    refresh(qc) // the position event
    await vi.advanceTimersByTimeAsync(2000)
    expect(obs.getCurrentResult().data).toBe(1)
    unsub()
  })

  it('invalidates each affected key once per window, other spaces included', async () => {
    const qc = new QueryClient()
    const spy = vi.spyOn(qc, 'invalidateQueries')
    for (let i = 0; i < 500; i++) {
      applyChange(qc, runChange('spc_a', i))
      applyChange(qc, runChange('spc_b', i))
    }
    expect(spy).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(INVALIDATE_WINDOW_MS)
    const calls = (space: string) => spy.mock.calls.filter(([f]) => JSON.stringify(f?.queryKey) === JSON.stringify(keys.runs(space)))
    expect(calls('spc_a')).toHaveLength(1)
    expect(calls('spc_b')).toHaveLength(1)
    for (const [, opts] of spy.mock.calls) expect(opts).toEqual({ cancelRefetch: false })
  })

  it('aborts a runs list request nobody waits for any more', async () => {
    vi.useRealTimers()
    let signal: AbortSignal | undefined
    const get = vi.spyOn(api, 'GET').mockImplementation(((_path: string, init: { signal?: AbortSignal }) => {
      signal = init.signal
      return new Promise((_, reject) => init.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError'))))
    }) as never)
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const p = qc.fetchQuery(runsQuery('spc_a')).catch(() => undefined)
    await new Promise((r) => setTimeout(r, 0))
    expect(get).toHaveBeenCalledTimes(1)
    expect(signal?.aborted).toBe(false)
    await qc.cancelQueries({ queryKey: keys.runs('spc_a') })
    await p
    expect(signal?.aborted).toBe(true)
    get.mockRestore()
  })

  it('refreshes every space\'s usage-limit holds on a hold change, and only that space\'s waits on a wait change', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    for (const sp of ['spc_a', 'spc_b']) {
      qc.setQueryData(keys.usageLimits(sp), [])
      qc.setQueryData(keys.limitWaits(sp), [])
    }
    applyChange(qc, { seq: 1, at: 0, space_id: 'spc_a', resource_type: 'usage_limit', resource_id: 'ulm_1', action: 'created' })
    applyChange(qc, { seq: 2, at: 0, space_id: 'spc_a', resource_type: 'limit_wait', resource_id: 'lwt_1', action: 'created' })
    await vi.advanceTimersByTimeAsync(INVALIDATE_WINDOW_MS)
    const stale = (k: readonly unknown[]) => qc.getQueryState(k)?.isInvalidated
    // A hold on a shared account shows, redacted, in the other spaces bound to it.
    expect(stale(keys.usageLimits('spc_a'))).toBe(true)
    expect(stale(keys.usageLimits('spc_b'))).toBe(true)
    expect(stale(keys.limitWaits('spc_a'))).toBe(true)
    expect(stale(keys.limitWaits('spc_b'))).toBe(false)
  })

  it('refreshes only that space\'s event waits and runs on a wait change', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    for (const sp of ['spc_a', 'spc_b']) {
      qc.setQueryData(keys.eventWaits(sp, { state: 'open' }), [])
      qc.setQueryData(keys.runs(sp), [])
    }
    applyChange(qc, { seq: 1, at: 0, space_id: 'spc_a', resource_type: 'event_wait', resource_id: 'ewt_1', action: 'updated' })
    await vi.advanceTimersByTimeAsync(INVALIDATE_WINDOW_MS)
    const stale = (k: readonly unknown[]) => qc.getQueryState(k)?.isInvalidated
    expect(stale(keys.eventWaits('spc_a', { state: 'open' }))).toBe(true)
    expect(stale(keys.runs('spc_a'))).toBe(true)
    expect(stale(keys.eventWaits('spc_b', { state: 'open' }))).toBe(false)
    expect(stale(keys.runs('spc_b'))).toBe(false)
  })

  it('refetches the all-spaces usage series once per window, however many runs change', async () => {
    const qc = new QueryClient()
    qc.setQueryData(keys.usageSeries('', 'q'), {})
    qc.setQueryData(keys.usageSeries('spc_a', 'q'), {})
    for (let i = 0; i < 100; i++) applyChange(qc, runChange('spc_a', i))
    await vi.advanceTimersByTimeAsync(INVALIDATE_WINDOW_MS)
    const stale = (k: readonly unknown[]) => qc.getQueryState(k)?.isInvalidated
    expect(stale(keys.usageSeries('', 'q'))).toBe(false) // not on every change
    await vi.advanceTimersByTimeAsync(USAGE_SERIES_WINDOW_MS)
    expect(stale(keys.usageSeries('', 'q'))).toBe(true)
    expect(stale(keys.usageSeries('spc_a', 'q'))).toBe(false)
    // Once the window has fired it re-arms: the next run change starts a new one, and the series is refetched again.
    qc.setQueryData(keys.usageSeries('', 'q'), {}) // the refetch landed: fresh again
    for (let i = 0; i < 100; i++) applyChange(qc, runChange('spc_a', i))
    await vi.advanceTimersByTimeAsync(INVALIDATE_WINDOW_MS)
    expect(stale(keys.usageSeries('', 'q'))).toBe(false) // throttled, not immediate
    await vi.advanceTimersByTimeAsync(USAGE_SERIES_WINDOW_MS)
    expect(stale(keys.usageSeries('', 'q'))).toBe(true)
  })
})
