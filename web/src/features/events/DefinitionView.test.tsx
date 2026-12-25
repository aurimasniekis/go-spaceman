import { MantineProvider } from '@mantine/core'
import { render, screen } from '@testing-library/react'
import { beforeEach, describe, expect, it } from 'vitest'
import type { Definition } from '@/api/client'
import { DefinitionView } from './DefinitionView'

beforeEach(() => {
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia
  globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver
})

const base = { subject: 'evt.x.>', title: 't', body: '' } as unknown as Definition

describe('DefinitionView', () => {
  it('marks a facts-only definition', () => {
    render(<MantineProvider><DefinitionView def={{ ...base, facts_only: true }} /></MantineProvider>)
    expect(screen.getByText('facts only')).toBeTruthy()
  })

  it('shows no mark for an ordinary definition', () => {
    render(<MantineProvider><DefinitionView def={base} /></MantineProvider>)
    expect(screen.queryByText('facts only')).toBeNull()
  })
})
