import type { CompatibilityIssue, PartitionPreflight, PartitionTableResult } from '@/api/migration'

// Older or incomplete reports can retain the plan or per-partition counts alone.
export function hasPartitions(row: PartitionTableResult) {
  if (row.source || row.plan) return true
  return [row.source_rows, row.target_rows, row.baseline].some(counts => counts && Object.keys(counts).length)
}

export function isPartitionFailure(status: string) {
  return status === 'blocked' || status === 'failed' || status === 'incomplete'
}

// Only the embedded table report uses this order. Keep the saved result intact for export.
export function summarizePartitionReport(result: PartitionPreflight) {
  const tables = result.tables ?? []
  const issues = result.issues ?? []
  const tableIssues = new Map<string, CompatibilityIssue[]>()
  const alerts: CompatibilityIssue[] = []
  const names = new Set(issues.length ? tables.map(row => row.source_table) : [])
  let warningCount = 0
  for (const issue of issues) {
    if (issue.severity === 'warning') warningCount++
    const table = issue.object?.kind === 'table' ? issue.object.name : undefined
    if (!table || !names.has(table)) {
      alerts.push(issue)
      continue
    }
    const group = tableIssues.get(table) ?? []
    group.push(issue)
    tableIssues.set(table, group)
  }

  const errors: PartitionTableResult[] = []
  const warnings: PartitionTableResult[] = []
  const partitions: PartitionTableResult[] = []
  const ordinary: PartitionTableResult[] = []
  let partitionCount = 0
  for (const row of tables) {
    const partitioned = hasPartitions(row)
    if (partitioned) partitionCount++
    const problems = tableIssues.get(row.source_table)
    if (row.error || row.source?.unsupported || isPartitionFailure(row.status)
      || problems?.some(issue => issue.severity === 'error')) {
      errors.push(row)
    } else if (problems) warnings.push(row)
    else if (partitioned) partitions.push(row)
    else ordinary.push(row)
  }

  const preflightFailed = result.ready === false || result.can_start === false
  const hasErrors = !!result.fatal_error || preflightFailed || errors.length > 0 || alerts.some(issue => issue.severity === 'error')
  return {
    visible: hasErrors || partitionCount > 0 || warningCount > 0,
    hasErrors, preflightFailed, partitionCount, warningCount, errorCount: errors.length,
    alerts, tableIssues, tables: errors.concat(warnings, partitions, ordinary),
  }
}
