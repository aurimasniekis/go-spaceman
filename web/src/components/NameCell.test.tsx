import { MantineProvider } from '@mantine/core'
import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { NameCell, NAME_CELL_MAX } from './NameCell'

window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, onchange: null, dispatchEvent: () => false })) as unknown as typeof window.matchMedia

describe('NameCell', () => {
  it('caps its width, clamps a long description to two lines and keeps the full text as the title', () => {
    const long = 'A very long description. '.repeat(20).trim()
    render(<MantineProvider><NameCell name={<span>Docs</span>} description={long} /></MantineProvider>)
    expect(screen.getByTestId('name-cell').style.maxWidth).toBe(NAME_CELL_MAX)
    const d = screen.getByTestId('name-cell-description')
    expect(d.getAttribute('title')).toBe(long)
    expect(d.getAttribute('class')).toMatch(/Text-root/)
    expect(d.getAttribute('data-line-clamp')).toBe('true')
    expect(d.outerHTML).toMatch(/--text-line-clamp: 2/)
  })
  it('renders a description-only cell without a name', () => {
    render(<MantineProvider><NameCell description="Only a description" /></MantineProvider>)
    expect(screen.getByTestId('name-cell-description').textContent).toBe('Only a description')
  })
  it('shows no description line when there is none', () => {
    render(<MantineProvider><NameCell name="Docs" /></MantineProvider>)
    expect(screen.queryByTestId('name-cell-description')).toBeNull()
  })
})
