import { describe, expect, it } from 'vitest'
import { applySelectionToggle } from './selection'

describe('applySelectionToggle', () => {
  const keys = ['a', 'b', 'c', 'd', 'e']

  it('toggles a single key when shift is not held', () => {
    const first = applySelectionToggle(new Set(), keys, 'b', null, false)
    expect([...first]).toEqual(['b'])

    const second = applySelectionToggle(first, keys, 'b', 'b', false)
    expect([...second]).toEqual([])
  })

  it('selects an inclusive forward or reverse range with shift held', () => {
    const initial = new Set(['b'])
    const forward = applySelectionToggle(initial, keys, 'd', 'b', true)
    expect([...forward].sort()).toEqual(['b', 'c', 'd'])

    const reverse = applySelectionToggle(new Set(['d']), keys, 'a', 'd', true)
    expect([...reverse].sort()).toEqual(['a', 'b', 'c', 'd'])
  })

  it('deselects a range when shift-clicking an already selected target', () => {
    const initial = new Set(['a', 'b', 'c', 'd'])
    const next = applySelectionToggle(initial, keys, 'd', 'b', true)
    expect([...next]).toEqual(['a'])
  })

  it('falls back to single toggle when anchor is missing from current list', () => {
    const next = applySelectionToggle(new Set(), keys, 'c', 'gone', true)
    expect([...next]).toEqual(['c'])
  })
})
