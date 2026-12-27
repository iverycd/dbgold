import type { AssessmentConfig, AssessmentFinding, AssessmentReport, AssessmentStatus } from '@/api/assessment'

export const assessmentStates = [
  { key: 'blocked', name: '阻止', color: '#d54941', tag: 'red' },
  { key: 'warning', name: '告警', color: '#e58a15', tag: 'orange' },
  { key: 'passed', name: '通过', color: '#15977f', tag: 'green' },
  { key: 'unchecked', name: '未检查', color: '#97a7bd', tag: 'gray' },
] as const
export const assessmentImpacts = { task: '任务', table: '整表', object: '对象' }
export const coverageStates: Record<string, string> = {
  scope: '范围说明', checked: '已检查', skipped: '已跳过', failed: '检查失败', unsupported: '不支持',
  disabled: '未启用', not_applicable: '不适用', unchecked: '未检查',
}
const taskImpacts = {
  blocked: '任务受阻', no_match: '无匹配表', all_blocked: '全部表受阻',
  partial: '部分表受阻', unknown: '任务影响待确认', clear: '未发现任务级阻止项',
}
export function assessmentConclusion(report: AssessmentReport) {
  if (report.task_impact && taskImpacts[report.task_impact]) return taskImpacts[report.task_impact]
  const counts = report.counts
  if (counts.blocked) return '存在阻止项，请先调整范围或处理问题'
  if (counts.warning) return '存在告警，请复核迁移影响'
  if (!counts.passed) return '尚无已通过的检查项'
  return counts.unchecked ? '已检查项通过，仍有待核实项' : '全部检查项通过'
}
export const assessmentModes = { all: '全部表', include: '仅迁移指定表', exclude: '排除指定表' }
export const assessmentContents = { both: '表结构及数据', schema_only: '仅表结构', data_only: '仅数据' }
export const mongoModes = { protect: '保护已有集合', append: '追加文档', overwrite: '覆盖集合' }
export const assessmentKinds: Record<string, string> = {
  version: '数据库版本', task: '范围', settings: '设置', permission: '权限', target: '目标库',
  config: '配置', instance: '实例', driver: '驱动', metadata: '元数据', schema: 'Schema',
  table: '表', column: '字段', type: '类型', name: '名称', index: '索引', primary_key: '主键',
  foreign_key: '外键', check: '检查约束', check_constraint: '检查约束', sequence: '序列',
  constraint: '约束', unique: '唯一约束', unique_index: '唯一索引', comment: '注释',
  trigger: '触发器', function: '函数', procedure: '存储过程', view: '视图', partition: '分区',
  routine: '例程', package: '程序包', materialized_view: '物化视图', db_link: '数据库链接',
  data: '数据', existing: '目标对象状态', capacity: '容量', values: '特殊值', default: '默认值',
}

export function assessmentOptions(c: AssessmentConfig) {
  if (c.mongo_write_mode) return mongoModes[c.mongo_write_mode]
  return [
    assessmentContents[c.migrate_content], c.lower_case_names && '对象名转小写',
    c.overwrite_existing && '覆盖重建', c.char_in_length && '字符长度', c.use_nvarchar2 && 'NVARCHAR2',
    (c.char_length_multiplier ?? 1) > 1 && `${c.scale_fixed_char ? 'VARCHAR 和 CHAR' : 'VARCHAR'} 长度放大 ${c.char_length_multiplier} 倍`,
    c.distributed && '分布式', c.change_owner && '更改所有者', c.migrate_triggers && '触发器',
    c.migrate_routines && '例程', c.scan_special_values && '特殊值扫描',
  ].filter(Boolean).join(' · ')
}

export function groupFindings(items: AssessmentFinding[]) {
  const groups = new Map<string, Record<AssessmentStatus | 'total', number>>()
  for (const item of items) {
    let group = groups.get(item.group)
    if (!group) {
      group = { total: 0, blocked: 0, passed: 0, warning: 0, unchecked: 0 }
      groups.set(item.group, group)
    }
    group[item.status]++
    group.total++
  }
  return Array.from(groups)
}

export function filterFindings(items: AssessmentFinding[], status = '', kind = '', keyword = '') {
  const q = keyword.trim().toLowerCase()
  return items.filter(item =>
    (!status || item.status === status) && (!kind || item.kind === kind) &&
    (!q || [item.name, item.table, item.column, item.target, item.reason, item.suggestion, item.group]
      .some(value => value?.toLowerCase().includes(q))))
}
