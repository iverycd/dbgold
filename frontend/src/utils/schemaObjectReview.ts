import type { SchemaTableComparison } from '@/api/schema'

type Row = SchemaTableComparison['columns' | 'keys' | 'properties'][number]

// Table properties share a plan change. Only use reasons linked to this row,
// never a fallback change ID from the whole table.
export function objectReviewReason(row: Row, reasons?: ReadonlyMap<string, string>) {
  if (row.status === 'same') return
  if (row.reason) return row.reason
  for (const id of row.change_ids ?? []) {
    const reason = reasons?.get(id)
    if (reason) return reason
  }
  if (row.status === 'review') {
    for (const value of [row.source, row.expected, row.target]) {
      if (value && typeof value === 'object' && 'unsupported' in value && value.unsupported) return value.unsupported
    }
  }
}
