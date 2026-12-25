import { MantineProvider } from '@mantine/core'
import { render, screen } from '@testing-library/react'
import { beforeEach, describe, expect, it } from 'vitest'
import type { Relocation } from '@/api/client'
import { RelocationWarnings } from './RelocationCard'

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
