import type { DataMigrationJob, MongoWriteMode, MongoPreflight, MongoTableResult, DataValidationValue, DataValidationReport, CategoryReport, CompatibilityFunctionsReport, MigrationReport, MigrationSkippedRow, PartitionTableResult, ObjectResult, TriggerAdaptationReport } from '@/api/migration'
import { driverErrorForDataResult, formatDriverError, formatRowCountDetail, indexMigrationDataIssues, issueLabels, reportDataIssueLines, rowCountEntries, summarizeRowCounts, type MigrationDataIssueIndex } from './migrationDataIssues'
import { isPostgresDatabase } from './connectionDatabase'
import { scaledBytes } from './transferSize'
import { formatWarningScope, summarizeMongoWarnings, type WarningSummary } from './migrationWarningGroups'

export { formatWarningScope, summarizeMigrationWarnings, type WarningGroup, type WarningSummary } from './migrationWarningGroups'

export function formatEstimatedTransfer(job?: Pick<DataMigrationJob, 'estimated_transfer_bytes'> | null): string {
  return scaledBytes(job?.estimated_transfer_bytes ?? null)
}

export function isPGFamilyJob(job?: Pick<DataMigrationJob, 'src_db_type' | 'dst_db_type'> | null) {
  return !!job && isPostgresDatabase(job.src_db_type) && isPostgresDatabase(job.dst_db_type)
}

export const migrationWarningLabel = '已完成（有警告）'

export function isMigrationWarning(job?: { status: string; outcome?: string } | null) {
  return job?.status === 'done' && job.outcome === 'warning'
}

export const incompleteSkipNotice = '部分越界行明细未保存，下载文件可能不完整。'

const partitionStatuses: Record<string, string> = {
  ordinary: '普通表', ready: '可迁移', succeeded: '核验通过', blocked: '已阻止', failed: '核验失败', incomplete: '未完成',
}

export function partitionStatusLabel({ status, skipped_rows }: PartitionTableResult) {
  if (status === 'incomplete' && skipped_rows) return '数据不完整'
  return partitionStatuses[status] || status || '状态未记录'
}

export function skippedRowSummary(report: MigrationReport, job?: DataMigrationJob | null) {
  const affected = report.partition_migration?.tables?.filter(row => row.skipped_rows)
  if (!affected?.length) return ''
  const total = affected.reduce((sum, row) => sum + (row.skipped_rows ?? 0), 0)
  const status = isMigrationWarning(job) ? migrationWarningLabel + ' · ' : ''
  const notice = affected.some(row => row.skip_details_incomplete) ? incompleteSkipNotice : ''
  return `${status}${affected.length} 张表因整数越界跳过 ${total} 行。${notice}可在任务报告中单独下载越界行明细（NDJSON）。`
}

export function skippedRowSample(sample: MigrationSkippedRow) {
  return [
    sample.partition && `分区 ${sample.partition}`,
    `读取序号 ${sample.row}`,
    sample.key && `主键 ${JSON.stringify(sample.key)}`,
    `越界值 ${JSON.stringify(sample.values)}`,
  ].filter(Boolean).join(' · ')
}

export function skippedRowLines(table: PartitionTableResult) {
  if (!table.skipped_rows) return []
  const lines = [`整数越界，已跳过 ${table.skipped_rows} 行`]
  for (const [partition, count] of Object.entries(table.skipped_by_partition ?? {})) {
    if (partition) lines.push(`分区 ${partition} 跳过 ${count} 行`)
  }
  for (const sample of table.skipped_samples ?? []) lines.push(`示例 · ${skippedRowSample(sample)}`)
  if (table.skip_details_incomplete) lines.push(incompleteSkipNotice)
  return lines
}

// Historical PG/MySQL reports keep their original field and wire shape.
export function migrationPGPreflight(report?: Pick<MigrationReport, 'preflight' | 'pg_oracle_preflight' | 'pg_family_preflight' | 'cross_preflight'> | null) {
  return report?.pg_family_preflight ?? report?.cross_preflight ?? report?.pg_oracle_preflight ?? report?.preflight ?? null
}

export function migrationReportPreflightPanel(report?: Pick<MigrationReport, 'pg_oracle_preflight' | 'pg_family_preflight' | 'cross_preflight'> | null) {
  return report?.pg_family_preflight ?? report?.cross_preflight ?? report?.pg_oracle_preflight ?? null
}

// ready means every object passed. can_start also allows a healthy subset, and
// an explicit top-level refusal always overrides a nested partition result.
export function preflightCanStart(result?: { can_start?: boolean; partition_preflight?: { can_start?: boolean }; ready?: boolean } | null): boolean {
  return result?.can_start ?? result?.partition_preflight?.can_start ?? result?.ready ?? false
}

export function preflightStatusLabel(result?: { can_start?: boolean; partition_preflight?: { can_start?: boolean }; ready?: boolean } | null): string {
  return !result ? '待预检' : !preflightCanStart(result) ? '预检未通过' : result.ready ? '预检通过' : '部分可执行'
}

// Isolate the original MySQL KEY clause for this failed index. Split only at
// table-body commas, preserving nested expressions and quoted text verbatim.
export function sourceIndexDefinition(ddl: string, name: string): string {
  if (!/^\s*CREATE\s+TABLE\b/i.test(ddl) || !name) return ''
  const clauses: string[] = []
  let quote = '', depth = 0, start = -1
  for (let i = 0; i < ddl.length; i++) {
    const char = ddl[i]
    if (quote) {
      if (char === '\\') { i++; continue }
      if (char === quote) {
        if (ddl[i + 1] === quote) i++
        else quote = ''
      }
      continue
    }
    if (char === '`' || char === "'" || char === '"') { quote = char; continue }
    if (char === '(') {
      if (depth++ === 0) start = i + 1
    } else if (char === ')') {
      if (--depth === 0) { clauses.push(ddl.slice(start, i).trim()); break }
    } else if (char === ',' && depth === 1) {
      clauses.push(ddl.slice(start, i).trim())
      start = i + 1
    }
  }
  const indexes = clauses.flatMap(clause => {
    const match = clause.match(/^(?:(?:UNIQUE|FULLTEXT|SPATIAL)\s+)?(?:KEY|INDEX)\s+(?:`((?:``|[^`])+)`|([^\s(]+))\s*(?:USING\s+\w+\s*)?\(/i)
    return match ? [{ name: match[1]?.replace(/``/g, '`') ?? match[2], clause }] : []
  })
  const exact = indexes.find(index => index.name === name)
  if (exact) return exact.clause
  // Legacy reports retained only the normalized target name. Avoid guessing
  // when more than one source index could match it.
  const matches = indexes.filter(index => index.name.toLowerCase() === name.toLowerCase())
  return matches.length === 1 ? matches[0].clause : ''
}

export function failureStage(item: ObjectResult): ObjectResult['stage'] {
  if (item.stage) return item.stage
  // Older reports used a synthetic object for a category-wide read failure.
  if (item.name === '元数据读取' && !item.ddl?.trim()) return 'metadata'
  return undefined
}

function dataFailureLabel(item: ObjectResult, dataIssues?: MigrationDataIssueIndex) {
  const source = item.source_name || item.table
  const target = item.target_table || item.target_name
  const table = source || item.name || target || ''
  const related = (dataIssues?.byName.get(table) || []).filter(issue =>
    (!source || issue.table === source) && (!target || !issue.target_table || issue.target_table === target))
  if (new Set(related.map(issue => JSON.stringify([issue.table, issue.target_table]))).size > 1) return issueLabels.unknown
  const exact = related.filter(issue => issue.message && issue.message === item.error)
  const reasons = new Set((exact.length ? exact : related).map(issue => issue.kind))
  const reason = reasons.size === 1 ? reasons.values().next().value : undefined
  return issueLabels[reason || (item.failed_page ? 'copy_error' : 'unknown')]
}

function copyFailureProgress(item: ObjectResult) {
  const page = item.failed_page
  const hasPage = page != null && Number.isSafeInteger(page) && page > 0
  // A recorded failed page comes with a confirmed count. Go omits zero
  // counts in JSON. Reports without either field predate this accounting.
  const rows = item.committed_rows ?? (hasPage ? 0 : undefined)
  if (rows == null) return ''
  const original = [item.error, item.driver_error?.message].filter(Boolean).join('\n')
  const parts: string[] = []
  if (hasPage && !new RegExp(`第\\s*${page}\\s*[页批]`).test(original)) {
    parts.push(`首个失败页 ${page}`)
  }
  const recorded = original.match(/已(?:确认)?提交\s*(\d+)\s*行/)
  if (Number.isSafeInteger(rows) && rows >= 0 && (!recorded || item.committed_rows != null && Number(recorded[1]) !== rows)) {
    parts.push(`已确认提交 ${rows} 行`)
  }
  return parts.join(' · ')
}

export function describeFailure(item: ObjectResult, category?: string, dataIssues?: MigrationDataIssueIndex) {
  const stage = failureStage(item)
  const stageLabel = stage === 'metadata' ? '元数据读取失败'
    : stage === 'preflight' ? '迁移预检失败'
    : stage === 'dependency' ? '依赖对象失败，已跳过'
    : stage === 'task' ? '任务级错误，迁移已终止'
    : stage === 'unsupported' ? '不支持自动转换'
    : category === 'data' ? dataFailureLabel(item, dataIssues)
    : stage === 'validation' ? (category === 'views' || category === 'native:view' ? '目标视图有效性校验失败' : '目标对象校验失败')
    : stage === 'create' ? '目标对象创建失败'
    : stage === 'compile' ? '目标对象编译失败'
    : stage === 'execute' ? 'DDL 执行失败' : '失败阶段未记录'
  const emptyDDLMessage = stage === 'metadata' ? '元数据读取失败，尚未生成目标 DDL。'
    : stage === 'preflight' ? '该对象预检未通过，尚未执行该对象的目标写入。'
    : stage === 'dependency' ? '该对象依赖的表或对象失败，未执行该对象的目标写入。'
    : stage === 'task' ? '任务已终止，后续对象未执行；此前已成功提交的对象和分页予以保留。'
    : stage === 'unsupported' ? '该对象暂不支持自动转换，未生成目标 DDL。'
    : stage === 'validation' ? '目标校验失败，报告未记录目标 DDL。'
    : stage === 'create' || stage === 'compile' ? `${stageLabel}，报告未记录目标 DDL。`
    : stage === 'execute' ? 'DDL 执行失败，但报告未记录目标 DDL。' : '未记录 DDL。'
  const sourceKind = category === 'functions' ? '函数' : category === 'procedures' ? '存储过程' : category === 'triggers' ? '触发器' : category === 'views' ? '视图' : '表'
  return { stageLabel, emptyDDLMessage, sourceDDLLabel: `源端${sourceKind}定义（仅供参考，需适配目标库）`, sourceDDLCopyLabel: `复制源端${sourceKind}定义`, showTargetDDL: category !== 'data' || !!item.ddl?.trim() }
}

export function categoryPresentation(category: CategoryReport) {
  const metadataFailed = category.items?.some(item => failureStage(item) === 'metadata') ?? false
  // Older reports represented a category-wide read failure with a synthetic
  // item. A named object's metadata failure still has known object counts.
  const legacyMetadataFailure = category.total_unknown === undefined && (category.items?.some(item =>
    item.name === '元数据读取' && failureStage(item) === 'metadata' && !item.ddl?.trim()
      && !item.source_name && !item.target_name && !item.table && !item.target_table,
  ) ?? false)
  const totalUnknown = category.total_unknown === true || legacyMetadataFailure
  const allFailed = !totalUnknown && category.total > 0 && category.success === 0 && category.failed === category.total
  return {
    totalLabel: totalUnknown ? '未知' : String(category.total),
    failedLabel: totalUnknown ? '未知' : String(category.failed),
    statusLabel: totalUnknown ? (metadataFailed ? '元数据读取失败' : '对象总数未知')
      : allFailed ? '全部失败' : category.failed > 0 ? '部分失败' : category.total === 0 ? '无对象' : '全部成功',
    statusColor: allFailed ? 'red' : metadataFailed || category.failed > 0 ? 'orange'
      : totalUnknown || category.total === 0 ? 'gray' : 'green',
  }
}

export function compatibilityReportGroups(report?: CompatibilityFunctionsReport) {
  if (!report) return []
  const items = report.items ?? []
  const procedureItems = items.filter(item => item.kind === 'procedure')
  const created = procedureItems.filter(item => item.status === 'created').length
  const reused = procedureItems.filter(item => item.status === 'reused').length
  const procedures: CompatibilityFunctionsReport = {
    total: procedureItems.length, success: created + reused,
    failed: procedureItems.filter(item => item.status === 'failed').length,
    created, reused, items: procedureItems,
  }
  // Historical reports may have aggregate counts without complete item details.
  // Subtract only explicitly recorded procedures to retain those function counts.
  const functions: CompatibilityFunctionsReport = {
    total: report.total - procedures.total,
    success: report.success - procedures.success,
    failed: report.failed - procedures.failed,
    created: report.created - procedures.created,
    reused: report.reused - procedures.reused,
    items: items.filter(item => item.kind !== 'procedure'),
    extensions: report.extensions,
  }
  const groups = [{ key: 'compatibility_functions', label: '兼容函数', kind: 'function' as const, report: functions }]
  return procedureItems.length
    ? [...groups, { key: 'compatibility_procedures', label: '兼容存储过程', kind: 'procedure' as const, report: procedures }]
    : groups
}

function triggerAdaptationPresentation(report: TriggerAdaptationReport) {
  if (!report.recorded) return { totalLabel: '未记录', failedLabel: '—', statusLabel: '关联触发器结果未记录', statusColor: 'gray' }
  const complete = report.success === report.total && !report.failed && !report.blocked && !report.pending && !report.unknown
  const status: string[] = []
  if (report.success > 0) status.push('部分适配')
  if (report.failed > 0) status.push(`失败${report.failed}个`)
  if (report.blocked > 0) status.push(`阻塞${report.blocked}个`)
  if (report.pending > 0) status.push(`待执行${report.pending}个`)
  if (report.unknown > 0) status.push(`结果未知${report.unknown}个`)
  return {
    totalLabel: String(report.total), failedLabel: String(report.failed),
    statusLabel: report.total === 0 ? '无关联触发器' : complete ? (report.mode === 'mysql_auto_increment' ? '已转换为 AUTO_INCREMENT，起点已校准' : '全部适配') : status.join('，') || '尚未适配',
    statusColor: report.total === 0 ? 'gray' : complete ? 'green' : 'orange',
  }
}

function triggerMigrationPresentation(category: CategoryReport) {
  const presentation = categoryPresentation(category)
  if (category.total_unknown || presentation.totalLabel === '未知') return presentation
  const pending = Math.max(0, category.total - category.success - category.failed)
  if (!pending) return presentation
  return {
    ...presentation,
    statusLabel: `${category.failed ? '部分失败' : category.success ? '部分完成' : '尚未执行'}，待执行${pending}个`,
    statusColor: category.failed || category.success ? 'orange' : 'gray',
  }
}

export function reportCategories(report: MigrationReport) {
  const adaptation = report.trigger_adaptation
  const dataIssues = indexMigrationDataIssues(report)
  const categories = [
    ['tables', '表'], ['data', '数据迁移'], ['primaryKeys', '主键'], ['views', '视图'],
    ['indexes', '索引'], ['constraints', '外键'], ['sequences', '序列'],
    ['comments', '注释'], ['triggers', '触发器'],
    ...(report.functions ? [['functions', '函数'] as const] : []),
    ...(report.procedures ? [['procedures', '存储过程'] as const] : []),
  ] as const
  const sources = [
    ...categories.map(([key, label]) => ({
      key, label: key === 'triggers' && report.pg_oracle_preflight ? '自动编号触发器'
        : key === 'triggers' && adaptation ? '源端触发器'
        : key === 'constraints' && (report.pg_oracle_preflight || report.pg_family_preflight) ? '外键与 CHECK 约束'
        : key === 'constraints' && report.native_schema ? '约束' : label,
      category: report[key] ?? { total: 0, success: 0, failed: 0, items: [] },
      compatibilityReport: undefined as CompatibilityFunctionsReport | undefined,
      compatibilityKind: undefined as 'function' | 'procedure' | undefined,
    })),
    ...(report.native_schema?.categories ?? []).map(category => ({
      key: `native:${category.kind}`, label: category.label, category,
      compatibilityReport: undefined as CompatibilityFunctionsReport | undefined,
      compatibilityKind: undefined as 'function' | 'procedure' | undefined,
    })),
    ...(adaptation ? [{
      key: 'trigger_adaptation', label: adaptation.mode === 'mysql_auto_increment' ? '自增列形式的触发器' : '序列关联触发器',
      category: { total: adaptation.total, success: adaptation.success, failed: adaptation.failed, items: [] as ObjectResult[] },
      compatibilityReport: undefined as CompatibilityFunctionsReport | undefined,
      compatibilityKind: undefined as 'function' | 'procedure' | undefined,
    }] : []),
    ...compatibilityReportGroups(report.compatibility_functions).map(group => ({
      key: group.key, label: group.label, category: group.report,
      compatibilityReport: group.report, compatibilityKind: group.kind,
    })),
  ]
  return sources.map(({ key, label, category, compatibilityReport, compatibilityKind }) => {
    const isTrigger = key === 'triggers' && !report.trigger_migration_enabled
    const isTriggerAdaptation = key === 'trigger_adaptation'
    const sourceInventoryOnly = isTrigger && !!adaptation
    const presentation = isTriggerAdaptation && adaptation ? triggerAdaptationPresentation(adaptation)
      : key === 'triggers' && report.trigger_migration_enabled ? triggerMigrationPresentation(category) : categoryPresentation(category)
    if (key === 'data' && category.failed > 0) {
      const reasons = new Set((category.items || []).map(item => describeFailure(item, key, dataIssues).stageLabel))
      if (reasons.size) {
        presentation.statusLabel = [...reasons].join('、')
        presentation.statusColor = reasons.has(issueLabels.copy_error) ? 'red' : 'orange'
      }
    }
    if (key === 'data' && report.data?.incomplete) {
      const partial = `${report.data.incomplete} 张表数据不完整`
      presentation.statusLabel = category.failed ? `${presentation.statusLabel}，${partial}` : partial
      if (!category.failed) presentation.statusColor = 'orange'
    } else if (key === 'data' && category.total > 0 && category.total === category.success && !category.failed && !report.data?.total_unknown &&
        !dataIssues.issues.some(issue => issue.kind === 'copy_error' || issue.kind === 'unknown')) {
      const summary = summarizeRowCounts(report, dataIssues)
      if (summary.countErrors || summary.mismatched || summary.unknown) {
        presentation.statusLabel = summary.countErrors ? '复制完成，行数统计失败' : '复制完成，行数待核对'
        presentation.statusColor = 'orange'
      }
    }
    const isCompatibility = !!compatibilityReport
    const items = category.items ?? []
    // View-only planners can record successful executions alongside failures.
    const failureItems = key === 'views' || key === 'functions' || key === 'procedures' ? items.filter(item => item.error || item.driver_error?.message) : items
    return {
      autoIncrementItems: isTriggerAdaptation && adaptation?.mode === 'mysql_auto_increment' ? adaptation.items ?? [] : [],
      ...category, ...presentation, key, label, isTrigger, isTriggerAdaptation, isCompatibility,
      isInformational: isTrigger || isTriggerAdaptation, sourceInventoryOnly,
      totalLabel: sourceInventoryOnly && category.total < 0 ? '获取失败' : presentation.totalLabel,
      successLabel: isTrigger || isTriggerAdaptation && !adaptation?.recorded ? '—' : String(category.success),
      failedLabel: sourceInventoryOnly ? '—' : presentation.failedLabel,
      statusLabel: sourceInventoryOnly ? (adaptation?.mode === 'mysql_auto_increment' ? '源端数量；自增转换见下方，普通触发器未迁移' : '仅统计源端数量') : presentation.statusLabel,
      compatibilityReport, compatibilityKind,
      created: compatibilityReport?.created ?? 0,
      reused: compatibilityReport?.reused ?? 0,
      success: isTrigger ? 0 : category.success,
      failed: isTrigger ? 0 : category.failed,
      items: isTrigger ? [] : failureItems.map((item, index) => ({
        ...item, ...describeFailure(item, key, dataIssues),
        copyProgress: key === 'data' ? copyFailureProgress(item) : '',
        driver_error: key === 'data' ? driverErrorForDataResult(dataIssues, item) : item.driver_error,
        suggestedDDLLabel: key === 'data' ? '建议 DDL（手动执行）' : '建议 DDL（手动创建）',
        repairKind: key.startsWith('native:') ? key.slice(7) : report.pg_family_preflight && item.object_kind ? item.object_kind : key,
        nameLabel: key === 'indexes' && failureStage(item) !== 'metadata' ? '索引名称：' : '',
        targetNameLabel: failureStage(item) === 'unsupported' ? '目标索引名称（计划）：' : '目标索引名称：',
        targetTableLabel: item.target_table ? [item.target_schema, item.target_table].filter(Boolean).join('.') : '',
        sourceIndexDDL: key === 'indexes' ? sourceIndexDefinition(item.source_ddl ?? '', item.source_name || item.name) : '',
        key: JSON.stringify([key, item.table ?? '', item.name, item.stage ?? '', index]),
      })),
    }
  })
}

export function routineWarningSummary(rows: ReturnType<typeof reportCategories>, targetType: string) {
  let procedures = 0, functions = 0
  let syntaxError = false
  for (const row of rows) {
    if (!row.failed) continue
    if (row.key === 'procedures' || row.key === 'native:procedure' || row.compatibilityKind === 'procedure') procedures += row.failed
    else if (row.key === 'functions' || row.key === 'native:function' || row.compatibilityKind === 'function') functions += row.failed
    else continue
    const failures = row.compatibilityReport
      ? row.compatibilityReport.items.filter(item => item.status === 'failed')
      : row.items
    if (failures.some(({ driver_error }) => driver_error?.sql_state === '42601' ||
        targetType === 'mysql' && driver_error?.code === '1064')) syntaxError = true
  }
  const counts = [procedures && `${procedures} 个存储过程`, functions && `${functions} 个函数`].filter(Boolean)
  if (!counts.length) return ''
  const summary = `表迁移已完成。目标库未能创建 ${counts.join('和 ')}`
  if (!syntaxError) return `${summary}，请查看下方错误详情，确认失败原因并进行相应处理。`
  const kind = procedures && functions ? '存储过程或函数' : procedures ? '存储过程' : '函数'
  return `${summary}。${procedures + functions === 1 ? '该' : '部分'}${kind}的 SQL 语法与目标数据库不兼容，请调整相关语句后重试。`
}

export function migrationOverviewRows(rows: ReturnType<typeof reportCategories>) {
  if (!rows.some(row => row.compatibilityKind === 'procedure')) return rows

  // Keep both compatibility rows together on the first page of the overview.
  const afterComments = rows.findIndex(row => row.key === 'comments') + 1
  const remainingRows = rows.slice(afterComments)
  return [
    ...rows.slice(0, afterComments),
    ...remainingRows.filter(row => row.isCompatibility),
    ...remainingRows.filter(row => !row.isCompatibility),
  ]
}

export function overviewRowHasDetails(row: Record<string, unknown>) {
  const compatibility = row.compatibilityReport as CompatibilityFunctionsReport | undefined
  return (Array.isArray(row.autoIncrementItems) && row.autoIncrementItems.length > 0) || (row.isCompatibility
    ? (Array.isArray(row.items) && row.items.length > 0) || !!compatibility?.extensions?.length
    : typeof row.failed === 'number' && row.failed > 0)
}

type ReportFailureItem = ReturnType<typeof reportCategories>[number]['items'][number]
type OriginalFailureEntry = { key: string; category: string; kind?: string } & (
  { name: string; item: ObjectResult & Partial<ReportFailureItem>; stageLabel: string } | { missing: number }
)

export function pgMySQLPreparationFailures(report: MigrationReport | null | undefined, categories: ReturnType<typeof reportCategories>) {
  if (!report?.preflight || migrationReportPreflightPanel(report)) return []

  const recordedByReason = new Map<string, { category: string; item: ObjectResult }[]>()
  for (const row of categories) {
    if (row.isInformational || row.isCompatibility || row.failed <= 0) continue
    for (const item of row.items) {
      const reason = item.error?.trim()
      if (!reason) continue
      const recorded = recordedByReason.get(reason) ?? []
      recorded.push({ category: row.key, item })
      recordedByReason.set(reason, recorded)
    }
  }

  const seen = new Set<string>()
  return (report.preflight.issues ?? []).flatMap(({ severity, object, reason, definition }) => {
    const error = reason.trim()
    if (severity !== 'error' || !error) return []

    const { kind, table, name } = object
    const key = JSON.stringify(['pg-mysql-preparation', kind, table || '', name, error])
    if (seen.has(key)) return []
    seen.add(key)

    const alreadyRecorded = recordedByReason.get(error)?.some(({ category, item }) => {
      const sourceName = item.source_name || item.name
      // A blocked child can surface as the parent table's failure in the report.
      if (table && category === 'tables' && sourceName === table && (!item.table || item.table === table)) return true
      return sourceName === name && (!table || item.table === table)
        && (!item.object_kind || item.object_kind === kind)
    })
    if (alreadyRecorded) return []

    const label = table && table !== name ? `${table}.${name}` : name
    const item: ObjectResult = {
      object_kind: kind, name: label, source_name: name, table,
      stage: 'preflight', ddl: '', source_ddl: definition, error: reason,
    }
    return [{ key, name: label, item, stageLabel: '迁移准备失败' }]
  })
}

export function originalFailureDetails(categories: ReturnType<typeof reportCategories>) {
  const entries: OriginalFailureEntry[] = []
  for (const row of categories) {
    if (row.isInformational) continue
    const extensions = row.compatibilityReport?.extensions?.filter(item => item.error || item.driver_error?.message) || []
    if (row.failed <= 0 && !extensions.length) continue
    const items = row.compatibilityReport
      ? row.compatibilityReport.items.filter(item => item.status === 'failed').map(item => ({
        item, name: [item.schema, item.signature || item.name].filter(Boolean).join('.'), stageLabel: '兼容对象初始化',
      }))
      : row.items.map(item => ({ item, name: item.name || item.target_name || item.source_name, stageLabel: item.stageLabel }))
    for (const [index, detail] of items.entries()) {
      entries.push({ ...detail, name: detail.name || '对象名未记录', key: `${row.key}:${index}`, kind: row.key, category: row.label })
    }
    for (const [index, extension] of extensions.entries()) {
      const name = [extension.schema, extension.name].filter(Boolean).join('.')
      const item = { name, error: extension.error || '', ddl: extension.sql || '', driver_error: extension.driver_error }
      entries.push({ key: `${row.key}:extension:${index}`, name, item, category: row.label, stageLabel: '兼容扩展初始化' })
    }
    if (row.failed > items.length) {
      entries.push({ key: `${row.key}:missing`, category: row.label, missing: row.failed - items.length })
    }
  }
  return entries
}

function appendReportDDL(lines: string[], label: string, ddl: string) {
  lines.push(label)
  for (const line of ddl.split('\n')) lines.push(`      ${line}`)
}


export const mongoWriteModes: Record<MongoWriteMode, { label: string; description: string }> = {
  protect: { label: '保护已有集合', description: '遇到同名集合会阻止该表，其他通过预检的表继续迁移。' },
  append: { label: '追加文档', description: '只插入文档，不更新已有数据。写入失败时保留已提交的文档。无主键表重复追加可能产生重复数据。' },
  overwrite: { label: '覆盖集合', description: '逐表写入临时集合并核对数量，成功后替换目标同名集合。原有数据、索引和集合配置会被替换，请先备份。' },
}

const mongoStatuses: Record<MongoTableResult['status'], string> = {
  ready: '可执行', blocked: '已阻止', running: '写入中', done: '已完成', failed: '失败', cancelled: '已取消',
}

// Use the same evidence for the manual preview, both report screens and text exports.
export function mongoMigrationSummary(plan?: MongoPreflight, report?: MigrationReport, job?: DataMigrationJob | null) {
  const mode = plan?.write_mode || job?.mongo_write_mode
  const counts = new Map((report?.rowCounts ?? []).map(row => [row.table, row]))
  const { warningSummary, warningDetails } = summarizeMongoWarnings(plan, report?.warnings)
  const errors = new Map<string, { table: string; message: string }>()
  function error(table: string, message?: string) {
    if (message) errors.set(JSON.stringify([table, message]), { table, message })
  }
  error('任务', plan?.error)
  const tables = (plan?.tables ?? []).map(row => {
    const keys = row.primary_key ?? []
    const count = counts.get(row.table)
    const blocked = row.status === 'blocked'
    error(row.table, row.error)
    return {
      ...row,
      state: mongoStatuses[row.status] ?? row.status,
      idSource: keys.length > 1 ? `子文档（${keys.join('、')}）` : keys[0] ?? (blocked ? '—' : '自动生成 ObjectId'),
      source: blocked ? '—' : row.source_rows,
      before: blocked || mode !== 'append' ? '—' : row.baseline,
      written: blocked ? '—' : row.committed,
      increase: blocked ? '—' : row.added,
      mismatch: count?.match === false,
      verification: !count ? '未核对' : count.match ? '一致' : count.src === count.dst ? '核对未通过' : `不一致（源 ${count.src} / 新增 ${count.dst}）`,
    }
  })
  for (const category of [report?.tables, report?.data]) {
    for (const item of category?.items ?? []) {
      const table = item.table || item.source_name || item.name
      error(table, item.error)
      error(table, formatDriverError(item.driver_error))
    }
  }
  for (const issue of report?.data_issues ?? []) {
    error(issue.table, issue.message || issueLabels[issue.kind])
    error(issue.table, formatDriverError(issue.driver_error))
  }
  const ready = tables.filter(row => row.status === 'ready').length
  const done = tables.filter(row => row.status === 'done').length
  const blocked = tables.filter(row => row.status === 'blocked').length
  const failed = tables.filter(row => row.status === 'failed').length
  const cancelled = tables.filter(row => row.status === 'cancelled').length
  const matched = [...counts.values()].filter(row => row.match).length
  const preflight = plan?.ready ? '预检通过' : blocked && tables.length > blocked ? '部分可执行' : '预检未通过'
  const summary = report
    ? `共 ${tables.length} 张表，已完成 ${done}，阻止 ${blocked}，失败 ${failed}，取消 ${cancelled}。文档数量一致 ${matched} / ${counts.size}，仅核对数量。`
    : `共 ${tables.length} 张表，可执行 ${ready}，阻止 ${blocked}。启动任务时将自动重新预检。`
  const settings = [
    `目标数据库 ${plan?.database || job?.dst_conn?.database || '—'}`,
    `写入方式 ${mode ? mongoWriteModes[mode]?.label || mode : '—'}`,
  ]
  if (job?.migrate_mode) {
    const scope = job.migrate_mode === 'include' ? '仅迁移' : job.migrate_mode === 'exclude' ? '排除' : '全部表'
    settings.push([scope, job.table_filter].filter(Boolean).join(' '), `每批最多 ${job.page_size} 行`, `并行 ${job.max_parallel} 张表`)
  }
  return { tables, settings, summary, preflight, warningSummary, warningDetails, errors: [...errors.values()] }
}

export function formatMongoMigrationReport(report: MigrationReport, job?: DataMigrationJob | null): string[] {
  const result = mongoMigrationSummary(report.mongo_preflight, report, job)
  const lines = ['=== MongoDB 集合迁移与数量核对 ===', result.settings.join(' · '), result.preflight, result.summary, '']
  for (const row of result.tables) {
    lines.push(`${row.table} → ${row.collection} · ${row.state} · _id 来源 ${row.idSource}`,
      `  源行数 ${row.source} · 追加前 ${row.before} · 已提交 ${row.written} · 新增文档 ${row.increase} · ${row.verification}`)
    if (row.failed_batch) lines.push(`  失败批次 ${row.failed_batch}`)
    if (row.temporary_collection) lines.push(`  临时集合 ${row.temporary_collection}`)
  }
  for (const line of formatWarningSummary(result.warningSummary)) lines.push(line)
  for (const warning of result.warningDetails) {
    lines.push(`告警 · ${warning.mongoText}`)
    if (warning.source_ddl?.trim()) lines.push('  源端 DDL', warning.source_ddl)
  }
  for (const failure of result.errors) lines.push(`错误 · ${failure.table}`, failure.message)
  return lines
}

export const xuguTrailingSpaceNotice = '本次迁移允许移除适用字符值末尾的半角空格。目标字符值可能与源值不同。'

export function formatWarningSummary({ groups, levels, detailCount, tableCount, mongo }: WarningSummary): string[] {
  if (!detailCount) return []
  const lines = [
    '=== 迁移告警汇总 ===',
    `${groups.length} 组 · ${detailCount} 条明细${formatWarningScope(tableCount, mongo)}`,
    levels.map(level => `${level.label} ${level.groupCount} 组 / ${level.detailCount} 条`).join(' · '),
  ]
  for (const group of groups) {
    lines.push(`[${group.label}] ${group.title} · ${group.items.length} 条明细${formatWarningScope(group.tableCount, mongo)}`)
    if (group.impact) lines.push(`  ${group.impact}`)
  }
  lines.push('')
  return lines
}

export function formatReportWarnings(warnings: MigrationReport['warnings']): string[] {
  if (!warnings?.length) return []
  const lines = ['=== 迁移告警 ===']
  for (const warning of warnings) {
    const name = [warning.table, warning.column].filter(Boolean).join('.')
    const count = warning.count == null ? '' : `（${warning.count}）`
    lines.push(`${name ? name + ': ' : ''}${warning.reason || '未记录告警原因'}${count}`)
    if (warning.source_ddl?.trim()) lines.push('  源端 DDL', warning.source_ddl)
  }
  lines.push('')
  return lines
}

export function formatReportRowCounts(report: MigrationReport): string[] {
  const index = indexMigrationDataIssues(report)
  const entries = rowCountEntries(report, index)
  const lines: string[] = []
  if (entries.length) {
    lines.push('', '=== 行数对比 ===', summarizeRowCounts(report, index).text)
    for (const entry of entries) {
      const detail = entry.comparable && entry.row ? formatRowCountDetail(entry.row) : entry.detail
      lines.push(`${entry.table}：${entry.label}${detail ? ` · ${detail}` : ''}`)
    }
  }
  const issues = reportDataIssueLines(report, index)
  if (issues.length) {
    lines.push('', '=== 数据异常明细 ===')
    for (const issue of issues) lines.push(issue)
  }
  return lines
}

export function reportSpecialSections(report: MigrationReport) {
  const sections: { title: string; lines: string[] }[] = []
  if (report.trigger_adaptation?.mode === 'mysql_auto_increment' && report.trigger_adaptation.items?.length) {
    const lines: string[] = []
    for (const item of report.trigger_adaptation.items) {
      lines.push(`  ${item.trigger}：${item.sequence_owner}.${item.sequence} → ${item.target_table}.${item.target_column} AUTO_INCREMENT`)
      lines.push(`    源列：${item.table}.${item.column}；转换：${autoIncrementStatus(item.conversion_status)}；校准：${autoIncrementStatus(item.calibration_status)}；起点：${item.start ?? '未记录'}`)
      if (item.shared_sequence) lines.push('    共享序列：转换后各表独立自增，新 ID 不再保证跨表唯一')
      if (item.error) lines.push(`    原因：${item.error}`)
    }
    sections.push({ title: '自增列形式的触发器明细', lines })
  }
  for (const group of compatibilityReportGroups(report.compatibility_functions)) {
    const compatibility = group.report
    const routineLabel = group.kind === 'procedure' ? '存储过程' : '函数'
    const lines = [`新建 ${compatibility.created}，复用 ${compatibility.reused}`]
    for (const item of compatibility.items) {
      const status = item.status === 'reused' && item.definition_warning === '已存在，跳过，未校验定义'
        ? '已存在，跳过，未校验定义'
        : ({ created: '新建', reused: '复用', failed: '失败' })[item.status] || item.status
      lines.push(`  ${item.schema}.${item.signature || item.name}：${status}`)
      if (item.generator) lines.push(`    底层函数：${item.generator}`)
      if (item.error && item.error !== item.driver_error?.message) lines.push(`    失败原因：${item.error}`)
      const driver = formatDriverError(item.driver_error)
      if (driver) lines.push(`    数据库驱动异常：\n${driver}`)
      if (item.ddl) appendReportDDL(lines, `    ${routineLabel} DDL：`, item.ddl)
      else if (!item.definition_warning) lines.push(`    尚未生成${routineLabel} DDL`)
      if (item.definition_warning) lines.push(`    ${item.definition_warning}`)
    }
    for (const extension of compatibility.extensions ?? []) {
      lines.push(`  扩展 ${extension.schema}.${extension.name}：${({ installed: '已安装', reused: '已复用', failed: '失败', rolled_back: '已回滚', unknown: '结果待核验' })[extension.status]}`)
      if (extension.sql) lines.push(`    SQL：${extension.sql}`)
      if (extension.error && extension.error !== extension.driver_error?.message) lines.push(`    原因：${extension.error}`)
      const driver = formatDriverError(extension.driver_error)
      if (driver) lines.push(`    数据库驱动异常：\n${driver}`)
    }
    sections.push({ title: `${group.label}明细`, lines })
  }
  return sections
}

type FailureField = { label: string; value: string; kind?: 'ddl' | 'driver' | 'error' }

export function reportFailureFields(category: string, item: ReturnType<typeof reportCategories>[number]['items'][number]) {
  const fields: FailureField[] = []
  if (category === 'indexes') {
    if (item.source_name) fields.push({ label: '源索引名称：', value: item.source_name })
    if (item.target_name) fields.push({ label: item.targetNameLabel, value: item.target_name })
    if (item.targetTableLabel) fields.push({ label: '目标表：', value: item.targetTableLabel })
  }
  if (item.table) fields.push({ label: '所属表：', value: item.table })
  fields.push({ label: '失败阶段：', value: item.stageLabel })
  if (item.copyProgress) fields.push({ label: '复制进度：', value: item.copyProgress })
  if (item.error && item.error !== item.driver_error?.message) fields.push({ label: '失败原因：', value: item.error, kind: 'error' })
  const driver = formatDriverError(item.driver_error)
  if (driver) fields.push({ label: '数据库驱动异常：', value: driver, kind: 'driver' })
  if (item.ddl?.trim()) fields.push({ label: '目标 DDL：', value: item.ddl, kind: 'ddl' })
  else if (item.showTargetDDL) fields.push({ label: '目标 DDL：', value: item.emptyDDLMessage })
  if (item.source_ddl?.trim()) {
    if (item.sourceIndexDDL) fields.push({ label: '源端失败索引定义（仅供参考，需适配目标库）：', value: item.sourceIndexDDL, kind: 'ddl' })
    fields.push({ label: `${item.sourceDDLLabel}：`, value: item.source_ddl, kind: 'ddl' })
  }
  if (item.suggestion) fields.push({ label: '建议：', value: item.suggestion })
  for (const rename of item.column_renames ?? []) {
    fields.push({ label: '建议列名：', value: `${rename.source} → ${rename.target}` })
  }
  if (item.suggested_ddl) fields.push({ label: `${item.suggestedDDLLabel}：`, value: item.suggested_ddl, kind: 'ddl' })
  return fields
}

export function formatReportCategories(report: MigrationReport): string[] {
  const categories = reportCategories(report)
  const lines = ['=== 迁移概览 ===']
  const originalFailures = categories.reduce((sum, row) => sum + (row.isInformational ? 0 : row.failed), 0)
  lines.push(`原始报告记录失败 ${originalFailures} 项`)
  for (const row of categories) {
    if (row.isTrigger) {
      lines.push(`${row.label.padEnd(6)} 总计 ${row.total === -1 ? '获取失败' : row.totalLabel}  （${row.sourceInventoryOnly ? row.statusLabel : '未迁移'}）`)
    } else {
      lines.push(`${row.label.padEnd(6)} 总计 ${row.totalLabel}  成功 ${row.successLabel}  失败 ${row.failedLabel}  状态：${row.statusLabel}`)
    }
  }
  for (const section of reportSpecialSections(report)) {
    lines.push('', `=== ${section.title} ===`)
    for (const line of section.lines) lines.push(line)
  }
  lines.push('')
  const failedCategories = categories.filter(row => !row.isInformational && !row.isCompatibility && row.failed > 0 && row.items.length > 0)
  if (!failedCategories.length) return lines
  lines.push('=== 失败项详情 ===')
  for (const row of failedCategories) {
    lines.push('', `【${row.label}】`)
    for (const item of row.items) {
      lines.push(`  ● ${item.nameLabel}${item.name}`)
      for (const { label, value, kind } of reportFailureFields(row.key, item)) {
        if (kind === 'ddl') appendReportDDL(lines, `    ${label}`, value)
        else lines.push(`    ${label}${kind === 'driver' ? '\n' : ''}${value}`)
      }
    }
  }
  return [...lines, '']
}

export function autoIncrementStatus(status: string): string {
  return ({ converted: '已转换为 AUTO_INCREMENT', reused: '已验证现有自增列', succeeded: '已校准', failed: '失败', blocked: '已阻止', pending: '待执行', disabled: '源触发器已禁用，未转换', not_applicable: '不适用' } as Record<string, string>)[status] ?? '未记录'
}

// A missing validation block means no content check was recorded, never a pass.
export function dataValidationStatus(status?: string): { label: string; color: string } {
  const states: Record<string, { label: string; color: string }> = {
    passed: { label: '全量校验通过', color: 'green' },
    mismatch: { label: '内容不一致', color: 'orange' },
    error: { label: '校验失败', color: 'red' },
    unsupported: { label: '无法校验', color: 'orange' },
    cancelled: { label: '校验已取消', color: 'gray' },
    incomplete: { label: '校验未完成', color: 'orange' },
  }
  return states[status || ''] || { label: '未完成', color: 'orange' }
}

export function dataValidationNeedsAttention(report?: DataValidationReport, enabled = false): boolean {
  if (!report) return enabled
  return report.status !== 'passed' || report.tables.some(table => table.status !== 'passed')
}

export function dataValidationLabel(report?: DataValidationReport, enabled = false): string {
  if (!report) return enabled ? '未完成' : '未启用'
  if (report.status === 'passed' && report.tables.some(table => table.status !== 'passed')) return '校验未全部通过'
  return dataValidationStatus(report.status).label
}

export function formatDataValidationValue(value?: DataValidationValue): string {
  if (!value) return '不存在'
  if (value.null) return 'NULL'
  if (value.sha256) return `二进制（${value.length ?? 0} 字节，SHA256 ${value.sha256}）`
  return `${JSON.stringify(value.text)}${value.truncated ? `（已截断，原长度 ${value.length ?? '未知'}）` : ''}`
}

export function formatValidationSamples(table: DataValidationReport['tables'][number]): string[] {
  const lines: string[] = []
  for (const sample of table.samples || []) {
    const type = ({ missing: '目标缺失', extra: '目标多余', changed: '字段变化', duplicate_key: '重复主键' } as Record<string, string>)[sample.type] || sample.type
    if (sample.key) lines.push(`  主键：${Object.entries(sample.key).map(([column, value]) => `${column}=${formatDataValidationValue(value)}`).join('，')}`)
    for (const field of sample.fields || []) lines.push(`  ${field.column}：源 ${formatDataValidationValue(field.source)} / 目标 ${formatDataValidationValue(field.target)}`)
    lines.push(`  ${type}：主键指纹 ${sample.key_hash || '—'}；行指纹 ${sample.row_hash || '—'}${sample.columns?.length ? `；字段 ${sample.columns.join('、')}` : ''}`)
  }
  return lines
}

export function formatDataValidation(report?: DataValidationReport, enabled = false): string[] {
  const lines = ['', '=== 数据内容校验 ===', dataValidationLabel(report, enabled)]
  if (!report) {
    lines.push(enabled ? '任务启用了内容校验，但未记录完整结果。' : '本任务未记录数据内容校验结果，行数相同不代表内容一致。')
    return lines
  }
  for (const table of report.tables) {
    lines.push(`${table.source_table} → ${table.target_table}：${dataValidationStatus(table.status).label}；源 ${table.source_rows} / 目标 ${table.target_rows}，缺失 ${table.missing_rows}，多余 ${table.extra_rows}，字段变化 ${table.changed_rows}，重复主键 ${table.duplicate_keys}`)
    if (table.error) lines.push(`  原因：${table.error}`)
    for (const line of formatValidationSamples(table)) lines.push(line)
  }
  return lines
}

export function nativeSchemaNeedsAttention(report?: MigrationReport | null): boolean {
  return report?.native_schema?.preflight?.ready === false || !!report?.native_schema?.verification?.some(issue => issue.severity !== 'warning')
}

export interface MigrationTiming {
  created_at?: string | null
  finished_at?: string | null
  status?: string
}

function migrationDate(value?: string | null): Date | null {
  const text = value?.trim()
  if (!text || /^000[01]-01-01(?:T|\s|$)/.test(text)) return null
  const date = new Date(text)
  return Number.isFinite(date.getTime()) ? date : null
}

function formatMigrationDate(date: Date | null): string {
  if (!date) return '未记录'
  const pad = (value: number) => String(value).padStart(2, '0')
  return `${String(date.getFullYear()).padStart(4, '0')}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`
}

export function migrationTimingSummary(job?: MigrationTiming | null, unavailable = false): { startedAt: string; finishedAt: string; duration: string } {
  if (unavailable) return { startedAt: '时间信息暂不可用', finishedAt: '时间信息暂不可用', duration: '—' }
  const start = migrationDate(job?.created_at)
  const end = migrationDate(job?.finished_at)
  const running = job?.status === 'running' && !end
  let duration = running ? '进行中' : '—'
  if (start && end && end.getTime() >= start.getTime()) {
    const seconds = Math.floor((end.getTime() - start.getTime()) / 1000)
    const days = Math.floor(seconds / 86400)
    const hours = Math.floor(seconds % 86400 / 3600)
    const minutes = Math.floor(seconds % 3600 / 60)
    const parts: string[] = []
    if (days) parts.push(`${days} 天`)
    if (days || hours) parts.push(`${hours} 小时`)
    if (days || hours || minutes) parts.push(`${minutes} 分`)
    parts.push(`${seconds % 60} 秒`)
    duration = parts.join(' ')
  }
  return {
    startedAt: formatMigrationDate(start),
    finishedAt: running ? '尚未结束' : formatMigrationDate(end),
    duration,
  }
}

export function formatMigrationTiming(job?: MigrationTiming | null, unavailable = false): string[] {
  const timing = migrationTimingSummary(job, unavailable)
  return [`迁移开始时间：${timing.startedAt}`, `迁移结束时间：${timing.finishedAt}`, `总耗时：${timing.duration}`]
}
