<template>
  <div class="detail-page">
    <a-spin v-if="loading && !job" class="page-loading" />

    <a-result v-else-if="loadError && !job" status="error" title="无法加载单次迁移任务" :subtitle="loadError">
      <template #extra>
        <a-space>
          <a-button @click="backToHistory">返回任务中心</a-button>
          <a-button type="primary" @click="load">重试</a-button>
        </a-space>
      </template>
    </a-result>

    <template v-else-if="job">
      <header class="task-header">
        <div class="task-heading">
          <a-button type="text" class="back-button" @click="backToHistory">
            <template #icon><icon-left /></template>
            返回单次迁移
          </a-button>
          <div class="title-line">
            <h1>单次迁移报告</h1>
            <a-tag v-if="hasWarning" color="orange">{{ migrationWarningLabel }}</a-tag>
            <a-tag v-else :color="statusColor(job.status)">{{ statusText(job.status) }}</a-tag>
            <span v-if="refreshing" class="refreshing"><icon-loading /> 正在刷新</span>
          </div>
          <div class="job-identity">
            <code>{{ job.job_id }}</code>
            <a-button type="text" size="mini" aria-label="复制 Job ID" @click="copy(job.job_id, 'Job ID')"><icon-copy /></a-button>
          </div>
          <p class="task-summary">{{ summaryText }}</p>
        </div>
        <div class="task-actions">
          <a-button @click="router.push({ path: '/dashboard', query: { job_id: job.job_id } })">
            <template #icon><icon-bar-chart /></template>监控趋势
          </a-button>
          <a-button v-if="job?.dst_db_type !== 'gbase8a' && job.status !== 'running' && !job.migrate_objects" @click="router.push({ path: '/data-compare', query: { migration: job.job_id } })">
            <template #icon><icon-swap /></template>数据比对
          </a-button>
          <MigrationReportExportButton :disabled="!report" :loading="exporting" @export="exportReport" />
          <a-button :loading="refreshing" @click="load"><template #icon><icon-refresh /></template>刷新</a-button>
        </div>
      </header>

      <MigrationTimingSummary :job="job" />

      <MigrationConnectionRoute
        :src-db-type="job.src_db_type"
        :dst-db-type="job.dst_db_type"
        :src-conn="job.src_conn"
        :dst-conn="job.dst_conn"
        :src-database="isMongo ? job.source_database || job.src_conn?.database : job.src_conn?.database"
        :src-schema="job.src_db_type === 'mysql' ? undefined : job.source_schema"
        :dst-database="report?.mongo_preflight?.database || ((job.dst_db_type === 'gbase8a' || job.dst_db_type === 'mysql') && job.dst_schema) || job.dst_conn?.database"
        :dst-schema="isMongo || job.dst_db_type === 'gbase8a' || job.dst_db_type === 'mysql' ? undefined : job.dst_schema"
        :mode-label="migrationModeText"
      />

      <template v-if="isMongo">
        <a-alert v-if="reportError" type="warning">{{ reportError }}</a-alert>
        <MongoMigrationPanel v-if="report" :result="report.mongo_preflight" :report="report" :job="job" />
        <p v-else-if="job.status !== 'running'">预估传输量 <strong>{{ formatEstimatedTransfer(job) }}</strong></p>
      </template>
      <template v-else>
      <section class="metrics-grid" :class="{ 'with-transfer': job.status !== 'running' }" aria-label="报告指标">
        <div class="metric-item metric-highlight">
          <span class="metric-label">报告状态</span>
          <strong>{{ reportHealthText }}</strong>
          <span class="metric-note">{{ report ? '报告已生成' : '等待迁移结果' }}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">表结构</span>
          <strong>{{ report?.tables.success || 0 }} / {{ report?.tables.total || 0 }}</strong>
          <span class="metric-note">成功 / 总数</span>
        </div>
        <div v-if="job.status !== 'running'" class="metric-item">
          <span class="metric-label">预估传输量</span>
          <strong>{{ formatEstimatedTransfer(job) }}</strong>
          <span class="metric-note">按已确认提交的业务数据估算</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">报告项</span>
          <strong>{{ objectSuccessCount }} / {{ objectTotalCount }}</strong>
          <span v-if="report?.data?.incomplete" class="metric-note">{{ report.data.incomplete }} 张表数据不完整</span>
          <a-button v-if="recordedFailedItems.length" type="text" size="mini" @click="activeTab = 'failures'">原始报告记录失败 {{ failedObjectCount }} 项</a-button>
          <span v-else class="metric-note">原始报告记录失败 {{ failedObjectCount }} 项</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">行数对比</span>
          <strong>{{ rowSummary.checked - rowSummary.mismatched }} / {{ rowSummary.checked }}</strong>
          <span class="metric-note">行数一致 / 已核对</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">数据内容校验</span>
          <strong>{{ contentValidationLabel }}</strong>
          <span class="metric-note">{{ report?.dataValidation ? '全量内容比对结果' : job.validate_data ? '等待完整校验结果' : '未检查字段内容' }}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">并行配置</span>
          <strong>{{ job.max_parallel || 0 }} / {{ job.intra_table_parallel || 0 }}</strong>
          <span class="metric-note">任务 / 表内并行 · {{ job.oracle_read_strategy === 'stream' ? '每次提交' : job.mysql_read_strategy === 'stream' ? '每批' : '每页' }} {{ job.page_size || 0 }}</span>
        </div>
        <div v-if="warningSummary.detailCount" class="warning-stats" aria-label="迁移告警与提示">
          <div v-for="stat in warningSummary.levels" :key="stat.level" class="metric-item">
            <span class="metric-label">{{ stat.label }}</span>
            <strong :class="stat.groupCount > 0 && 'warning-' + stat.level">{{ stat.groupCount }} 组</strong>
            <span class="metric-note">{{ stat.detailCount }} 条</span>
          </div>
        </div>
      </section>

      <section v-if="risks.length" class="risk-section">
        <div class="section-heading">
          <div><span class="eyebrow">需要处理</span><h2>报告风险与下一步</h2></div>
          <a-tag :color="hasWarning ? 'orange' : 'red'">{{ risks.length }} 项</a-tag>
        </div>
        <div class="risk-list">
          <article v-for="risk in risks" :key="risk.key" class="risk-item" :class="`risk-${risk.level}`">
            <div class="risk-icon"><icon-exclamation-circle-fill /></div>
            <div class="risk-content">
              <strong>{{ risk.title }}</strong>
              <p>{{ risk.description }}</p>
            </div>
            <a-button v-if="risk.tab" size="small" @click="risk.tab === 'rowcounts' ? showRowDifference() : activeTab = risk.tab">{{ risk.action }}</a-button>
          </article>
        </div>
      </section>

      <a-alert v-if="report?.xugu_trim_trailing_spaces" type="warning">{{ xuguTrailingSpaceNotice }}</a-alert>
      <MigrationRepairPanel v-if="job?.dst_db_type !== 'gbase8a'" id="object-repair" ref="repairPanel" :jobID="jobID" :report="report" @show-row-difference="showRowDifference" />

      <section class="detail-tabs-surface">
        <DamengNativePreflightPanel v-if="report?.native_schema" :result="report.native_schema.preflight" :inventory="report.native_schema.inventory" :verification="report.native_schema.verification" readonly />
        <PartitionPreflightPanel v-if="report?.partition_migration" :result="report.partition_migration" :jobID="jobID" readonly />
        <a-collapse v-if="reportPreflightPanel" style="margin: 16px 0">
          <a-collapse-item key="pg-preflight" :header="`迁移前预检记录（${preflightStatusLabel(reportPreflightPanel)}）`">
            <PGPreflightPanel :result="reportPreflightPanel" :excluded="reportPreflightPanel.excluded" readonly />
          </a-collapse-item>
        </a-collapse>
        <div v-if="report?.auto_repairs?.length" class="auto-repair-summary" aria-label="自动修复汇总">
          <span>自动修复涉及 <strong>{{ autoRepairTableCount }}</strong> 张表、<strong>{{ report.auto_repairs.length }}</strong> 项字段调整</span>
          <a-button type="text" size="small" @click="activeTab = 'auto-repairs'">查看明细</a-button>
        </div>
        <a-alert v-if="reportError" type="warning" class="report-alert">
          {{ reportError }}
        </a-alert>

        <a-tabs v-model:active-key="activeTab" lazy-load>
          <a-tab-pane key="overview" title="迁移概览">
            <div v-if="report" class="tab-content">
              <div class="tab-toolbar">
                <div><h2>分类迁移结果</h2><p>按对象类型核对迁移数量和失败情况。</p></div>
              </div>
              <a-alert v-if="rowIssueCount" type="warning" class="report-alert">
                {{ rowSummary.text }}
                <a-button type="text" size="mini" @click="showRowDifference()">{{ rowSummary.mismatched ? '查看行数差异' : '查看行数校验' }}</a-button>
              </a-alert>
              <a-collapse v-if="preparationFailures.length" class="overview-preparation">
                <a-collapse-item key="preparation-errors" :header="`迁移准备报错（${preparationFailures.length}）`">
                  <a-list :data="preparationFailures" :bordered="false" :pagination-props="preparationFailures.length > 5 ? { pageSize: 5 } : undefined" size="small">
                    <template #item="{ item }">
                      <a-list-item :key="item.key">
                        <strong class="overview-failure-name">{{ item.name }}</strong>
                        <MigrationOriginalError :error="item.item.error" :driver-error="item.item.driver_error" @copy="copy($event, '报错')" />
                      </a-list-item>
                    </template>
                  </a-list>
                </a-collapse-item>
              </a-collapse>
              <a-table :data="overviewRows" row-key="key" :pagination="{ pageSize: 10 }" size="small" :scroll="{ x: 760 }"
                :row-class="record => overviewRowHasDetails(record) ? '' : 'category-no-details'"
                :expandable="{ icon: (_, record) => overviewRowHasDetails(record) ? undefined : null }">
                <template #columns>
                  <a-table-column title="对象类型" data-index="label" :width="150" />
                  <a-table-column title="总数" data-index="totalLabel" :width="100" />
                  <a-table-column title="成功" :width="100"><template #cell="{ record }">{{ record.successLabel }}</template></a-table-column>
                  <a-table-column title="失败" :width="100"><template #cell="{ record }"><span :class="{ 'danger-text': record.failed > 0 }">{{ record.isTrigger ? '—' : record.failedLabel }}</span></template></a-table-column>
                  <a-table-column title="成功率" :width="180">
                    <template #cell="{ record }">
                      <span v-if="record.isInformational || record.total <= 0">—</span>
                      <a-progress v-else size="small" :percent="record.success / record.total" :show-text="false" :status="record.failed || record.incomplete ? 'warning' : 'success'" />
                    </template>
                  </a-table-column>
                  <a-table-column title="状态">
                    <template #cell="{ record }">
                      <a-tag v-if="record.isTrigger" color="gray">{{ record.sourceInventoryOnly ? record.statusLabel : record.total === -1 ? '获取失败 · 未迁移' : `${record.total} 个 · 未迁移` }}</a-tag>
                      <a-tag v-else :color="record.statusColor">{{ record.statusLabel }}</a-tag>
                      <span v-if="record.isCompatibility"> 新建 {{ record.created }}，复用 {{ record.reused }}</span>
                    </template>
                  </a-table-column>
                </template>
                <template #expand-row="{ record }">
                  <OracleMySQLAutoIncrementPanel v-if="record.autoIncrementItems?.length" :items="record.autoIncrementItems" />
                  <CompatibilityFunctionsPanel v-else-if="record.compatibilityReport" :report="record.compatibilityReport" :kind="record.compatibilityKind" />
                  <div v-else class="overview-failures">
                    <a-list v-if="record.items.length" :data="record.items" :bordered="false" :pagination-props="record.items.length > 5 ? { pageSize: 5 } : undefined" size="small">
                      <template #item="{ item }">
                        <a-list-item :key="item.key">
                          <div class="overview-failure-heading">
                            <strong class="overview-failure-name">{{ item.name }}</strong>
                            <a-button v-if="job?.dst_db_type !== 'gbase8a'" type="text" size="mini" @click="focusRepair(item)">去修复</a-button>
                          </div>
                          <div class="overview-failure-context">
                            <span>{{ item.stageLabel }}</span>
                            <span v-if="item.copyProgress">{{ item.copyProgress }}</span>
                            <span v-if="item.table && item.table !== item.name">所属表 {{ item.table }}</span>
                          </div>
                          <MigrationOriginalError :error="item.error" :driver-error="item.driver_error" @copy="copy($event, '报错')" />
                        </a-list-item>
                      </template>
                    </a-list>
                    <p v-if="record.failed > record.items.length" class="overview-failure-context">{{ record.failed - record.items.length }} 项未保存错误明细，请查看任务执行日志。</p>
                  </div>
                </template>
              </a-table>
            </div>
            <a-empty v-else :description="reportError || '报告尚未生成'" />
          </a-tab-pane>

          <a-tab-pane v-if="report?.auto_repairs?.length" key="auto-repairs">
            <template #title>自动修复明细（{{ report.auto_repairs.length }}）</template>
            <div class="tab-content"><AutoRepairPanel :key="jobID" :repairs="report.auto_repairs" /></div>
          </a-tab-pane>

          <a-tab-pane v-if="failedItems.length" key="failures">
            <template #title>失败对象 <a-badge :count="failedItems.length" /></template>
            <div class="tab-content">
              <div class="tab-toolbar filter-toolbar">
                <div><h2>失败对象</h2><p>筛选并查看完整错误与待修复 DDL。</p></div>
                <div class="filters">
                  <a-select v-model="failureCategory" style="width: 150px">
                    <a-option value="all">全部分类</a-option>
                    <a-option v-for="row in failedCategoryOptions" :key="row.key" :value="row.key">{{ row.label }}</a-option>
                  </a-select>
                  <a-input-search v-model="failureKeyword" allow-clear placeholder="搜索对象名称" style="width: 240px" />
                </div>
              </div>
              <a-table :data="filteredFailedItems" row-key="key" size="small" :pagination="{ pageSize: 10 }" :scroll="{ x: 900, y: 480 }" :expandable="failedExpandable">
                <template #columns>
                  <a-table-column title="对象" data-index="name" :width="260" />
                  <a-table-column title="分类" data-index="categoryLabel" :width="130" />
                  <a-table-column title="错误摘要"><template #cell="{ record }"><span v-if="record.category === 'data' || record.category === preparationCategory.key" class="issue-stage">{{ record.stageLabel }}</span><span class="error-clamp">{{ record.error || '—' }}</span></template></a-table-column>
                  <a-table-column title="DDL" :width="90"><template #cell="{ record }"><a-tag :color="record.ddl ? 'orange' : 'gray'">{{ record.ddl ? '有' : '无' }}</a-tag></template></a-table-column>
                </template>
                <template #expand-row="{ record }">
                  <div class="failure-detail">
                    <div v-if="record.copyProgress" class="overview-failure-context">{{ record.copyProgress }}</div>
                    <MigrationOriginalError :error="record.error" :driver-error="record.driver_error" @copy="copy($event, '报错')" />
                    <div v-if="record.ddl"><strong>失败 DDL</strong><pre>{{ record.ddl }}</pre><a-button size="mini" type="text" @click="copy(record.ddl, '失败 DDL')"><icon-copy /> 复制 DDL</a-button></div>
                    <div v-if="record.source_ddl"><strong>源端定义（只读，仅供适配参考）</strong><pre>{{ record.source_ddl }}</pre><a-button size="mini" type="text" @click="copy(record.source_ddl, '源端定义')"><icon-copy /> 复制源端定义</a-button></div>
                    <a-alert v-if="record.suggestion" type="warning">{{ record.suggestion }}</a-alert>
                    <div v-if="record.suggested_ddl"><strong>建议 DDL（需核对后手工采用）</strong><pre>{{ record.suggested_ddl }}</pre><a-button size="mini" type="text" @click="copy(record.suggested_ddl, '建议 DDL')"><icon-copy /> 复制建议 DDL</a-button></div>
                  </div>
                </template>
              </a-table>
              <a-empty v-if="!filteredFailedItems.length" description="没有符合筛选条件的失败对象" />
            </div>
          </a-tab-pane>

          <a-tab-pane v-if="rowEntries.length" key="rowcounts">
            <template #title>行数对比 <a-badge v-if="rowIssueCount" :count="rowIssueCount" :dot-style="{ backgroundColor: 'rgb(var(--orange-6))' }" /></template>
            <div class="tab-content">
              <MigrationRowCountPanel :key="jobID" ref="rowPanel" :entries="rowEntries" :summary="rowSummary.text" attention-only />
            </div>
          </a-tab-pane>

          <a-tab-pane v-if="warningSummary.detailCount" key="warnings" title="迁移告警与提示">
            <div class="tab-content"><MigrationWarningsTable :summary="warningSummary" /></div>
          </a-tab-pane>

          <a-tab-pane v-if="report" key="validation" title="数据内容校验">
            <div class="tab-content"><DataValidationPanel :report="report.dataValidation" :enabled="job.validate_data" /></div>
          </a-tab-pane>

          <a-tab-pane key="config" title="任务配置">
            <div class="tab-content config-grid">
              <section class="config-section">
                <div class="section-heading compact"><div><span class="eyebrow">MIGRATION</span><h2>迁移范围</h2></div></div>
                <dl class="info-grid">
                  <div><dt>迁移类型</dt><dd>{{ migrationTypeText }}</dd></div>
                  <div><dt>迁移模式</dt><dd>{{ migrationModeText }}</dd></div>
                  <div v-if="(pgFamilyJob || job.mysql_native || job.dst_db_type === 'gbase8a') && job.migrate_content"><dt>迁移内容</dt><dd>{{ job.migrate_objects ? '指定对象' : job.migrate_content === 'data_only' ? '仅迁移数据行' : job.migrate_content === 'schema_only' ? '仅创建表结构' : '表结构 + 数据行' }}</dd></div>
                  <div v-if="!(pgFamilyJob || job.mysql_native || job.dst_db_type === 'gbase8a') || !job.migrate_objects || job.table_filter" class="full"><dt>{{ (job.mysql_native || job.dst_db_type === 'gbase8a') && job.migrate_objects === 'views' ? '指定视图' : '表过滤条件' }}</dt><dd class="mono-value">{{ job.table_filter || '全部表' }}</dd></div>
                  <div><dt>{{ job.dst_db_type === 'gbase8a' ? '目标数据库' : '目标 Schema' }}</dt><dd>{{ job.dst_schema || '使用连接默认值' }}</dd></div>
                  <div><dt>所属批次</dt><dd>{{ job.batch_id || '单任务' }}</dd></div>
                </dl>
              </section>
              <section class="config-section">
                <div class="section-heading compact"><div><span class="eyebrow">PERFORMANCE</span><h2>执行参数</h2></div></div>
                <dl class="info-grid">
                  <div v-if="job.src_db_type === 'mysql' && job.dst_db_type === 'dameng' && !job.migrate_objects && (!job.batch_id || job.dameng_write_strategy)"><dt>达梦普通表写入方式</dt><dd>{{ job.dameng_write_strategy === 'batch' ? '批量写入' : '逐行写入' }}</dd></div>
                  <div v-if="job.src_db_type === 'mysql' && (job.dst_db_type === 'gaussdb' && !job.batch_id || job.dst_db_type === 'mysql' && job.migrate_content !== 'schema_only') && !job.migrate_objects"><dt>MySQL 普通表读取方式</dt><dd>{{ job.mysql_read_strategy === 'stream' ? '单次扫描（静态源库）' : '分页读取（OFFSET）' }}</dd></div>
                  <div v-if="job.src_db_type === 'oracle' && job.dst_db_type === 'gaussdb' && !job.batch_id && !job.migrate_objects && job.migrate_content !== 'schema_only'"><dt>Oracle 普通表读取方式</dt><dd>{{ job.oracle_read_strategy === 'stream' ? '单次扫描（源库已停写）' : '分页读取' }}</dd></div>
                  <div><dt>{{ job.oracle_read_strategy === 'stream' ? '每次提交行数' : pgFamilyJob || job.dst_db_type === 'gbase8a' || job.mysql_read_strategy === 'stream' ? '每批行数' : '分页大小' }}</dt><dd>{{ job.page_size || '—' }}</dd></div>
                  <div><dt>最大并行</dt><dd>{{ job.max_parallel || '—' }}</dd></div>
                  <div><dt>{{ job.oracle_read_strategy === 'stream' || job.mysql_native && job.mysql_read_strategy === 'stream' ? '表内写入并发数' : '表内并行' }}</dt><dd>{{ job.intra_table_parallel || '—' }}</dd></div>
                  <div><dt>数据内容校验</dt><dd>{{ yesNo(job.validate_data) }}</dd></div>
                  <div><dt>触发器迁移</dt><dd>{{ yesNo(job.migrate_triggers) }}</dd></div>
                  <template v-if="pgFamilyJob">
                    <div><dt>函数和存储过程</dt><dd>{{ yesNo(job.migrate_routines) }}</dd></div>
                    <div v-if="job.routine_names?.length"><dt>例程签名</dt><dd>{{ job.routine_names.join('、') }}</dd></div>
                  </template>
                  <div v-if="(pgFamilyJob || job.mysql_native || job.dst_db_type === 'gbase8a') && !job.migrate_objects && job.migrate_content !== 'data_only'"><dt>覆盖同名表</dt><dd>{{ yesNo(job.overwrite_existing) }}</dd></div>
                  <div v-if="isMySQLToPostgresFamily(job.src_db_type, job.dst_db_type) && !job.migrate_objects && job.migrate_content && job.migrate_content !== 'data_only'">
                    <dt>目标表删除方式</dt><dd>{{ job.migrate_mode === 'include' || job.restrict_table_drop ? '非级联删除（不使用 CASCADE）' : '级联删除（使用 CASCADE）' }}</dd>
                  </div>
                  <template v-if="job.dst_db_type === 'gbase8a'">
                    <div v-if="job.routine_names?.length" class="full"><dt>例程名称</dt><dd>{{ job.routine_names.join('、') }}</dd></div>
                    <div v-if="!job.migrate_objects && job.migrate_content !== 'data_only'" class="full">
                      <dt>表分布方式</dt>
                      <dd>默认随机分布
                        <div v-for="(rule, table) in job.gbase8a_distributions" :key="table">{{ table }} · {{ rule.mode === 'hash' ? '哈希分布（' + rule.columns?.join('、') + '）' : rule.mode === 'replicated' ? '复制表' : '随机分布' }}</div>
                      </dd>
                    </div>
                  </template>
                  <div><dt>名称转小写</dt><dd>{{ yesNo(job.lower_case_names) }}</dd></div>
                  <div v-if="!pgFamilyJob && !job.mysql_native && job.dst_db_type !== 'gbase8a'"><dt>字符按长度映射</dt><dd>{{ yesNo(job.char_in_length) }}</dd></div>
                  <div v-if="!pgFamilyJob && !job.mysql_native && job.dst_db_type !== 'gbase8a'"><dt>{{ job.src_db_type === 'oracle' && job.dst_db_type === 'dameng' ? '使用 NVARCHAR(n CHAR)' : '使用 NVARCHAR2' }}</dt><dd>{{ yesNo(job.use_nvarchar2) }}</dd></div>
                  <template v-if="isOracleToPostgresFamily(job.src_db_type, job.dst_db_type) && !job.migrate_objects && job.migrate_content !== 'data_only'">
                    <div><dt>字段长度放大倍数</dt><dd>{{ job.char_in_length || job.use_nvarchar2 ? '已停用' : (job.char_length_multiplier || 1) + ' 倍' }}</dd></div>
                    <div v-if="(job.char_length_multiplier ?? 1) > 1"><dt>同时放大定长 CHAR</dt><dd>{{ yesNo(job.scale_fixed_char) }}</dd></div>
                  </template>
                  <div v-if="!job.mysql_native && job.dst_db_type !== 'gbase8a'"><dt>修改对象 Owner</dt><dd>{{ yesNo(job.change_owner) }}</dd></div>
                </dl>
              </section>
              <section class="config-section full-width">
                <div class="section-heading compact"><div><span class="eyebrow">TIMELINE</span><h2>时间信息</h2></div></div>
                <dl class="info-grid timeline-grid">
                  <div><dt>开始时间</dt><dd>{{ timingSummary.startedAt }}</dd></div>
                  <div><dt>结束时间</dt><dd>{{ timingSummary.finishedAt }}</dd></div>
                  <div><dt>迁移耗时</dt><dd>{{ timingSummary.duration }}</dd></div>
                </dl>
              </section>
            </div>
          </a-tab-pane>
        </a-tabs>
      </section>
      </template>
    </template>
  </div>
</template>

<script setup lang="ts">
import MigrationReportExportButton from '@/components/MigrationReportExportButton.vue'
import { downloadMigrationReport, type MigrationReportExportFormat } from '@/utils/migrationReportExport'
import MongoMigrationPanel from '@/components/MongoMigrationPanel.vue'
import MigrationRowCountPanel from '@/components/MigrationRowCountPanel.vue'
import MigrationWarningsTable from '@/components/MigrationWarningsTable.vue'
import { indexMigrationDataIssues, rowCountEntries, summarizeRowCounts } from '@/utils/migrationDataIssues'
import MigrationRepairPanel from '@/components/MigrationRepairPanel.vue'
import MigrationOriginalError from '@/components/MigrationOriginalError.vue'
import DamengNativePreflightPanel from './DamengNativePreflightPanel.vue'
import PartitionPreflightPanel from './PartitionPreflightPanel.vue'
import PGPreflightPanel from './PGMySQLPreflightPanel.vue'
import CompatibilityFunctionsPanel from '@/components/CompatibilityFunctionsPanel.vue'
import OracleMySQLAutoIncrementPanel from '@/components/OracleMySQLAutoIncrementPanel.vue'
import { formatEstimatedTransfer, isPGFamilyJob, isMigrationWarning, migrationWarningLabel, routineWarningSummary, reportCategories, migrationOverviewRows, overviewRowHasDetails, nativeSchemaNeedsAttention, dataValidationLabel, dataValidationNeedsAttention, migrationTimingSummary, migrationReportPreflightPanel, pgMySQLPreparationFailures, preflightStatusLabel, xuguTrailingSpaceNotice, summarizeMigrationWarnings } from '@/utils/migrationReport'
import DataValidationPanel from '@/components/DataValidationPanel.vue'
import AutoRepairPanel from '@/components/AutoRepairPanel.vue'
import { groupAutoRepairs } from '@/utils/autoRepairs'
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import MigrationConnectionRoute from '@/components/MigrationConnectionRoute.vue'
import MigrationTimingSummary from '@/components/MigrationTimingSummary.vue'
import { copyText } from '@/utils/clipboard'
import { isMySQLToPostgresFamily, isOracleToPostgresFamily } from '@/utils/connectionDatabase'
import {
  getDataMigrationJob,
  getDataMigrationReport,
  type DataMigrationJob,
  type MigrationReport,
  type ObjectResult,
} from '@/api/migration'

interface FailedItem extends ObjectResult { key: string; category: string; categoryLabel: string; stageLabel: string; copyProgress?: string }
interface RiskItem { key: string; level: 'warning' | 'danger'; title: string; description: string; tab?: string; action?: string }

const route = useRoute()
const router = useRouter()
const repairPanel = ref<InstanceType<typeof MigrationRepairPanel> | null>(null)
watch(repairPanel, panel => {
  if (panel && route.hash === '#object-repair') panel.$el.scrollIntoView()
}, { flush: 'post' })
const job = ref<DataMigrationJob | null>(null)
const report = ref<MigrationReport | null>(null)
const hasWarning = computed(() => isMigrationWarning(job.value))
const warningSummary = computed(() => summarizeMigrationWarnings(report.value, job.value))
const pgFamilyJob = computed(() => isPGFamilyJob(job.value))
const isMongo = computed(() => job.value?.dst_db_type === 'mongodb' || !!report.value?.mongo_preflight)
const exporting = ref(false)
const reportPreflightPanel = computed(() => migrationReportPreflightPanel(report.value))
const loading = ref(false)
const refreshing = ref(false)
const loadError = ref('')
const reportError = ref('')
const activeTab = ref('overview')
const failureCategory = ref('all')
const failureKeyword = ref('')
const rowPanel = ref<InstanceType<typeof MigrationRowCountPanel> | null>(null)
let timer: number | undefined
let requestRunning = false
let disposed = false
let loadVersion = 0

const jobID = computed(() => String(route.params.jobId || ''))
const timingSummary = computed(() => migrationTimingSummary(job.value))
const categoryRows = computed(() => report.value ? reportCategories(report.value) : [])
const overviewRows = computed(() => migrationOverviewRows(categoryRows.value))
const autoRepairTableCount = computed(() => groupAutoRepairs(report.value?.auto_repairs).length)
const migratedCategories = computed(() => categoryRows.value.filter(row => !row.isInformational))
const objectTotalCount = computed(() => migratedCategories.value.reduce((sum, row) => sum + Math.max(row.total, 0), 0))
const objectSuccessCount = computed(() => migratedCategories.value.reduce((sum, row) => sum + row.success, 0))
const failedObjectCount = computed(() => migratedCategories.value.reduce((sum, row) => sum + row.failed, 0))
const failedBusinessObjectCount = computed(() => migratedCategories.value.filter(row => !row.isCompatibility).reduce((sum, row) => sum + row.failed, 0))
const recordedFailedItems = computed<FailedItem[]>(() => migratedCategories.value.filter(row => !row.isCompatibility).flatMap(row => row.items.map((item, index) => ({ ...item, key: `${row.key}-${item.name}-${index}`, category: row.key, categoryLabel: row.label }))))
const preparationCategory = { key: 'preparation', label: '迁移准备' }
const preparationFailures = computed(() => report.value ? pgMySQLPreparationFailures(report.value, categoryRows.value) : [])
const failedItems = computed<FailedItem[]>(() => [
  ...preparationFailures.value.map(({ key, name, item, stageLabel }) => ({ ...item, key, name, stageLabel, category: preparationCategory.key, categoryLabel: preparationCategory.label })),
  ...recordedFailedItems.value,
])
const failedCategoryOptions = computed(() => {
  const options = migratedCategories.value.filter(row => !row.isCompatibility && row.items.length).map(row => ({ key: row.key, label: row.label }))
  if (preparationFailures.value.length) options.push(preparationCategory)
  return options
})
const filteredFailedItems = computed(() => {
  const keyword = failureKeyword.value.trim().toLowerCase()
  return failedItems.value.filter(item => (failureCategory.value === 'all' || item.category === failureCategory.value) && (!keyword || item.name.toLowerCase().includes(keyword)))
})
const failedExpandable = { icon: (_: boolean, record: Record<string, unknown>) => (record.error || record.driver_error || record.ddl || record.copyProgress) ? undefined : null }

const dataIssueIndex = computed(() => indexMigrationDataIssues(report.value))
const rowEntries = computed(() => rowCountEntries(report.value, dataIssueIndex.value))
const rowIssueCount = computed(() => rowEntries.value.filter(entry => entry.color !== 'green').length)
const rowSummary = computed(() => summarizeRowCounts(report.value, dataIssueIndex.value))
async function showRowDifference(table?: string) {
  const id = jobID.value
  activeTab.value = 'rowcounts'
  await nextTick()
  if (id === jobID.value) await rowPanel.value?.focusTable(table)
}

const migrationTypeText = computed(() => job.value?.migrate_objects === 'views' ? '视图迁移' : job.value?.migrate_objects ? '仅对象迁移' : job.value?.batch_id ? '批量迁移' : '单次迁移')
const migrationModeText = computed(() => {
  if ((pgFamilyJob.value || job.value?.mysql_native || job.value?.dst_db_type === 'gbase8a') && job.value?.migrate_objects) {
    const labels: Record<string, string> = { primary_keys: '主键', indexes: '索引', sequences: '序列', foreign_keys: '外键', check_constraints: 'CHECK 约束', comments: '注释', triggers: '触发器', functions: '函数', procedures: '存储过程', views: '指定视图' }
    return job.value.migrate_objects.split(',').map(kind => labels[kind] || kind).join('、')
  }
  if (job.value?.migrate_objects) return '对象迁移'
  return ({ all: '全部表', include: '仅包含指定表', exclude: '排除指定表' } as Record<string, string>)[job.value?.migrate_mode || ''] || job.value?.migrate_mode || '单次迁移'
})
const contentValidationLabel = computed(() => dataValidationLabel(report.value?.dataValidation, job.value?.validate_data))
const contentValidationAttention = computed(() => dataValidationNeedsAttention(report.value?.dataValidation, job.value?.validate_data))
const pendingTriggerCount = computed(() => report.value?.trigger_migration_enabled
  ? Math.max(0, report.value.triggers.total - report.value.triggers.success - report.value.triggers.failed) : 0)
const reportHealthText = computed(() => {
  if (!report.value) return job.value?.status === 'running' ? '生成中' : '暂无报告'
  if (hasWarning.value || report.value.data?.incomplete) return '需要处理'
  const plan = report.value.preflight
  const mysqlTaskFailed = plan && !reportPreflightPanel.value && (plan.can_start === false || job.value?.status === 'failed')
  if (mysqlTaskFailed || report.value.pg_family_preflight && (!report.value.pg_family_preflight.ready || job.value?.status === 'failed') || nativeSchemaNeedsAttention(report.value) || failedObjectCount.value || preparationFailures.value.length || rowIssueCount.value || contentValidationAttention.value) return '需要处理'
  if (pendingTriggerCount.value) return '尚未完成'
  return '全部通过'
})
const summaryText = computed(() => {
  if (hasWarning.value && job.value) {
    return routineWarningSummary(categoryRows.value, job.value.dst_db_type) || job.value.summary || migrationWarningLabel
  }
  if (job.value?.summary) return job.value.summary
  if (isMongo.value) return job.value?.status === 'running' ? '正在写入 MongoDB，任务结束后将显示各集合的迁移结果。' : '请核对各集合的文档数量及迁移结果。'
  if (job.value?.status === 'running') return '迁移正在执行，完成后将在此生成对象与行数校验报告。'
  if (reportHealthText.value === '全部通过') return report.value?.dataValidation ? '迁移对象、行数与数据内容校验均已通过。' : '迁移对象与行数校验均已通过；数据内容校验未启用。'
  return pendingTriggerCount.value ? '迁移已结束，部分触发器尚未执行，请核对迁移概览。' : '迁移已结束，请核对失败对象、行数及数据内容校验结果。'
})
const risks = computed<RiskItem[]>(() => {
  const items: RiskItem[] = []
  const objectLevel = hasWarning.value ? 'warning' : 'danger'
  if (preparationFailures.value.length) items.push({ key: 'preparation', level: 'danger', title: `迁移准备有 ${preparationFailures.value.length} 个阻止项`, description: '查看阻止原因和相关对象。', tab: 'failures', action: '查看失败明细' })
  else if (job.value?.status === 'failed' && (failedObjectCount.value || !rowIssueCount.value)) items.push({ key: 'job-failed', level: 'danger', title: '迁移任务以失败状态结束', description: '请核对原始报告记录的失败原因。', tab: failedItems.value.length ? 'failures' : 'overview', action: '查看结果' })
  for (const row of categoryRows.value.filter(row => row.isCompatibility && row.failed > 0)) {
    items.push({ key: row.key, level: objectLevel, title: `${row.label}初始化失败`, description: `在迁移概览展开${row.label}，查看初始化结果、DDL 和错误明细。`, tab: 'overview', action: `查看${row.label}` })
  }
  if (failedBusinessObjectCount.value > 0) items.push({ key: 'objects', level: objectLevel, title: `原始报告记录失败 ${failedBusinessObjectCount.value} 项`, description: failedItems.value.length ? '可按对象查看原始错误与发生阶段。' : '报告记录了失败对象，但没有保存可展开的错误明细，请结合任务日志进一步定位。', tab: failedItems.value.length ? 'failures' : 'overview', action: failedItems.value.length ? '查看失败对象' : '查看迁移概览' })
  if (pendingTriggerCount.value) items.push({ key: 'pending-triggers', level: 'warning', title: `${pendingTriggerCount.value} 个触发器尚未执行`, description: '原任务结束前未完成这些触发器，请核对对象修复记录后重试原生成 SQL。', tab: 'overview', action: '查看迁移概览' })
  if (rowIssueCount.value) items.push({ key: 'rows', level: 'warning', title: '行数校验需核对', description: rowSummary.value.text, tab: 'rowcounts', action: rowSummary.value.mismatched ? '查看行数差异' : '查看行数校验' })
  if (report.value && contentValidationAttention.value) items.push({ key: 'content-validation', level: 'danger', title: `数据内容校验：${contentValidationLabel.value}`, description: '请核查未通过的表、数据差异与失败原因；只有全量校验完整通过才表示本次内容比对通过。', tab: 'validation', action: '查看内容校验' })
  if (reportError.value && job.value?.status !== 'running') items.push({ key: 'report', level: 'warning', title: '报告数据不可用', description: reportError.value })
  return items
})

function statusText(status: string) { return ({ running: '迁移中', done: '已完成', failed: '失败', cancelled: '已取消' } as Record<string, string>)[status] || status }
function statusColor(status: string) { return ({ running: 'blue', done: 'green', failed: 'red', cancelled: 'gray' } as Record<string, string>)[status] || 'gray' }
function yesNo(value?: boolean) { return value ? '是' : '否' }

async function copy(value: string, label: string) {
  try {
    await copyText(value)
    Message.success(`${label}已复制`)
  } catch {
    Message.error('复制失败')
  }
}

function focusRepair(item: ReturnType<typeof reportCategories>[number]['items'][number]) {
  return repairPanel.value?.focusObject({ ...item, kind: item.repairKind })
}

async function loadReport(current: DataMigrationJob, version: number) {
  reportError.value = ''
  try {
    const data = (await getDataMigrationReport(current.job_id)).data
    if (disposed || version !== loadVersion || current.job_id !== jobID.value) return
    report.value = data
  } catch (error: any) {
    if (disposed || version !== loadVersion || current.job_id !== jobID.value) return
    report.value = null
    reportError.value = error?.response?.status === 404
      ? (current.status === 'running' ? '迁移尚未结束，报告将在任务完成后生成。' : '该任务没有可用的迁移报告。')
      : '迁移报告暂时无法加载，请稍后重试。'
  }
}

async function load() {
  if (requestRunning || disposed) return
  requestRunning = true
  const version = ++loadVersion
  const requestedID = jobID.value
  if (job.value) refreshing.value = true
  else loading.value = true
  loadError.value = ''
  try {
    const current = (await getDataMigrationJob(requestedID)).data
    if (disposed || version !== loadVersion || requestedID !== jobID.value) return
    job.value = current
    await loadReport(current, version)
    if (disposed || version !== loadVersion || requestedID !== jobID.value) return
    if (current.status === 'running' && !timer) timer = window.setInterval(load, 5000)
    if (current.status !== 'running' && timer) {
      clearInterval(timer)
      timer = undefined
    }
  } catch (error: any) {
    if (disposed || version !== loadVersion || requestedID !== jobID.value) return
    loadError.value = error?.response?.data?.error || '单次迁移任务不存在或无权访问'
  } finally {
    if (version !== loadVersion) return
    requestRunning = false
    loading.value = false
    refreshing.value = false
  }
}

async function exportReport(format: MigrationReportExportFormat = 'html') {
  if (!report.value || !job.value || exporting.value) return
  const current = job.value
  const isCurrent = () => !disposed && current.job_id === jobID.value
  exporting.value = true
  try {
    await downloadMigrationReport({
      origin: 'detail', jobID: current.job_id, job: current, report: report.value,
      repairPanel: repairPanel.value, isCurrent,
    }, format)
  } catch (error: any) {
    if (isCurrent()) Message.error(error?.response?.data?.error || error?.message || '导出报告失败，请重试')
  } finally {
    exporting.value = false
  }
}

function backToHistory() { router.push({ path: '/history', query: { tab: 'data' } }) }

onMounted(load)
watch(() => report.value?.auto_repairs?.length, count => {
  if (!count && activeTab.value === 'auto-repairs') activeTab.value = 'overview'
})
watch(jobID, () => {
  loadVersion++
  requestRunning = false
  if (timer) clearInterval(timer)
  timer = undefined
  job.value = null; report.value = null; reportError.value = ''; activeTab.value = 'overview'
  void load()
})
onUnmounted(() => {
  disposed = true
  if (timer) clearInterval(timer)
})
</script>

<style scoped>
.detail-page :deep(.category-no-details .arco-table-expand-btn) { display: none; }
.overview-preparation { margin-bottom: 12px; }
.overview-failures { padding: 4px 10px; }
.overview-failure-heading { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.overview-failure-name { overflow-wrap: anywhere; color: var(--color-text-1); }
.overview-failure-context { display: flex; flex-wrap: wrap; gap: 4px 12px; color: var(--color-text-2); font-size: 12px; }
.detail-page { container: job-detail / inline-size; width: min(100%, 1440px); margin: 0 auto; padding-bottom: 40px; }
.page-loading { display: flex; justify-content: center; padding: 120px 0; }
.task-header { display: flex; align-items: flex-start; justify-content: space-between; gap: 24px; padding: 16px 20px; margin: 0 0 18px; border: 1px solid var(--border); border-radius: var(--radius-md); background: var(--bg-surface); box-shadow: var(--shadow-sm); }
.task-heading { min-width: 0; max-width: 100%; }
.back-button { padding-left: 0; margin-bottom: 4px; color: var(--fg-muted); }
.title-line { display: flex; align-items: center; flex-wrap: wrap; gap: 10px; }
.title-line h1 { margin: 0; color: var(--fg-primary); font-size: 23px; line-height: 1.35; }
.refreshing { color: var(--fg-muted); font-size: 12px; }
.job-identity { display: flex; align-items: center; gap: 2px; min-width: 0; margin-top: 5px; }
.job-identity code { overflow: hidden; color: var(--fg-secondary); font-family: var(--font-mono); font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
.task-summary { max-width: 780px; margin: 6px 0 0; color: var(--fg-muted); line-height: 1.55; overflow-wrap: anywhere; }
.task-actions { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; padding-top: 28px; }
.metrics-grid { display: grid; grid-template-columns: repeat(6,minmax(0,1fr)); gap: 1px; overflow: hidden; margin-top: 16px; border: 1px solid var(--border); border-radius: var(--radius-md); background: var(--border); box-shadow: var(--shadow-sm); }
.metrics-grid.with-transfer { grid-template-columns: repeat(7,minmax(0,1fr)); }
.metric-item { display: flex; flex-direction: column; align-items: flex-start; min-width: 0; padding: 17px 18px; background: var(--bg-surface); }
.metric-item :deep(.arco-btn) { max-width: 100%; height: auto; padding: 0; white-space: normal; text-align: left; }
.metric-highlight { background-image: linear-gradient(135deg,rgba(34,197,94,.08),transparent); }
.metric-label { color: var(--fg-muted); font-size: 11px; font-weight: 600; }
.metric-item strong { margin: 7px 0 4px; color: var(--fg-primary); font-family: var(--font-mono); font-size: 18px; overflow-wrap: anywhere; }
.metric-note { color: var(--fg-muted); font-size: 11px; line-height: 1.4; overflow-wrap: anywhere; }
.warning-stats { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); grid-column: 1 / -1; gap: 1px; }
.warning-stats .metric-item { flex-direction: row; flex-wrap: wrap; align-items: baseline; gap: 4px 12px; padding-block: 12px; }
.warning-stats strong { margin: 0; }
.metric-item .warning-high { color: rgb(var(--danger-7)); }
.metric-item .warning-review { color: rgb(var(--orange-7)); }
.metric-item .warning-info { color: rgb(var(--arcoblue-7)); }
.issue-stage { display: block; font-weight: 600; }
.risk-section,.detail-tabs-surface { padding: 20px; margin-top: 16px; border: 1px solid var(--border); border-radius: var(--radius-md); background: var(--bg-surface); box-shadow: var(--shadow-sm); }
.section-heading { display: flex; align-items: center; justify-content: space-between; gap: 16px; margin-bottom: 14px; }
.section-heading.compact { margin-bottom: 10px; }
.section-heading h2,.tab-toolbar h2 { margin: 2px 0 0; font-size: 16px; }
.eyebrow { color: var(--fg-muted); font-size: 10px; font-weight: 700; letter-spacing: .1em; }
.risk-list { display: grid; gap: 10px; }
.risk-item { display: flex; align-items: flex-start; gap: 12px; padding: 14px; border-left: 3px solid; background: var(--bg-surface2); }
.risk-warning { border-color: #f59e0b; }
.risk-danger { border-color: var(--destructive); }
.risk-icon { flex: none; padding-top: 1px; color: #f59e0b; }
.risk-danger .risk-icon { color: var(--destructive); }
.risk-content { min-width: 0; flex: 1; }
.risk-content p { margin: 4px 0 0; color: var(--fg-secondary); line-height: 1.55; }
.detail-tabs-surface { min-height: 380px; }
.report-alert { margin-bottom: 12px; }
.auto-repair-summary { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 4px 12px; padding: 8px 12px; margin-bottom: 12px; border-radius: 4px; background: var(--bg-surface2); color: var(--fg-secondary); font-size: 13px; }
.auto-repair-summary strong { color: var(--fg-primary); font-variant-numeric: tabular-nums; }
.tab-content { padding-top: 8px; }
.tab-toolbar { display: flex; align-items: flex-start; justify-content: space-between; gap: 16px; margin: 0 0 18px; }
.tab-toolbar p { margin: 5px 0 0; color: var(--fg-muted); }
.filter-toolbar { align-items: flex-end; }
.filters { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 10px; }
.danger-text { color: var(--destructive); font-weight: 600; }
.error-clamp { display: -webkit-box; overflow: hidden; line-height: 1.5; overflow-wrap: anywhere; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
.failure-detail { display: grid; gap: 14px; padding: 10px; }
.failure-detail pre { max-height: 280px; overflow: auto; padding: 12px; border-radius: 4px; background: #111827; color: #e5e7eb; font-family: var(--font-mono); font-size: 12px; line-height: 1.6; white-space: pre-wrap; overflow-wrap: anywhere; }
.config-grid { display: grid; grid-template-columns: repeat(2,minmax(0,1fr)); gap: 24px; }
.config-section { min-width: 0; }
.full-width { grid-column: 1 / -1; }
.info-grid { display: grid; grid-template-columns: repeat(2,minmax(0,1fr)); margin: 0; border-top: 1px solid var(--border); }
.info-grid div { padding: 12px 0; border-bottom: 1px solid var(--border); }
.info-grid div:nth-child(odd) { padding-right: 14px; }
.info-grid .full { grid-column: 1 / -1; padding-right: 0; }
.info-grid dt { color: var(--fg-muted); font-size: 11px; }
.info-grid dd { margin: 5px 0 0; color: var(--fg-primary); font-size: 13px; overflow-wrap: anywhere; }
.mono-value { font-family: var(--font-mono); }
.timeline-grid { grid-template-columns: repeat(3,minmax(0,1fr)); }

@container job-detail (max-width: 1200px) {
  .metrics-grid { grid-template-columns: repeat(3,minmax(0,1fr)); }
  .metrics-grid.with-transfer { grid-template-columns: repeat(4,minmax(0,1fr)); }
  .with-transfer > .metric-item:nth-child(7) { grid-column: span 2; }
}
@container job-detail (max-width: 680px) {
  .metrics-grid, .metrics-grid.with-transfer { grid-template-columns: repeat(2,minmax(0,1fr)); }
  .warning-stats .metric-item { flex-direction: column; align-items: flex-start; padding-inline: 10px; }
}
@container job-detail (max-width: 340px) {
  .metric-item { padding: 14px 10px; }
  .metric-item strong { font-size: 16px; }
}
@media (max-width: 900px) {
  .task-header { flex-direction: column; }
  .task-actions { justify-content: flex-start; padding-top: 0; }
  .config-grid { grid-template-columns: 1fr; }
  .full-width { grid-column: auto; }
  .filter-toolbar { align-items: stretch; flex-direction: column; }
  .filters { justify-content: flex-start; }
}
@media (max-width: 680px) {
  .detail-page { padding-bottom: 24px; }
  .task-header,.risk-section,.detail-tabs-surface { padding: 16px; }
  .risk-item { flex-wrap: wrap; }
  .risk-item .arco-btn { margin-left: 30px; }
  .filters { flex-direction: column; }
  .filters :deep(.arco-select),.filters :deep(.arco-input-wrapper) { width: 100% !important; }
  .info-grid,.timeline-grid { grid-template-columns: 1fr; }
  .info-grid .full { grid-column: auto; }
  .info-grid div { padding-right: 0 !important; }
}
</style>
