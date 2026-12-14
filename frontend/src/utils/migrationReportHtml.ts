import type { MigrationReport } from '@/api/migration'
import type { ReportSnapshot } from './migrationReportExport'
import { autoRepairSourceType, autoRepairStatus, autoRepairType, groupAutoRepairs } from './autoRepairs'
import { indexMigrationDataIssues, reportDataIssueLines, rowCountEntries, summarizeRowCounts } from './migrationDataIssues'
import {
  dataValidationLabel, dataValidationNeedsAttention, dataValidationStatus, formatValidationSamples,
  migrationOverviewRows, migrationTimingSummary, mongoMigrationSummary, pgMySQLPreparationFailures,
  preflightCanStart, preflightStatusLabel, reportCategories, reportFailureFields, reportSpecialSections, xuguTrailingSpaceNotice,
} from './migrationReport'

const styles = `
*{box-sizing:border-box}
body{margin:0;color:#20322d;background:white;font:14px/1.65 system-ui,"PingFang SC","Microsoft YaHei",sans-serif;overflow-wrap:anywhere;font-variant-numeric:tabular-nums}
main{max-width:1160px;margin:auto;padding:36px 32px 56px}
header{border-top:4px solid #138053;padding-top:22px}
.headline,nav,.timing{display:flex;align-items:center;flex-wrap:wrap;gap:8px 24px}
.headline{justify-content:space-between}
h1,h2,h3,p,dl,dd,pre{margin:0}
h1{font-size:26px;line-height:1.35;letter-spacing:-.5px}
h1 span,a{color:#087447}
small,dt,.muted{color:#566b65;font-size:13px}
.timing{margin:18px 0;gap:8px 36px}
.timing div{display:flex;gap:10px;align-items:baseline}
.metrics{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:12px}
.metrics div{border:1px solid #dde7e3;border-radius:10px;padding:15px 18px;background:#fafcfb}
.metrics dd{margin-top:3px;font-size:22px;line-height:1.4;font-weight:650}
nav{margin:20px 0 12px;padding:11px 0;border-block:1px solid #e1e9e6;gap:6px 22px}
a{text-decoration:none;font-weight:550}
a:hover,a:focus-visible{text-decoration:underline}
section{margin-top:30px;scroll-margin-top:16px}
h2{font-size:18px;line-height:1.3;border-left:4px solid #159662;padding-left:10px;margin:0 0 14px}
h3{font-size:15px;margin-bottom:6px}
p+p,p+.table,.table+p{margin-top:10px}
.table{overflow:auto;border:1px solid #dfe7e4;border-radius:9px;margin-top:12px}
table{width:100%;border-spacing:0;min-width:600px;font-size:13px}
th,td{text-align:left;padding:10px 15px;vertical-align:top}
th{background:#f2f7f4;color:#426055;font-weight:600;white-space:nowrap}
td{border-top:1px solid #e5ebe8}
td:first-child{font-weight:550}
tbody tr:hover{background:#f8fbfa}
.badge{display:inline-block;padding:1px 8px;border-radius:5px;font-weight:550;font-size:12px;color:#52645e;background:#eef2f1}
.green{color:#087347}.orange{color:#a24c00}.red{color:#bf3030}
.badge.green{background:#e6f7ed}.badge.orange{background:#fff1da}.badge.red{background:#ffeded}
article,pre,.notice{border:1px solid #dfe7e4;border-radius:8px;padding:14px 16px;margin-top:10px}
article{border-left:3px solid #d65454}
article h3 .badge{margin-right:10px}
.notice{background:#fffbf0;color:#894300;border-color:#f2d596}
pre,code{font:13px/1.6 ui-monospace,SFMono-Regular,Consolas,"Liberation Mono",monospace;white-space:pre-wrap;overflow-wrap:anywhere;tab-size:4}
pre{background:#f7f9f8}
article pre{border:0;border-radius:5px;margin:4px 0 8px;padding:9px 12px}
footer{margin-top:32px;padding-top:14px;border-top:1px solid #dfe7e4}
@media screen and (max-width:700px){
  main{padding:16px}h1{font-size:22px}.timing{display:grid;gap:4px}
  .metrics{grid-template-columns:repeat(2,minmax(0,1fr));gap:8px}
  .metrics div,article,pre{padding:12px}.metrics dd{font-size:18px}
  th,td{padding:8px 10px}
}
@media print{
  @page{margin:14mm}
  main{max-width:none;padding:0}
  body,small,dt,.muted,table{font-size:9pt}
  nav,footer{display:none}
  header{padding-top:12px}.timing{margin:12px 0}
  .metrics{grid-template-columns:repeat(auto-fit,minmax(115px,1fr));gap:5px}
  .metrics div{padding:6px}.metrics dd{font-size:12pt}
  .table{overflow:visible;border:0}table{min-width:0;table-layout:fixed}
  th,td{padding:4px;white-space:normal}
  #overview th:last-child,#counts th:last-child{width:28%}
  h2{margin-bottom:8px;font-size:16px}h3{margin-bottom:4px;font-size:13px}small{font-size:8pt}
  h2,h3{break-after:avoid}tr,.metrics,article{break-inside:avoid}
  pre,code{font-size:8pt}pre{padding:7px;box-decoration-break:clone}
  article{padding:7px 10px;margin-top:6px}article pre{padding:4px 8px;margin:2px 0 4px}
  section{margin-top:14px}
}
`

const entities: Record<string, string> = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }
function escape(value: unknown): string {
  return String(value ?? '—').replace(/[&<>"']/g, char => entities[char])
}

function code(value: string) {
  return `<pre><code>${escape(value)}</code></pre>`
}

function badge(label: string, color?: string) {
  const tone = color === 'red' || color === 'orange' || color === 'green' ? color : ''
  return `<span class="badge ${tone}">${escape(label)}</span>`
}

function metric(label: string, value: string | number, tone: 'green' | 'red' | 'orange' | '' = '') {
  return `<div><dt>${escape(label)}</dt><dd class="${tone}">${escape(value)}</dd></div>`
}

function table<T>(headers: string[], rows: T[], cells: (row: T) => string) {
  if (!rows.length) return ''
  return `<div class="table"><table><thead><tr>${headers.map(title => `<th scope="col">${escape(title)}</th>`).join('')}</tr></thead>
<tbody>${rows.map(row => `<tr>${cells(row)}</tr>`).join('\n')}</tbody></table></div>`
}

interface Section { id: string; title: string; body: string }

export function renderMigrationReportHtml(snapshot: ReportSnapshot): string {
  const { jobID, job, timingUnavailable, exportedAt, mongo } = snapshot
  const { startedAt, finishedAt, duration } = migrationTimingSummary(job, timingUnavailable)
  const { metrics, sections } = mongo ? mongoLayout(snapshot) : relationalLayout(snapshot)
  return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'">
<title>DBGold 迁移报告 · ${escape(jobID)}</title>
<style>${styles}</style>
</head>
<body>
<main id="top">
<header>
<div class="headline"><h1><span>DBGold</span> 迁移报告</h1><small>导出时间　${escape(exportedAt)}</small></div>
<p class="muted">任务 ID　${escape(jobID)}</p>
<dl class="timing"><div><dt>迁移开始时间</dt><dd>${escape(startedAt)}</dd></div><div><dt>迁移结束时间</dt><dd>${escape(finishedAt)}</dd></div><div><dt>总耗时</dt><dd>${escape(duration)}</dd></div></dl>
<dl class="metrics">${metrics}</dl>
</header>
<nav aria-label="报告目录">${sections.map(({ id, title }) => `<a href="#${id}">${escape(title)}</a>`).join('')}</nav>
${sections.map(({ id, title, body }) => `<section id="${id}"><h2>${escape(title)}</h2>${body}</section>`).join('\n')}
<footer><a href="#top">返回顶部 ↑</a></footer>
</main>
</body>
</html>`
}

function failures(categories: ReturnType<typeof reportCategories>, report: MigrationReport) {
  const blocks: string[] = []
  for (const { item, name, stageLabel } of pgMySQLPreparationFailures(report, categories)) {
    blocks.push(`<article><h3>${badge(stageLabel, 'red')}${escape(name)}</h3>${code(item.error)}
      ${item.source_ddl ? '<small>源端定义</small>' + code(item.source_ddl) : ''}</article>`)
  }
  for (const row of categories) {
    // Compatibility routines and extensions have their own complete sections.
    if (row.isInformational || row.isCompatibility || !row.failed) continue
    for (const item of row.items) {
      const fields = reportFailureFields(row.key, item).map(({ label, value, kind }) =>
        `<div><small>${escape(label)}</small>${kind ? code(value) : escape(value)}</div>`).join('')
      blocks.push(`<article><h3>${badge(row.label, 'red')}${escape(item.nameLabel)}${escape(item.name)}</h3>${fields}</article>`)
    }
    if (row.failed > row.items.length) {
      blocks.push(`<p class="notice">${escape(row.label)}另有 ${row.failed - row.items.length} 项未保存错误明细，请查看任务执行日志。</p>`)
    }
  }
  return blocks.join('\n')
}

function validationBody(validation: MigrationReport['dataValidation'], enabled: boolean) {
  if (!validation) return enabled
    ? '<p class="notice">任务启用了内容校验，但未记录完整结果。</p>'
    : '<p>本任务未记录数据内容校验结果，行数相同不代表内容一致。</p>'
  const details: string[] = []
  const rows = table(['源表 → 目标表', '源行数', '目标行数', '缺失', '多余', '字段变化', '重复主键', '校验结果'], validation.tables, row => {
    const name = `${escape(row.source_table)} → ${escape(row.target_table)}`
    const status = dataValidationStatus(row.status)
    if (row.error || row.note || row.samples?.length) {
      const samples = formatValidationSamples(row)
      details.push(`<article><h3>${name}</h3>${row.error ? code(row.error) : ''}${row.note ? code(row.note) : ''}
        ${samples.length ? '<small>差异样本</small>' + code(samples.join('\n')) : ''}</article>`)
    }
    return `<td>${name}</td><td>${escape(row.source_rows)}</td><td>${escape(row.target_rows)}</td>
      <td>${escape(row.missing_rows)}</td><td>${escape(row.extra_rows)}</td><td>${escape(row.changed_rows)}</td>
      <td>${escape(row.duplicate_keys)}</td><td>${badge(status.label, status.color)}</td>`
  })
  return rows + details.join('\n') || badge(dataValidationLabel(validation), dataValidationStatus(validation.status).color)
}

function relationalLayout({ report, job, history, preflight, partitionTitle }: ReportSnapshot) {
  const categories = reportCategories(report)
  const failed = categories.reduce((sum, row) => sum + (row.isInformational ? 0 : row.failed), 0)
  const index = indexMigrationDataIssues(report)
  const summary = summarizeRowCounts(report, index)
  const validation = report.dataValidation
  const enabled = !!job?.validate_data
  const warnings = report.warnings ?? []
  const metrics = [
    metric('迁移表数', categories[0].totalLabel),
    metric('原始报告记录失败', failed, failed ? 'red' : 'green'),
    metric('行数不一致', summary.checked ? summary.mismatched : '—', summary.mismatched ? 'orange' : ''),
    metric('数据内容校验', dataValidationLabel(validation, enabled),
      dataValidationNeedsAttention(validation, enabled) ? (validation?.status === 'error' ? 'red' : 'orange') : validation ? 'green' : ''),
    metric('迁移告警', warnings.length, warnings.length ? 'orange' : ''),
  ].join('')

  const overview = table(['对象类型', '总数', '成功', '失败', '状态'], migrationOverviewRows(categories), row => {
    const status = row.isTrigger && !row.sourceInventoryOnly ? '未迁移' : row.statusLabel
    const total = row.isTrigger && row.total === -1 ? '获取失败' : row.totalLabel
    return `<td>${escape(row.label)}</td><td>${escape(total)}</td><td>${escape(row.successLabel)}</td>
      <td>${row.isTrigger ? '—' : escape(row.failedLabel)}</td><td>${badge(status, row.isTrigger ? 'gray' : row.statusColor)}</td>`
  })
  const sections: Section[] = [{ id: 'overview', title: '迁移概览', body: overview }]
  if (report.xugu_trim_trailing_spaces) sections[0].body += `<p class="notice">${escape(xuguTrailingSpaceNotice)}</p>`
  const errors = failures(categories, report)
  if (errors) sections.push({ id: 'failures', title: '失败项详情', body: errors })
  for (const [i, section] of reportSpecialSections(report).entries()) {
    sections.push({ id: `special-${i}`, title: section.title, body: code(section.lines.join('\n')) })
  }

  const entries = rowCountEntries(report, index)
  if (entries.length) {
    const counts = table(['表名', '源行数', '目标行数', '差异', '校验结果'], entries, entry => {
      const row = entry.comparable ? entry.row : undefined
      const delta = row ? row.dst - row.src : 0
      const detail = entry.detail && (!entry.mismatch || entry.color === 'red') ? code(entry.detail) : ''
      return `<td>${escape(entry.table)}</td><td>${escape(row?.src)}</td><td>${escape(row?.dst)}</td>
        <td>${row ? (delta > 0 ? '+' : '') + delta : '—'}</td><td>${badge(entry.label, entry.color)}${detail}</td>`
    })
    sections.push({ id: 'counts', title: '行数对比', body: `<p>${escape(summary.text)}</p>${counts}` })
  }
  const issues = reportDataIssueLines(report, index)
  if (issues.length) sections.push({ id: 'issues', title: '数据异常明细', body: code(issues.join('\n')) })
  sections.push({ id: 'validation', title: '数据内容校验', body: validationBody(validation, enabled) })
  if (warnings.length) {
    const body = table(['表名', '列名', '告警原因', '次数'], warnings, warning =>
      `<td>${escape(warning.table || '—')}</td><td>${escape(warning.column || '—')}</td>
      <td>${escape(warning.reason)}${warning.source_ddl ? '<div>源端 DDL</div>' + code(warning.source_ddl) : ''}</td>
      <td>${escape(warning.count)}</td>`)
    sections.push({ id: 'warnings', title: '迁移告警', body })
  }
  if (report.auto_repairs?.length) {
    const groups = groupAutoRepairs(report.auto_repairs)
    const changes = table(['源表 → 目标表', '源字段', '源列类型', '目标结果', '调整类型', '原因', '状态'], report.auto_repairs, item =>
      `<td>${escape(item.table)} → ${escape(item.target_table)}</td><td>${escape(item.source)}</td>
      <td>${escape(autoRepairSourceType(item))}</td><td>${escape(item.target)}</td>
      <td>${escape(autoRepairType(item.type))}</td><td>${escape(item.reason)}</td>
      <td>${badge(autoRepairStatus(item.status), item.status === 'reused' ? 'gray' : 'green')}</td>`)
    sections.push({ id: 'automatic', title: '自动修复', body: `<p>涉及 ${groups.length} 张表、${report.auto_repairs.length} 项字段调整</p>${changes}` })
  }
  if (preflight) {
    const color = !preflightCanStart(preflight) ? 'red' : preflight.ready ? 'green' : 'orange'
    sections.push({ id: 'preflight', title: '兼容预检与计划', body: badge(preflightStatusLabel(preflight), color) + code(JSON.stringify(preflight, null, 2)) })
  }
  if (report.partition_migration) {
    sections.push({ id: 'partitions', title: partitionTitle, body: code(JSON.stringify(report.partition_migration, null, 2)) })
  }
  if (report.native_schema) {
    sections.push({ id: 'native', title: '达梦全对象清单、预检与核对', body: code(JSON.stringify(report.native_schema, null, 2)) })
  }
  if (history.length) sections.push({ id: 'repairs', title: '对象修复与执行历史', body: code(history.join('\n')) })
  return { metrics, sections }
}

function mongoLayout({ report, job }: ReportSnapshot) {
  const plan = report.mongo_preflight
  const { tables, settings, preflight, summary, warnings, errors } = mongoMigrationSummary(plan, report, job)
  const blockedOrFailed = tables.filter(row => row.status === 'blocked' || row.status === 'failed').length
  const metrics = [
    metric('源表数', plan ? tables.length : '—'),
    metric('已完成', plan ? tables.filter(row => row.status === 'done').length : '—', plan ? 'green' : ''),
    metric('阻止或失败', plan ? blockedOrFailed : '—', blockedOrFailed ? 'red' : ''),
    metric('迁移告警', warnings.length, warnings.length ? 'orange' : ''),
  ].join('')
  const counts = table(['源表 → 集合', '_id 来源', '源行数', '追加前文档', '已提交', '新增文档', '数量核对', '状态'], tables, row => {
    const color = row.status === 'failed' || row.status === 'blocked' ? 'red' : row.status === 'done' ? 'green' : 'gray'
    return `<td>${escape(row.table)} → ${escape(row.collection || '—')}
      ${row.temporary_collection ? `<div>临时集合 ${escape(row.temporary_collection)}</div>` : ''}</td>
      <td>${escape(row.idSource)}</td><td>${escape(row.source)}</td><td>${escape(row.before)}</td>
      <td>${escape(row.written)}</td><td>${escape(row.increase)}</td>
      <td>${badge(row.verification, row.mismatch ? 'orange' : row.verification === '一致' ? 'green' : 'gray')}</td>
      <td>${badge(row.state, color)}${row.failed_batch ? `<div>失败批次 ${escape(row.failed_batch)}</div>` : ''}</td>`
  })
  const body = [
    `<p>${escape(settings.join(' · '))}</p>`,
    plan ? `<p>${badge(preflight, plan.ready ? 'green' : 'orange')} ${escape(summary)}</p>` : '<p class="notice">本次任务未记录集合明细，请查看任务日志。</p>',
    plan?.write_mode === 'overwrite' ? '<p>已提交数包含临时集合的写入。请以新增文档数和迁移状态核对正式集合。</p>' : '',
    counts,
  ].join('')
  const sections: Section[] = [{ id: 'collections', title: 'MongoDB 集合迁移与数量核对', body }]
  if (warnings.length) sections.push({ id: 'warnings', title: '迁移告警', body: code(warnings.join('\n')) })
  if (errors.length) sections.push({
    id: 'errors', title: '错误明细',
    body: errors.map(item => `<article><h3>${escape(item.table)}</h3>${code(item.message)}</article>`).join('\n'),
  })
  return { metrics, sections }
}
