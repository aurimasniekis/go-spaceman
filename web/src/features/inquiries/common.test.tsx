import { describe, expect, it } from 'vitest'
import { visible } from './common'

describe('visible', () => {
  it.each([
    ['controls', [0x00, 0x1b, 0x85]],
    ['format and reordering characters', [0xad, 0x200b, 0x200d, 0x202e, 0x2066, 0xfeff]],
    ['line and paragraph separators', [0x2028, 0x2029]],
    ['variation selectors', [0xfe00, 0xfe0f, 0x180b, 0xe0100, 0xe01ef]],
    ['the combining grapheme joiner', [0x34f]],
    ['fillers', [0x115f, 0x1160, 0x3164, 0xffa0, 0x17b4]],
    ['the blank Braille pattern', [0x2800]],
    ['tags and unassigned invisible code points', [0xe0001, 0xe0041, 0x2065, 0xfff0, 0xe0fff]],
  ])('names %s', (_, codes) => {
    for (const code of codes) {
      expect(visible(`a${String.fromCodePoint(code)}b`)).toBe(`a⟨U+${code.toString(16).toUpperCase().padStart(4, '0')}⟩b`)
    }
  })

  it('leaves ordinary text, tabs and line breaks as they are', () => {
    const text = 'a\tb\r\nc é ⠁ 日本 ✔ 👩'
    expect(visible(text)).toBe(text)
  })
})
