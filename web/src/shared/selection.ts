/**
 * Computes the next selection set for single toggle or Shift+click range selection
 * across an ordered list of keys.
 */
export function applySelectionToggle(
  current: Set<string>,
  orderedKeys: string[],
  targetKey: string,
  anchorKey: string | null,
  shiftKey: boolean
): Set<string> {
  const next = new Set(current)

  if (shiftKey && anchorKey) {
    const startIdx = orderedKeys.indexOf(anchorKey)
    const endIdx = orderedKeys.indexOf(targetKey)
    if (startIdx >= 0 && endIdx >= 0) {
      const [from, to] = startIdx <= endIdx ? [startIdx, endIdx] : [endIdx, startIdx]
      const shouldSelect = !current.has(targetKey)
      for (let i = from; i <= to; i++) {
        if (shouldSelect) next.add(orderedKeys[i])
        else next.delete(orderedKeys[i])
      }
      return next
    }
  }

  if (next.has(targetKey)) next.delete(targetKey)
  else next.add(targetKey)
  return next
}
