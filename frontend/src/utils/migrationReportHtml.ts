import type { MigrationReport } from '@/api/migration'
import type { HtmlRepairHistory } from './migrationRepair'
import type { ReportSnapshot } from './migrationReportExport'
import { autoRepairSourceType, autoRepairStatus, autoRepairType, groupAutoRepairs } from './autoRepairs'
import { indexMigrationDataIssues, reportDataIssueDetails, rowCountEntries, summarizeRowCounts } from './migrationDataIssues'
import {
  dataValidationLabel, dataValidationNeedsAttention, dataValidationStatus, formatEstimatedTransfer, formatValidationSamples, formatWarningScope,
  migrationOverviewRows, migrationTimingSummary, mongoMigrationSummary, pgMySQLPreparationFailures,
  reportCategories, reportFailureFields, skippedRowSummary, summarizeMigrationWarnings, xuguTrailingSpaceNotice,
  type WarningSummary,
} from './migrationReport'
import { reportPlanDetails } from './migrationReportPlanDetails'

const styles = `
*{box-sizing:border-box}
:root{--green:#087753;--muted:#596d68;--line:#dfe7e4;--bg:#f5f8f7;--ink:#172e29}
body{margin:0;color:var(--ink);background:white;font:14px/1.5 system-ui,"PingFang SC","Microsoft YaHei",sans-serif;overflow-wrap:anywhere;font-variant-numeric:tabular-nums}
main{max-width:1112px;margin:auto;padding:26px 28px}
h1,p,dl,dd,pre{margin:0}
.headline,.metadata,.timing,.timing div,h1,.summary,.title{display:flex;align-items:center;gap:10px}
.headline,.metadata,.timing{justify-content:space-between;flex-wrap:wrap}
h1{font-size:22px;line-height:1.3;letter-spacing:-.4px}
h1 b{color:var(--green);padding-right:13px;margin-right:3px;border-right:1px solid var(--line)}
.logo{background:var(--green);border-radius:9px;padding:6px;width:34px;height:34px}
small,dt,.muted,.metadata{font-size:12px;color:var(--muted)}
.metadata{margin-top:14px;gap:6px 18px}
.metadata span{margin-left:7px;font-family:ui-monospace,monospace}
.timing{gap:6px 20px}
.timing div{gap:7px}
.timing dd{color:#334d47;font-weight:500}
.metrics{display:grid;grid-template-columns:repeat(auto-fit,minmax(138px,1fr));gap:10px;margin:18px 0}
.metrics a,.metrics div{display:block;border:1px solid var(--line);border-radius:10px;padding:11px 15px;background:#fcfdfd;color:inherit}
.metrics a:hover{border-color:#80b7a0;background:#f1faf5}
.metrics a small:after{content:"↘";float:right;color:var(--muted)}
.metrics strong{display:block;margin-top:4px;font-size:21px;font-weight:650;line-height:1.3}
.metrics .warning-total{font-size:16px;line-height:1.7}
.metrics .number{font-size:24px}
a{color:var(--green);text-decoration:none}
a:focus-visible,summary:focus-visible,.table:focus-visible{outline:2px solid var(--green);outline-offset:-2px;border-radius:6px}
.section{margin:9px 0;border:1px solid var(--line);border-radius:10px;scroll-margin-top:12px}
summary{cursor:pointer;list-style:none;border-radius:inherit}
summary::-webkit-details-marker{display:none}
summary:hover,.section:target>summary{background:#f1f8f5}
.summary{justify-content:space-between;padding:11px 16px;min-height:45px}
.title{min-width:0;font-size:15px;font-weight:620}
.title:before{content:"";width:6px;height:6px;flex:none;border:solid #70857d;border-width:0 2px 2px 0;transform:rotate(-45deg);margin:0 4px 0 1px}
details[open]>summary .title:before{transform:translateY(-2px) rotate(45deg);border-color:var(--green)}
.section[open]>summary .title{color:var(--green)}
.section[open]>summary{border-bottom:1px solid var(--line);border-radius:9px 9px 0 0}
.summary>.badge{max-width:58%;flex:none;text-align:right}
.content{padding:12px 16px}
.content:has(>.table:only-child){padding:0}
.content>.table:only-child{border:0;border-radius:0 0 9px 9px}
.content>*+*{margin-top:10px}
.object{border:1px solid var(--line);border-radius:7px}
.object .summary{min-height:36px;padding:8px 12px}
.object .title{font-size:13px;font-weight:550}
.detail{padding:4px 12px 12px;font-size:13px}
.detail small{display:inline-block;margin-top:5px}
.object+.object{margin-top:6px}
.table{overflow:auto;max-height:min(52vh,480px);border:1px solid var(--line);border-radius:7px}
table{width:100%;border-spacing:0;min-width:550px;font-size:13px}
th,td{text-align:left;padding:7px 14px;vertical-align:middle}
th{position:sticky;top:0;z-index:1;background:#f1f6f4;color:#47625a;font-weight:550;font-size:12px;white-space:nowrap}
td{border-top:1px solid #e9efec}
td:first-child{font-weight:530}
td small{display:block}
tbody tr:hover{background:#f7faf8}
:is(#overview,#counts,#validation,#collections) :is(th,td):not(:first-child),#warnings :is(td,th):last-child{text-align:right}
#overview table{min-width:390px}
#overview td{padding-block:5px}
#overview .table{max-height:max(420px,52vh)}
.badge{display:inline-block;padding:2px 8px;border-radius:6px;font-weight:550;font-size:12px;color:#50655e;background:#f1f4f3}
.green{color:#08764e}.orange{color:#a24c00}.red{color:#b93035}.blue{color:#255f9a}
.badge.green{background:#e6f7ed}.badge.orange{background:#fff2de}.badge.red{background:#ffeded}.badge.blue{background:#ecf5ff}
#warnings td:nth-child(3){white-space:pre-wrap}
.notice{background:#fff8ea;color:#894300;border-radius:6px;padding:8px 12px}
pre,code{font:12.5px/1.6 ui-monospace,SFMono-Regular,Consolas,monospace;white-space:pre-wrap;overflow-wrap:anywhere;tab-size:4}
pre{background:var(--bg);padding:9px 12px;border-radius:6px;max-height:360px;overflow:auto;text-align:left}
footer{display:flex;justify-content:space-between;gap:10px;margin-top:16px;color:var(--muted);font-size:12px}
footer a{flex:none}
@media screen{
  .content:has(>.object:nth-of-type(12)):not(:has(>.table)){max-height:65vh;overflow:auto}
  #validation table,#collections table{min-width:780px}
  #validation td:first-child,#collections td:first-child{min-width:180px}
  #validation td:not(:first-child):not(:last-child){white-space:nowrap}
}
@media screen and (max-width:760px){
  main{padding:16px 12px}h1{font-size:18px;gap:6px}h1 b{padding-right:8px}
  .headline,.metadata,.timing{gap:6px 12px}.logo{width:28px;height:28px}
  .metrics{grid-template-columns:repeat(2,minmax(0,1fr));gap:6px;margin:12px 0}
  .metrics a,.metrics div{padding:9px 11px}.metrics :last-child:nth-child(odd):is(div,a){grid-column:1/-1}
  .metrics strong,.metrics .number{font-size:18px}.title{font-size:14px}
  .summary,.content,.object .summary{padding:9px 10px}
  .summary>.badge{max-width:49%}th,td{padding:7px 9px}
  #overview table{min-width:0}#overview td,#overview th{padding:5px;font-size:12px}
  #overview .badge{padding:2px 4px}
}
@media print{
  @page{margin:13mm}
  main{max-width:none;padding:0}
  body,small,dt,.metadata,table,th,.badge{font-size:9pt}
  .metrics{gap:5px;margin:10px 0;grid-template-columns:repeat(auto-fit,minmax(110px,1fr))}
  .metrics a,.metrics div{padding:6px}.metrics strong,.metrics .number{font-size:12pt}.metrics .warning-total{font-size:10pt}
  footer,.metrics a small:after,details:not([open])> :not(summary){display:none}
  .section,.object{border-radius:3px;margin-block:5px}
  .summary,.object .summary{padding:5px 8px;min-height:0}.title{font-size:11pt}
  .content,.detail{padding:6px}
  .table,#overview .table,pre{max-height:none;overflow:visible;border:0}
  table,#overview table{min-width:0;table-layout:fixed}
  th,td{position:static;padding:4px;white-space:normal}
  #overview th:last-child,#counts th:last-child{width:28%}
  #counts th:first-child,#validation th:first-child{width:32%}
  #validation th:last-child{width:14%}
  #warnings th:nth-child(3){width:45%}
  details[open]>summary{break-after:avoid}tr,.metrics,summary{break-inside:avoid}
  pre,code{font-size:8pt}pre{padding:7px;box-decoration-break:clone}
}
`

const entities: Record<string, string> = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }
function escape(value: unknown): string {
  return String(value ?? '—').replace(/[&<>"']/g, char => entities[char])
}

function code(value: string) {
  return `<pre><code>${escape(value)}</code></pre>`
}

const numberFormat = new Intl.NumberFormat('zh-CN')
function number(value: number | string | undefined) {
  if (typeof value === 'number') return numberFormat.format(value)
  return value && /^\d+$/.test(value) ? numberFormat.format(Number(value)) : escape(value)
}

function badge(label: string, color?: string) {
  const tone = color === 'red' || color === 'orange' || color === 'green' || color === 'blue' ? color : ''
  return `<span class="badge ${tone}">${escape(label)}</span>`
}

type Tone = 'green' | 'red' | 'orange' | 'blue' | ''
interface Metric { label: string; value: string | number; tone?: Tone; target?: string }
interface Section { id: string; title: string; summary: string; tone?: Tone; body: string }

function metric({ label, value, tone, target }: Metric, sections: Section[]) {
  const link = target && sections.some(section => section.id === target)
  const numeric = typeof value === 'number' || /^\d+$/.test(value)
  return `${link ? `<a href="#${target}">` : '<div>'}<small>${escape(label)}</small>
    <strong class="${tone ?? ''}${numeric ? ' number' : target === 'warnings' ? ' warning-total' : ''}">${number(value)}</strong>${link ? '</a>' : '</div>'}`
}

function table<T>(headers: string[], rows: T[], cells: (row: T) => string) {
  if (!rows.length) return ''
  return `<div class="table" tabindex="0"><table><thead><tr>${headers.map(title => `<th scope="col">${escape(title)}</th>`).join('')}</tr></thead>
<tbody>${rows.map(row => `<tr>${cells(row)}</tr>`).join('\n')}</tbody></table></div>`
}

function summary(title: string, status: string, tone?: Tone) {
  return `<summary><span class="summary"><span class="title">${escape(title)}</span>${status ? badge(status, tone) : ''}</span></summary>`
}

function objectDetails(name: string, status: string, body: string, tone?: Tone) {
  return `<details class="object">${summary(name, status, tone)}<div class="detail">${body}</div></details>`
}

function chapter({ id, title, summary: status, tone, body }: Section) {
  return `<details class="section" id="${escape(id)}"${id === 'overview' ? ' open' : ''}>${summary(title, status, tone)}<div class="content">${body}</div></details>`
}

export function renderMigrationReportHtml(snapshot: ReportSnapshot, repairs?: HtmlRepairHistory): string {
  const { jobID, job, timingUnavailable, exportedAt, mongo } = snapshot
  const { startedAt, finishedAt, duration } = migrationTimingSummary(job, timingUnavailable)
  const { metrics, sections } = mongo ? mongoLayout(snapshot) : relationalLayout(snapshot, repairs)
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
<div class="headline"><h1><svg class="logo" aria-hidden="true" viewBox="0 0 24 24" fill="none" stroke="white" stroke-width="1.7"><ellipse cx="12" cy="5" rx="8" ry="3"/><path d="M4 5v14a8 3 0 0 0 16 0V5M4 12a8 3 0 0 0 16 0"/></svg><b>DBGold</b>迁移报告</h1><small>导出时间　${escape(exportedAt)}</small></div>
<div class="metadata"><div>任务 ID<span>${escape(jobID)}</span></div>
<dl class="timing">
<div><dt>开始时间</dt><dd>${escape(startedAt)}</dd></div>
<div><dt>结束时间</dt><dd>${escape(finishedAt)}</dd></div>
<div><dt>总耗时</dt><dd>${escape(duration)}</dd></div>
${job?.status === 'running' ? '' : `<div><dt>预估传输量</dt><dd>${escape(formatEstimatedTransfer(job))}</dd></div>`}
</dl></div>
<nav class="metrics" aria-label="核心指标与章节导航">${metrics.map(item => metric(item, sections)).join('')}</nav>
</header>
${sections.map(chapter).join('\n')}
<footer><span>${mongo ? '仅核对文档数量' : '完整对象定义和列映射可在 TXT 报告中查看'}</span><a href="#top">返回顶部 ↑</a></footer>
</main>
</body>
</html>`
}

type Categories = ReturnType<typeof reportCategories>

function failureSection(categories: Categories, report: MigrationReport): Section | undefined {
  const blocks: string[] = []
  const preparation = pgMySQLPreparationFailures(report, categories)
  for (const { item, name, stageLabel } of preparation) {
    const source = item.source_ddl ? '<small>源端定义</small>' + code(item.source_ddl) : ''
    blocks.push(objectDetails(name, stageLabel, code(item.error) + source, 'red'))
  }
  let count = 0
  for (const row of categories) {
    // Compatibility failures have separate details for routines and extensions.
    if (row.isInformational || row.isCompatibility || !row.failed) continue
    count += row.failed
    for (const item of row.items) {
      const fields = reportFailureFields(row.key, item).map(({ label, value, kind }) =>
        `<div><small>${escape(label)}</small>${kind ? code(value) : escape(value)}</div>`).join('')
      blocks.push(objectDetails(item.name || item.target_name || '对象名未记录', `${row.label} · ${item.stageLabel}`, fields, 'red'))
    }
    if (row.failed > row.items.length) {
      blocks.push(`<p class="notice">${escape(row.label)}另有 ${row.failed - row.items.length} 项未保存错误明细，请查看任务执行日志。</p>`)
    }
  }
  if (!blocks.length) return
  const status = [count && `${number(count)} 项失败`, preparation.length && `${number(preparation.length)} 项准备问题`].filter(Boolean)
  return { id: 'failures', title: '失败对象', summary: status.join(' · '), tone: 'red', body: blocks.join('\n') }
}

function validationSection(validation: MigrationReport['dataValidation'], enabled: boolean): Section {
  const label = dataValidationLabel(validation, enabled)
  const tone = dataValidationNeedsAttention(validation, enabled) ? (validation?.status === 'error' ? 'red' : 'orange') : validation ? 'green' : ''
  let body = enabled ? '<p class="notice">任务启用了内容校验，但未记录完整结果。</p>'
    : '<p>本任务未记录数据内容校验结果，行数相同不代表内容一致。</p>'
  if (validation) {
    const details: string[] = []
    const rows = table(['源表 → 目标表', '源行数', '目标行数', '缺失', '多余', '字段变化', '重复主键', '校验结果'], validation.tables, row => {
      const name = `${row.source_table} → ${row.target_table}`
      const status = dataValidationStatus(row.status)
      const samples = formatValidationSamples(row)
      const info = (row.error ? code(row.error) : '') + (row.note ? code(row.note) : '')
        + (samples.length ? '<small>差异样本</small>' + code(samples.join('\n')) : '')
      if (info) details.push(objectDetails(name, status.label, info, row.status === 'error' ? 'red' : row.status === 'passed' ? 'green' : 'orange'))
      return `<td>${escape(name)}</td><td>${number(row.source_rows)}</td><td>${number(row.target_rows)}</td>
        <td>${number(row.missing_rows)}</td><td>${number(row.extra_rows)}</td><td>${number(row.changed_rows)}</td>
        <td>${number(row.duplicate_keys)}</td><td>${badge(status.label, status.color)}</td>`
    })
    body = rows ? rows + details.join('\n') : '<p>未记录逐表校验明细。</p>'
  }
  return { id: 'validation', title: '数据内容校验', summary: label, tone, body }
}

function addRepairs(sections: Section[], repairs?: HtmlRepairHistory) {
  if (!repairs) return
  const { total, records, attention, attempts } = repairs
  if (records.length) {
    const details = records.map(row => objectDetails(`${row.kind} · ${row.name}`, row.status,
      code(row.lines.join('\n')), row.attention ? 'orange' : '')).join('\n')
    sections.push({
      id: 'repairs', title: '对象修复', summary: attention ? `${number(attention)} 项待处理` : `${number(records.length)} 项记录`,
      tone: attention ? 'orange' : '',
      body: `<p class="muted">共 ${number(total)} 个对象，列出 ${number(records.length)} 个有异常、草稿变更或修复记录的对象。</p>${details}`,
    })
  }
  if (attempts.length) sections.push({
    id: 'history', title: '修复执行历史', summary: `${number(attempts.length)} 次`,
    body: attempts.map(item => objectDetails(item.name, item.status, code(item.lines.join('\n')))).join('\n'),
  })
}

const warningTones = { high: 'red', review: 'orange', info: 'blue' } as const

function warningMetrics({ levels }: WarningSummary): Metric[] {
  return levels.map(level => ({
    label: level.label, target: 'warnings',
    value: `${level.groupCount} 组 / ${level.detailCount} 条`,
    tone: level.detailCount ? warningTones[level.level] : '',
  }))
}

function addWarnings(sections: Section[], { groups, detailCount, tableCount, mongo }: WarningSummary) {
  if (!detailCount) return
  const details = groups.map(group => {
    const rows = table([mongo ? '源表 → 集合' : '表或 Schema', '列或对象', '原因', '数量'], group.items, item => {
      const collection = item.collection ? ` → ${escape(item.collection)}` : ''
      const ddl = item.source_ddl?.trim() ? objectDetails('源端 DDL', '', code(item.source_ddl)) : ''
      return `<td>${escape(item.table || '—')}${collection}</td><td>${escape(item.column || '—')}</td>
        <td>${escape(item.reason)}${ddl}</td><td>${number(item.count)}</td>`
    })
    const status = `${group.label} · ${group.items.length} 条明细${formatWarningScope(group.tableCount, mongo)}`
    return objectDetails(`${group.title} · ${group.impact}`, status, rows, warningTones[group.level])
  })
  sections.push({
    id: 'warnings', title: '迁移告警与提示', tone: warningTones[groups[0].level],
    summary: `${groups.length} 组 · ${detailCount} 条明细${formatWarningScope(tableCount, mongo)}`,
    body: details.join('\n'),
  })
}

function relationalLayout({ report, job, partitionTitle }: ReportSnapshot, repairs?: HtmlRepairHistory) {
  const categories = reportCategories(report)
  const failed = categories.reduce((sum, row) => sum + (row.isInformational ? 0 : row.failed), 0)
  const index = indexMigrationDataIssues(report)
  const counts = summarizeRowCounts(report, index)
  const validation = validationSection(report.dataValidation, !!job?.validate_data)
  const warnings = summarizeMigrationWarnings(report, job)
  const metrics: Metric[] = [
    { label: '迁移表数', value: categories[0].totalLabel, target: 'overview' },
    { label: '原始报告记录失败', value: failed, tone: failed ? 'red' : 'green', target: 'failures' },
    { label: '行数不一致', value: counts.checked ? counts.mismatched : '—', tone: counts.mismatched ? 'orange' : '', target: 'counts' },
    { label: '数据内容校验', value: validation.summary, tone: validation.tone, target: 'validation' },
    ...warningMetrics(warnings),
  ]
  const overview = table(['对象类型', '总数', '成功', '失败', '状态'], migrationOverviewRows(categories), row => {
    const status = row.isTrigger && !row.sourceInventoryOnly ? '未迁移' : row.statusLabel
    const total = row.isTrigger && row.total === -1 ? '获取失败' : row.totalLabel
    const extra = row.isCompatibility ? `<small>新建 ${number(row.created)}，复用 ${number(row.reused)}</small>` : ''
    return `<td>${escape(row.label)}${extra}</td><td>${number(total)}</td><td>${number(row.successLabel)}</td>
      <td>${row.isTrigger ? '—' : number(row.failedLabel)}</td><td>${badge(status, row.isTrigger ? 'gray' : row.statusColor)}</td>`
  })
  const sections: Section[] = [{
    id: 'overview', title: '迁移概览', summary: `${categories.length} 类对象`, body: overview,
  }]
  if (report.xugu_trim_trailing_spaces) sections[0].body += `<p class="notice">${escape(xuguTrailingSpaceNotice)}</p>`
  const skipped = skippedRowSummary(report, job)
  if (skipped) sections[0].body += `<p class="notice">${escape(skipped)}</p>`
  const failures = failureSection(categories, report)
  if (failures) sections.push(failures)
  const entries = rowCountEntries(report, index)
  if (entries.length) {
    const rows = table(['表名', '源行数', '目标行数', '差异', '校验结果'], entries, entry => {
      const row = entry.comparable ? entry.row : undefined
      const delta = row ? row.dst - row.src : 0
      return `<td>${escape(entry.table)}</td><td>${number(row?.src)}</td><td>${number(row?.dst)}</td><td>${row ? (delta > 0 ? '+' : '') + number(delta) : '—'}</td><td>${badge(entry.label, entry.color)}</td>`
    })
    const attention = entries.filter(entry => entry.color !== 'green').length
    sections.push({
      id: 'counts', title: '行数对比', tone: attention ? 'orange' : 'green',
      summary: `${number(entries.length)} 张表 · ${attention ? number(attention) + ' 张需核对' : '全部一致'}`,
      body: `<p>${escape(counts.text)}</p>${rows}`,
    })
  }
  const issues = reportDataIssueDetails(report, index)
  if (issues.length) sections.push({
    id: 'issues', title: '数据异常明细', summary: `${number(issues.length)} 项`, tone: 'orange',
    body: issues.map(item => objectDetails(item.table, item.label, code(item.line), 'orange')).join('\n'),
  })
  sections.push(validation)
  addWarnings(sections, warnings)
  if (report.auto_repairs?.length) {
    const groups = groupAutoRepairs(report.auto_repairs)
    const changes = table(['源表 → 目标表', '源字段', '源列类型', '目标结果', '调整类型', '原因', '状态'], report.auto_repairs, item =>
      `<td>${escape(item.table)} → ${escape(item.target_table)}</td><td>${escape(item.source)}</td>
      <td>${escape(autoRepairSourceType(item))}</td><td>${escape(item.target)}</td>
      <td>${escape(autoRepairType(item.type))}</td><td>${escape(item.reason)}</td>
      <td>${badge(autoRepairStatus(item.status), item.status === 'reused' ? 'gray' : 'green')}</td>`)
    sections.push({ id: 'automatic', title: '自动修复', summary: `${number(groups.length)} 张表 · ${number(report.auto_repairs.length)} 项调整`, body: changes })
  }
  for (const { items, ...section } of reportPlanDetails(report, partitionTitle)) {
    sections.push({ ...section, body: items.map(item => objectDetails(item.name, item.status ?? '', code(item.lines.join('\n')))).join('\n') })
  }
  addRepairs(sections, repairs)
  return { metrics, sections }
}

function mongoLayout({ report, job }: ReportSnapshot) {
  const plan = report.mongo_preflight
  const { tables, settings, preflight, summary, errors, warningSummary: warnings } = mongoMigrationSummary(plan, report, job)
  const blockedOrFailed = tables.filter(row => row.status === 'blocked' || row.status === 'failed').length
  const metrics: Metric[] = [
    { label: '源表数', value: plan ? tables.length : '—', target: 'collections' },
    { label: '已完成', value: plan ? tables.filter(row => row.status === 'done').length : '—', tone: plan ? 'green' : '' },
    { label: '阻止或失败', value: plan ? blockedOrFailed : '—', tone: blockedOrFailed ? 'red' : '', target: 'errors' },
    ...warningMetrics(warnings),
  ]
  const body = [
    `<p>${escape(settings.join(' · '))}</p>`,
    plan ? `<p>${escape(summary)}</p>` : '<p class="notice">本次任务未记录集合明细，请查看任务日志。</p>',
    plan?.write_mode === 'overwrite' ? '<p>已提交数包含临时集合的写入。请以新增文档数和迁移状态核对正式集合。</p>' : '',
  ].join('')
  const sections: Section[] = [{
    id: 'overview', title: 'MongoDB 集合迁移与数量核对', summary: plan ? preflight : '未记录',
    tone: plan?.ready ? 'green' : 'orange', body,
  }]
  if (tables.length) {
    const counts = table(['源表 → 集合', '_id 来源', '源行数', '追加前文档', '已提交', '新增文档', '数量核对', '状态'], tables, row => {
      const color = row.status === 'failed' || row.status === 'blocked' ? 'red' : row.status === 'done' ? 'green' : 'gray'
      return `<td>${escape(row.table)} → ${escape(row.collection || '—')}
        ${row.temporary_collection ? `<div>临时集合 ${escape(row.temporary_collection)}</div>` : ''}</td>
        <td>${escape(row.idSource)}</td><td>${number(row.source)}</td><td>${number(row.before)}</td>
        <td>${number(row.written)}</td><td>${number(row.increase)}</td>
        <td>${badge(row.verification, row.mismatch ? 'orange' : row.verification === '一致' ? 'green' : 'gray')}</td>
        <td>${badge(row.state, color)}${row.failed_batch ? `<div>失败批次 ${number(row.failed_batch)}</div>` : ''}</td>`
    })
    sections.push({ id: 'collections', title: '集合明细', summary: `${number(tables.length)} 张源表`, body: counts })
  }
  addWarnings(sections, warnings)
  if (errors.length) sections.push({
    id: 'errors', title: '错误明细', summary: `${number(errors.length)} 项`, tone: 'red',
    body: errors.map(item => objectDetails(item.table, '错误', code(item.message), 'red')).join('\n'),
  })
  return { metrics, sections }
}
