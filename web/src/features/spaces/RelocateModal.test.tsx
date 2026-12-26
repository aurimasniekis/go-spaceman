import { MantineProvider } from '@mantine/core'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, type Space } from '@/api/client'
import { keys } from '@/api/queries'
import { RelocateModal } from './RelocateModal'

beforeEach(() => {
  window.matchMedia = ((q: string) => ({
    matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
  vi.spyOn(api, 'GET').mockImplementation(() => new Promise(() => {}))
})
afterEach(() => vi.restoreAllMocks())

describe('relocation dialog', () => {
  it.each([['connected', true], ['offline', false]])('says before the move what is not checked: source %s', async (_, connected) => {
    const qc = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } })
    qc.setQueryData(keys.nodes, [{ id: 'nod_1', name: 'build-01', state: 'active', connected }])
    render(
      <MantineProvider>
        <QueryClientProvider client={qc}>
          <RelocateModal space={{ id: 'spc_1', name: 'Payments', node_id: 'nod_1', state: 'paused' } as unknown as Space} opened onClose={() => {}} />
        </QueryClientProvider>
      </MantineProvider>,
    )
    expect(await screen.findByText(/repositories inside ignored folders/)).toBeInTheDocument()
  })
})
