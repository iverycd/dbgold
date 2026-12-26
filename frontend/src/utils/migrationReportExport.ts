import type { DataMigrationJob, MigrationReport } from '@/api/migration'
import type { HtmlRepairHistory } from './migrationRepair'
import { formatAutoRepairs } from './autoRepairs'
import {
  formatDataValidation, formatEstimatedTransfer, formatMigrationTiming, formatMongoMigrationReport, formatReportCategories,
  formatReportRowCounts, formatReportWarnings, formatWarningSummary, migrationPGPreflight, partitionStatusLabel, skippedRowLines, skippedRowSummary,
  summarizeMigrationWarnings, xuguTrailingSpaceNotice,
} from './migrationReport'
import { renderMigrationReportHtml } from './migrationReportHtml'

export type MigrationReportExportFormat = 'html' | 'txt'

interface ReportSource {
  jobID: string
  job: DataMigrationJob | null
  report: MigrationReport
  timingUnavailable?: boolean
}

export interface ReportSnapshot extends ReportSource {
  exportedAt: string
  mongo: boolean
  partitionTitle: string
}

interface ExportOptions extends ReportSource {
  origin: 'panel' | 'detail'
  repairPanel: {
    exportHistory(): Promise<string[]>
    exportHtmlHistory(): Promise<HtmlRepairHistory>
  } | null
  isCurrent(): boolean
}

function partitionTitle(plan: MigrationReport['partition_migration']) {
  if (plan?.target_type === 'mysql') {
    if (plan.source_type === 'mysql') return 'MySQL → MySQL 迁移预检与核验'
    if (plan.source_type === 'sqlserver') return 'SQL Server → MySQL 迁移预检与核验'
  }
  return '分区迁移计划、名称映射与逐叶核验'
}

function renderText(snapshot: ReportSnapshot, origin: ExportOptions['origin'], history: string[]) {
  const { jobID, job, report, timingUnavailable, exportedAt, mongo, partitionTitle } = snapshot
  const lines = ['单次迁移报告', `Job ID: ${jobID}`, ...formatMigrationTiming(job, timingUnavailable)]
  if (job?.status !== 'running') lines.push(`预估传输量：${formatEstimatedTransfer(job)}`)
  lines.push(`导出时间: ${exportedAt}`, '')
  // A single section may exceed the JavaScript argument count limit.
  function append(section: string[]) {
    for (const line of section) lines.push(line)
  }
  function appendPartition() {
    if (report.partition_migration) lines.push(`=== ${partitionTitle} ===`, JSON.stringify(report.partition_migration, null, 2), '')
  }
  if (mongo) {
    append(formatMongoMigrationReport(report, job))
  } else {
    if (report.xugu_trim_trailing_spaces) lines.push(xuguTrailingSpaceNotice, '')
    const skipped = skippedRowSummary(report, job)
    if (skipped) {
      lines.push('=== 整数越界跳行 ===', skipped)
      for (const table of report.partition_migration?.tables ?? []) {
        if (!table.skipped_rows) continue
        lines.push(`${table.source_table} · ${partitionStatusLabel(table)}`)
        append(skippedRowLines(table))
      }
      lines.push('')
    }
    append(formatAutoRepairs(report.auto_repairs))
    const preflight = migrationPGPreflight(report)
    if (preflight) lines.push('=== 兼容预检与计划 ===', JSON.stringify(preflight, null, 2), '')
    // Keep each entry point's historical TXT section order and validation labels.
    if (origin === 'panel') appendPartition()
    append(formatWarningSummary(summarizeMigrationWarnings(report, job)))
    append(formatReportWarnings(report.warnings))
    append(formatReportCategories(report))
    if (report.native_schema) lines.push('=== 达梦全对象清单、预检与核对 ===', JSON.stringify(report.native_schema, null, 2), '')
    if (origin === 'detail') appendPartition()
    append(formatReportRowCounts(report))
    append(formatDataValidation(report.dataValidation, origin === 'detail' && job?.validate_data))
    append(history)
  }
  return lines.join('\n')
}

export async function downloadMigrationReport(options: ExportOptions, format: MigrationReportExportFormat = 'html') {
  const { jobID, job, report, timingUnavailable, origin, repairPanel, isCurrent } = options
  const mongo = !!report.mongo_preflight || job?.dst_db_type === 'mongodb'
  const exportedAt = new Date().toLocaleString('zh-CN')
  const html = format === 'html'
  const repairs = mongo ? null : repairPanel
  const htmlHistory = html && repairs ? await repairs.exportHtmlHistory() : undefined
  const textHistory = !html && repairs ? await repairs.exportHistory() : []
  if (!isCurrent()) return

  const snapshot: ReportSnapshot = {
    jobID, job, report, timingUnavailable, exportedAt, mongo, partitionTitle: partitionTitle(report.partition_migration),
  }
  const content = html ? renderMigrationReportHtml(snapshot, htmlHistory) : renderText(snapshot, origin, textHistory)
  const blob = new Blob([content], { type: html ? 'text/html;charset=utf-8' : 'text/plain;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  try {
    const anchor = document.createElement('a')
    anchor.href = url
    anchor.download = `migration-report-${jobID.slice(0, 8)}.${format}`
    anchor.click()
  } finally {
    URL.revokeObjectURL(url)
  }
}
