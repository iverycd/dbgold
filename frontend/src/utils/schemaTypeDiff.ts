// Display aliases only. The backend decides whether a type differs.
const aliases = new Map([
  ['character varying', 'varchar'], ['varchar2', 'varchar'], ['nvarchar2', 'nvarchar'],
  ['character', 'char'], ['bpchar', 'char'], ['varbit', 'bit varying'],
  ['decimal', 'numeric'], ['number', 'numeric'],
])

function parseType(type: string) {
  const match = /^(\s*([a-z][\w ]*)\(\s*)(\d+(?:\s*,\s*-?\d+)?)(\s*\)[a-z ]*)$/i.exec(type)
  if (!match) return
  const [, prefix, name, args, suffix] = match
  const base = name.trim().toLowerCase().replace(/ +/g, ' ')
  return {
    base: aliases.get(base) ?? base,
    suffix: suffix.trim().toLowerCase().replace(/ +/g, ' '),
    params: args.split(/\s*,\s*/),
    parts: [prefix, ...args.split(/(\s*,\s*)/), suffix],
  }
}

function differenceLabel(base: string, changed: boolean[]) {
  if (base === 'numeric') {
    if (changed[0] && changed[1]) return '精度和小数位数不同'
    return changed[0] ? '精度不同' : '小数位数不同'
  }
  if (changed.length === 1) {
    if (['char', 'varchar', 'nvarchar', 'binary', 'varbinary', 'bit', 'bit varying'].includes(base)) return '长度参数不同'
    if (['timestamp', 'time', 'datetime'].includes(base)) return '精度不同'
  }
  return '类型不同'
}

export function schemaTypeDiff(source: string, target: string, expected?: string) {
  const left = parseType(source)
  const right = parseType(target)
  const mapped = expected === undefined ? left : parseType(expected)
  // Highlight individual parameters only when they correspond across all three definitions.
  if (left && right && mapped && left.base === mapped.base && mapped.base === right.base &&
    left.suffix === mapped.suffix && mapped.suffix === right.suffix &&
    left.params.length === right.params.length && left.params.join(',') === mapped.params.join(',')) {
    const changed = left.params.map((value, i) => value !== right.params[i])
    if (changed.some(Boolean)) {
      const split = (parts: string[]) => parts.map((text, i) => ({ text, changed: i % 2 === 1 && changed[(i - 1) / 2] }))
      return { source: split(left.parts), target: split(right.parts), label: differenceLabel(left.base, changed) }
    }
  }
  return { source: [{ text: source, changed: true }], target: [{ text: target, changed: true }], label: '类型不同' }
}
