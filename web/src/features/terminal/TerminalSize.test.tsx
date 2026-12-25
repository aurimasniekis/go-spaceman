import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider, useQuery } from '@tanstack/react-query'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import axe from 'axe-core'
import { type ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Run } from '@/api/client'
import { keys } from '@/api/queries'
import { choiceKey, fitDimensions, inBounds, loadChoice, parseChoice, resizeBlocker, saveChoice, sizeLabel, TerminalSizeControl } from './TerminalSize'

beforeEach(() => {
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  window.localStorage.clear()
})
afterEach(() => vi.restoreAllMocks())

const run = (extra: Partial<Run> = {}): Run => ({ id: 'run_1', space_id: 'spc_1', desired: 'running', observed: 'running', terminal_sizing: true, ...extra }) as Run

function wrap(ui: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
  return render(<MantineProvider><QueryClientProvider client={qc}>{ui}</QueryClientProvider></MantineProvider>)
}

describe('terminal size choices', () => {
  it('parse, bound and remember', () => {
    expect(parseChoice('120x40')).toEqual({ kind: 'fixed', cols: 120, rows: 40 })
    expect(parseChoice('default')).toEqual({ kind: 'default' })
    expect(parseChoice('39x24')).toEqual({ kind: 'fit' })
    expect(parseChoice('80x201')).toEqual({ kind: 'fit' })
    expect(parseChoice(null)).toEqual({ kind: 'fit' })
    expect(parseChoice('junk')).toEqual({ kind: 'fit' })
    expect(inBounds(40, 10) && inBounds(400, 200)).toBe(true)
    expect(inBounds(80.5, 24) || inBounds(401, 24) || inBounds(80, 9)).toBe(false)
    expect(loadChoice()).toEqual({ kind: 'fit' })
    saveChoice({ kind: 'fixed', cols: 160, rows: 50 })
    expect(choiceKey(loadChoice())).toBe('160x50')
  })

  it('fit the area at the regular cell size, within the bounds', () => {
    expect(fitDimensions(1200, 700, 8, 17)).toEqual({ cols: 150, rows: 41 })
    expect(fitDimensions(200, 100, 8, 17)).toEqual({ cols: 40, rows: 10 })
    expect(fitDimensions(10000, 10000, 8, 17)).toEqual({ cols: 400, rows: 200 })
    expect(fitDimensions(0, 700, 8, 17)).toBeNull()
  })

  it('say who may resize', () => {
    expect(resizeBlocker(run(), true, 'user:1', false)).toBe('')
    expect(resizeBlocker(run(), false, 'user:1', false)).toMatch(/takeover permission/)
    expect(resizeBlocker(run({ terminal_sizing: false }), true, 'user:1', false)).toMatch(/too old/)
    expect(resizeBlocker(run(), true, 'user:1', true)).toMatch(/ended/)
    const takeover = { id: 'tko_1', holder: 'user:2', holder_label: 'Bob' } as Run['takeover']
    expect(resizeBlocker(run({ takeover }), true, 'user:1', false)).toMatch(/Bob has taken over/)
    expect(resizeBlocker(run({ takeover }), true, 'user:2', false)).toBe('')
    expect(sizeLabel(run())).toBe('Node default')
    expect(sizeLabel(run({ terminal_size: { cols: 120, rows: 40 } }))).toBe('120×40')
  })
})

describe('TerminalSizeControl', () => {
  it('is disabled with the reason when the viewer cannot resize', () => {
    wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="Resizing needs terminal takeover permission" measure={() => null} />)
    // Focusable, with its reason as its description (keyboard and screen readers), and opens nothing.
    const b = screen.getByTestId('terminal-size')
    expect(b).not.toBeDisabled()
    expect(b).toHaveAttribute('aria-disabled', 'true')
    expect(b).toHaveAccessibleDescription('Resizing needs terminal takeover permission')
    fireEvent.click(b)
    expect(screen.queryByTestId('terminal-size-fit')).toBeNull()
  })

  it('applies a preset, fit and the node default, and never on its own', async () => {
    saveChoice({ kind: 'fixed', cols: 200, rows: 60 })
    const put = vi.spyOn(api, 'PUT').mockResolvedValue({ data: run({ terminal_size: { cols: 120, rows: 40 } }), response: new Response() } as never)
    const del = vi.spyOn(api, 'DELETE').mockResolvedValue({ data: run(), response: new Response() } as never)
    const r = run({ terminal_size: { cols: 100, rows: 30 } })
    wrap(<TerminalSizeControl spaceId="spc_1" run={r} blocker="" measure={() => ({ cols: 150, rows: 41 })} />)
    expect(put).not.toHaveBeenCalled() // the remembered 200x60 is only preselected
    fireEvent.click(screen.getByTestId('terminal-size'))
    await screen.findByTestId('terminal-size-120x40')
    // The choices are a radio group: the remembered one is checked.
    expect(screen.getByRole('menuitemradio', { name: '200 × 60', hidden: true })).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByRole('menuitemradio', { name: 'Fit to window', hidden: true })).toHaveAttribute('aria-checked', 'false')
    fireEvent.click(screen.getByTestId('terminal-size-120x40'))
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1))
    expect(put.mock.calls[0][1]).toMatchObject({ params: { path: { space_id: 'spc_1', run_id: 'run_1' } }, body: { cols: 120, rows: 40 } })
    expect(choiceKey(loadChoice())).toBe('120x40')

    fireEvent.click(screen.getByTestId('terminal-size'))
    fireEvent.click(await screen.findByTestId('terminal-size-fit'))
    await waitFor(() => expect(put).toHaveBeenCalledTimes(2))
    expect(put.mock.calls[1][1]).toMatchObject({ body: { cols: 150, rows: 41 } })

    fireEvent.click(screen.getByTestId('terminal-size'))
    fireEvent.click(await screen.findByTestId('terminal-size-default'))
    await waitFor(() => expect(del).toHaveBeenCalledTimes(1))
    expect(loadChoice()).toEqual({ kind: 'default' })
  })

  it('refits on window resizes only, and stops once someone else resized the run', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      let fit = { cols: 150, rows: 41 }
      const put = vi.spyOn(api, 'PUT').mockImplementation(async (_p, init) => {
        const b = (init as { body: { cols: number; rows: number } }).body
        return { data: run({ terminal_size: { cols: b.cols, rows: b.rows } }), response: new Response() } as never
      })
      // The page shows the run from the query cache, as RunPage does: this browser's own resizes land there, and so
      // does someone else's (setQueryData stands in for the live update).
      const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
      qc.setQueryData(keys.run('spc_1', 'run_1'), run({ terminal_size: { cols: 100, rows: 30 } }))
      function Page() {
        const { data } = useQuery({ queryKey: keys.run('spc_1', 'run_1'), queryFn: () => Promise.reject(new Error('not fetched')) })
        return data ? <TerminalSizeControl spaceId="spc_1" run={data as Run} blocker="" measure={() => fit} /> : null
      }
      render(<MantineProvider><QueryClientProvider client={qc}><Page /></QueryClientProvider></MantineProvider>)
      const label = () => screen.getByTestId('terminal-size')
      fireEvent.click(label())
      fireEvent.click(await screen.findByTestId('terminal-size-fit'))
      await waitFor(() => expect(label()).toHaveTextContent(/^150×41 · fit$/))

      // Only a change of the window's size refits (debounced).
      fit = { cols: 160, rows: 45 }
      window.dispatchEvent(new Event('resize'))
      await vi.advanceTimersByTimeAsync(500)
      await waitFor(() => expect(label()).toHaveTextContent(/^160×45 · fit$/))
      expect(put).toHaveBeenCalledTimes(2)

      // Someone else set 80x24: this browser stops fitting, shows their size, and a later window resize sends nothing.
      act(() => qc.setQueryData(keys.run('spc_1', 'run_1'), run({ terminal_size: { cols: 80, rows: 24 } })))
      await waitFor(() => expect(label()).toHaveTextContent(/^80×24$/))
      fit = { cols: 170, rows: 50 }
      window.dispatchEvent(new Event('resize'))
      await vi.advanceTimersByTimeAsync(500)
      expect(put).toHaveBeenCalledTimes(2)
      fireEvent.click(label())
      expect(await screen.findByRole('menuitemradio', { name: '80 × 24', hidden: true })).toHaveAttribute('aria-checked', 'true')
      expect(loadChoice()).toEqual({ kind: 'fit' }) // the remembered choice stays this viewer's own
    } finally {
      vi.useRealTimers()
    }
  })

  it('has no ARIA violations with the menu open (target attributes, menu children)', async () => {
    wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
    fireEvent.click(screen.getByTestId('terminal-size'))
    await screen.findByTestId('terminal-size-fit')
    document.querySelectorAll<HTMLElement>('[role=menu]').forEach((e) => { e.style.display = 'block' }) // jsdom has no transition end
    const r = await axe.run(document.body, { runOnly: ['aria-allowed-attr', 'aria-required-children', 'aria-valid-attr-value'] })
    expect(r.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.failureSummary).join(' ')}`)).toEqual([])
  })

  it('has a named dialog and no ARIA violations with Custom… open', async () => {
    wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
    fireEvent.click(screen.getByTestId('terminal-size'))
    fireEvent.click(await screen.findByTestId('terminal-size-custom'))
    const dialog = await screen.findByRole('dialog', { name: 'Custom terminal size' })
    expect(dialog).toBeInTheDocument()
    const r = await axe.run(document.body, { runOnly: ['aria-allowed-attr', 'aria-required-children', 'aria-valid-attr-value', 'aria-dialog-name'] })
    expect(r.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.failureSummary).join(' ')}`)).toEqual([])
  })

  it('moves focus to Columns when Custom… opens, and Esc closes it and returns focus to the trigger', async () => {
    wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
    const trigger = screen.getByTestId('terminal-size')
    fireEvent.click(trigger)
    fireEvent.click(await screen.findByTestId('terminal-size-custom'))
    const cols = await screen.findByTestId('terminal-size-cols')
    const dialog = cols.closest<HTMLElement>('[role=dialog]')!
    dialog.style.display = 'block' // jsdom has no transition end, and a display:none field cannot take focus
    await waitFor(() => expect(cols).toHaveFocus(), { timeout: 4000 })
    fireEvent.keyDown(cols, { key: 'Escape' })
    await waitFor(() => expect(cols.isConnected).toBe(false))
    expect(trigger).toHaveFocus()
    // Mantine used to refocus the (unmounting) menu item after Esc: focus must still be on the trigger a tick later.
    await new Promise((r) => setTimeout(r, 100))
    expect(trigger).toHaveFocus()
    expect(document.body).not.toHaveFocus()
  })

  it('does not pass focus back through the trigger when Custom… opens', async () => {
    wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
    const trigger = screen.getByTestId('terminal-size')
    act(() => trigger.focus())
    fireEvent.click(trigger)
    const item = await screen.findByTestId('terminal-size-custom')
    item.closest<HTMLElement>('[role=menu]')!.style.display = 'block' // as for the dialog below
    act(() => item.focus())
    expect(item).toHaveFocus()
    const refocused = vi.fn()
    trigger.addEventListener('focus', refocused)
    fireEvent.click(item)
    const cols = await screen.findByTestId('terminal-size-cols')
    cols.closest<HTMLElement>('[role=dialog]')!.style.display = 'block'
    await waitFor(() => expect(cols).toHaveFocus(), { timeout: 4000 })
    // The menu's focus return runs on a short timer after it closes.
    await new Promise((r) => setTimeout(r, 100))
    expect(refocused).not.toHaveBeenCalled()
    expect(cols).toHaveFocus()
    // Another choice made from the menu still returns focus to the trigger.
    fireEvent.keyDown(cols, { key: 'Escape' })
    expect(trigger).toHaveFocus()
    fireEvent.click(trigger)
    const preset = await screen.findByTestId('terminal-size-default')
    preset.closest<HTMLElement>('[role=menu]')!.style.display = 'block'
    act(() => preset.focus())
    expect(preset).toHaveFocus()
    fireEvent.click(preset)
    await waitFor(() => expect(trigger).toHaveFocus())
  })

  it('moves focus to Columns when Custom… is chosen while the form is already open', async () => {
    wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
    const trigger = screen.getByTestId('terminal-size')
    const showForm = async () => {
      const cols = await screen.findByTestId('terminal-size-cols')
      cols.closest<HTMLElement>('[role=dialog]')!.style.display = 'block' // jsdom has no transition end
      await waitFor(() => expect(cols).toHaveFocus(), { timeout: 4000 })
      return cols
    }
    fireEvent.click(trigger)
    fireEvent.click(await screen.findByTestId('terminal-size-custom'))
    await showForm()
    // The size button opens the menu again, and Custom… is chosen from the keyboard.
    act(() => trigger.focus())
    fireEvent.click(trigger)
    const item = await screen.findByTestId('terminal-size-custom')
    item.closest<HTMLElement>('[role=menu]')!.style.display = 'block'
    act(() => item.focus())
    expect(item).toHaveFocus()
    fireEvent.click(item)
    const cols = await showForm()
    fireEvent.keyDown(cols, { key: 'Escape' })
    await waitFor(() => expect(cols.isConnected).toBe(false))
    expect(trigger).toHaveFocus()
  })

  it('returns focus to the trigger after Apply', async () => {
    wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
    const trigger = screen.getByTestId('terminal-size')
    fireEvent.click(trigger)
    fireEvent.click(await screen.findByTestId('terminal-size-custom'))
    const cols = await screen.findByTestId('terminal-size-cols')
    cols.closest<HTMLElement>('[role=dialog]')!.style.display = 'block'
    await waitFor(() => expect(cols).toHaveFocus(), { timeout: 4000 })
    fireEvent.submit(cols.closest('form')!)
    await new Promise((r) => setTimeout(r, 100))
    expect(trigger).toHaveFocus()
  })

  describe('while a resize is in flight', () => {
    /** Every PUT stays pending until the test settles it. */
    function holdPuts() {
      const calls: { resolve: (v: unknown) => void; reject: (e: unknown) => void }[] = []
      const put = vi.spyOn(api, 'PUT').mockImplementation(() => new Promise((resolve, reject) => { calls.push({ resolve, reject }) }) as never)
      return { put, calls }
    }

    it('sends exactly one PUT for a preset chosen while another is pending', async () => {
      const { put, calls } = holdPuts()
      wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
      fireEvent.click(screen.getByTestId('terminal-size'))
      fireEvent.click(await screen.findByTestId('terminal-size-120x40'))
      await waitFor(() => expect(put).toHaveBeenCalledTimes(1))
      expect(screen.getByTestId('terminal-size')).toHaveAttribute('aria-busy', 'true')

      // Another preset while the first is pending is ignored: the menu closes and no second request goes out.
      fireEvent.click(screen.getByTestId('terminal-size'))
      fireEvent.click(await screen.findByTestId('terminal-size-160x50'))
      await new Promise((r) => setTimeout(r, 50))
      expect(put).toHaveBeenCalledTimes(1)
      expect(put.mock.calls[0][1]).toMatchObject({ body: { cols: 120, rows: 40 } })

      await act(async () => calls[0].resolve({ data: run({ terminal_size: { cols: 120, rows: 40 } }), response: new Response() }))
      await waitFor(() => expect(screen.getByTestId('terminal-size')).toHaveAttribute('aria-busy', 'false'))
      expect(put).toHaveBeenCalledTimes(1)
    })

    it('keeps the trigger focusable and not disabled, with aria-busy, and has no ARIA violations', async () => {
      const { put, calls } = holdPuts()
      wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
      const trigger = screen.getByTestId('terminal-size')
      fireEvent.click(trigger)
      fireEvent.click(await screen.findByTestId('terminal-size-120x40'))
      await waitFor(() => expect(put).toHaveBeenCalledTimes(1))
      expect(trigger).toHaveAttribute('aria-busy', 'true')
      expect(trigger).not.toBeDisabled()
      const r = await axe.run(document.body, { runOnly: ['aria-allowed-attr', 'aria-required-children', 'aria-valid-attr-value'] })
      expect(r.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.failureSummary).join(' ')}`)).toEqual([])
      await act(async () => calls[0].resolve({ data: run({ terminal_size: { cols: 120, rows: 40 } }), response: new Response() }))
      await waitFor(() => expect(trigger).toHaveAttribute('aria-busy', 'false'))
    })

    it('clears busy after a rejected PUT', async () => {
      const { put, calls } = holdPuts()
      wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
      const trigger = screen.getByTestId('terminal-size')
      fireEvent.click(trigger)
      fireEvent.click(await screen.findByTestId('terminal-size-120x40'))
      await waitFor(() => expect(put).toHaveBeenCalledTimes(1))
      expect(trigger).toHaveAttribute('aria-busy', 'true')
      await act(async () => calls[0].reject(new Error('node unreachable')))
      await waitFor(() => expect(trigger).toHaveAttribute('aria-busy', 'false'))
      expect(trigger).not.toBeDisabled()
    })

    it('keeps the Custom dialog open and focus in the form when submitted while busy', async () => {
      const { put, calls } = holdPuts()
      wrap(<TerminalSizeControl spaceId="spc_1" run={run()} blocker="" measure={() => null} />)
      const trigger = screen.getByTestId('terminal-size')
      fireEvent.click(trigger)
      fireEvent.click(await screen.findByTestId('terminal-size-120x40'))
      await waitFor(() => expect(put).toHaveBeenCalledTimes(1))

      // Custom… while busy, then a valid size submitted with the PUT still pending.
      fireEvent.click(trigger)
      fireEvent.click(await screen.findByTestId('terminal-size-custom'))
      const cols = await screen.findByTestId('terminal-size-cols')
      const dialog = cols.closest<HTMLElement>('[role=dialog]')!
      dialog.style.display = 'block'
      await waitFor(() => expect(cols).toHaveFocus(), { timeout: 4000 })
      fireEvent.change(cols, { target: { value: '170' } })
      expect(screen.getByTestId('terminal-size-apply')).toHaveAttribute('aria-disabled', 'true')
      const form = cols.closest('form')!
      fireEvent.submit(form)
      await new Promise((r) => setTimeout(r, 100))

      expect(put).toHaveBeenCalledTimes(1)
      expect(screen.getByRole('dialog', { name: 'Custom terminal size' })).toBeInTheDocument()
      expect(form).toContainElement(document.activeElement as HTMLElement)
      expect(trigger).not.toHaveFocus()

      await act(async () => calls[0].resolve({ data: run({ terminal_size: { cols: 120, rows: 40 } }), response: new Response() }))
      await waitFor(() => expect(trigger).toHaveAttribute('aria-busy', 'false'))
    })

    it('keeps focus on Apply when a refit flips busy while it has focus', async () => {
      const { put, calls } = holdPuts()
      const fit = { cols: 150, rows: 41 }
      wrap(<TerminalSizeControl spaceId="spc_1" run={run({ terminal_size: { cols: 100, rows: 30 } })} blocker="" measure={() => fit} />)
      const trigger = screen.getByTestId('terminal-size')
      fireEvent.click(trigger)
      fireEvent.click(await screen.findByTestId('terminal-size-fit'))
      await waitFor(() => expect(put).toHaveBeenCalledTimes(1))
      await act(async () => calls[0].resolve({ data: run({ terminal_size: { cols: 150, rows: 41 } }), response: new Response() }))
      await waitFor(() => expect(trigger).toHaveAttribute('aria-busy', 'false'))

      fireEvent.click(trigger)
      fireEvent.click(await screen.findByTestId('terminal-size-custom'))
      const cols = await screen.findByTestId('terminal-size-cols')
      cols.closest<HTMLElement>('[role=dialog]')!.style.display = 'block'
      await waitFor(() => expect(cols).toHaveFocus(), { timeout: 4000 })
      const apply = screen.getByTestId('terminal-size-apply')
      act(() => apply.focus())
      expect(apply).toHaveFocus()

      // The window resizes: the fit refit PUT goes out and busy flips while Apply has focus.
      fit.cols = 160
      window.dispatchEvent(new Event('resize'))
      await waitFor(() => expect(put).toHaveBeenCalledTimes(2), { timeout: 4000 })
      await waitFor(() => expect(apply).toHaveAttribute('aria-disabled', 'true'))
      expect(apply).not.toBeDisabled()
      expect(apply).toHaveFocus()
      expect(document.body).not.toHaveFocus()

      await act(async () => calls[1].resolve({ data: run({ terminal_size: { cols: 160, rows: 41 } }), response: new Response() }))
      await waitFor(() => expect(apply).not.toHaveAttribute('aria-disabled'))
    })
  })
})
