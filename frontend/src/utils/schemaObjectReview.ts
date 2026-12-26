import type { SchemaComparisonRow, SchemaTableComparison } from '@/api/schema'

type Row = SchemaTableComparison['columns' | 'keys' | 'properties'][number]

// Older reports only confirm absence through the table's missing status.
export function isTargetTableMissing(table?: SchemaTableComparison) {
  return table?.target_missing ?? table?.status === 'missing'
}

// A blocked CREATE can give every row the table's review status.
export function needsRowReview(row: SchemaComparisonRow<unknown>, table: SchemaTableComparison, reason?: string) {
  return !!reason || (isTargetTableMissing(table) ? !!row.reason : row.status === 'review')
}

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
