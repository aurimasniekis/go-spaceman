import { MantineProvider } from '@mantine/core'
import { render, screen } from '@testing-library/react'
import { beforeEach, describe, expect, it } from 'vitest'
import type { Relocation } from '@/api/client'
import { RelocationReport, RelocationWarnings } from './RelocationCard'

beforeEach(() => {
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
})

const show = (prepared: unknown) =>
  render(<MantineProvider><RelocationWarnings r={{ prepared } as unknown as Relocation} /></MantineProvider>)

describe('relocation warnings', () => {
  it('names the repository and the LFS error from the prepared result', () => {
    show({ repos: [{ path: 'app', warnings: ['app: Git LFS files were not downloaded and stay pointers: batch response: Repository not found'] }, { path: 'lib' }] })
    expect(screen.getByRole('alert', { name: 'Relocation warnings' })).toBeInTheDocument()
    expect(screen.getByText('app:')).toBeInTheDocument()
    expect(screen.getByText(/stay pointers: batch response: Repository not found/)).toBeInTheDocument()
  })

  it('renders nothing without warnings', () => {
    show({ repos: [{ path: 'app' }] })
    expect(screen.queryByRole('alert')).toBeNull()
    show(undefined)
    expect(screen.queryByRole('alert')).toBeNull()
  })
})

describe('relocation report', () => {
  const report = (issues: unknown[]) =>
    render(
      <MantineProvider>
        <RelocationReport r={{ issues, report: { checked_at: '2026-12-25T08:00:00Z', flushed: true, repositories: [], instances: [] } } as unknown as Relocation} />
      </MantineProvider>,
    )

  it('never says that nothing would be lost, and names what is not checked', () => {
    report([])
    expect(screen.getByText(/^Clean: everything the check covers/)).toBeInTheDocument()
    expect(screen.queryByText(/nothing would be lost/)).toBeNull()
    expect(screen.getByText(/repositories inside ignored folders/)).toBeInTheDocument()
  })

  it('shows a note as neither blocking nor needing an export', () => {
    report([{ code: 'ignored_repository', path: 'app/deps/a', detail: 'Not carried.', exportable: false, note: true }])
    expect(screen.getByText(/Not carried\./)).toBeInTheDocument()
    expect(screen.getByText(/Clean: everything the check covers/)).toBeInTheDocument()
    expect(screen.queryByText(/blocks until resolved/)).not.toBeInTheDocument()
  })

  it('names a nested repository and still says what is not checked', () => {
    report([{ code: 'nested_repository', path: 'app/tool', detail: 'Move it.', exportable: false }])
    expect(screen.getByText('app/tool:')).toBeInTheDocument()
    expect(screen.getByText(/blocks until resolved/)).toBeInTheDocument()
    expect(screen.getByText(/repositories inside ignored folders/)).toBeInTheDocument()
  })
})
