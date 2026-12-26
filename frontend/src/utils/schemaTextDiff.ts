/// <reference lib="es2022.intl" />

type Part = { text: string, changed?: boolean }

const graphemes = typeof Intl.Segmenter === 'function' ? new Intl.Segmenter() : undefined

function tokens(value: string, kind: string) {
  if (kind === 'comment') {
    return graphemes ? Array.from(graphemes.segment(value), item => item.segment) : Array.from(value)
  }
  // Keep comparison operators and identifiers whole, e.g. >= versus >.
  if (kind === 'definition') return value.match(/[<>=!]+|[\p{L}\p{M}\p{N}_]+|./gsu) ?? []
  return value.match(/[^_]+|_/g) ?? []
}

// The planner decides which values differ. Only shorten shared comment text.
export function schemaTextDiff(source: string, target: string, kind: string): { source: Part[], target: Part[] } {
  if (source === target) return { source: [{ text: source }], target: [{ text: target }] }
  const left = tokens(source, kind)
  const right = tokens(target, kind)
  const limit = Math.min(left.length, right.length)
  let start = 0
  let tail = 0
  while (start < limit && left[start] === right[start]) start++
  while (start + tail < limit && left[left.length - tail - 1] === right[right.length - tail - 1]) tail++

  const context = 8
  const clipStart = kind === 'comment' && start > context
  const clipEnd = kind === 'comment' && tail > context
  const before = (clipStart ? '…' : '') + left.slice(clipStart ? start - context : 0, start).join('')
  const end = left.length - tail
  const after = left.slice(end, clipEnd ? end + context : undefined).join('')
  const suffix = clipEnd ? after.replace(/^(.+?)[，。；！？,;!?].*$/su, '$1') + '…' : after

  function split(items: string[]) {
    const parts: Part[] = []
    if (before) parts.push({ text: before })
    // Multiple edits can share an unchanged middle, e.g. both bounds of a CHECK.
    // Only compare positions inside the edit when the token counts align.
    const aligned = left.length === right.length && (kind === 'comment' || kind === 'definition')
    const stop = items.length - tail
    for (let i = start; i < stop;) {
      const changed = !aligned || left[i] !== right[i]
      let next = i + 1
      while (next < stop && (!aligned || (left[next] !== right[next]) === changed)) next++
      parts.push({ text: items.slice(i, next).join(''), changed })
      i = next
    }
    if (suffix) parts.push({ text: suffix })
    return parts
  }
  return { source: split(left), target: split(right) }
}
