<template>
  <div class="migration-workspace">
    <a-tabs
      v-model:active-key="activeTab"
      class="migration-mode-tabs"
      type="capsule"
      :destroy-on-hide="false"
      :lazy-load="false"
    >
      <template #extra>
        <header class="migration-page-heading">
          <icon-swap aria-hidden="true" />
          <h2>数据库迁移</h2>
        </header>
      </template>
      <a-tab-pane key="data-migrate" title="单次迁移">
        <a-alert v-if="assessmentLoading">正在核对评估配置及连接范围…</a-alert>
        <a-form :model="dataMigrate" :disabled="assessmentLoading" layout="vertical" class="migration-form">
          <a-alert v-if="taskScopes.data && dataMigrate.configExpanded" :type="scopeChanged('data') ? 'warning' : 'info'">
            {{ scopeChanged('data') ? '当前库或 Schema 与原评估范围不同，请按当前选择重新核对。' : '已带入评估范围。' }}
            本页签的库和 Schema 仅用于本次迁移，不修改已保存连接。
          </a-alert>
          <MigrationConfigSummary
            v-if="configSummaries.data"
            v-model:expanded="dataMigrate.configExpanded"
            v-bind="configSummaries.data"
          />
          <!-- 源库 / 目标库选择 -->
          <div v-show="dataMigrate.configExpanded" class="migration-connections migration-connections-compact">
            <div class="migration-connection-side">
              <a-card class="conn-card">
                <div class="conn-card-header">
                  <span class="connection-heading"><icon-storage aria-hidden="true" />源库</span>
                  <MigrationDbTypeTag :db-type="selectedSrc?.db_type" />
                  <a-tooltip
                    v-if="dataMigrate.srcDatabase && canExportRoutines"
                    :trigger="['hover', 'focus']"
                    :content="isGBase8a ? '仅导出当前表筛选范围内的 MySQL 触发器原文，使用前请手动适配目标库。' : '导出源库自定义函数/存储过程/触发器原始 DDL 为 .sql 文件。跨厂商语法不兼容，导出内容未做转换，需手动适配目标库。'"
                  >
                    <a-button
                      class="conn-card-export"
                      type="text"
                      size="small"
                      :loading="exportingRoutines"
                      :disabled="databaseSelectionBlocked('data')"
                      @click="handleExportRoutines"
                    >
                      <template #icon><icon-download /></template>
                      {{ isGBase8a ? '导出触发器 SQL' : '导出 SQL' }}
                    </a-button>
                  </a-tooltip>
                </div>
                <div class="migration-connection-selectors">
                  <a-select
                    v-model="srcEnvFilter"
                    placeholder="按环境筛选"
                    style="width: 100%"
                    allow-clear
                  >
                    <template #prefix><span class="migration-select-label">环境</span></template>
                    <a-option v-for="e in envHistory" :key="e" :value="e" :label="e" />
                  </a-select>
                  <a-select
                    v-model="dataMigrate.srcConnId"
                    :disabled="migrationContextLocked('data')"
                    placeholder="选择源库连接"
                    style="width: 100%"
                    allow-search
                    @change="(val) => { checkPairSupport(); loadSrcDatabases(val as number) }"
                  >
                    <template #prefix><span class="migration-select-label">连接</span></template>
                    <a-option v-for="c in srcConnections" :key="c.id" :value="c.id" :label="c.name">
                      <a-tag :color="getDbTypeColor(c.db_type)" size="small" style="margin-right:6px">{{ getDbTypeLabel(c.db_type) }}</a-tag>{{ c.name }}
                    </a-option>
                  </a-select>
                </div>
                <div v-if="selectedSrc" class="conn-meta">
                  <span class="conn-meta-item"><span class="conn-meta-label">地址</span>{{ selectedSrc.host }}:{{ selectedSrc.port }}</span>
                  <span v-if="!taskScopes.data && selectedSrc.database && !supportsDatabaseEditing(selectedSrc.db_type)" class="conn-meta-item"><span class="conn-meta-label">{{ selectedSrc.db_type === 'oracle' ? 'Service Name' : '数据库' }}</span>{{ selectedSrc.database }}</span>
                  <span class="conn-meta-item"><span class="conn-meta-label">账号</span>{{ selectedSrc.username }}</span>
                </div>
                <MigrationScopeFields v-if="taskScopes.data" :endpoint="taskScopes.data.src" label="源端" :disabled="migrationContextLocked('data')" />
                <DatabaseNameEditor v-else :connection="selectedSrc" :disabled="migrationContextLocked('data')" />
                <div v-if="!taskScopes.data && sourceUsesSchema(selectedSrc)" class="migration-schema-field migration-schema-control">
                  <a-select
                    v-model="dataMigrate.srcDatabase"
                    :disabled="migrationContextLocked('data')"
                    placeholder="选择要迁移的 Schema"
                    class="migration-schema-select"
                    allow-search
                  >
                    <template #prefix><span class="migration-select-label">源 Schema</span></template>
                    <a-option v-for="db in dataMigrate.srcDatabases" :key="db" :value="db" :label="db" />
                  </a-select>
                  <SchemaRefreshButton
                    side="source"
                    :loading="schemaListLoading('data', 'source')"
                    :disabled="migrationContextLocked('data') || databaseSelectionBlocked('data')"
                    @refresh="refreshSchemas('data', 'source')"
                  />
                </div>
              </a-card>
            </div>
            <div class="migration-connection-arrow">
              <icon-arrow-right />
            </div>
            <div class="migration-connection-side">
              <a-card class="conn-card">
                <div class="conn-card-header">
                  <span class="connection-heading connection-heading-target"><icon-storage aria-hidden="true" />目标库</span>
                  <MigrationDbTypeTag :db-type="selectedDst?.db_type" />
                </div>
                <div class="migration-connection-selectors">
                  <a-select
                    v-model="dstEnvFilter"
                    placeholder="按环境筛选"
                    style="width: 100%"
                    allow-clear
                  >
                    <template #prefix><span class="migration-select-label">环境</span></template>
                    <a-option v-for="e in envHistory" :key="e" :value="e" :label="e" />
                  </a-select>
                  <a-select
                    v-model="dataMigrate.dstConnId"
                    :disabled="migrationContextLocked('data')"
                    placeholder="选择目标库连接"
                    style="width: 100%"
                    allow-search
                    @change="(val) => { checkPairSupport(); loadDstSchemas(val as number) }"
                  >
                    <template #prefix><span class="migration-select-label">连接</span></template>
                    <a-option v-for="c in dataTargetConnections" :key="c.id" :value="c.id" :label="c.name">
                      <a-tag :color="getDbTypeColor(c.db_type)" size="small" style="margin-right:6px">{{ getDbTypeLabel(c.db_type) }}</a-tag>{{ c.name }}
                    </a-option>
                  </a-select>
                </div>
                <div v-if="selectedDst" class="conn-meta">
                  <span class="conn-meta-item"><span class="conn-meta-label">地址</span>{{ selectedDst.host }}:{{ selectedDst.port }}</span>
                  <span v-if="!taskScopes.data && !supportsDatabaseEditing(selectedDst.db_type)" class="conn-meta-item"><span class="conn-meta-label">{{ selectedDst.db_type === 'oracle' ? 'Service Name' : '数据库' }}</span>{{ targetDatabaseName(selectedDst, dataMigrate.dstSchema) }}</span>
                  <span class="conn-meta-item"><span class="conn-meta-label">账号</span>{{ selectedDst.username }}</span>
                </div>
                <template v-if="taskScopes.data">
                  <MigrationScopeFields :endpoint="taskScopes.data.dst" label="目标端" :disabled="migrationContextLocked('data')" />
                  <a-alert v-if="taskScopes.data.targetError()" type="warning">{{ taskScopes.data.targetError() }}</a-alert>
                </template>
                <DatabaseNameEditor v-else :connection="selectedDst" :disabled="migrationContextLocked('data')" />
                <p v-if="!taskScopes.data && isMongoTarget && !selectedDst?.database" class="adv-hint">请先输入并保存目标数据库名称。</p>
                <div v-if="!taskScopes.data && dataMigrate.dstConnId && selectedDst?.db_type !== 'mysql' && selectedDst?.db_type !== 'gbase8a' && !isMongoTarget" class="migration-schema-field">
                  <div class="migration-schema-control">
                    <a-select
                      v-model="dataMigrate.dstSchema"
                      :disabled="migrationContextLocked('data')"
                      :placeholder="selectedDst?.db_type === 'oracle' ? '留空使用当前登录用户' : '请选择目标 Schema'"
                      :allow-clear="selectedDst?.db_type === 'oracle'"
                      class="migration-schema-select"
                      allow-search
                    >
                      <template #prefix><span class="migration-select-label">目标 Schema</span></template>
                      <a-option v-for="s in dataMigrate.dstSchemas" :key="s" :value="s" :label="s" />
                    </a-select>
                    <SchemaRefreshButton
                      side="target"
                      :loading="schemaListLoading('data', 'target')"
                      :disabled="migrationContextLocked('data') || databaseSelectionBlocked('data')"
                      @refresh="refreshSchemas('data', 'target')"
                    />
                    <a-tooltip :trigger="['hover', 'focus']">
                      <template #content>
                        <span v-if="selectedDst?.db_type === 'oracle'">Schema 为已有 Oracle 用户，留空使用当前登录用户；连接中的数据库为 Service Name。请确保该用户具备创建对象的权限。</span>
                        <span v-else-if="selectedDst?.db_type === 'sqlserver'">Schema 属于上方已保存的数据库，默认 dbo。请确保目标 Schema 具备创建对象的权限。</span>
                        <span v-else>请确保目标 Schema 拥有创建对象的权限，否则请在目标数据库中自行处理模式权限后再执行迁移。</span>
                      </template>
                      <button type="button" class="migration-field-help" aria-label="目标 Schema 说明">
                        <icon-info-circle aria-hidden="true" />
                      </button>
                    </a-tooltip>
                  </div>
                </div>
              </a-card>
            </div>
          </div>

          <!-- 不支持提示 -->
          <a-alert v-if="dataMigrate.configExpanded && selectedSrc?.db_type === 'sqlserver' && selectedDst?.db_type === 'dameng'" type="info" style="margin-bottom: 12px">
              仅迁移 {{ taskScopes.data ? taskScopes.data.src.schema || '所选 Schema' : 'dbo' }} 对象，达梦对象名统一大写。不兼容类型、精度和对象会在写入前报错；不自动降级。迁移期间请暂停源表写入。
            </a-alert>
            <a-alert
            v-if="dataMigrate.unsupportedMsg"
            type="error"
            style="margin-bottom: 16px"
          >
            {{ dataMigrate.unsupportedMsg }}
          </a-alert>

          <section v-show="dataMigrate.configExpanded" class="migration-surface migration-settings">
            <div class="migration-section-heading"><h3>迁移设置</h3></div>
          <!-- 迁移范围 -->
          <a-form-item v-if="!isDamengNative" label="迁移范围" class="migration-scope">
            <a-radio-group v-model="dataMigrate.mode" :disabled="isMongoTarget && dataMigrate.running">
              <a-radio value="all">{{ schemaTableScope ? '源 Schema 内全部表' : '全库迁移' }}</a-radio>
              <a-radio value="exclude">排除指定表</a-radio>
              <a-radio value="include">仅迁移指定表</a-radio>
            </a-radio-group>
            <template v-if="dataMigrate.mode !== 'all'">
              <a-input
                v-model="dataMigrate.filter"
                :disabled="isMongoTarget && dataMigrate.running"
                placeholder="逗号分隔表名，支持 * 通配符，如：*_log,tmp_*"
                style="margin-top: 8px; max-width: 400px"
                @input="validateTableFilter"
              />
              <div v-if="tableFilterError" style="color: rgb(var(--danger-6)); font-size: 12px; margin-top: 4px">
                {{ tableFilterError }}
              </div>
            </template>
          </a-form-item>

          <!-- 迁移内容 -->
          <a-form-item v-if="!isDamengNative && !isMongoTarget" label="迁移内容" class="migration-content">
            <a-radio-group v-model="dataMigrate.content">
              <a-radio value="both">表结构 + 数据行</a-radio>
              <a-radio value="schema_only">仅创建表结构</a-radio>
              <a-radio value="data_only">仅迁移数据行</a-radio>
            </a-radio-group>
          </a-form-item>

          <a-form-item v-if="canSelectOracleReadStrategy" label="Oracle 普通表读取方式">
            <a-radio-group v-model="dataMigrate.oracleReadStrategy" :disabled="dataMigrate.running">
              <a-radio value="offset">分页读取（默认）</a-radio>
              <a-radio value="stream">单次扫描（源库已停写）</a-radio>
            </a-radio-group>
            <template #extra>
              单次扫描时请保持 Oracle 源库停写，直到迁移和校验结束。大字段可分批传输，仍按每页行数提交。分区表沿用原读取方式。
            </template>
          </a-form-item>

          <a-form-item v-if="canRestrictTableDrop" label="目标同名表">
            <a-checkbox v-model="dataMigrate.restrictTableDrop" :disabled="dataMigrate.running">删除目标表时不使用 CASCADE</a-checkbox>
            <template #extra>
              目标库回收站不支持级联删除时可勾选。仍会删除并重建同名表，若外键或视图阻止删除，将保留原表并记录错误。
            </template>
          </a-form-item>

          <a-alert v-if="isDamengNative" type="info" style="margin-bottom:16px">整个 Schema 的全部对象和数据一并迁移，包含触发器、函数、存储过程和包。对象定义保持达梦原生语法。</a-alert>
          <a-alert v-if="isSQLServerMySQL && dataMigrate.content !== 'schema_only'" type="info" style="margin-bottom:16px">
            复制数据时，每张普通表只扫描一次，MySQL 分批写入并独立提交。请暂停源库和目标库的业务写入，直到迁移和校验结束。
          </a-alert>
          <a-form-item v-if="isDamengNative" label="目标对象冲突">
            <a-checkbox v-model="dataMigrate.overwriteExisting">覆盖目标同名对象（删除后重建，默认关闭）</a-checkbox>
          </a-form-item>

          <template v-if="isGBase8a">
            <a-form-item v-if="configureDistribution" label="目标同名表">
              <a-checkbox v-model="dataMigrate.overwriteExisting">删除后重建（默认关闭）</a-checkbox>
            </a-form-item>
            <a-form-item v-if="configureDistribution" label="表分布方式">
              <div class="distribution-settings">
                <div>默认随机分布。可为迁移范围内的表指定其他分布方式。</div>
                <div v-for="(row, i) in distributions" :key="i" class="distribution-row">
                  <a-input v-model="row.table" aria-label="源表名" placeholder="源表名（区分大小写）" />
                  <a-select v-model="row.mode" aria-label="分布方式">
                    <a-option value="random">随机分布</a-option>
                    <a-option value="hash">哈希分布</a-option>
                    <a-option value="replicated">复制表</a-option>
                  </a-select>
                  <a-input-tag v-if="row.mode === 'hash'" v-model="row.columns" aria-label="哈希分布列"
                    placeholder="输入源列名，回车确认" allow-clear />
                  <a-button type="text" status="danger" @click="distributions.splice(i, 1)">移除</a-button>
                </div>
                <a-button size="small" @click="distributions.push({ table: '', mode: 'hash', columns: [] })">添加分布配置</a-button>
              </div>
            </a-form-item>
            <a-alert :type="dataMigrate.overwriteExisting ? 'warning' : 'info'" style="margin-bottom:16px">
              <template v-if="dataMigrate.content === 'data_only'">向已有表追加数据，按新增行数校验。重复执行可能导致数据重复。</template>
              <template v-else-if="dataMigrate.overwriteExisting">将删除并重建迁移范围内的目标同名表，已有数据会丢失。请先备份。</template>
              <template v-else>保留目标同名表并跳过冲突表。分区不能等价转换时将跳过该表。</template>
              请暂停两端写入及结构变更，直至迁移和校验结束。
              <template v-if="selectedSrc?.db_type === 'mysql'">触发器仅支持导出原文。</template>
              <template v-else-if="dataMigrate.content !== 'data_only'">无法保留自增行为时，迁移报告会说明原因。</template>
            </a-alert>
          </template>

          <template v-if="isMySQLNative">
            <a-form-item v-if="dataMigrate.content !== 'data_only'" label="目标同名表">
              <a-checkbox v-model="dataMigrate.overwriteExisting">删除后重建（默认关闭）</a-checkbox>
            </a-form-item>
            <a-alert :type="dataMigrate.overwriteExisting ? 'warning' : 'info'" style="margin-bottom:16px">
              <template v-if="dataMigrate.content === 'data_only'">向已有表追加数据，按新增行数核对。目标表存在 INSERT 触发器时跳过该表。</template>
              <template v-else-if="dataMigrate.overwriteExisting">将删除并重建迁移范围内的目标同名表。DROP TABLE 无法回滚，请先备份。</template>
              <template v-else>保留已有同名表，跳过冲突表。默认保留对象名大小写，视图请在视图迁移页单独选择。</template>
              复制数据仅支持 InnoDB。迁移和校验期间请暂停两端写入及结构变更。
            </a-alert>
          </template>

          <template v-if="isPGFamilyData">
            <a-form-item v-if="dataMigrate.content !== 'data_only'" label="目标同名表">
              <a-checkbox v-model="dataMigrate.overwriteExisting">删除后重建（默认关闭）</a-checkbox>
              <template #extra>关闭时保留目标同名表，跳过冲突表，继续迁移其他可执行表。</template>
            </a-form-item>
            <a-alert :type="dataMigrate.overwriteExisting ? 'warning' : 'info'" style="margin-bottom:16px">
              <template v-if="dataMigrate.content === 'data_only'">向目标已有表追加数据并校准相关序列。重复执行可能导致数据重复。</template>
              <template v-else-if="dataMigrate.overwriteExisting">所选目标同名表将被删除重建，已有数据会丢失。请先备份。</template>
              <template v-else>默认保留对象名大小写，新建对象归目标连接用户所有。视图请在视图迁移页单独选择。</template>
              迁移和校验期间请暂停两端写入及结构变更。
            </a-alert>
          </template>
          <template v-if="isMongoTarget">
            <a-form-item label="写入方式">
              <a-radio-group v-model="dataMigrate.mongoWriteMode" :disabled="dataMigrate.running">
                <a-radio value="protect">保护已有集合（默认）</a-radio>
                <a-radio value="append">追加文档</a-radio>
                <a-radio value="overwrite">覆盖集合</a-radio>
              </a-radio-group>
            </a-form-item>
            <a-alert :type="dataMigrate.mongoWriteMode === 'protect' ? 'info' : 'warning'">
              {{ mongoWriteModes[dataMigrate.mongoWriteMode].description }}
            </a-alert>
            <a-row :gutter="16" style="margin-top: 16px">
              <a-col :xs="24" :sm="12" :lg="6">
                <a-form-item label="每批行数">
                  <a-input-number v-model="dataMigrate.mongoPageSize" :min="1" :max="100000" :precision="0" :disabled="dataMigrate.running" style="width: 100%" />
                </a-form-item>
              </a-col>
              <a-col :xs="24" :sm="12" :lg="6">
                <a-form-item label="并行迁移表数">
                  <a-input-number v-model="dataMigrate.mongoMaxParallel" :min="1" :max="32" :precision="0" :disabled="dataMigrate.running" style="width: 100%" />
                </a-form-item>
              </a-col>
            </a-row>
            <div class="mongo-mapping">
              <p>每张表对应同名集合，每行写入一个文档，表名和字段名保留大小写。新集合仅有 _id 索引，不复制源索引、约束及视图。</p>
              <p>保留原主键列。单列主键直接作为 _id，联合主键按主键顺序生成 _id 子文档，无主键时生成 ObjectId。JSON 转为嵌套值，超出精度的数值保留为文本。</p>
              <p>请暂停源库与目标库的业务写入和结构变更，直至文档数量核对完成。</p>
            </div>
          </template>
          <!-- 高级设置 -->
          <a-collapse v-else class="migration-advanced">
            <a-collapse-item key="advanced">
              <template #header>
                高级设置<span v-if="dataSupportsTriggers && dataMigrate.migrateTriggers && dataMigrate.content !== 'data_only'" class="adv-section-note">· 已启用触发器迁移</span>
                <span v-if="charScaleOptions === null" class="adv-section-note" style="color: rgb(var(--danger-6))">· 字段长度放大倍数无效</span>
                <span v-else-if="(charScaleOptions.char_length_multiplier ?? 1) > 1" class="adv-section-note">· {{ charScaleOptions.scale_fixed_char ? 'VARCHAR 和 CHAR' : 'VARCHAR' }} × {{ charScaleOptions.char_length_multiplier }}</span>
              </template>
              <a-row :gutter="24" class="migration-advanced-grid">
                <!-- 左列：迁移参数与选项 -->
                <a-col :xs="24" :lg="12">
                  <div class="adv-section-title">迁移性能</div>
                  <a-form-item v-if="canSelectDamengWriteStrategy" label="达梦普通表写入方式">
                    <a-radio-group v-model="dataMigrate.damengWriteStrategy">
                      <a-radio value="batch">批量写入（默认）</a-radio>
                      <a-radio value="row">逐行写入</a-radio>
                    </a-radio-group>
                    <template #extra>每页仍作为一个事务提交。超长字段等不适合批量绑定的值在同一事务内逐行写入。</template>
                  </a-form-item>
                  <a-form-item v-if="canSelectMySQLReadStrategy" label="MySQL 普通表读取方式">
                    <a-radio-group v-model="dataMigrate.mysqlReadStrategy">
                      <a-radio value="offset">分页读取（OFFSET）</a-radio>
                      <a-radio value="stream">单次扫描（静态源库）</a-radio>
                    </a-radio-group>
                    <template #extra>单次扫描适用于已停写的源库或静态副本。复制数据时，每张普通表只扫描一次，分批写入目标库。请保持源数据不变，直到迁移和校验结束。<template v-if="isMySQLNative">分区表和无主键表始终使用单次扫描。</template></template>
                  </a-form-item>
                  <a-row :gutter="16">
                    <a-col :span="8">
                      <a-form-item :label="useOracleStream ? '每次提交行数' : streamsTableRows || isOscarDameng || isPGXugu || isPGFamilyData || isGBase8a ? '每批行数' : '每页行数'">
                        <a-input-number v-model="dataMigrate.pageSize" :min="1000" :max="500000" :step="1000" style="width: 100%" />
                      </a-form-item>
                    </a-col>
                    <a-col :span="8">
                      <a-form-item label="最大并发数">
                        <a-input-number v-model="dataMigrate.maxParallel" :min="1" :max="50" style="width: 100%" />
                      </a-form-item>
                    </a-col>
                    <a-col v-if="!isOscarDameng && !isPGXugu && !isPGFamilyData && !isGBase8a" :span="8">
                      <a-form-item :label="streamsTableRows ? '表内写入并发数' : '表内分页并发数'">
                        <a-input-number v-model="dataMigrate.intraTableParallel" :min="1" :max="20" style="width: 100%" />
                      </a-form-item>
                    </a-col>
                  </a-row>

                  <div class="adv-section-title">对象选项</div>
                  <a-row :gutter="16">
                    <a-col v-if="selectedDst?.db_type !== 'dameng' && selectedDst?.db_type !== 'oscar' && selectedDst?.db_type !== 'oracle'" :span="12">
                      <a-checkbox v-model="dataMigrate.lowerCaseNames" class="adv-check">对象名转小写</a-checkbox>
                    </a-col>
                    <a-col v-if="selectedDst?.db_type === 'oscar' || selectedDst?.db_type === 'oracle'" :span="12">
                      <span class="adv-check">{{ selectedDst?.db_type === 'oracle' ? 'Oracle' : 'Oscar' }} 对象名统一转大写</span>
                    </a-col>
                    <a-col v-if="!isDamengNative && !dataOmitsOwnerAndDistribution && (!isPGFamilyData || dataMigrate.content !== 'data_only')" :span="12">
                      <a-checkbox v-model="dataMigrate.changeOwner" :disabled="selectedDst?.db_type === 'oracle' || selectedDst?.db_type === 'sqlserver'" class="adv-check">更改对象 owner 为 Schema 同名角色</a-checkbox>
                    </a-col>
                    <a-col v-if="!isPGFamilyData && !isMySQLNative && !isGBase8a && !isDamengNative && !isOscarDameng && selectedDst?.db_type !== 'xugu'" :span="12">
                      <a-checkbox v-model="dataMigrate.charInLength" :disabled="selectedDst?.db_type === 'oracle' || selectedDst?.db_type === 'sqlserver'" class="adv-check">char 长度单位（CHAR）</a-checkbox>
                    </a-col>
                    <a-col v-if="!isPGFamilyData && !isMySQLNative && !isGBase8a && !isDamengNative && !isOscarDameng && selectedDst?.db_type !== 'xugu'" :span="12">
                      <a-checkbox :disabled="selectedDst?.db_type === 'sqlserver'" v-model="dataMigrate.useNvarchar2" class="adv-check">{{ selectedSrc?.db_type === 'oracle' && selectedDst?.db_type === 'dameng' ? '使用 NVARCHAR(n CHAR)' : '使用 nvarchar2' }}</a-checkbox>
                    </a-col>
                    <a-col v-if="canScaleCharLength" :span="24">
                      <CharLengthScale
                        v-model:multiplier="dataMigrate.charLengthMultiplier"
                        v-model:scale-fixed-char="dataMigrate.scaleFixedChar"
                        :conflict="dataMigrate.charInLength || dataMigrate.useNvarchar2"
                        :invalid="charScaleOptions === null"
                        :busy="dataMigrate.running"
                      />
                    </a-col>
                    <a-col v-if="!isDamengNative && !dataOmitsOwnerAndDistribution && !isPGFamilyData" :span="12">
                      <a-checkbox v-model="dataMigrate.distributed" :disabled="selectedDst?.db_type === 'oscar' || selectedDst?.db_type === 'oracle' || selectedDst?.db_type === 'sqlserver'" class="adv-check">分布式模式（GaussDB 建表时设置 HASH 分布键，唯一键按需使用 GSI）</a-checkbox>
                    </a-col>
                    <a-col v-if="!isGBase8a" :span="24">
                      <a-checkbox v-model="dataMigrate.validateData" :disabled="dataMigrate.content === 'schema_only' || selectedDst?.db_type === 'xugu'" class="adv-check">迁移后校验数据内容</a-checkbox>
                      <div v-if="selectedDst?.db_type === 'xugu'" class="adv-hint">虚谷目标在数据复制后核对行数，暂不支持逐行内容校验。</div>
                      <div v-else-if="dataMigrate.validateData" class="adv-hint">全量读取源库与目标库，比对数据内容并记录差异，会增加耗时。请停止两端业务写入，直至迁移与校验结束。</div>
                    </a-col>
                    <a-col v-if="isPGFamilyData" :span="24">
                      <a-checkbox v-model="dataMigrate.migrateRoutines" :disabled="dataMigrate.content === 'data_only'" class="adv-check">迁移函数和存储过程</a-checkbox>
                      <div v-if="dataMigrate.migrateRoutines" class="adv-hint">按函数或存储过程的完整签名区分重载。需要指定签名时，请使用对象迁移。</div>
                    </a-col>
                    <a-col v-if="dataSupportsTriggers && !isDamengNative" :span="24">
                      <a-checkbox v-model="dataMigrate.migrateTriggers" :disabled="dataMigrate.content === 'data_only'" class="adv-check">迁移所选表的触发器</a-checkbox>
                      <div v-if="dataMigrate.migrateTriggers" class="adv-hint">{{ triggerMigrationHint(selectedDst?.db_type, isPGFamilyData) }}</div>
                    </a-col>
                  </a-row>

                  <template v-if="!isDamengNative && !isOscarDameng && !isPGXugu && !isPGFamilyData && !isMySQLNative && !isGBase8a"><div class="adv-section-title">视图剥离模式名</div>
                  <a-input
                    v-model="dataMigrate.stripViewSchemas"
                    placeholder="逗号分隔，如 financeplatform_3.0, otherdb"
                    allow-clear
                  />
                  <div class="adv-hint">迁移视图时，从视图定义中去除这些模式名前缀（忽略大小写）。用于跨库引用导致目标库找不到 schema 的场景。</div></template>
                </a-col>

                <!-- 右列：连接池配置 -->
                <a-col :xs="24" :lg="12">
                  <div class="adv-section-title">连接池配置 <span class="adv-section-note">0 表示使用默认值</span></div>
                  <div class="adv-subtitle">源库连接池</div>
                  <a-row :gutter="16">
                    <a-col :span="8">
                      <a-form-item label="最大连接数">
                        <a-input-number v-model="dataMigrate.srcMaxOpenConns" :min="0" :max="500" placeholder="默认 50" style="width: 100%" />
                      </a-form-item>
                    </a-col>
                    <a-col :span="8">
                      <a-form-item label="最大空闲连接数">
                        <a-input-number v-model="dataMigrate.srcMaxIdleConns" :min="0" :max="500" placeholder="默认 25" style="width: 100%" />
                      </a-form-item>
                    </a-col>
                    <a-col :span="8">
                      <a-form-item label="连接生命周期（秒）">
                        <a-input-number v-model="dataMigrate.srcConnMaxLifetime" :min="0" placeholder="默认 3600" style="width: 100%" />
                      </a-form-item>
                    </a-col>
                  </a-row>
                  <div class="adv-subtitle">目标库连接池</div>
                  <a-row :gutter="16">
                    <a-col :span="8">
                      <a-form-item label="最大连接数" style="margin-bottom: 0">
                        <a-input-number v-model="dataMigrate.dstMaxOpenConns" :min="0" :max="500" placeholder="默认 50" style="width: 100%" />
                      </a-form-item>
                    </a-col>
                    <a-col :span="8">
                      <a-form-item label="最大空闲连接数" style="margin-bottom: 0">
                        <a-input-number v-model="dataMigrate.dstMaxIdleConns" :min="0" :max="500" placeholder="默认 25" style="width: 100%" />
                      </a-form-item>
                    </a-col>
                    <a-col :span="8">
                      <a-form-item label="连接生命周期（秒）" style="margin-bottom: 0">
                        <a-input-number v-model="dataMigrate.dstConnMaxLifetime" :min="0" placeholder="默认 3600" style="width: 100%" />
                      </a-form-item>
                    </a-col>
                  </a-row>
                </a-col>
              </a-row>
            </a-collapse-item>
          </a-collapse>

          </section>

          <MongoMigrationPanel v-if="dataMigrate.configExpanded && isMongoTarget && mongoCheck" :result="mongoCheck" />
          <DamengNativePreflightPanel v-if="dataMigrate.configExpanded && isDamengNative" :result="nativeCheck" :busy="nativeCheckBusy" :disabled="dataMigrate.running || databaseSelectionBlocked('data')" @check="runNativeCheck" />
          <PGPreflightPanel v-if="(dataMigrate.configExpanded || pgTaskSummaries.data) && isPGPreflightSelection('data')" :target-type="pgTargetType('data')"
            :result="pgTaskSummaries.data ? (pgTaskSummaries.data.preflight ?? pgTaskSummaries.data.preview) : pgChecks.data"
            :compact="!!pgTaskSummaries.data && (!pgTaskSummaries.data.preflight || preflightCanStart(pgTaskSummaries.data.preflight))"
            :summary-source="pgTaskSummaries.data?.preflight ? 'report' : 'page'"
            :excluded="pgExclusions.data" :busy="pgBusy.data" :disabled="dataMigrate.running || databaseSelectionBlocked('data') || (isPGFamilyData && (!canStartMigration || !dataMigrate.dstSchema))"
            @view-report="showPGTaskResult('data', 'report')" @view-logs="showPGTaskResult('data', 'logs')"
            @check="runPGCheck('data')" @exclude="excludePGObject('data', $event)" @restore="restorePGObject('data', $event)" />
          <section ref="dataResultsSection" tabindex="-1" v-if="dataMigrate.running || dataMigrate.logs.length || dataMigrate.currentJobId || partitionCheckIssues" class="migration-surface migration-results">
            <PartitionPreflightPanel v-if="dataMigrate.configExpanded && partitionCheckIssues" :result="partitionCheckIssues" :structure-preview="isDamengDataPreflight" />
            <a-tabs v-model:active-key="dataMigrateResultTab" :destroy-on-hide="false" :lazy-load="false">
              <template #extra>
                <a-button v-if="dataMigrateResultTab === 'logs' && dataMigrate.logs.length" size="small" @click="copyLogs">复制日志</a-button>
              </template>
              <a-tab-pane key="logs" title="执行日志">
                <a-empty v-if="!dataMigrate.logs.length" description="等待迁移日志…" />
                <!-- 日志区 -->
                <div v-show="dataMigrate.logs.length">
                  <div ref="logContainer" class="migration-log-container">
                    <div
                      v-for="(line, i) in dataMigrate.logs"
                      :key="i"
                      :class="getLogClass(line)"
                      class="log-line"
                    >{{ line }}</div>
                  </div>
                </div>
              </a-tab-pane>
              <a-tab-pane v-if="dataMigrate.finished && dataMigrate.currentJobId" key="report" title="迁移报告">
                <!-- 迁移报告 -->
                <div v-if="dataMigrate.finished && dataMigrate.currentJobId">
                  <MigrationReportPanel ref="dataReportPanel" :disable-repair="isGBase8a" :key="dataMigrate.currentJobId" :jobID="dataMigrate.currentJobId" compact-partition-records @loaded="(jobID, report) => onPGReportLoaded('data', jobID, report)" />
                </div>
              </a-tab-pane>
            </a-tabs>
          </section>
          <!-- 操作按钮 -->
          <MigrationActionBar :status="executionStatus('data')" :busy="dataMigrate.running">
            <a-button
              v-if="isDamengDataPreflight || isPGXugu || isSQLServerMySQL || isMySQLNative || isGBase8a || isMongoTarget || isOracleGaussDB || canScaleCharLength || canRestrictTableDrop"
              :disabled="!canStartMigration"
              :loading="pgBusy.data"
              @click="runPGCheck('data')"
            >{{ partitionCheckIssues || mongoCheck ? '重新预检' : '运行预检' }}</a-button>
            <a-button
              type="primary"
              :disabled="!canStartMigration"
              :loading="dataMigrate.running"
              @click="requestDataMigration"
            >开始迁移</a-button>
            <a-button
              v-if="dataMigrate.running && dataMigrate.currentJobId"
              status="danger"
              @click="cancelDataMigration"
            >停止迁移</a-button>
            <a-button
              v-if="dataMigrate.finished"
              @click="resetDataMigration"
            >重新迁移</a-button>
          </MigrationActionBar>

        </a-form>
      </a-tab-pane>

      <a-tab-pane key="incremental" title="增量迁移">
        <IncrementalMigrationPanel :connections="connections" />
      </a-tab-pane>

      <a-tab-pane key="view-migrate" title="视图迁移">
        <a-form :model="viewMigrate" :disabled="assessmentLoading" layout="vertical" class="migration-form">
          <a-alert v-if="taskScopes.views && viewMigrate.configExpanded" :type="scopeChanged('views') ? 'warning' : 'info'">
            {{ scopeChanged('views') ? '当前库或 Schema 与原评估范围不同，请按当前选择重新核对。' : '已带入评估范围。' }}
            本页签的库和 Schema 仅用于本次迁移，不修改已保存连接。
          </a-alert>
          <MigrationConfigSummary
            v-if="configSummaries.views"
            v-model:expanded="viewMigrate.configExpanded"
            v-bind="configSummaries.views"
          />
          <!-- 源库 / 目标库选择 -->
          <div v-show="viewMigrate.configExpanded" class="migration-connections migration-connections-compact">
            <div class="migration-connection-side">
              <a-card class="conn-card">
                <div class="conn-card-header">
                  <span class="connection-heading"><icon-storage aria-hidden="true" />源库</span>
                  <MigrationDbTypeTag :db-type="vmSelectedSrc?.db_type" />
                </div>
                <div class="migration-connection-selectors">
                  <a-select
                    v-model="srcEnvFilter"
                    placeholder="按环境筛选"
                    style="width: 100%"
                    allow-clear
                  >
                    <template #prefix><span class="migration-select-label">环境</span></template>
                    <a-option v-for="e in envHistory" :key="e" :value="e" :label="e" />
                  </a-select>
                  <a-select
                    v-model="viewMigrate.srcConnId"
                    :disabled="migrationContextLocked('views')"
                    placeholder="选择源库连接"
                    style="width: 100%"
                    allow-search
                    @change="(val) => { vmCheckPairSupport(); vmLoadSrcDatabases(val as number) }"
                  >
                    <template #prefix><span class="migration-select-label">连接</span></template>
                    <a-option v-for="c in srcConnections" :key="c.id" :value="c.id" :label="c.name">
                      <a-tag :color="getDbTypeColor(c.db_type)" size="small" style="margin-right:6px">{{ getDbTypeLabel(c.db_type) }}</a-tag>{{ c.name }}
                    </a-option>
                  </a-select>
                </div>
                <div v-if="vmSelectedSrc" class="conn-meta">
                  <span class="conn-meta-item"><span class="conn-meta-label">地址</span>{{ vmSelectedSrc.host }}:{{ vmSelectedSrc.port }}</span>
                  <span v-if="!taskScopes.views && vmSelectedSrc.database && !supportsDatabaseEditing(vmSelectedSrc.db_type)" class="conn-meta-item"><span class="conn-meta-label">{{ vmSelectedSrc.db_type === 'oracle' ? 'Service Name' : '数据库' }}</span>{{ vmSelectedSrc.database }}</span>
                  <span class="conn-meta-item"><span class="conn-meta-label">账号</span>{{ vmSelectedSrc.username }}</span>
                </div>
                <MigrationScopeFields v-if="taskScopes.views" :endpoint="taskScopes.views.src" label="源端" :disabled="migrationContextLocked('views')" />
                <DatabaseNameEditor v-else :connection="vmSelectedSrc" :disabled="migrationContextLocked('views')" />
                <div v-if="!taskScopes.views && sourceUsesSchema(vmSelectedSrc)" class="migration-schema-field migration-schema-control">
                  <a-select
                    v-model="viewMigrate.srcDatabase"
                    :disabled="migrationContextLocked('views')"
                    placeholder="选择 Schema"
                    class="migration-schema-select"
                    allow-search
                    @change="vmLoadViews"
                  >
                    <template #prefix><span class="migration-select-label">源 Schema</span></template>
                    <a-option v-for="db in viewMigrate.srcDatabases" :key="db" :value="db" :label="db" />
                  </a-select>
                  <SchemaRefreshButton
                    side="source"
                    :loading="schemaListLoading('views', 'source')"
                    :disabled="migrationContextLocked('views') || databaseSelectionBlocked('views')"
                    @refresh="refreshSchemas('views', 'source')"
                  />
                </div>
              </a-card>
            </div>
            <div class="migration-connection-arrow">
              <icon-arrow-right />
            </div>
            <div class="migration-connection-side">
              <a-card class="conn-card">
                <div class="conn-card-header">
                  <span class="connection-heading connection-heading-target"><icon-storage aria-hidden="true" />目标库</span>
                  <MigrationDbTypeTag :db-type="vmSelectedDst?.db_type" />
                </div>
                <div class="migration-connection-selectors">
                  <a-select
                    v-model="dstEnvFilter"
                    placeholder="按环境筛选"
                    style="width: 100%"
                    allow-clear
                  >
                    <template #prefix><span class="migration-select-label">环境</span></template>
                    <a-option v-for="e in envHistory" :key="e" :value="e" :label="e" />
                  </a-select>
                  <a-select
                    v-model="viewMigrate.dstConnId"
                    :disabled="migrationContextLocked('views')"
                    placeholder="选择目标库连接"
                    style="width: 100%"
                    allow-search
                    @change="(val) => { vmCheckPairSupport(); vmLoadDstSchemas(val as number) }"
                  >
                    <template #prefix><span class="migration-select-label">连接</span></template>
                    <a-option v-for="c in viewTargetConnections" :key="c.id" :value="c.id" :label="c.name">
                      <a-tag :color="getDbTypeColor(c.db_type)" size="small" style="margin-right:6px">{{ getDbTypeLabel(c.db_type) }}</a-tag>{{ c.name }}
                    </a-option>
                  </a-select>
                </div>
                <div v-if="vmSelectedDst" class="conn-meta">
                  <span class="conn-meta-item"><span class="conn-meta-label">地址</span>{{ vmSelectedDst.host }}:{{ vmSelectedDst.port }}</span>
                  <span v-if="!taskScopes.views && !supportsDatabaseEditing(vmSelectedDst.db_type)" class="conn-meta-item"><span class="conn-meta-label">{{ vmSelectedDst.db_type === 'oracle' ? 'Service Name' : '数据库' }}</span>{{ targetDatabaseName(vmSelectedDst, viewMigrate.dstSchema) }}</span>
                  <span class="conn-meta-item"><span class="conn-meta-label">账号</span>{{ vmSelectedDst.username }}</span>
                </div>
                <template v-if="taskScopes.views">
                  <MigrationScopeFields :endpoint="taskScopes.views.dst" label="目标端" :disabled="migrationContextLocked('views')" />
                  <a-alert v-if="taskScopes.views.targetError()" type="warning">{{ taskScopes.views.targetError() }}</a-alert>
                </template>
                <DatabaseNameEditor v-else :connection="vmSelectedDst" :disabled="migrationContextLocked('views')" />
                <div v-if="!taskScopes.views && viewMigrate.dstConnId && vmSelectedDst?.db_type !== 'mysql' && vmSelectedDst?.db_type !== 'gbase8a'" class="migration-schema-field">
                  <div class="migration-schema-control">
                    <a-select
                      v-model="viewMigrate.dstSchema"
                      :disabled="migrationContextLocked('views')"
                      :placeholder="vmSelectedDst?.db_type === 'oracle' ? '留空使用当前登录用户' : '请选择目标 Schema'"
                      :allow-clear="vmSelectedDst?.db_type === 'oracle'"
                      class="migration-schema-select"
                      allow-search
                    >
                      <template #prefix><span class="migration-select-label">目标 Schema</span></template>
                      <a-option v-for="s in viewMigrate.dstSchemas" :key="s" :value="s" :label="s" />
                    </a-select>
                    <SchemaRefreshButton
                      side="target"
                      :loading="schemaListLoading('views', 'target')"
                      :disabled="migrationContextLocked('views') || databaseSelectionBlocked('views')"
                      @refresh="refreshSchemas('views', 'target')"
                    />
                    <a-tooltip :trigger="['hover', 'focus']">
                      <template #content>
                        <span v-if="vmSelectedDst?.db_type === 'oracle'">Schema 为已有 Oracle 用户，留空使用当前登录用户；连接中的数据库为 Service Name。请确保该用户具备创建对象的权限。</span>
                        <span v-else-if="vmSelectedDst?.db_type === 'sqlserver'">Schema 属于上方已保存的数据库，默认 dbo。请确保目标 Schema 具备创建对象的权限。</span>
                        <span v-else>请确保目标 Schema 拥有创建对象的权限，否则请在目标数据库中自行处理模式权限后再执行迁移。</span>
                      </template>
                      <button type="button" class="migration-field-help" aria-label="目标 Schema 说明">
                        <icon-info-circle aria-hidden="true" />
                      </button>
                    </a-tooltip>
                  </div>
                </div>
              </a-card>
            </div>
          </div>

          <!-- 不支持提示 -->
          <a-alert v-if="viewMigrate.configExpanded && vmSelectedSrc?.db_type === 'sqlserver' && vmSelectedDst?.db_type === 'dameng'" type="info" style="margin-bottom: 12px">
              仅迁移 {{ taskScopes.views ? taskScopes.views.src.schema || '所选 Schema' : 'dbo' }} 对象，达梦对象名统一大写。不兼容类型、精度和对象会在写入前报错；不自动降级。迁移期间请暂停源表写入。
            </a-alert>
            <a-alert
            v-if="viewMigrate.unsupportedMsg"
            type="error"
            style="margin-bottom: 16px"
          >
            {{ viewMigrate.unsupportedMsg }}
          </a-alert>

          <section v-show="viewMigrate.configExpanded" class="migration-surface migration-settings">
            <div class="migration-section-heading"><h3>视图选择</h3></div>
          <!-- 视图选择 -->
          <a-spin :loading="viewMigrate.loadingViews" style="display:block">
            <div v-if="viewMigrate.views.length > 0" style="margin-bottom: 16px">
              <a-space style="margin-bottom: 8px" wrap>
                <a-input
                  v-model="viewMigrate.search"
                  placeholder="搜索视图名"
                  allow-clear
                  style="width: 240px"
                >
                  <template #prefix><icon-search /></template>
                </a-input>
                <a-button size="small" @click="vmSelectAllFiltered">全选当前结果</a-button>
                <a-button size="small" @click="vmClearSelection">清空选择</a-button>
                <span style="font-size: 12px; color: var(--color-text-3)">
                  已选 {{ viewMigrate.selected.length }} / 共 {{ viewMigrate.views.length }}
                </span>
              </a-space>
              <a-table
                :data="vmFilteredRows"
                row-key="name"
                :pagination="{ pageSize: 15, showTotal: true }"
                :scroll="{ y: 360 }"
                size="small"
                :row-selection="{ type: 'checkbox', showCheckedAll: true }"
                v-model:selected-keys="viewMigrate.selected"
              >
                <template #columns>
                  <a-table-column title="视图名" data-index="name" />
                </template>
              </a-table>
            </div>
            <a-empty v-else-if="viewMigrate.srcConnId && !viewMigrate.loadingViews" description="该连接下没有视图，或所选数据库不含视图" />
          </a-spin>

          <!-- 高级设置 -->
          <a-collapse class="migration-advanced">
            <a-collapse-item key="advanced" header="高级设置">
              <div class="adv-section-title">对象选项</div>
              <a-row :gutter="16">
                <a-col v-if="vmSelectedDst?.db_type !== 'dameng' && vmSelectedDst?.db_type !== 'oscar' && vmSelectedDst?.db_type !== 'oracle'" :span="12">
                  <a-checkbox v-model="viewMigrate.lowerCaseNames" class="adv-check">对象名转小写</a-checkbox>
                </a-col>
                <a-col v-if="vmSelectedDst?.db_type === 'oscar' || vmSelectedDst?.db_type === 'oracle'" :span="12">
                  <span class="adv-check">{{ vmSelectedDst?.db_type === 'oracle' ? 'Oracle' : 'Oscar' }} 对象名统一转大写</span>
                </a-col>
                <a-col v-if="!viewOmitsOwner" :span="12">
                  <a-checkbox v-model="viewMigrate.changeOwner" :disabled="vmSelectedDst?.db_type === 'oracle' || vmSelectedDst?.db_type === 'sqlserver'" class="adv-check">更改对象 owner 为 Schema 同名角色</a-checkbox>
                </a-col>
              </a-row>
              <template v-if="!viewPGXugu && !isPGFamilyViews && !isGBase8aViews">
                <div class="adv-section-title">视图剥离模式名</div>
                <a-input
                  v-model="viewMigrate.stripViewSchemas"
                  placeholder="逗号分隔，如 financeplatform_3.0, otherdb"
                  allow-clear
                />
                <div class="adv-hint">从视图定义中去除这些模式名前缀（忽略大小写）。用于跨库引用导致目标库找不到 schema 的场景。</div>
              </template>
            </a-collapse-item>
          </a-collapse>

          </section>

          <a-alert v-if="viewMigrate.configExpanded && isGBase8aViews" type="info">
            仅迁移所选视图。请先迁移依赖表，并同时选择尚未迁移的依赖视图。
            <template v-if="vmSelectedSrc?.db_type !== 'mysql'">仅支持基础查询视图，请在预检中查看无法转换的 SQL。</template>
          </a-alert>
          <a-alert v-if="viewMigrate.configExpanded && isMySQLNativeViews" type="info">仅迁移所选视图，保留目标同名对象。请先迁移依赖表，并同时选择尚未迁移的依赖视图。视图的 DEFINER 使用目标连接账号。</a-alert>
          <PartitionPreflightPanel v-if="viewMigrate.configExpanded && (isMySQLNativeViews || isGBase8aViews) && pgChecks.views?.partition_preflight" :result="pgChecks.views.partition_preflight" />
          <PGPreflightPanel v-if="viewMigrate.configExpanded && isPGPreflightSelection('views')" :target-type="pgTargetType('views')" :result="pgChecks.views" :excluded="pgExclusions.views" :busy="pgBusy.views" :disabled="viewMigrate.running || databaseSelectionBlocked('views') || (isPGFamilyViews && !vmCanMigrate)"
            @check="runPGCheck('views')" @exclude="excludePGObject('views', $event)" @restore="restorePGObject('views', $event)" />

          <CompatibilityFunctionsPanel v-for="group in vmCompatibilityGroups" :key="group.key" :report="group.report" :kind="group.kind" />
          <!-- 结果 -->
          <div v-if="viewMigrate.results.length > 0 || viewMigrate.jobId" class="migration-surface migration-results">
            <div class="migration-section-heading">
              <h3>迁移结果</h3>
              <router-link v-if="viewMigrate.jobId" :to="`/history/data/${encodeURIComponent(viewMigrate.jobId)}#object-repair`">查看报告与对象修复</router-link>
            </div>
            <a-tabs v-if="viewMigrate.results.length" :key="viewMigrate.jobId" :destroy-on-hide="false">
              <a-tab-pane v-if="vmFailCount" key="failed" :title="'失败 ' + vmFailCount">
                <MigrationFailureList :views="viewMigrate.results" :disable-repair="isGBase8aViews" />
              </a-tab-pane>
              <a-tab-pane v-if="vmSuccessRows.length" key="success" :title="'成功 ' + vmSuccessRows.length">
                <a-table
                  :data="vmSuccessRows"
                  row-key="name"
                  :pagination="{ pageSize: 10, showTotal: true }"
                  :scroll="{ y: 360 }"
                  size="small"
                >
                  <template #columns>
                    <a-table-column title="视图名" data-index="name" />
                  </template>
                </a-table>
              </a-tab-pane>
            </a-tabs>
            <a-empty v-else description="暂无视图执行明细" />
          </div>
        <!-- 操作按钮 -->
          <MigrationActionBar :status="viewMigrate.running ? '正在迁移视图' : (viewMigrate.results.length || viewMigrate.jobId) ? '执行已结束，请查看结果' : '配置完成后可开始迁移'" :busy="viewMigrate.running">
            <a-button v-if="isMySQLNativeViews || isGBase8aViews" :disabled="!vmCanMigrate" :loading="pgBusy.views" @click="runPGCheck('views')">
              {{ pgChecks.views ? '重新预检' : '运行预检' }}
            </a-button>
            <a-button
              type="primary"
              :disabled="!vmCanMigrate"
              :loading="viewMigrate.running"
              v-if="viewMigrate.configExpanded"
              @click="handleMigrateViews"
            >开始迁移视图</a-button>
            <a-button v-else @click="viewMigrate.configExpanded = true">重新配置</a-button>
          </MigrationActionBar>

        </a-form>
      </a-tab-pane>

      <a-tab-pane key="object-migrate" title="对象迁移">
        <a-form :model="objMigrate" layout="vertical" class="migration-form">
          <MigrationConfigSummary
            v-if="configSummaries.objects"
            v-model:expanded="objMigrate.configExpanded"
            v-bind="configSummaries.objects"
          />
          <!-- 源库 / 目标库选择 -->
          <div v-show="objMigrate.configExpanded" class="migration-connections migration-connections-compact">
            <div class="migration-connection-side">
              <a-card class="conn-card">
                <div class="conn-card-header">
                  <span class="connection-heading"><icon-storage aria-hidden="true" />源库</span>
                  <MigrationDbTypeTag :db-type="omSelectedSrc?.db_type" />
                </div>
                <div class="migration-connection-selectors">
                  <a-select
                    v-model="srcEnvFilter"
                    placeholder="按环境筛选"
                    style="width: 100%"
                    allow-clear
                  >
                    <template #prefix><span class="migration-select-label">环境</span></template>
                    <a-option v-for="e in envHistory" :key="e" :value="e" :label="e" />
                  </a-select>
                  <a-select
                    v-model="objMigrate.srcConnId"
                    :disabled="migrationContextLocked('objects')"
                    placeholder="选择源库连接"
                    style="width: 100%"
                    allow-search
                    @change="(val) => { omCheckPairSupport(); omLoadSrcDatabases(val as number) }"
                  >
                    <template #prefix><span class="migration-select-label">连接</span></template>
                    <a-option v-for="c in srcConnections" :key="c.id" :value="c.id" :label="c.name">
                      <a-tag :color="getDbTypeColor(c.db_type)" size="small" style="margin-right:6px">{{ getDbTypeLabel(c.db_type) }}</a-tag>{{ c.name }}
                    </a-option>
                  </a-select>
                </div>
                <div v-if="omSelectedSrc" class="conn-meta">
                  <span class="conn-meta-item"><span class="conn-meta-label">地址</span>{{ omSelectedSrc.host }}:{{ omSelectedSrc.port }}</span>
                  <span v-if="omSelectedSrc.database && !supportsDatabaseEditing(omSelectedSrc.db_type)" class="conn-meta-item"><span class="conn-meta-label">{{ omSelectedSrc.db_type === 'oracle' ? 'Service Name' : '数据库' }}</span>{{ omSelectedSrc.database }}</span>
                  <span class="conn-meta-item"><span class="conn-meta-label">账号</span>{{ omSelectedSrc.username }}</span>
                </div>
                <DatabaseNameEditor :connection="omSelectedSrc" :disabled="migrationContextLocked('objects')" />
                <div v-if="sourceUsesSchema(omSelectedSrc)" class="migration-schema-field migration-schema-control">
                  <a-select
                    v-model="objMigrate.srcDatabase"
                    :disabled="migrationContextLocked('objects')"
                    placeholder="选择 Schema"
                    class="migration-schema-select"
                    allow-search
                    @change="omLoadTables"
                  >
                    <template #prefix><span class="migration-select-label">源 Schema</span></template>
                    <a-option v-for="db in objMigrate.srcDatabases" :key="db" :value="db" :label="db" />
                  </a-select>
                  <SchemaRefreshButton
                    side="source"
                    :loading="schemaListLoading('objects', 'source')"
                    :disabled="migrationContextLocked('objects') || databaseSelectionBlocked('objects')"
                    @refresh="refreshSchemas('objects', 'source')"
                  />
                </div>
              </a-card>
            </div>
            <div class="migration-connection-arrow">
              <icon-arrow-right />
            </div>
            <div class="migration-connection-side">
              <a-card class="conn-card">
                <div class="conn-card-header">
                  <span class="connection-heading connection-heading-target"><icon-storage aria-hidden="true" />目标库</span>
                  <MigrationDbTypeTag :db-type="omSelectedDst?.db_type" />
                </div>
                <div class="migration-connection-selectors">
                  <a-select
                    v-model="dstEnvFilter"
                    placeholder="按环境筛选"
                    style="width: 100%"
                    allow-clear
                  >
                    <template #prefix><span class="migration-select-label">环境</span></template>
                    <a-option v-for="e in envHistory" :key="e" :value="e" :label="e" />
                  </a-select>
                  <a-select
                    v-model="objMigrate.dstConnId"
                    :disabled="migrationContextLocked('objects')"
                    placeholder="选择目标库连接"
                    style="width: 100%"
                    allow-search
                    @change="(val) => { omCheckPairSupport(); omLoadDstSchemas(val as number) }"
                  >
                    <template #prefix><span class="migration-select-label">连接</span></template>
                    <a-option v-for="c in pgConnections" :key="c.id" :value="c.id" :label="c.name">
                      <a-tag :color="getDbTypeColor(c.db_type)" size="small" style="margin-right:6px">{{ getDbTypeLabel(c.db_type) }}</a-tag>{{ c.name }}
                    </a-option>
                  </a-select>
                </div>
                <div v-if="omSelectedDst" class="conn-meta">
                  <span class="conn-meta-item"><span class="conn-meta-label">地址</span>{{ omSelectedDst.host }}:{{ omSelectedDst.port }}</span>
                  <span v-if="!supportsDatabaseEditing(omSelectedDst.db_type)" class="conn-meta-item"><span class="conn-meta-label">{{ omSelectedDst.db_type === 'oracle' ? 'Service Name' : '数据库' }}</span>{{ targetDatabaseName(omSelectedDst, objMigrate.dstSchema) }}</span>
                  <span class="conn-meta-item"><span class="conn-meta-label">账号</span>{{ omSelectedDst.username }}</span>
                </div>
                <DatabaseNameEditor :connection="omSelectedDst" :disabled="migrationContextLocked('objects')" />
                <div v-if="objMigrate.dstConnId && omSelectedDst?.db_type !== 'mysql' && omSelectedDst?.db_type !== 'gbase8a'" class="migration-schema-field">
                  <div class="migration-schema-control">
                    <a-select
                      v-model="objMigrate.dstSchema"
                      :disabled="migrationContextLocked('objects')"
                      :placeholder="omSelectedDst?.db_type === 'oracle' ? '留空使用当前登录用户' : '请选择目标 Schema'"
                      :allow-clear="omSelectedDst?.db_type === 'oracle'"
                      class="migration-schema-select"
                      allow-search
                    >
                      <template #prefix><span class="migration-select-label">目标 Schema</span></template>
                      <a-option v-for="s in objMigrate.dstSchemas" :key="s" :value="s" :label="s" />
                    </a-select>
                    <SchemaRefreshButton
                      side="target"
                      :loading="schemaListLoading('objects', 'target')"
                      :disabled="migrationContextLocked('objects') || databaseSelectionBlocked('objects')"
                      @refresh="refreshSchemas('objects', 'target')"
                    />
                    <a-tooltip :trigger="['hover', 'focus']">
                      <template #content>
                        目标 Schema 需具备创建对象的权限。<template v-if="omNeedsTables">请先迁移目标表及引用表。</template><template v-else>仅迁移例程时无需选择表，预检会核对所需依赖。</template>
                      </template>
                      <button type="button" class="migration-field-help" aria-label="目标 Schema 说明">
                        <icon-info-circle aria-hidden="true" />
                      </button>
                    </a-tooltip>
                  </div>
                  <p v-if="omNeedsTables" class="schema-object-tip"><icon-info-circle />请先迁移目标表及引用表</p>
                </div>
              </a-card>
            </div>
          </div>

          <!-- 不支持提示 -->
          <a-alert v-if="objMigrate.configExpanded && omSelectedSrc?.db_type === 'sqlserver' && omSelectedDst?.db_type === 'dameng'" type="info" style="margin-bottom: 12px">
              仅迁移 dbo 对象，达梦对象名统一大写。不兼容类型、精度和对象会在写入前报错；不自动降级。迁移期间请暂停源表写入。
            </a-alert>
            <a-alert
            v-if="objMigrate.unsupportedMsg"
            type="error"
            style="margin-bottom: 16px"
          >
            {{ objMigrate.unsupportedMsg }}
          </a-alert>

          <section v-show="objMigrate.configExpanded" class="migration-surface migration-settings">
            <div class="migration-section-heading"><h3>对象选择</h3></div>
          <!-- 对象类型选择 -->
          <a-form-item label="迁移对象类型" style="margin-bottom: 16px">
            <a-checkbox-group v-model="objMigrate.objects" class="migration-object-options">
              <a-checkbox v-for="opt in objectTypeOptions" :key="opt.value" :value="opt.value">{{ opt.label }}</a-checkbox>
            </a-checkbox-group>
          </a-form-item>

          <a-alert v-if="objMigrate.objects.includes('triggers')" type="info">{{ triggerMigrationHint(omSelectedDst?.db_type, isPGFamilyObjects) }}</a-alert>

          <a-form-item v-if="omRoutineKinds.length" :label="isGBase8aObjects ? '函数和存储过程名称' : '函数和存储过程签名'">
            <a-select v-model="objMigrate.routineNames" :loading="objMigrate.loadingRoutines"
              :disabled="migrationContextLocked('objects') || !objMigrate.srcDatabase"
              multiple allow-search allow-clear :placeholder="isGBase8aObjects ? '选择源库例程名，可多选' : '按完整签名选择，可选多个重载'">
              <a-option v-for="signature in objMigrate.routines" :key="signature" :value="signature">{{ signature }}</a-option>
            </a-select>
            <template #extra>{{ isGBase8aObjects ? '按名称和所选类型迁移。若同时勾选函数和存储过程，将迁移该名称下的两类对象。' : '仅迁移勾选的签名。' }}单独迁移函数或存储过程时，无需选表。</template>
          </a-form-item>

          <!-- 表选择 -->
          <a-spin v-if="omNeedsTables" :loading="objMigrate.loadingTables" style="display:block">
            <div v-if="objMigrate.tables.length > 0" style="margin-bottom: 16px">
              <a-space style="margin-bottom: 8px" wrap>
                <a-input
                  v-model="objMigrate.search"
                  placeholder="搜索表名"
                  allow-clear
                  style="width: 240px"
                >
                  <template #prefix><icon-search /></template>
                </a-input>
                <a-button size="small" @click="omSelectAllFiltered">全选当前结果</a-button>
                <a-button size="small" @click="omClearSelection">清空选择</a-button>
                <span style="font-size: 12px; color: var(--color-text-3)">
                  已选 {{ objMigrate.selected.length }} / 共 {{ objMigrate.tables.length }}
                </span>
              </a-space>
              <a-table
                :data="omFilteredRows"
                row-key="name"
                :pagination="{ pageSize: 15, showTotal: true }"
                :scroll="{ y: 360 }"
                size="small"
                :row-selection="{ type: 'checkbox', showCheckedAll: true }"
                v-model:selected-keys="objMigrate.selected"
              >
                <template #columns>
                  <a-table-column title="表名" data-index="name" />
                </template>
              </a-table>
            </div>
            <a-empty v-else-if="objMigrate.srcConnId && !objMigrate.loadingTables" description="该连接下没有表，或所选数据库不含表" />
          </a-spin>

          <!-- 手动输入表名 -->
          <a-form-item v-if="omNeedsTables" label="手动追加表名（可选）" style="max-width: 560px; margin-bottom: 16px">
            <a-input
              v-model="objMigrate.manualTables"
              placeholder="逗号分隔表名，与上方勾选合并去重"
              allow-clear
            />
            <template #extra>
              表名需与源库原始大小写一致；将与表格勾选的表合并后一并迁移。
            </template>
          </a-form-item>

          <!-- 高级设置 -->
          <a-collapse class="migration-advanced">
            <a-collapse-item key="advanced" header="高级设置">
              <div class="adv-section-title">对象选项</div>
              <a-row :gutter="16">
                <a-col v-if="omSelectedDst?.db_type !== 'dameng' && omSelectedDst?.db_type !== 'oscar' && omSelectedDst?.db_type !== 'oracle'" :span="12">
                  <a-checkbox v-model="objMigrate.lowerCaseNames" class="adv-check">对象名转小写</a-checkbox>
                </a-col>
                <a-col v-if="omSelectedDst?.db_type === 'oscar' || omSelectedDst?.db_type === 'oracle'" :span="12">
                  <span class="adv-check">{{ omSelectedDst?.db_type === 'oracle' ? 'Oracle' : 'Oscar' }} 对象名统一转大写</span>
                </a-col>
                <a-col v-if="!objectOmitsOwnerAndDistribution" :span="12">
                  <a-checkbox v-model="objMigrate.changeOwner" :disabled="omSelectedDst?.db_type === 'oracle' || omSelectedDst?.db_type === 'sqlserver'" class="adv-check">更改对象 owner 为 Schema 同名角色</a-checkbox>
                </a-col>
                <a-col v-if="!objectOmitsOwnerAndDistribution && !isPGFamilyObjects" :span="12">
                  <a-checkbox v-model="objMigrate.distributed" :disabled="omSelectedDst?.db_type === 'oscar' || omSelectedDst?.db_type === 'oracle' || omSelectedDst?.db_type === 'sqlserver'" class="adv-check">GaussDB 分布式（按实际分布键选择普通索引或 GSI）</a-checkbox>
                </a-col>
              </a-row>
            </a-collapse-item>
          </a-collapse>

          </section>

          <PartitionPreflightPanel v-if="objMigrate.configExpanded && (isMySQLNativeObjects || isGBase8aObjects) && pgChecks.objects?.partition_preflight" :result="pgChecks.objects.partition_preflight" />
          <PGPreflightPanel v-if="(objMigrate.configExpanded || pgTaskSummaries.objects) && isPGPreflightSelection('objects')" :target-type="pgTargetType('objects')"
            :result="pgTaskSummaries.objects ? (pgTaskSummaries.objects.preflight ?? pgTaskSummaries.objects.preview) : pgChecks.objects"
            :compact="!!pgTaskSummaries.objects" :summary-source="pgTaskSummaries.objects?.preflight ? 'report' : 'page'"
            :excluded="pgExclusions.objects" :busy="pgBusy.objects" :disabled="objMigrate.running || databaseSelectionBlocked('objects') || (isPGFamilyObjects && !omCanMigrate)"
            @view-report="showPGTaskResult('objects', 'report')" @view-logs="showPGTaskResult('objects', 'logs')"
            @check="runPGCheck('objects')" @exclude="excludePGObject('objects', $event)" @restore="restorePGObject('objects', $event)" />

          <section ref="objectsResultsSection" tabindex="-1" v-if="objMigrate.running || objMigrate.logs.length || objMigrate.currentJobId" class="migration-surface migration-results">
            <a-tabs v-model:active-key="objMigrateResultTab" :destroy-on-hide="false" :lazy-load="false">
              <template #extra>
                <a-button v-if="objMigrateResultTab === 'logs' && objMigrate.logs.length" size="small" @click="copyObjLogs">复制日志</a-button>
              </template>
              <a-tab-pane key="logs" title="执行日志">
                <a-empty v-if="!objMigrate.logs.length" description="等待迁移日志…" />
                <!-- 日志区 -->
                <div v-show="objMigrate.logs.length">
                  <div ref="objLogContainer" class="migration-log-container">
                    <div
                      v-for="(line, i) in objMigrate.logs"
                      :key="i"
                      :class="getLogClass(line)"
                      class="log-line"
                    >{{ line }}</div>
                  </div>
                </div>
              </a-tab-pane>
              <a-tab-pane v-if="objMigrate.finished && objMigrate.currentJobId" key="report" title="迁移报告">
                <!-- 迁移报告 -->
                <div v-if="objMigrate.finished && objMigrate.currentJobId">
                  <MigrationReportPanel ref="objectReportPanel" :disable-repair="isGBase8aObjects" :key="objMigrate.currentJobId" :jobID="objMigrate.currentJobId" @loaded="(jobID, report) => onPGReportLoaded('objects', jobID, report)" />
                </div>
              </a-tab-pane>
            </a-tabs>
          </section>
          <!-- 操作按钮 -->
          <MigrationActionBar :status="executionStatus('objects')" :busy="objMigrate.running">
            <a-button v-if="isMySQLNativeObjects || isGBase8aObjects" :disabled="!omCanMigrate" :loading="pgBusy.objects" @click="runPGCheck('objects')">
              {{ pgChecks.objects ? '重新预检' : '运行预检' }}
            </a-button>
            <a-button
              type="primary"
              :disabled="!omCanMigrate"
              :loading="objMigrate.running"
              v-if="objMigrate.configExpanded || objMigrate.running"
              @click="startObjectMigration"
            >开始迁移对象</a-button>
            <a-button
              v-if="objMigrate.running"
              status="danger"
              @click="cancelObjectMigration"
            >停止迁移</a-button>
            <a-button
              v-if="objMigrate.finished"
              @click="resetObjectMigration"
            >重新迁移</a-button>
          </MigrationActionBar>

        </a-form>
      </a-tab-pane>

    </a-tabs>

    <a-modal
      v-model:visible="dataMigrationConfirmVisible"
      title="确认开始迁移"
      modal-class="migration-confirm-modal"
      width="min(560px, calc(100vw - 32px))"
      :mask-closable="false"
      :closable="true"
      :esc-to-close="true"
      ok-text="确认并开始"
      cancel-text="取消"
      :ok-button-props="{ status: selectedDst?.db_type === 'mongodb' ? (dataMigrate.mongoWriteMode === 'overwrite' ? 'danger' : 'normal') : isDamengNative || isPGFamilyData || isMySQLNative || isGBase8a ? (dataMigrate.overwriteExisting ? 'danger' : 'normal') : dataMigrate.content === 'data_only' ? 'normal' : 'danger' }"
      @ok="confirmDataMigration"
    >
      <dl class="migration-confirm-summary">
        <template v-if="taskScopes.data">
          <div><dt>源连接</dt><dd>{{ selectedSrc?.name }} <span class="migration-confirm-address">{{ selectedSrc?.host }}:{{ selectedSrc?.port }}</span></dd></div>
          <div><dt>源数据库</dt><dd>{{ taskScopes.data.src.catalog || '连接服务' }}</dd></div>
          <div v-if="taskScopes.data.src.schema"><dt>源 Schema</dt><dd>{{ taskScopes.data.src.schema }}</dd></div>
        </template>
        <div><dt>目标连接</dt><dd>{{ selectedDst?.name }} <span class="migration-confirm-address">{{ selectedDst?.host }}:{{ selectedDst?.port }}</span></dd></div>
        <div><dt>目标数据库</dt><dd>{{ taskScopes.data ? taskScopes.data.dst.catalog || '连接服务' : selectedDst ? targetDatabaseName(selectedDst, dataMigrate.dstSchema) : '未选择' }}</dd></div>
        <div v-if="selectedDst?.db_type === 'mongodb'"><dt>写入方式</dt><dd>{{ mongoWriteModes[dataMigrate.mongoWriteMode].label }}</dd></div>
        <div v-else-if="selectedDst?.db_type !== 'mysql' && selectedDst?.db_type !== 'gbase8a'"><dt>目标 Schema</dt><dd>{{ dataMigrate.dstSchema || '默认 Schema' }}</dd></div>
        <div><dt>迁移内容</dt><dd>{{ dataMigrationContentLabel }}</dd></div>
        <div><dt>迁移范围</dt><dd>{{ dataMigrationScopeLabel }}</dd></div>
        <div v-if="canRestrictTableDrop"><dt>目标表删除方式</dt><dd>{{ dataMigrate.restrictTableDrop ? '非级联删除（不使用 CASCADE）' : '级联删除（使用 CASCADE）' }}</dd></div>
        <div v-if="charScaleOptions && (charScaleOptions.char_length_multiplier ?? 1) > 1">
          <dt>字段长度放大</dt>
          <dd>{{ charScaleOptions.scale_fixed_char ? 'VARCHAR 和 CHAR' : 'VARCHAR' }} × {{ charScaleOptions.char_length_multiplier }}</dd>
        </div>
        <div v-if="useOracleStream"><dt>普通表读取方式</dt><dd>单次扫描（源库已停写）</dd></div>
        <template v-if="(isPGFamilyData || isMySQLNative || isGBase8a) && dataMigrate.content !== 'data_only'">
          <div><dt>目标同名表</dt><dd>{{ dataMigrate.overwriteExisting ? '删除后重建' : '保留并跳过冲突表' }}</dd></div>
          <div v-if="isPGFamilyData"><dt>函数和存储过程</dt><dd>{{ dataMigrate.migrateRoutines ? '迁移' : '不迁移' }}</dd></div>
          <div v-if="isGBase8a"><dt>表分布方式</dt><dd>默认随机分布，逐表配置 {{ distributions.length }} 张</dd></div>
          <div v-else><dt>触发器</dt><dd>{{ dataMigrate.migrateTriggers ? '迁移' : '不迁移' }}</dd></div>
        </template>
        <div v-if="isDamengNative"><dt>同名对象覆盖</dt><dd>{{ dataMigrate.overwriteExisting ? '已启用：删除后重建' : '关闭：发现冲突将阻止迁移' }}</dd></div>
      </dl>
      <a-alert :type="selectedDst?.db_type === 'mongodb' ? (dataMigrate.mongoWriteMode === 'overwrite' ? 'error' : dataMigrate.mongoWriteMode === 'append' ? 'warning' : 'info') : dataMigrate.content === 'data_only' ? 'info' : 'warning'">
        <template v-if="selectedDst?.db_type === 'mongodb'">
          <strong>{{ mongoWriteModes[dataMigrate.mongoWriteMode].description }}</strong>
          <div>请暂停源库和目标库的业务写入及结构变更，直到迁移和核对结束。</div>
        </template>
        <template v-else-if="isDamengNative">
          <template v-if="dataMigrate.overwriteExisting">计划内的目标同名对象将<strong>删除后重建</strong>，相关已有数据会被替换。请核对预检删除清单。</template>
          <template v-else>同名对象覆盖已关闭。发现冲突会在目标写入前阻止本次任务，请保持源库停写至迁移和核对完成。</template>
        </template>
        <template v-else-if="isGBase8a">
          <template v-if="dataMigrate.content === 'data_only'">数据将追加到目标表，按新增行数校验。重复执行可能导致数据重复。</template>
          <template v-else-if="dataMigrate.overwriteExisting">范围内的目标同名表将<strong>被删除重建，现有数据会丢失</strong>。请确认已完成备份。</template>
          <template v-else>保留目标同名表，跳过冲突表，继续迁移其他可执行表。</template>
          <template v-if="dataMigrate.content !== 'schema_only'">
            整数超出目标列范围时将跳过整行，明细可在报告中下载。
            <template v-if="dataMigrate.overwriteExisting">若一张表的所有行都被跳过，重建后的表将为空。</template>
          </template>
          请暂停两端写入及结构变更，直至迁移和校验结束。
        </template>
        <template v-else-if="isMySQLNative">
          <template v-if="dataMigrate.content === 'data_only'">数据将追加到目标表，按新增行数校验。目标表存在 INSERT 触发器时跳过该表。</template>
          <template v-else-if="dataMigrate.overwriteExisting">范围内的目标同名表将<strong>被删除重建，现有数据会丢失</strong>。DROP TABLE 无法回滚，请确认已完成备份。</template>
          <template v-else>保留已有同名表，跳过冲突表，继续迁移其他可执行表。</template>
          <div v-if="dataMigrate.content !== 'data_only' && dataMigrate.migrateTriggers">使用目标连接账号作为触发器的 DEFINER。</div>
          请暂停两端写入及结构变更，直至迁移和校验结束。
        </template>
        <template v-else-if="isPGFamilyData">
          <template v-if="dataMigrate.content === 'data_only'">数据将追加到目标表，相关序列将按迁移结果校准。</template>
          <template v-else-if="dataMigrate.overwriteExisting">迁移范围内的目标同名表将<strong>被删除重建</strong>，<strong>现有数据会丢失</strong>，请确认已完成备份。</template>
          <template v-else>保持目标同名表不变，跳过冲突表，其余可执行表继续迁移。</template>
          请暂停两端写入及结构变更，直至迁移和校验结束。
        </template>
        <template v-else-if="isSQLServerMySQL && dataMigrate.content === 'data_only'">
          数据将追加到目标表，按新增行数校验。
          <span v-if="dataMigrate.validateData">内容校验会核对新增数据和目标表原有数据。</span>
        </template>
        <template v-else-if="dataMigrate.content === 'data_only'">
          本次迁移将向目标表写入数据，请确认目标表结构和数据符合迁移要求。
        </template>
        <template v-else>
          本次迁移范围内的目标同名表将<strong>被删除重建</strong>，<strong>现有数据会丢失</strong>，请确认已完成备份。
        </template>
        <div v-if="isPGMySQLData">请在迁移和校验期间停止源库写入及结构变更。</div>
        <div v-if="useOracleStream">请保持 Oracle 源库停写，直到迁移和校验结束。</div>
        <div v-if="isSQLServerMySQL && dataMigrate.content !== 'schema_only'">请暂停源库和目标库的业务写入，直到迁移和校验结束。</div>
        <div v-if="isMySQLXugu">
          虚谷可能移除 CHAR / VARCHAR {{ dataMigrate.content === 'data_only' ? '字符值' : dataMigrate.content === 'schema_only' ? '列默认值' : '字符值及列默认值' }}末尾的半角空格。
        </div>
      </a-alert>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { ref, reactive, computed, watch, nextTick, onMounted, onUnmounted, provide } from 'vue'
import { onBeforeRouteLeave, onBeforeRouteUpdate, useRoute } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import { getDbTypeColor, getDbTypeLabel } from '@/utils/dbType'
import { applyTargetMigrationDefaults, charLengthOptions } from '@/utils/migrationOptions'
import CharLengthScale from '@/components/CharLengthScale.vue'
import { copyText } from '@/utils/clipboard'
import MigrationConfigSummary from '@/components/MigrationConfigSummary.vue'
import MigrationDbTypeTag from '@/components/MigrationDbTypeTag.vue'
import MigrationFailureList from '@/components/MigrationFailureList.vue'
import MigrationActionBar from '@/components/MigrationActionBar.vue'
import MigrationReportPanel from './MigrationReportPanel.vue'
import CompatibilityFunctionsPanel from '@/components/CompatibilityFunctionsPanel.vue'
import { compatibilityReportGroups, preflightCanStart, migrationPGPreflight, mongoWriteModes } from '@/utils/migrationReport'
import MongoMigrationPanel from '@/components/MongoMigrationPanel.vue'
import PGPreflightPanel from './PGMySQLPreflightPanel.vue'
import DamengNativePreflightPanel from './DamengNativePreflightPanel.vue'
import PartitionPreflightPanel from './PartitionPreflightPanel.vue'
import IncrementalMigrationPanel from './IncrementalMigrationPanel.vue'
import DatabaseNameEditor from '@/components/DatabaseNameEditor.vue'
import MigrationScopeFields from '@/components/MigrationScopeFields.vue'
import { createMigrationScope, type ScopeSelection } from '@/composables/migrationScope'
import SchemaRefreshButton from '@/components/SchemaRefreshButton.vue'
import { createConnectionDatabaseEditors, CONNECTION_DATABASE_EDITORS_KEY } from '@/composables/connectionDatabaseEditors'
import { isMySQLToPostgresFamily, isOracleToPostgresFamily, isPostgresDatabase, supportsDatabaseEditing } from '@/utils/connectionDatabase'
import type { AssessmentConfig, AssessmentReport } from '@/api/assessment'
import { listConnections, listConnectionDatabases, listConnectionSchemas, listConnectionViews, type Connection } from '@/api/connections'
import { downloadRoutines } from '@/api/schema'
import {
  getSupportedPairs,
  preflightDataMigration,
  preflightDamengNative,
  type DamengNativePreflight,
  type MongoPreflight,
  type MongoWriteMode,
  type GBase8aDistribution,
  type PGPreflight,
  type PGPreflightRequest,
  type MigrationObjectRef,
  type MigrationReport,
  type CompatibilityFunctionsReport,
  startDataMigration as apiStartMigration,
  cancelDataMigration as apiCancelMigration,
  createDataMigrateEventSource,
  migrateViews as apiMigrateViews,
  listConnectionTables,
  listConnectionRoutines,
  startObjectMigration as apiStartObjectMigration,
  type MigrateObjectType,
  type SupportedPair,
  type ObjectResult,
} from '@/api/migration'

const activeTab = ref('data-migrate')

const route = useRoute()

// ===== 数据迁移 Tab =====
const connections = ref<Connection[]>([])
// Only new assessments carry a temporary scope. Never feed these values into
// the shared editor, which intentionally persists changes across all tabs.
const taskScopes = reactive<Partial<Record<PGCheckKind, ScopeSelection>>>({})
const originalAssessment = ref<AssessmentConfig>()
function scopeChanged(kind: PGCheckKind) {
  const current = taskScopes[kind]
  const cfg = originalAssessment.value
  const previous = cfg?.scope
  if (!current || !previous) return false
  return current.src.id !== cfg.src_conn_id || current.dst.id !== cfg.dst_conn_id ||
    current.src.catalog !== previous.source_catalog || current.dst.catalog !== previous.target_catalog ||
    current.src.schema !== previous.source_schema || current.dst.schema !== previous.target_schema
}
function scopedRequest(kind: PGCheckKind) {
  const selection = taskScopes[kind]
  return selection ? { scope: selection.snapshot() } : {}
}
function resetAssessmentScope() {
  taskScopes.data = undefined
  taskScopes.views = undefined
  originalAssessment.value = undefined
}
const supportedPairs = ref<SupportedPair[]>([])
const logContainer = ref<HTMLElement | null>(null)
let currentEventSource: EventSource | null = null

const dataMigrate = reactive({
  srcConnId: undefined as number | undefined,
  dstConnId: undefined as number | undefined,
  srcDatabase: '',
  srcDatabases: [] as string[],
  dstSchema: '',
  dstSchemas: [] as string[],
  mode: 'all' as 'all' | 'include' | 'exclude',
  filter: '',
  content: 'both' as 'both' | 'schema_only' | 'data_only',
  migrateTriggers: false,
  migrateRoutines: false,
  overwriteExisting: false,
  restrictTableDrop: false,
  mongoWriteMode: 'protect' as MongoWriteMode,
  mongoPageSize: 1000,
  mongoMaxParallel: 4,
  validateData: false,
  pageSize: 20000,
  maxParallel: 10,
  intraTableParallel: 8,
  mysqlReadStrategy: 'offset' as 'offset' | 'stream',
  oracleReadStrategy: 'offset' as 'offset' | 'stream',
  damengWriteStrategy: 'batch' as 'row' | 'batch',
  lowerCaseNames: true,
  charInLength: false,
  useNvarchar2: false,
  charLengthMultiplier: '1',
  scaleFixedChar: false,
  distributed: false,
  changeOwner: false,
  stripViewSchemas: '',
  srcMaxOpenConns: 50,
  srcMaxIdleConns: 25,
  srcConnMaxLifetime: 3600,
  dstMaxOpenConns: 50,
  dstMaxIdleConns: 25,
  dstConnMaxLifetime: 3600,
  configExpanded: true,
  running: false,
  finished: false,
  logs: [] as string[],
  unsupportedMsg: '',
  currentJobId: '',
})

const tableFilterError = ref('')
const dataMigrationConfirmVisible = ref(false)
const dataMigrationStarting = ref(false)
const dataMigrationChecking = ref(false)
// The editable form can change after submission. Keep display values for each run.
const configSummaries = reactive<Record<PGCheckKind, ReturnType<typeof captureConfig>>>({
  data: null, views: null, objects: null,
})
const dataMigrationContentLabel = computed(() => isMongoTarget.value ? '表数据写入同名集合' : isDamengNative.value ? 'Schema 全部对象 + 数据' : ({
  both: '表结构 + 数据行',
  schema_only: '仅创建表结构',
  data_only: '仅迁移数据行',
}[dataMigrate.content]))
const dataMigrationScopeLabel = computed(() => {
  if (isDamengNative.value) return `整个 Schema：${dataMigrate.srcDatabase}`
  if (dataMigrate.mode === 'all') return schemaTableScope.value ? `源 Schema ${taskScopes.data?.src.schema ?? dataMigrate.srcDatabase} 内全部表` : '全库迁移'
  const label = dataMigrate.mode === 'include' ? '仅迁移指定表' : '排除指定表'
  return `${label}：${dataMigrate.filter || '未指定表名'}`
})

function validateTableFilter(): boolean {
  if (taskScopes.data && dataMigrate.mode !== 'all' && !dataMigrate.filter.split(',').every(value => value.trim())) {
    tableFilterError.value = '范围已更改，请重新填写指定或排除的表名'
    return false
  }
  if ((isMongoTarget.value || isPGFamilyData.value || isGBase8a.value) && dataMigrate.mode !== 'all' && !dataMigrate.filter.split(',').some(name => name.trim())) {
    tableFilterError.value = '请至少填写一个表名或通配符'
    return false
  }
  if (!dataMigrate.filter || dataMigrate.mode === 'all') {
    tableFilterError.value = ''
    return true
  }
  const parts = dataMigrate.filter.split(',')
  const validName = isMongoTarget.value ? /^[\p{L}\p{M}\p{N}_.%*-]+$/u
    : isPGXugu.value || isPGFamilyData.value || isGBase8a.value ? /^[\p{L}\p{M}\p{N}_*%-]+$/u : /^[a-zA-Z0-9_*%-]+$/
  for (const part of parts) {
    const trimmed = part.trim()
    if (trimmed && !validName.test(trimmed)) {
      tableFilterError.value = isMongoTarget.value ? '请输入表名或通配符 *，多个名称以英文逗号分隔' : '表名只能包含字母、数字、下划线和通配符 *，分隔符只能使用英文逗号'
      return false
    }
  }
  tableFilterError.value = ''
  return true
}

// 按环境筛选（源库 / 目标库各自独立，三个 Tab 共用，与连接管理页逻辑一致）
const srcEnvFilter = ref<string | undefined>(undefined)
const dstEnvFilter = ref<string | undefined>(undefined)
// envHistory：从已有连接里去重取出用过的环境值，供筛选下拉使用
const envHistory = computed(() => {
  const set = new Set(connections.value.map((c) => c.env).filter((v): v is string => !!v))
  return Array.from(set)
})

const srcConnections = computed(() =>
  connections.value.filter(
    (c) =>
      (c.db_type === 'mysql' || c.db_type === 'sqlserver' || c.db_type === 'dameng' || c.db_type === 'oracle' || c.db_type === 'postgres' || c.db_type === 'gaussdb' || c.db_type === 'highgo' || c.db_type === 'vastbase' || c.db_type === 'gbase' || c.db_type === 'seabox' || c.db_type === 'kingbase' || c.db_type === 'oscar') &&
      (!srcEnvFilter.value || c.env === srcEnvFilter.value)
  )
)
const pgConnections = computed(() =>
  connections.value.filter(
    (c) =>
      (c.db_type === 'postgres' || c.db_type === 'gaussdb' || c.db_type === 'seabox' || c.db_type === 'dameng' || c.db_type === 'highgo' || c.db_type === 'vastbase' || c.db_type === 'gbase' || c.db_type === 'kingbase' || c.db_type === 'mysql' || c.db_type === 'oscar' || c.db_type === 'oracle' || c.db_type === 'sqlserver' || c.db_type === 'xugu' || c.db_type === 'gbase8a') &&
      (!dstEnvFilter.value || c.env === dstEnvFilter.value)
  )
)
const selectedSrc = computed(() =>
  connections.value.find((c) => c.id === dataMigrate.srcConnId)
)
// Only the single migration form can target MongoDB. Views and objects share the SQL list.
const dataTargetConnections = computed(() => {
  const enabled = supportedPairs.value.some(p => p.target === 'mongodb' && (!selectedSrc.value || p.source === selectedSrc.value.db_type))
  const sql = taskScopes.data ? pgConnections.value.filter(c => c.db_type !== 'gbase8a') : pgConnections.value
  if (!enabled) return sql
  return sql.concat(connections.value.filter(c => c.db_type === 'mongodb' && (!dstEnvFilter.value || c.env === dstEnvFilter.value)))
})
// 支持导出函数/存储过程/触发器的源库类型（与后端可选导出接口实现保持一致）
const ROUTINE_EXPORT_TYPES = ['mysql', 'oracle', 'sqlserver', 'dameng', 'postgres', 'gaussdb', 'highgo', 'vastbase', 'gbase', 'seabox', 'kingbase']
const canExportRoutines = computed(() =>
  !isMongoTarget.value && !!selectedSrc.value && (!isGBase8a.value || selectedSrc.value.db_type === 'mysql') && ROUTINE_EXPORT_TYPES.includes(selectedSrc.value.db_type)
)
const exportingRoutines = ref(false)
const handleExportRoutines = async () => {
  if (!dataMigrate.srcConnId || !dataMigrate.srcDatabase || databaseSelectionBlocked('data')) return
  if (isGBase8a.value && !validateTableFilter()) return
  exportingRoutines.value = true
  try {
    if (isGBase8a.value) {
      await downloadRoutines(dataMigrate.srcConnId, dataMigrate.srcDatabase, {
        migrate_mode: dataMigrate.mode, table_filter: dataMigrate.mode === 'all' ? '' : dataMigrate.filter,
      })
    } else if (taskScopes.data) {
      await downloadRoutines(dataMigrate.srcConnId, dataMigrate.srcDatabase, undefined, taskScopes.data.src.metadata)
    } else {
      await downloadRoutines(dataMigrate.srcConnId, dataMigrate.srcDatabase)
    }
    Message.success('导出成功')
  } catch (e: any) {
    Message.error(`导出失败: ${e?.message ?? e}`)
  } finally {
    exportingRoutines.value = false
  }
}
// MySQL 的目标 Schema 就是实际写入的数据库，可能与连接默认库不同。
function targetDatabaseName(connection: Connection, targetSchema: string): string {
  if (connection.db_type === 'mysql' || connection.db_type === 'gbase8a') {
    return targetSchema || connection.database || '未选择'
  }
  return connection.database || '未配置'
}

const selectedDst = computed(() =>
  connections.value.find((c) => c.id === dataMigrate.dstConnId)
)
const isGBase8a = computed(() => selectedDst.value?.db_type === 'gbase8a')
type DistributionRow = { table: string; mode: GBase8aDistribution['mode']; columns: string[] }
const distributions = ref<DistributionRow[]>([])
const configureDistribution = computed(() => isGBase8a.value && dataMigrate.content !== 'data_only')
function distributionRequest(): Record<string, GBase8aDistribution> {
  return Object.fromEntries(distributions.value.map(({ table, mode, columns }) => [
    table.trim(), mode === 'hash' ? { mode, columns: columns.map(c => c.trim()) } : { mode },
  ]))
}
function validDistributions(): boolean {
  const names = new Set<string>()
  for (const row of distributions.value) {
    const name = row.table.trim()
    if (!name || names.has(name)) {
      Message.error('请逐表填写源表名，同一张表只能配置一次分布方式')
      return false
    }
    names.add(name)
    if (row.mode !== 'hash') continue
    const keys = row.columns.map(c => c.trim().toLowerCase())
    if (!keys.length || keys.includes('') || keys.length !== new Set(keys).size) {
      Message.error(`请为表 ${name} 指定不重复的哈希分布列，输入列名后按回车确认`)
      return false
    }
  }
  return true
}
const effectiveTargetDatabase = computed(() => taskScopes.data?.dst.catalog ?? selectedDst.value?.database)
const isMongoTarget = computed(() => selectedDst.value?.db_type === 'mongodb')
const mongoCheck = ref<MongoPreflight | null>(null)
watch([() => dataMigrate.srcConnId, () => dataMigrate.srcDatabase, () => dataMigrate.dstConnId, effectiveTargetDatabase], () => {
  dataMigrate.mongoWriteMode = 'protect'
}, { flush: 'sync' })
function isMySQLNativePair(source?: Connection, destination?: Connection) {
  return source?.db_type === 'mysql' && destination?.db_type === 'mysql'
}
const isMySQLNative = computed(() => isMySQLNativePair(selectedSrc.value, selectedDst.value))
function isOscarMySQL(source?: Connection, destination?: Connection): boolean {
  return source?.db_type === 'oscar' && destination?.db_type === 'mysql'
}
function omitsOwnerAndDistribution(source?: Connection, destination?: Connection): boolean {
  return isMySQLNativePair(source, destination) || destination?.db_type === 'gbase8a' || destination?.db_type === 'xugu' || source?.db_type === 'oscar' && (destination?.db_type === 'mysql' || destination?.db_type === 'dameng')
}
const dataOmitsOwnerAndDistribution = computed(() => omitsOwnerAndDistribution(selectedSrc.value, selectedDst.value))
const canSelectMySQLReadStrategy = computed(() => selectedSrc.value?.db_type === 'mysql' && (selectedDst.value?.db_type === 'gaussdb' || isMySQLNative.value) && dataMigrate.content !== 'schema_only')
const isOracleGaussDB = computed(() => selectedSrc.value?.db_type === 'oracle' && selectedDst.value?.db_type === 'gaussdb')
const canRestrictTableDrop = computed(() => dataMigrate.mode !== 'include' && dataMigrate.content !== 'data_only' &&
  isMySQLToPostgresFamily(selectedSrc.value?.db_type, selectedDst.value?.db_type))
watch([canRestrictTableDrop, () => dataMigrate.srcConnId, () => dataMigrate.dstConnId], () => {
  dataMigrate.restrictTableDrop = false
}, { flush: 'sync' })
const canScaleCharLength = computed(() => dataMigrate.content !== 'data_only' &&
  isOracleToPostgresFamily(selectedSrc.value?.db_type, selectedDst.value?.db_type))
const charScaleOptions = computed(() => canScaleCharLength.value
  ? charLengthOptions(dataMigrate.charLengthMultiplier, dataMigrate.scaleFixedChar, dataMigrate.charInLength || dataMigrate.useNvarchar2)
  : {})
watch([canScaleCharLength, () => dataMigrate.srcConnId, () => dataMigrate.dstConnId], () => {
  dataMigrate.charLengthMultiplier = '1'
  dataMigrate.scaleFixedChar = false
}, { flush: 'sync' })
const canSelectOracleReadStrategy = computed(() => isOracleGaussDB.value && dataMigrate.content !== 'schema_only')
const useOracleStream = computed(() => canSelectOracleReadStrategy.value && dataMigrate.oracleReadStrategy === 'stream')
watch([
  canSelectOracleReadStrategy, () => dataMigrate.srcConnId, () => dataMigrate.srcDatabase,
  () => dataMigrate.dstConnId, effectiveTargetDatabase, () => dataMigrate.dstSchema,
], () => {
  dataMigrate.oracleReadStrategy = 'offset'
}, { flush: 'sync' })
const canSelectDamengWriteStrategy = computed(() => selectedSrc.value?.db_type === 'mysql' && selectedDst.value?.db_type === 'dameng' && dataMigrate.content !== 'schema_only')
watch([canSelectDamengWriteStrategy, () => dataMigrate.srcConnId, () => dataMigrate.srcDatabase, () => dataMigrate.dstConnId], () => {
  dataMigrate.damengWriteStrategy = 'batch'
}, { flush: 'sync' })
const useMySQLStream = computed(() => canSelectMySQLReadStrategy.value && dataMigrate.mysqlReadStrategy === 'stream')
const isSQLServerMySQL = computed(() => selectedSrc.value?.db_type === 'sqlserver' && selectedDst.value?.db_type === 'mysql')
const streamsTableRows = computed(() => useMySQLStream.value || useOracleStream.value || isSQLServerMySQL.value)
watch([canSelectMySQLReadStrategy, isMySQLNative, () => dataMigrate.srcConnId, () => dataMigrate.srcDatabase, () => dataMigrate.dstConnId], () => {
  dataMigrate.mysqlReadStrategy = isMySQLNative.value && canSelectMySQLReadStrategy.value ? 'stream' : 'offset'
}, { flush: 'sync' })

function sourceUsesSchema(connection?: Connection): boolean {
  return !!connection && connection.db_type !== 'mysql' && connection.db_type !== 'sqlserver'
}

function isPGFamilyPair(src?: Connection, dst?: Connection) {
  return !!src && !!dst && isPostgresDatabase(src.db_type) && isPostgresDatabase(dst.db_type)
}
const isPGFamilyData = computed(() => isPGFamilyPair(selectedSrc.value, selectedDst.value))
const schemaTableScope = computed(() => taskScopes.data ? !taskScopes.data.src.single
  : isPGFamilyData.value || isGBase8a.value && usesGBase8aCatalog(selectedSrc.value))

function applyPairDefaults(state: { lowerCaseNames: boolean; changeOwner: boolean; distributed?: boolean }, target: string | undefined, preserveNames: boolean) {
  applyTargetMigrationDefaults(state, target)
  if (preserveNames) {
    state.lowerCaseNames = false
    state.changeOwner = false
    if ('distributed' in state) state.distributed = false
  }
}
const isDamengNative = computed(() => selectedSrc.value?.db_type === 'dameng' && selectedDst.value?.db_type === 'dameng')
const isOscarDameng = computed(() => selectedSrc.value?.db_type === 'oscar' && selectedDst.value?.db_type === 'dameng')
const isDamengDataPreflight = computed(() => dataMigrate.content === 'data_only' && selectedDst.value?.db_type === 'dameng' &&
  (selectedSrc.value?.db_type === 'oracle' || selectedSrc.value?.db_type === 'oscar'))
const isMySQLXugu = computed(() => selectedSrc.value?.db_type === 'mysql' && selectedDst.value?.db_type === 'xugu')
const isPGXugu = computed(() => selectedDst.value?.db_type === 'xugu' && isPostgresDatabase(selectedSrc.value?.db_type ?? ''))
const isPGMySQLData = computed(() => isPGMySQLSelection('data'))
watch(isDamengNative, enabled => {
  if (!enabled) return
  Object.assign(dataMigrate, { mode: 'all', filter: '', content: 'both', migrateTriggers: true, lowerCaseNames: false, charInLength: false, useNvarchar2: false, distributed: false, changeOwner: false, stripViewSchemas: '' })
})
const dataSupportsTriggers = computed(() => supportedPairs.value.some(pair => pair.source === selectedSrc.value?.db_type && pair.target === selectedDst.value?.db_type && pair.supports_triggers))
watch(() => dataMigrate.content, content => { if (content === 'schema_only') dataMigrate.validateData = false })
watch([() => selectedSrc.value?.db_type, () => selectedDst.value?.db_type, dataSupportsTriggers, () => dataMigrate.content], ([src, dst, supported, content], [oldSrc, oldDst, oldSupported, oldContent]) => {
  if (!supported || content === 'data_only') { dataMigrate.migrateTriggers = false; return }
  if ((src === 'mysql' || isPGFamilyData.value) && (src !== oldSrc || dst !== oldDst || !oldSupported || oldContent === 'data_only')) {
    dataMigrate.migrateTriggers = true
  }
})
watch([isPGFamilyData, () => dataMigrate.content], ([family, content], [previous, oldContent]) => {
  if (!family || content === 'data_only') {
    dataMigrate.migrateRoutines = false
    if (family || isMySQLNative.value || isGBase8a.value) dataMigrate.overwriteExisting = false
  } else if (!previous || oldContent === 'data_only') {
    dataMigrate.migrateRoutines = true
  }
})
function triggerMigrationHint(targetType?: string, pgFamily = false): string {
  if (targetType === 'mysql') return '使用目标连接账号作为 DEFINER。包含数据时，在导入和校验完成后创建触发器。触发器预检失败将阻止所属表迁移。'
  if (pgFamily) return '迁移所选表的业务触发器。需要的触发器函数及其他依赖会在预检时检查。'
  return targetType === 'dameng'
    ? '自动转换受支持的 MySQL 行触发器，数据导入和校验完成后创建；目标触发器所有者需有相关表的直接权限。无法转换或创建的触发器会记录原因，其他对象继续迁移。'
    : '转换为 PG 触发器函数（SECURITY INVOKER），业务写入用户需有相关表权限；源库与目标会话应使用一致时区。复杂语法会报告不支持自动转换。'
}

watch([() => dataMigrate.dstConnId, isPGFamilyData, isMySQLNative], ([newId, family, mysql]) => {
  const dst = connections.value.find((c) => c.id === newId)
  applyPairDefaults(dataMigrate, dst?.db_type, family || mysql)
  dataMigrate.overwriteExisting = false
  if (dst?.db_type === 'xugu' || isGBase8a.value) dataMigrate.validateData = false
  dataMigrate.charInLength = dst?.db_type === 'dameng' || dst?.db_type === 'oracle'
})

const assessmentLoading = ref(false)
const canStartMigration = computed(() =>
  !assessmentLoading.value &&
  (!taskScopes.data || dataMigrate.mode === 'all' || dataMigrate.filter.split(',').every(value => value.trim())) &&
  charScaleOptions.value !== null &&
  dataMigrate.srcConnId !== undefined &&
  dataMigrate.dstConnId !== undefined &&
  dataMigrate.srcDatabase !== '' &&
  (!isMongoTarget.value || (!!effectiveTargetDatabase.value?.trim() && !pgBusy.data)) &&
  (!(isMySQLNative.value || isGBase8a.value) || !!dataMigrate.dstSchema && !pgBusy.data) &&
  !databaseSelectionBlocked('data') &&
  !dataMigrate.unsupportedMsg &&
  !dataMigrate.running &&
  !dataMigrationConfirmVisible.value &&
  !dataMigrationStarting.value
)

function checkPairSupport() {
  if (!dataMigrate.srcConnId || !dataMigrate.dstConnId) {
    dataMigrate.unsupportedMsg = ''
    return
  }
  const src = connections.value.find((c) => c.id === dataMigrate.srcConnId)
  const dst = connections.value.find((c) => c.id === dataMigrate.dstConnId)
  if (!src || !dst) return
  const supported = supportedPairs.value.some(
    (p) => p.source === src.db_type && p.target === dst.db_type
  )
  dataMigrate.unsupportedMsg = supported
    ? ''
    : `当前不支持 ${src.db_type} → ${dst.db_type} 的数据迁移`
}

async function loadSrcDatabases(connId: number) {
  await loadSchemas('data', 'source', connId)
}

async function loadDstSchemas(connId: number) {
  await loadSchemas('data', 'target', connId)
}

function getLogClass(line: string): string {
  if (line.includes('[ERROR]')) return 'log-error'
  if (line.includes('[WARN]')) return 'log-warn'
  if (line.includes('[DONE]')) return 'log-done'
  return ''
}

function validDataMigrationSettings(): boolean {
  if (charScaleOptions.value === null) return false
  if (!validateTableFilter()) return false
  if (configureDistribution.value && !validDistributions()) return false
  if (isMongoTarget.value) {
    if (!effectiveTargetDatabase.value?.trim()) {
      Message.error(taskScopes.data ? '请选择 MongoDB 目标数据库' : '请先设置并保存 MongoDB 目标数据库')
      return false
    }
    const { mongoPageSize: size, mongoMaxParallel: count } = dataMigrate
    if (!Number.isInteger(size) || size < 1 || size > 100000 || !Number.isInteger(count) || count < 1 || count > 32) {
      Message.error('每批行数须为 1 到 100000 的整数，并行迁移表数须为 1 到 32 的整数')
      return false
    }
  } else if (dataMigrate.dstConnId && !dataMigrate.dstSchema && selectedDst.value?.db_type !== 'oracle') {
    Message.error('请选择目标 Schema')
    return false
  }
  return true
}

function executionStatus(kind: 'data' | 'objects') {
  const state = kind === 'data' ? dataMigrate : objMigrate
  if (kind === 'data' && dataMigrationChecking.value) return '正在检查迁移条件'
  if (state.running) return state.currentJobId ? '正在迁移，请关注执行日志' : '正在提交迁移任务'
  if (state.finished) return state.currentJobId ? '执行已结束，请查看日志与报告' : '启动未成功，请查看执行日志'
  if (kind === 'data' && !isDamengNative.value) return '任务启动后可在执行日志中查看预检进度。'
  return '配置完成后可开始迁移'
}

function requestDataMigration() {
  dataMigrate.configExpanded = true
  if (!canStartMigration.value || !validDataMigrationSettings()) return
  dataMigrationConfirmVisible.value = true
}

async function confirmDataMigration() {
  if (!dataMigrationConfirmVisible.value || dataMigrationStarting.value || dataMigrate.running || databaseSelectionBlocked('data')) return
  dataMigrationConfirmVisible.value = false
  dataMigrationStarting.value = true
  try {
    await startDataMigration()
  } finally {
    dataMigrationStarting.value = false
  }
}

function elapsedLogTime(startedAt: number): string {
  return `耗时 ${Math.round(performance.now() - startedAt)}ms`
}

async function startDataMigration() {
  if (assessmentLoading.value || databaseSelectionBlocked('data') || !validDataMigrationSettings()) return
  if (isMongoTarget.value) clearPGCheck('data')
  const checkBeforeSubmit = isDamengNative.value
  clearMigrationResults('data')
  dataMigrate.running = true
  dataMigrationChecking.value = checkBeforeSubmit
  if (checkBeforeSubmit) dataMigrate.logs.push('[INFO] 正在检查迁移条件…')
  let phaseStartedAt: number | undefined
  try {
    if (checkBeforeSubmit) {
      phaseStartedAt = performance.now()
      if (!preflightCanStart(await runNativeCheck())) {
        dataMigrate.logs.push(`[WARN] 达梦全对象预检未通过，尚未启动任务，${elapsedLogTime(phaseStartedAt)}`)
        dataMigrate.running = false
        return
      }
      dataMigrate.logs.push(`[INFO] 迁移条件检查完成，${elapsedLogTime(phaseStartedAt)}`)
      phaseStartedAt = undefined
      dataMigrationChecking.value = false
    }
    const submitted = preparePGSubmission('data')
    const summary = captureConfig('data')
    const request = dataMigrationRequest()
    dataMigrate.logs.push('[INFO] 正在提交迁移任务…')
    phaseStartedAt = performance.now()
    const res = await apiStartMigration(request)
    if (!res.data?.job_id) throw new Error('未收到任务编号，请在任务中心确认创建结果')
    dataMigrate.currentJobId = res.data.job_id
    showSubmittedConfig('data', summary)
    dataMigrate.logs.push(`[INFO] 迁移任务已创建，${elapsedLogTime(phaseStartedAt)}，正在连接日志流…`)
    phaseStartedAt = undefined
    savePGSubmission('data', res.data.job_id, submitted)
    connectSSE(res.data.job_id)
  } catch (e: any) {
    const duration = phaseStartedAt === undefined ? '' : `，${elapsedLogTime(phaseStartedAt)}`
    dataMigrate.logs.push(`[ERROR] 启动失败: ${e?.response?.data?.error ?? e?.message ?? e}${duration}`)
    dataMigrate.running = false
    dataMigrate.finished = true
  } finally {
    dataMigrationChecking.value = false
  }
}

function connectSSE(jobID: string) {
  currentEventSource?.close()
  const eventSource = createDataMigrateEventSource(jobID)
  currentEventSource = eventSource
  const current = () => currentEventSource === eventSource && dataMigrate.currentJobId === jobID
  eventSource.addEventListener('message', (e) => {
    if (!current()) return
    if (e.data === '[STREAM_END]') {
      dataMigrate.running = false
      dataMigrate.finished = true
      eventSource.close()
      currentEventSource = null
      return
    }
    dataMigrate.logs.push(e.data)
    nextTick(() => {
      if (dataMigrate.currentJobId === jobID && logContainer.value) {
        logContainer.value.scrollTop = logContainer.value.scrollHeight
      }
    })
  })
  eventSource.onerror = () => {
    if (!current()) return
    dataMigrate.logs.push('[ERROR] 日志流连接中断，请查看历史任务获取详情')
    dataMigrate.running = false
    dataMigrate.finished = true
    eventSource.close()
    currentEventSource = null
  }
}

async function cancelDataMigration() {
  if (!dataMigrate.currentJobId) return
  try {
    await apiCancelMigration(dataMigrate.currentJobId)
  } catch {
    // 取消失败时 SSE 自然会断开
  }
}

function resetDataMigration() {
  if (dataMigrate.running || dataMigrationStarting.value) return
  clearMigrationResults('data')
  clearPGCheck('data', true)
  nativeCheckAbort?.abort()
  nativeCheckAbort = null
  nativeCheckBusy.value = false
  nativeCheck.value = null
}

function copyLogs() {
  copyText(dataMigrate.logs.join('\n')).catch(() => Message.error('复制失败'))
}

function handleBeforeUnload(e: BeforeUnloadEvent) {
  if (dataMigrate.running) {
    e.preventDefault()
    e.returnValue = ''
  }
}

function confirmLeavingMigration() {
  if (!dataMigrate.running) return true
  return new Promise<boolean>((resolve) => {
    Modal.confirm({
      title: '迁移正在进行中',
      content: '离开页面后迁移将继续在后台运行，但您将无法在此页面查看进度。确定要离开吗？',
      okText: '确定离开',
      cancelText: '留在此页',
      maskClosable: false,
      onOk: () => resolve(true),
      onCancel: () => resolve(false),
    })
  })
}
onBeforeRouteLeave(confirmLeavingMigration)

// Restore inputs only, never task state, planner output or prior approvals.
async function applyAssessment(id: string) {
  assessmentLoading.value = true
  try {
    const { getAnalysisJob } = await import('@/api/analysis')
    const { data: job } = await getAnalysisJob<AssessmentReport, AssessmentConfig>('assessment', id, { forMigration: true })
    if (job.kind !== 'assessment' || job.status !== 'done' || !job.config) throw new Error()
    const cfg = job.config
    const src = connections.value.find(c => c.id === cfg.src_conn_id)
    const dst = connections.value.find(c => c.id === cfg.dst_conn_id)
    if (!src || !dst || src.db_type !== job.source_type || dst.db_type !== job.target_type ||
      !supportedPairs.value.some(p => p.source === src.db_type && p.target === dst.db_type)) throw new Error()
    if (cfg.scope) {
      const restore = async () => {
        const selection = createMigrationScope()
        await Promise.all([selection.src.connect(src, cfg.scope), selection.dst.connect(dst, cfg.scope)])
        if (!selection.ready || selection.src.unit !== cfg.src_database || selection.dst.unit !== (cfg.target_schema || '')) {
          throw new Error('评估范围与原配置不一致，请重新评估')
        }
        return selection
      }
      const [data, views] = await Promise.all([restore(), cfg.view_names?.length ? restore() : undefined])
      originalAssessment.value = cfg
      taskScopes.data = data
      taskScopes.views = views
    } else {
      if (src.database !== cfg.source_catalog || dst.database !== cfg.target_catalog) throw new Error()
      resetAssessmentScope()
    }
    dataMigrate.srcConnId = src.id
    dataMigrate.dstConnId = dst.id
    if (!cfg.scope) {
      const loaded = await Promise.all([loadSchemas('data', 'source', src.id), loadSchemas('data', 'target', dst.id)])
      if (!loaded.every(Boolean) || selectedSrc.value?.id !== src.id || selectedDst.value?.id !== dst.id ||
        (sourceUsesSchema(src) ? !dataMigrate.srcDatabases.includes(cfg.src_database) : src.database !== cfg.src_database) ||
        (dst.db_type === 'mysql' ? dst.database !== cfg.target_schema :
          dst.db_type !== 'mongodb' && !dataMigrate.dstSchemas.includes(cfg.target_schema))) throw new Error()
    }
    Object.assign(dataMigrate, {
      srcDatabase: cfg.src_database, dstSchema: cfg.target_schema, content: cfg.migrate_content,
      mode: cfg.migrate_mode, filter: cfg.table_filter,
    })
    checkPairSupport()
    // Let connection and content defaults run before restoring explicit choices.
    await nextTick()
    Object.assign(dataMigrate, {
      lowerCaseNames: cfg.lower_case_names, useNvarchar2: cfg.use_nvarchar2, charInLength: cfg.char_in_length,
      charLengthMultiplier: String(cfg.char_length_multiplier || 1), scaleFixedChar: !!cfg.scale_fixed_char,
      distributed: cfg.distributed, changeOwner: !!cfg.change_owner,
      migrateTriggers: !!cfg.migrate_triggers, migrateRoutines: !!cfg.migrate_routines,
      overwriteExisting: cfg.overwrite_existing, mongoWriteMode: cfg.mongo_write_mode || 'protect',
    })
    if (cfg.view_names?.length) {
      Object.assign(viewMigrate, {
        srcConnId: src.id, dstConnId: dst.id, srcDatabase: cfg.src_database, dstSchema: cfg.target_schema,
        srcDatabases: [...dataMigrate.srcDatabases], dstSchemas: [...dataMigrate.dstSchemas],
      })
      vmCheckPairSupport()
      await nextTick()
      viewMigrate.lowerCaseNames = cfg.lower_case_names
      viewMigrate.changeOwner = !!cfg.change_owner
      await vmLoadViews()
      if (cfg.view_names.every(name => viewMigrate.views.includes(name))) {
        viewMigrate.selected = [...cfg.view_names]
        Message.success('所选视图已带入视图迁移，请单独确认并提交')
      } else {
        Message.warning('视图清单已变化，请在视图迁移中重新选择')
      }
    }
    Message.success('已带入评估设置，请核对迁移范围和覆盖策略。启动后将重新预检。')
  } catch (error: any) {
    resetAssessmentScope()
    dataMigrate.srcConnId = dataMigrate.dstConnId = undefined
    viewMigrate.srcConnId = viewMigrate.dstConnId = undefined
    resetSourceObjects('views')
    Message.error(error?.response?.data?.error || error?.message || '无法带入评估设置，请核对任务权限、连接和 Schema 是否已变化')
  } finally {
    assessmentLoading.value = false
  }
}

onMounted(async () => {
  // Switching between a handoff and direct entry remounts this same route.
  onBeforeRouteUpdate((to, from) => to.query.assessment === from.query.assessment || confirmLeavingMigration())
  window.addEventListener('beforeunload', handleBeforeUnload)
  const [connsRes, pairsRes] = await Promise.all([
    listConnections(),
    getSupportedPairs(),
  ])
  connections.value = connsRes.data
  supportedPairs.value = pairsRes.data
  if (typeof route.query.assessment === 'string' && route.query.assessment) {
    await applyAssessment(route.query.assessment)
    return
  }

  // 从工单「一键迁移」跳转而来时，按 query 预选源/目标连接并触发与手动选择一致的联动。
  const srcQ = Number(route.query.src)
  const dstQ = Number(route.query.dst)
  const srcDbQ = typeof route.query.srcdb === 'string' ? route.query.srcdb : ''
  if (srcQ && connections.value.some((c) => c.id === srcQ && c.db_type !== 'mongodb')) {
    dataMigrate.srcConnId = srcQ
    checkPairSupport()
    // 等源库数据库列表加载完成后，再按工单携带的库名预选（目标 schema 不预选）。
    await loadSrcDatabases(srcQ)
    if (srcDbQ && selectedSrc.value && !sourceUsesSchema(selectedSrc.value)) {
      // A ticket's alternate database is a draft until explicitly validated and saved.
      databaseEditors.editorFor(selectedSrc.value).setDraft(srcDbQ)
    } else if (srcDbQ && selectedSrc.value?.db_type !== 'oscar') {
      const exact = dataMigrate.srcDatabases.find((db) => db === srcDbQ)
      const dstType = connections.value.find((conn) => conn.id === dstQ)?.db_type
      const requiresExistingSchema = dstType === 'sqlserver' || isPostgresDatabase(selectedSrc.value?.db_type ?? '') && isPostgresDatabase(dstType ?? '')
      const ci = exact ?? (requiresExistingSchema ? undefined : dataMigrate.srcDatabases.find((db) => db.toLowerCase() === srcDbQ.toLowerCase()))
      if (ci) {
        dataMigrate.srcDatabase = ci
      } else if (!requiresExistingSchema) {
        dataMigrate.srcDatabases = [srcDbQ, ...dataMigrate.srcDatabases]
        dataMigrate.srcDatabase = srcDbQ
      }
    }
  }
  if (dstQ && connections.value.some((c) => c.id === dstQ)) {
    dataMigrate.dstConnId = dstQ
    checkPairSupport()
    loadDstSchemas(dstQ)
  }
})

onUnmounted(() => {
  nativeCheckAbort?.abort()
  window.removeEventListener('beforeunload', handleBeforeUnload)
  currentEventSource?.close()
  currentEventSource = null
  objEventSource?.close()
  objEventSource = null
})

// ===== 视图迁移 Tab =====
const viewMigrate = reactive({
  srcConnId: undefined as number | undefined,
  dstConnId: undefined as number | undefined,
  srcDatabase: '',
  srcDatabases: [] as string[],
  dstSchema: '',
  dstSchemas: [] as string[],
  views: [] as string[],
  selected: [] as string[],
  search: '',
  lowerCaseNames: true,
  changeOwner: false,
  stripViewSchemas: '',
  loadingViews: false,
  configExpanded: true,
  running: false,
  unsupportedMsg: '',
  results: [] as ObjectResult[],
  jobId: '',
  compatibilityFunctions: undefined as CompatibilityFunctionsReport | undefined,
})

const vmSelectedSrc = computed(() => connections.value.find((c) => c.id === viewMigrate.srcConnId))
const viewPGXugu = computed(() => vmSelectedDst.value?.db_type === 'xugu' && isPostgresDatabase(vmSelectedSrc.value?.db_type ?? ''))
const viewOmitsOwner = computed(() => isMySQLNativeViews.value || isGBase8aViews.value || vmSelectedDst.value?.db_type === 'xugu' || isOscarMySQL(vmSelectedSrc.value, vmSelectedDst.value))
const viewTargetConnections = computed(() => taskScopes.views ? pgConnections.value.filter(c => c.db_type !== 'gbase8a') : pgConnections.value)
const vmSelectedDst = computed(() => connections.value.find((c) => c.id === viewMigrate.dstConnId))

const isGBase8aViews = computed(() => vmSelectedDst.value?.db_type === 'gbase8a')
const isMySQLNativeViews = computed(() => isMySQLNativePair(vmSelectedSrc.value, vmSelectedDst.value))
const isPGFamilyViews = computed(() => isPGFamilyPair(vmSelectedSrc.value, vmSelectedDst.value))
const vmFilteredRows = computed(() => {
  const kw = viewMigrate.search.trim().toLowerCase()
  const list = kw ? viewMigrate.views.filter((v) => v.toLowerCase().includes(kw)) : viewMigrate.views
  return list.map((name) => ({ name }))
})

const vmSuccessRows = computed(() => viewMigrate.results.filter(r => !r.error && !r.driver_error?.message))
const vmFailCount = computed(() => viewMigrate.results.length - vmSuccessRows.value.length)
const vmCompatibilityGroups = computed(() => compatibilityReportGroups(viewMigrate.compatibilityFunctions))

const vmCanMigrate = computed(() =>
  !assessmentLoading.value &&
  viewMigrate.srcConnId !== undefined &&
  viewMigrate.dstConnId !== undefined &&
  viewMigrate.selected.length > 0 &&
  (!(isPGFamilyViews.value || isMySQLNativeViews.value || isGBase8aViews.value) || !!viewMigrate.srcDatabase && !!viewMigrate.dstSchema) &&
  (!(isMySQLNativeViews.value || isGBase8aViews.value) || !pgBusy.views) &&
  !viewMigrate.unsupportedMsg &&
  !databaseSelectionBlocked('views') &&
  !viewMigrate.running
)

watch([() => viewMigrate.dstConnId, isPGFamilyViews, isMySQLNativeViews, isGBase8aViews], ([newId, family, mysql, gbase], prev) => {
  const dst = connections.value.find((c) => c.id === newId)
  applyPairDefaults(viewMigrate, dst?.db_type, family || mysql)
  if (!taskScopes.views && (vmSelectedSrc.value?.db_type === 'sqlserver' || usesGBase8aCatalog(vmSelectedSrc.value) && gbase !== prev[3])) void vmLoadViews()
})

function vmCheckPairSupport() {
  if (!viewMigrate.srcConnId || !viewMigrate.dstConnId) {
    viewMigrate.unsupportedMsg = ''
    return
  }
  const src = connections.value.find((c) => c.id === viewMigrate.srcConnId)
  const dst = connections.value.find((c) => c.id === viewMigrate.dstConnId)
  if (!src || !dst) return
  const pair = supportedPairs.value.find((p) => p.source === src.db_type && p.target === dst.db_type)
  if (dst.db_type === 'mongodb') {
    viewMigrate.unsupportedMsg = 'MongoDB 仅支持单次表数据迁移'
  } else if (src.db_type === 'dameng' && dst.db_type === 'dameng') {
    viewMigrate.unsupportedMsg = '达梦同库迁移请使用 Schema 全对象迁移'
  } else {
    viewMigrate.unsupportedMsg = pair && pair.supports_view_migration !== false ? '' : `当前不支持 ${src.db_type} → ${dst.db_type} 的视图迁移`
  }
}

async function vmLoadSrcDatabases(connId: number) {
  if (await loadSchemas('views', 'source', connId) && !taskScopes.views && viewMigrate.srcDatabase) await vmLoadViews()
}

async function vmLoadDstSchemas(connId: number) {
  await loadSchemas('views', 'target', connId)
}

let vmLoadViewsRequest = 0
async function vmLoadViews() {
  const request = ++vmLoadViewsRequest
  const contextKey = sourceObjectsContextKey('views')
  if (!viewMigrate.srcConnId || !viewMigrate.srcDatabase || (taskScopes.views ? !taskScopes.views.src.ready : databaseSelectionBlocked('views'))) return
  // A source change synchronously clears the selection. A different target
  // reader can retain the same explicit list only after verifying every name.
  const reviewed = taskScopes.views && !assessmentLoading.value ? [...viewMigrate.selected] : []
  viewMigrate.loadingViews = true
  viewMigrate.views = []
  viewMigrate.selected = []
  clearMigrationResults('views')
  try {
    const args = [viewMigrate.srcConnId, viewMigrate.srcDatabase, vmSelectedDst.value?.db_type] as const
    const res = taskScopes.views ? await listConnectionViews(...args, taskScopes.views.src.metadata) : await listConnectionViews(...args)
    if (request !== vmLoadViewsRequest || contextKey !== sourceObjectsContextKey('views')) return
    viewMigrate.views = res.data ?? []
    if (reviewed.length) {
      if (reviewed.every(name => viewMigrate.views.includes(name))) viewMigrate.selected = reviewed
      else Message.warning('视图清单已变化，请重新选择')
    }
  } catch (e: any) {
    if (request !== vmLoadViewsRequest || contextKey !== sourceObjectsContextKey('views')) return
    Message.error(`加载视图失败: ${e?.response?.data?.error ?? e?.message ?? e}`)
  } finally {
    if (request === vmLoadViewsRequest) viewMigrate.loadingViews = false
  }
}

function vmSelectAllFiltered() {
  const set = new Set(viewMigrate.selected)
  for (const row of vmFilteredRows.value) set.add(row.name)
  viewMigrate.selected = Array.from(set)
}

function vmClearSelection() {
  viewMigrate.selected = []
}

async function handleMigrateViews() {
  if (viewMigrate.unsupportedMsg || databaseSelectionBlocked('views') || !viewMigrate.selected.length || viewMigrate.running || assessmentLoading.value) return
  if (viewMigrate.dstConnId && !viewMigrate.dstSchema && vmSelectedDst.value?.db_type !== 'oracle') {
    Message.error('请选择目标 Schema')
    return
  }
  viewMigrate.running = true
  clearMigrationResults('views')
  try {
    if (isPGPreflightSelection('views')) {
      const check = await ensurePGCheck('views')
      if (!preflightCanStart(check)) {
        const errors = check?.issues?.filter(issue => issue.severity === 'error') ?? []
        if (!errors.length || !errors.every(issue =>
          issue.object.kind === 'view' && viewMigrate.selected.includes(issue.object.name) &&
          !pgExclusions.views.some(excluded => excluded.kind === 'view' && excluded.name === issue.object.name)
        )) return
      }
    }
    const summary = captureConfig('views')
    const res = await apiMigrateViews({
      ...scopedRequest('views'),
      excluded_objects: isPGMySQLSelection('views') ? undefined : pgExclusions.views,
      src_conn_id: viewMigrate.srcConnId!,
      dst_conn_id: viewMigrate.dstConnId!,
      view_names: viewMigrate.selected,
      src_database: viewMigrate.srcDatabase || undefined,
      target_schema: viewMigrate.dstSchema || undefined,
      lower_case_names: viewMigrate.lowerCaseNames,
      change_owner: !viewOmitsOwner.value && viewMigrate.changeOwner,
      strip_view_schemas: viewPGXugu.value || isPGFamilyViews.value || isGBase8aViews.value ? undefined : viewMigrate.stripViewSchemas || undefined,
    })
    viewMigrate.jobId = res.data.job_id ?? ''
    viewMigrate.results = res.data.results ?? []
    viewMigrate.compatibilityFunctions = res.data.compatibility_functions ?? undefined
    if (viewMigrate.jobId || viewMigrate.results.length) showSubmittedConfig('views', summary)
    if (!viewMigrate.results.length && !viewMigrate.compatibilityFunctions?.failed) {
      Message.warning(viewMigrate.jobId ? '未收到视图执行明细，请查看任务报告' : '未收到视图执行结果，请在任务中心确认')
      return
    }
    const fail = vmFailCount.value
    if (viewMigrate.compatibilityFunctions?.failed) {
      const failedKinds = vmCompatibilityGroups.value.filter(group => group.report.failed > 0).map(group => group.label).join('、')
      Message.warning(`${failedKinds}初始化失败；视图迁移成功 ${viewMigrate.results.length - fail} 个，失败 ${fail} 个，请查看明细`)
    }
    else if (fail > 0) Message.warning(`迁移完成，${fail} 个视图失败`)
    else Message.success(`成功迁移 ${viewMigrate.results.length} 个视图`)
  } catch (e: any) {
    Message.error(`迁移失败: ${e?.response?.data?.error ?? e?.message ?? e}`)
  } finally {
    viewMigrate.running = false
  }
}

// ===== 对象迁移 Tab（主键/索引/序列/外键/注释）=====
const OBJECT_TYPE_OPTIONS: { label: string; value: MigrateObjectType }[] = [
  { label: '主键', value: 'primary_keys' },
  { label: '索引', value: 'indexes' },
  { label: '序列（自增列）', value: 'sequences' },
  { label: '外键', value: 'foreign_keys' },
  { label: 'CHECK 约束', value: 'check_constraints' },
  { label: '注释', value: 'comments' },
  { label: '触发器', value: 'triggers' },
  { label: '函数', value: 'functions' },
  { label: '存储过程', value: 'procedures' },
]

const objMigrate = reactive({
  srcConnId: undefined as number | undefined,
  dstConnId: undefined as number | undefined,
  srcDatabase: '',
  srcDatabases: [] as string[],
  dstSchema: '',
  dstSchemas: [] as string[],
  tables: [] as string[],          // 源库全部表名
  selected: [] as string[],        // 表格勾选的表
  routines: [] as string[],
  routineNames: [] as string[],
  loadingRoutines: false,
  manualTables: '',                 // 手动输入的逗号分隔表名
  search: '',
  objects: [] as MigrateObjectType[],
  lowerCaseNames: true,
  changeOwner: false,
  distributed: false,
  loadingTables: false,
  configExpanded: true,
  running: false,
  finished: false,
  unsupportedMsg: '',
  logs: [] as string[],
  currentJobId: '',
})

let objEventSource: EventSource | null = null
const objLogContainer = ref<HTMLElement | null>(null)

const omSelectedSrc = computed(() => connections.value.find((c) => c.id === objMigrate.srcConnId))
const omSelectedDst = computed(() => connections.value.find((c) => c.id === objMigrate.dstConnId))
const isGBase8aObjects = computed(() => omSelectedDst.value?.db_type === 'gbase8a')
const isMySQLNativeObjects = computed(() => isMySQLNativePair(omSelectedSrc.value, omSelectedDst.value))
const isPGFamilyObjects = computed(() => isPGFamilyPair(omSelectedSrc.value, omSelectedDst.value))
const objectOmitsOwnerAndDistribution = computed(() => omitsOwnerAndDistribution(omSelectedSrc.value, omSelectedDst.value))

const objectSupportsTriggers = computed(() => supportedPairs.value.some(pair => pair.source === omSelectedSrc.value?.db_type && pair.target === omSelectedDst.value?.db_type && pair.supports_triggers))
const objectSupportsChecks = computed(() => supportedPairs.value.some(pair => pair.source === omSelectedSrc.value?.db_type && pair.target === omSelectedDst.value?.db_type && pair.supports_check_constraints))
const objectSupportsRoutines = computed(() => (isPGFamilyObjects.value || isGBase8aObjects.value) && supportedPairs.value.some(pair =>
  pair.source === omSelectedSrc.value?.db_type && pair.target === omSelectedDst.value?.db_type && pair.supports_routines))
const isRoutineKind = (kind: string) => kind === 'functions' || kind === 'procedures'
const omRoutineKinds = computed(() => objectSupportsRoutines.value ? objMigrate.objects.filter(isRoutineKind) : [])
const omNeedsTables = computed(() => omRoutineKinds.value.length === 0 || objMigrate.objects.some(kind => !isRoutineKind(kind)))
watch(objectSupportsRoutines, supported => {
  if (!supported) objMigrate.objects = objMigrate.objects.filter(kind => !isRoutineKind(kind))
})
const objectTypeOptions = computed(() => OBJECT_TYPE_OPTIONS.filter(option =>
  (!isGBase8aObjects.value || ['indexes', 'comments', 'functions', 'procedures'].includes(option.value)) &&
  (!isRoutineKind(option.value) || objectSupportsRoutines.value) &&
  (option.value !== 'sequences' || omSelectedDst.value?.db_type !== 'xugu') &&
  (option.value !== 'triggers' || objectSupportsTriggers.value) &&
  (option.value !== 'check_constraints' || objectSupportsChecks.value)
).map(option => option.value === 'sequences' && omSelectedDst.value?.db_type === 'oracle' ? { ...option, label: '序列与自动编号' } : option))
watch(() => omSelectedDst.value?.db_type, target => {
  if (target === 'gbase8a') objMigrate.objects = objMigrate.objects.filter(kind => objectTypeOptions.value.some(o => o.value === kind))
  if (target === 'xugu') objMigrate.objects = objMigrate.objects.filter(kind => kind !== 'sequences')
})
watch(objectSupportsChecks, supported => { if (!supported) objMigrate.objects = objMigrate.objects.filter(kind => kind !== 'check_constraints') })
watch(objectSupportsTriggers, supported => { if (!supported) objMigrate.objects = objMigrate.objects.filter(kind => kind !== 'triggers') })

const omFilteredRows = computed(() => {
  const kw = objMigrate.search.trim().toLowerCase()
  const list = kw ? objMigrate.tables.filter((t) => t.toLowerCase().includes(kw)) : objMigrate.tables
  return list.map((name) => ({ name }))
})

// 合并表格勾选与手动输入,去重
const omFinalTables = computed(() => {
  const set = new Set<string>(objMigrate.selected)
  for (const t of objMigrate.manualTables.split(',')) {
    const v = t.trim()
    if (v) set.add(v)
  }
  return Array.from(set)
})

const omSelectedTables = computed(() => omNeedsTables.value ? omFinalTables.value : [])
const omRoutineSelection = computed(() => omRoutineKinds.value.length ? { routine_names: objMigrate.routineNames } : {})
const omCanMigrate = computed(() =>
  objMigrate.srcConnId !== undefined &&
  objMigrate.dstConnId !== undefined &&
  (!(isPGFamilyObjects.value || isMySQLNativeObjects.value || isGBase8aObjects.value) || !!objMigrate.srcDatabase && !!objMigrate.dstSchema) &&
  (!(isMySQLNativeObjects.value || isGBase8aObjects.value) || !pgBusy.objects) &&
  (!omNeedsTables.value || omFinalTables.value.length > 0) &&
  (!omRoutineKinds.value.length || objMigrate.routineNames.length > 0 && !objMigrate.loadingRoutines) &&
  objMigrate.objects.length > 0 &&
  !objMigrate.unsupportedMsg &&
  !databaseSelectionBlocked('objects') &&
  !objMigrate.running
)

watch([() => objMigrate.dstConnId, isPGFamilyObjects, isMySQLNativeObjects, isGBase8aObjects], ([newId, family, mysql, gbase], prev) => {
  const dst = connections.value.find((c) => c.id === newId)
  applyPairDefaults(objMigrate, dst?.db_type, family || mysql)
  if (omSelectedSrc.value?.db_type === 'sqlserver' || usesGBase8aCatalog(omSelectedSrc.value) && gbase !== prev[3]) void omLoadTables()
})

function omCheckPairSupport() {
  if (!objMigrate.srcConnId || !objMigrate.dstConnId) {
    objMigrate.unsupportedMsg = ''
    return
  }
  const src = connections.value.find((c) => c.id === objMigrate.srcConnId)
  const dst = connections.value.find((c) => c.id === objMigrate.dstConnId)
  if (!src || !dst) return
  const supported = dst.db_type !== 'mongodb' && supportedPairs.value.some((p) => p.source === src.db_type && p.target === dst.db_type)
  objMigrate.unsupportedMsg = src.db_type === 'dameng' && dst.db_type === 'dameng' ? '达梦同库迁移请使用 Schema 全对象迁移' : supported ? '' : `当前不支持 ${src.db_type} → ${dst.db_type} 的对象迁移`
}

async function omLoadSrcDatabases(connId: number) {
  if (await loadSchemas('objects', 'source', connId) && objMigrate.srcDatabase) await omLoadTables()
}

async function omLoadDstSchemas(connId: number) {
  await loadSchemas('objects', 'target', connId)
}

let omLoadTablesRequest = 0
async function omLoadTables() {
  const request = ++omLoadTablesRequest
  const contextKey = sourceObjectsContextKey('objects')
  if (!objMigrate.srcConnId || !objMigrate.srcDatabase || databaseSelectionBlocked('objects')) return
  objMigrate.loadingTables = true
  objMigrate.tables = []
  objMigrate.selected = []
  try {
    const res = await listConnectionTables(objMigrate.srcConnId, objMigrate.srcDatabase || undefined, omSelectedDst.value?.db_type)
    if (request !== omLoadTablesRequest || contextKey !== sourceObjectsContextKey('objects')) return
    objMigrate.tables = res.data ?? []
  } catch (e: any) {
    if (request !== omLoadTablesRequest || contextKey !== sourceObjectsContextKey('objects')) return
    Message.error(`加载表失败: ${e?.response?.data?.error ?? e?.message ?? e}`)
  } finally {
    if (request === omLoadTablesRequest) objMigrate.loadingTables = false
  }
}

function omSelectAllFiltered() {
  const set = new Set(objMigrate.selected)
  for (const row of omFilteredRows.value) set.add(row.name)
  objMigrate.selected = Array.from(set)
}

function omClearSelection() {
  objMigrate.selected = []
}

async function startObjectMigration() {
  if (databaseSelectionBlocked('objects')) return
  if (objMigrate.dstConnId && !objMigrate.dstSchema && omSelectedDst.value?.db_type !== 'oracle') {
    Message.error('请选择目标 Schema')
    return
  }
  if (omRoutineKinds.value.length && !objMigrate.routineNames.length) {
    Message.error(isGBase8aObjects.value ? '请至少选择一个函数或存储过程名称' : '请至少选择一个函数或存储过程签名')
    return
  }
  if (omNeedsTables.value && omFinalTables.value.length === 0) {
    Message.error('请至少选择一张表')
    return
  }
  if (objMigrate.objects.length === 0) {
    Message.error('请至少选择一种对象类型')
    return
  }
  clearMigrationResults('objects')
  objMigrate.running = true
  objMigrate.logs = ['[INFO] 正在提交迁移任务…']
  try {
    if (isPGPreflightSelection('objects')) {
      objMigrate.logs.push('[INFO] 正在执行迁移预检…')
      if (!preflightCanStart(await ensurePGCheck('objects'))) {
        objMigrate.logs.push('[WARN] 迁移预检未通过，尚未启动任务')
        objMigrate.running = false
        return
      }
    }
    const submitted = preparePGSubmission('objects')
    const summary = captureConfig('objects')
    const res = await apiStartObjectMigration({
      excluded_objects: isPGMySQLSelection('objects') ? undefined : pgExclusions.objects,
      src_conn_id: objMigrate.srcConnId!,
      dst_conn_id: objMigrate.dstConnId!,
      migrate_objects: objMigrate.objects,
      table_names: omSelectedTables.value, ...omRoutineSelection.value,
      src_database: objMigrate.srcDatabase || undefined,
      target_schema: objMigrate.dstSchema || undefined,
      lower_case_names: objMigrate.lowerCaseNames,
      change_owner: !objectOmitsOwnerAndDistribution.value && objMigrate.changeOwner,
      distributed: !isPGFamilyObjects.value && !objectOmitsOwnerAndDistribution.value && objMigrate.distributed,
    })
    if (!res.data?.job_id) throw new Error('未收到任务编号，请在任务中心确认创建结果')
    objMigrate.currentJobId = res.data.job_id
    showSubmittedConfig('objects', summary)
    objMigrate.logs.push('[INFO] 迁移任务已创建，正在连接日志流…')
    savePGSubmission('objects', res.data.job_id, submitted)
    omConnectSSE(res.data.job_id)
  } catch (e: any) {
    objMigrate.logs.push(`[ERROR] 启动失败: ${e?.response?.data?.error ?? e?.message ?? e}`)
    objMigrate.running = false
    objMigrate.finished = true
  }
}

function omConnectSSE(jobID: string) {
  objEventSource?.close()
  const eventSource = createDataMigrateEventSource(jobID)
  objEventSource = eventSource
  const current = () => objEventSource === eventSource && objMigrate.currentJobId === jobID
  eventSource.addEventListener('message', (e) => {
    if (!current()) return
    if (e.data === '[STREAM_END]') {
      objMigrate.running = false
      objMigrate.finished = true
      eventSource.close()
      objEventSource = null
      return
    }
    objMigrate.logs.push(e.data)
    nextTick(() => {
      if (objMigrate.currentJobId === jobID && objLogContainer.value) {
        objLogContainer.value.scrollTop = objLogContainer.value.scrollHeight
      }
    })
  })
  eventSource.onerror = () => {
    if (!current()) return
    objMigrate.logs.push('[ERROR] 日志流连接中断，请查看历史任务获取详情')
    objMigrate.running = false
    objMigrate.finished = true
    eventSource.close()
    objEventSource = null
  }
}

async function cancelObjectMigration() {
  if (!objMigrate.currentJobId) return
  try {
    await apiCancelMigration(objMigrate.currentJobId)
  } catch {
    // 取消失败时 SSE 自然会断开
  }
}

function resetObjectMigration() {
  if (objMigrate.running) return
  clearMigrationResults('objects')
  clearPGCheck('objects', true)
}

function copyObjLogs() {
  copyText(objMigrate.logs.join('\n')).catch(() => Message.error('复制失败'))
}

// Only the legacy unit fields are read by direction-specific options. Catalog and
// SQL Server schema remain independent, including when both catalogs contain dbo.
for (const kind of ['data', 'views'] as const) {
  const state = migrationState(kind)
  watch(() => {
    const src = taskScopes[kind]?.src
    return src && [src.id, src.type, src.catalog, src.schema]
  }, () => {
    const selection = taskScopes[kind]
    if (!selection) return
    state.srcDatabase = selection.src.unit
    if (!assessmentLoading.value) resetSourceObjects(kind)
  }, { flush: 'sync' })
  watch(() => taskScopes[kind]?.dst.unit, unit => {
    if (unit !== undefined) state.dstSchema = unit
  }, { flush: 'sync' })
}
watch(() => {
  const src = taskScopes.views?.src
  return src && [src.id, src.type, src.catalog, src.schema, vmSelectedDst.value?.db_type]
}, () => {
  if (taskScopes.views?.src.ready && !assessmentLoading.value) void vmLoadViews()
})

const databaseEditors = createConnectionDatabaseEditors(connections, onConnectionDatabaseSaved, (id) =>
  (['data', 'views', 'objects'] as PGCheckKind[]).some(kind => {
    const state = migrationState(kind)
    return migrationContextLocked(kind) && (state.srcConnId === id || state.dstConnId === id)
  }) || (exportingRoutines.value && dataMigrate.srcConnId === id)
)
provide(CONNECTION_DATABASE_EDITORS_KEY, databaseEditors)
onUnmounted(() => databaseEditors.dispose())

function migrationState(kind: PGCheckKind) {
  return kind === 'data' ? dataMigrate : kind === 'views' ? viewMigrate : objMigrate
}

function captureConfig(kind: PGCheckKind) {
  const state = migrationState(kind)
  const src = connections.value.find(c => c.id === state.srcConnId)
  const dst = connections.value.find(c => c.id === state.dstConnId)
  if (!src || !dst) return null

  const selection = taskScopes[kind]
  const srcDB = selection?.src.catalog ?? (sourceUsesSchema(src) ? src.database : state.srcDatabase)
  const srcSchema = selection?.src.schema ?? (sourceUsesSchema(src) ? state.srcDatabase : '')
  const dstDB = selection?.dst.catalog ?? targetDatabaseName(dst, state.dstSchema)
  const dstSchema = selection?.dst.schema ?? (dst.db_type === 'mysql' || dst.db_type === 'gbase8a' ? '' : state.dstSchema || (dst.db_type === 'oracle' ? dst.username : ''))
  const describe = (connection: Connection, database: string, schema: string) => [
    connection.name, `${connection.host}:${connection.port}`, database, schema && `Schema ${schema}`,
  ].filter(Boolean).join(' · ')
  const route = {
    source: [src.name, srcDB, srcSchema].filter(Boolean).join(' / '),
    target: [dst.name, dstDB, dstSchema].filter(Boolean).join(' / '),
    sourceType: src.db_type,
    targetType: dst.db_type,
    sourceDetail: describe(src, srcDB, srcSchema),
    targetDetail: describe(dst, dstDB, dstSchema),
  }
  if (kind === 'views') {
    return { ...route, scope: `${viewMigrate.selected.length} 个视图`, scopeDetail: viewMigrate.selected.join('、'), content: '视图定义' }
  }
  if (kind === 'objects') {
    const tables = omSelectedTables.value
    const signatures = omRoutineSelection.value.routine_names ?? []
    return {
      ...route,
      scope: [tables.length && `${tables.length} 张表`, signatures.length && `${signatures.length} ${isGBase8aObjects.value ? '个例程名' : '个签名'}`].filter(Boolean).join(' · '),
      scopeDetail: [...tables, ...signatures].join('\n'),
      content: OBJECT_TYPE_OPTIONS.filter(option => objMigrate.objects.includes(option.value)).map(option => option.label).join('、'),
    }
  }
  return {
    ...route,
    scope: dataMigrationScopeLabel.value,
    content: isMongoTarget.value ? mongoWriteModes[dataMigrate.mongoWriteMode].label : dataMigrationContentLabel.value,
  }
}

function showSubmittedConfig(kind: PGCheckKind, summary: ReturnType<typeof captureConfig>) {
  configSummaries[kind] = summary
  migrationState(kind).configExpanded = !summary
}

function migrationContextLocked(kind: PGCheckKind): boolean {
  return assessmentLoading.value || migrationState(kind).running || pgBusy[kind] || (kind === 'data' && (
    dataMigrationStarting.value || dataMigrationChecking.value || nativeCheckBusy.value
  ))
}
function clearMigrationResults(kind: PGCheckKind) {
  configSummaries[kind] = null
  migrationState(kind).configExpanded = true
  if (kind === 'views') {
    viewMigrate.results = []
    viewMigrate.jobId = ''
    viewMigrate.compatibilityFunctions = undefined
    return
  }
  const state = kind === 'data' ? dataMigrate : objMigrate
  if (kind === 'data') {
    currentEventSource?.close()
    currentEventSource = null
    dataMigrationChecking.value = false
    dataMigrateResultTab.value = 'logs'
  } else {
    objEventSource?.close()
    objEventSource = null
    objMigrateResultTab.value = 'logs'
  }
  state.logs = []
  state.currentJobId = ''
  state.finished = false
  pgSubmissions[kind] = null
}
function databaseSelectionBlocked(kind: PGCheckKind): boolean {
  const state = migrationState(kind)
  const selection = taskScopes[kind]
  if (selection) return !selection.ready || selection.src.id !== state.srcConnId || selection.dst.id !== state.dstConnId
  return databaseEditors.isBlocked(state.srcConnId) || databaseEditors.isBlocked(state.dstConnId)
}
function databaseContextKey(kind: PGCheckKind): string {
  const state = migrationState(kind)
  return JSON.stringify([state.srcConnId, state.dstConnId, state.srcDatabase, state.dstSchema,
    taskScopes[kind]?.snapshot() ?? [connections.value.find(c => c.id === state.srcConnId)?.database,
      connections.value.find(c => c.id === state.dstConnId)?.database]])
}
function usesGBase8aCatalog(src?: Connection) {
  return src?.db_type === 'oracle' || src?.db_type === 'postgres'
}

function sourceObjectsContextKey(kind: PGCheckKind): string {
  const state = migrationState(kind)
  const src = connections.value.find(c => c.id === state.srcConnId)
  const dst = connections.value.find(c => c.id === state.dstConnId)
  const catalogTarget = src?.db_type === 'sqlserver' ? dst?.db_type : usesGBase8aCatalog(src) && dst?.db_type === 'gbase8a'
  return JSON.stringify([state.srcConnId, taskScopes[kind]?.src.metadata ?? src?.database, state.srcDatabase, catalogTarget])
}
type SchemaSide = 'source' | 'target'
const metadataRequests = reactive(new Map<string, { id: symbol; refresh: boolean }>())
onUnmounted(() => metadataRequests.clear())
function schemaListLoading(kind: PGCheckKind, side: SchemaSide): boolean {
  return metadataRequests.has(`${kind}:${side}`)
}
async function refreshSchemas(kind: PGCheckKind, side: SchemaSide) {
  if (migrationContextLocked(kind) || databaseSelectionBlocked(kind) || schemaListLoading(kind, side)) return
  const state = migrationState(kind)
  const connId = side === 'source' ? state.srcConnId : state.dstConnId
  if (connId) await loadSchemas(kind, side, connId, true)
}
function resetSourceObjects(kind: PGCheckKind) {
  if (kind === 'views') {
    ++vmLoadViewsRequest
    viewMigrate.loadingViews = false
    if (taskScopes.views) viewMigrate.search = ''
    viewMigrate.views = []
    viewMigrate.selected = []
    clearMigrationResults('views')
  } else if (kind === 'objects') {
    ++omLoadTablesRequest
    objMigrate.loadingTables = false
    objMigrate.tables = []
    objMigrate.selected = []
    objMigrate.manualTables = ''
  } else {
    dataMigrate.filter = ''
    if (!taskScopes.data) dataMigrate.mode = 'all'
    tableFilterError.value = taskScopes.data && dataMigrate.mode !== 'all' ? '范围已更改，请重新填写指定或排除的表名' : ''
    dataMigrationConfirmVisible.value = false
  }
  clearPGCheck(kind, true)
}
async function loadSchemas(kind: PGCheckKind, side: SchemaSide, connId: number, refresh = false): Promise<boolean> {
  const state = migrationState(kind)
  const isSource = side === 'source'
  const temporary = taskScopes[kind]
  if (temporary) {
    const endpoint = isSource ? temporary.src : temporary.dst
    if (refresh) await endpoint.loadSchemas()
    else await endpoint.connect(connections.value.find(c => c.id === connId))
    return endpoint.ready
  }
  const key = `${kind}:${side}`
  const selection = isSource ? 'srcDatabase' : 'dstSchema'
  const options = isSource ? 'srcDatabases' : 'dstSchemas'
  metadataRequests.delete(key)
  const conn = connections.value.find(c => c.id === connId)
  if (!refresh) {
    state[selection] = ''
    state[options] = []
    if (isSource) resetSourceObjects(kind)
    else clearPGCheck(kind, true)
  }
  if (!conn) return false
  if (conn.db_type === 'mongodb') return kind === 'data' && !isSource
  if (isSource ? !sourceUsesSchema(conn) : conn.db_type === 'mysql' || conn.db_type === 'gbase8a') {
    if (!refresh) state[selection] = conn.database
    return true
  }
  const database = conn.database
  const request = Symbol()
  metadataRequests.set(key, { id: request, refresh })
  const current = () => metadataRequests.get(key)?.id === request &&
    (isSource ? state.srcConnId : state.dstConnId) === connId &&
    connections.value.find(c => c.id === connId)?.database === database
  const label = isSource ? '源 Schema' : '目标 Schema'
  try {
    const res = await (isSource ? listConnectionDatabases(connId) : listConnectionSchemas(connId))
    if (!current()) return false
    const schemas = res.data ?? []
    state[options] = schemas
    const selected = state[selection]
    if (refresh && selected && !schemas.includes(selected)) {
      state[selection] = ''
      if (isSource) resetSourceObjects(kind)
      Message.warning(`${label}“${selected}”已不在列表中，请重新选择`)
    } else if (!refresh && !isSource && conn.db_type === 'sqlserver' && schemas.includes('dbo')) {
      state.dstSchema = 'dbo'
    }
    return true
  } catch (e: any) {
    if (current()) Message.error(`获取${label} 失败: ${e?.response?.data?.error ?? e?.message ?? '连接失败，请检查连接配置'}`)
    return false
  } finally {
    if (metadataRequests.get(key)?.id === request) metadataRequests.delete(key)
  }
}
function onConnectionDatabaseSaved(connection: Connection) {
  for (const kind of ['data', 'views', 'objects'] as PGCheckKind[]) {
    const state = migrationState(kind)
    if (taskScopes[kind] || (state.srcConnId !== connection.id && state.dstConnId !== connection.id)) continue
    resetSourceObjects(kind)
    if (state.srcConnId === connection.id) {
      if (kind === 'data') void loadSrcDatabases(connection.id)
      else if (kind === 'views') void vmLoadSrcDatabases(connection.id)
      else void omLoadSrcDatabases(connection.id)
    }
    if (state.dstConnId === connection.id) void loadSchemas(kind, 'target', connection.id)
    // A destination-only change also invalidates source object selections.
    if (state.srcConnId !== connection.id) {
      if (kind === 'views') void vmLoadViews()
      if (kind === 'objects') void omLoadTables()
    }
  }
}


// Preview state is scoped to the three existing migration workflows.
type PGCheckKind = 'data' | 'views' | 'objects'
const pgChecks = reactive<Record<PGCheckKind, PGPreflight | null>>({ data: null, views: null, objects: null })
const pgExclusions = reactive<Record<PGCheckKind, MigrationObjectRef[]>>({ data: [], views: [], objects: [] })
const pgBusy = reactive<Record<PGCheckKind, boolean>>({ data: false, views: false, objects: false })
const pgAbort = new Map<PGCheckKind, AbortController>()
const pgCheckRequests = new Map<PGCheckKind, string>()
// Bind compact summaries to the submitted configuration and the actual job.
// A later configuration edit permanently restores the editable preview.
type PGTaskKind = 'data' | 'objects'
interface PGSubmission {
  jobID: string
  requestKey: string
  preview: PGPreflight | null
  preflight: PGPreflight | null
}
const pgSubmissions = reactive<Record<PGTaskKind, PGSubmission | null>>({ data: null, objects: null })
const dataReportPanel = ref<InstanceType<typeof MigrationReportPanel> | null>(null)
const objectReportPanel = ref<InstanceType<typeof MigrationReportPanel> | null>(null)
const dataResultsSection = ref<HTMLElement | null>(null)
const objectsResultsSection = ref<HTMLElement | null>(null)
function matchingPGSubmission(kind: PGTaskKind) {
  const state = kind === 'data' ? dataMigrate : objMigrate
  const submitted = pgSubmissions[kind]
  return submitted && submitted.jobID === state.currentJobId && submitted.requestKey === JSON.stringify(pgRequest(kind)) ? submitted : null
}
function visiblePGTaskSummary(kind: PGTaskKind) {
  const submitted = matchingPGSubmission(kind)
  return submitted?.preflight || submitted?.preview ? submitted : null
}
const pgTaskSummaries = computed(() => ({ data: visiblePGTaskSummary('data'), objects: visiblePGTaskSummary('objects') }))
function preparePGSubmission(kind: PGTaskKind): Omit<PGSubmission, 'jobID'> | null {
  if (!isPGPreflightSelection(kind)) return null
  const preview = pgChecks[kind]
  const requestKey = JSON.stringify(pgRequest(kind))
  const matchingPreview = preview && preflightCanStart(preview) && pgCheckRequests.get(kind) === requestKey ? preview : null
  return { requestKey, preview: matchingPreview, preflight: null }
}
function savePGSubmission(kind: PGTaskKind, jobID: string, submitted: Omit<PGSubmission, 'jobID'> | null) {
  // A configuration change while the start request was in flight invalidates its preview.
  if (submitted && submitted.requestKey === JSON.stringify(pgRequest(kind)) &&
      (!submitted.preview || pgCheckRequests.get(kind) === submitted.requestKey)) {
    pgSubmissions[kind] = { ...submitted, jobID }
  }
}
function onPGReportLoaded(kind: PGTaskKind, jobID: string, report: MigrationReport) {
  const state = kind === 'data' ? dataMigrate : objMigrate
  if (state.currentJobId !== jobID) return
  const submitted = matchingPGSubmission(kind)
  if (submitted) submitted.preflight = migrationPGPreflight(report)
  const tab = kind === 'data' ? dataMigrateResultTab : objMigrateResultTab
  tab.value = 'report'
}
async function showPGTaskResult(kind: PGTaskKind, destination: 'logs' | 'report') {
  const state = kind === 'data' ? dataMigrate : objMigrate
  const jobID = state.currentJobId
  if (!jobID) return
  const tab = kind === 'data' ? dataMigrateResultTab : objMigrateResultTab
  tab.value = destination
  await nextTick()
  if (state.currentJobId !== jobID) return
  if (destination === 'report') {
    await (kind === 'data' ? dataReportPanel : objectReportPanel).value?.showPreflight()
  } else {
    const section = (kind === 'data' ? dataResultsSection : objectsResultsSection).value
    section?.focus({ preventScroll: true })
    section?.scrollIntoView({ behavior: 'smooth', block: 'start' })
  }
}

function isPGMySQLSelection(kind: PGCheckKind) {
  const state = migrationState(kind)
  const src = connections.value.find(c => c.id === state.srcConnId)
  const dst = connections.value.find(c => c.id === state.dstConnId)
  return !!src && isPostgresDatabase(src.db_type) && dst?.db_type === 'mysql'
}
function isPGPreflightSelection(kind: PGCheckKind) {
  const state = migrationState(kind)
  const src = connections.value.find(c => c.id === state.srcConnId)
  const dst = connections.value.find(c => c.id === state.dstConnId)
  return isPGFamilyPair(src, dst) || !!src && ((src.db_type === 'dameng' && (dst?.db_type === 'oracle' || dst?.db_type === 'sqlserver')) || (dst?.db_type === 'oracle' && (src.db_type === 'sqlserver' || isPostgresDatabase(src.db_type))))
}
function pgTargetType(kind: PGCheckKind): 'mysql' | 'oracle' | 'sqlserver' | 'pg_family' {
  if ((kind === 'data' ? isPGFamilyData : kind === 'views' ? isPGFamilyViews : isPGFamilyObjects).value) return 'pg_family'
  const state = migrationState(kind)
  const type = connections.value.find(c => c.id === state.dstConnId)?.db_type
  return type === 'oracle' || type === 'sqlserver' ? type : 'mysql'
}
function dataMigrationRequest(): PGPreflightRequest {
  const destination = selectedDst.value
  if (destination?.db_type === 'mongodb') {
    return {
      ...scopedRequest('data'),
      src_conn_id: dataMigrate.srcConnId!,
      dst_conn_id: dataMigrate.dstConnId!,
      src_database: dataMigrate.srcDatabase,
      migrate_mode: dataMigrate.mode,
      table_filter: dataMigrate.mode === 'all' ? '' : dataMigrate.filter,
      migrate_content: 'both',
      mongo_write_mode: dataMigrate.mongoWriteMode,
      // Bind both manual checks and launch to the destination shown in this workspace.
      mongo_expected_target: {
        host: destination.host,
        port: destination.port,
        database: effectiveTargetDatabase.value!,
        mongo_replica_set: destination.mongo_replica_set || '',
        mongo_seeds: destination.mongo_seeds || '',
        mongo_tls: !!destination.mongo_tls,
      },
      page_size: dataMigrate.mongoPageSize,
      max_parallel: dataMigrate.mongoMaxParallel,
    }
  }
return {
      ...scopedRequest('data'),
      src_conn_id: dataMigrate.srcConnId!,
      dst_conn_id: dataMigrate.dstConnId!,
      migrate_mode: isDamengNative.value ? 'all' : dataMigrate.mode,
      ...(configureDistribution.value && distributions.value.length ? { gbase8a_distributions: distributionRequest() } : {}),
      overwrite_existing: (isDamengNative.value || (isPGFamilyData.value || isMySQLNative.value || isGBase8a.value) && dataMigrate.content !== 'data_only') && dataMigrate.overwriteExisting,
      ...(canRestrictTableDrop.value ? { restrict_table_drop: dataMigrate.restrictTableDrop } : {}),
      ...(isPGFamilyData.value ? { migrate_routines: dataMigrate.content !== 'data_only' && dataMigrate.migrateRoutines } : {}),
      table_filter: isDamengNative.value ? '' : dataMigrate.filter,
      migrate_content: isDamengNative.value ? 'both' : dataMigrate.content,
      migrate_triggers: isDamengNative.value || !isGBase8a.value && dataMigrate.content !== 'data_only' && dataMigrate.migrateTriggers,
      validate_data: !isGBase8a.value && dataMigrate.validateData,
      page_size: dataMigrate.pageSize,
      max_parallel: dataMigrate.maxParallel,
      intra_table_parallel: isOscarDameng.value || isPGXugu.value || isPGFamilyData.value || isGBase8a.value ? 1 : dataMigrate.intraTableParallel,
      ...(canSelectMySQLReadStrategy.value && (isMySQLNative.value || useMySQLStream.value) ? { mysql_read_strategy: dataMigrate.mysqlReadStrategy } : {}),
      ...(useOracleStream.value ? { oracle_read_strategy: dataMigrate.oracleReadStrategy } : {}),
      ...(canSelectDamengWriteStrategy.value ? { dameng_write_strategy: dataMigrate.damengWriteStrategy } : {}),
      lower_case_names: !isDamengNative.value && dataMigrate.lowerCaseNames,
      char_in_length: isOscarDameng.value || !isMySQLNative.value && !isGBase8a.value && !isPGFamilyData.value && !isDamengNative.value && dataMigrate.charInLength,
      use_nvarchar2: !isMySQLNative.value && !isGBase8a.value && !isPGFamilyData.value && !isDamengNative.value && !isOscarDameng.value && dataMigrate.useNvarchar2,
      ...charScaleOptions.value,
      distributed: !isPGFamilyData.value && !isDamengNative.value && !dataOmitsOwnerAndDistribution.value && dataMigrate.distributed,
      change_owner: (!isPGFamilyData.value || dataMigrate.content !== 'data_only') && !isDamengNative.value && !dataOmitsOwnerAndDistribution.value && dataMigrate.changeOwner,
      src_database: dataMigrate.srcDatabase,
      target_schema: dataMigrate.dstSchema || undefined,
      strip_view_schemas: isMySQLNative.value || isGBase8a.value || isDamengNative.value || isOscarDameng.value || isPGXugu.value || isPGFamilyData.value ? undefined : dataMigrate.stripViewSchemas || undefined,
      src_max_open_conns: dataMigrate.srcMaxOpenConns || undefined,
      src_max_idle_conns: dataMigrate.srcMaxIdleConns || undefined,
      src_conn_max_lifetime: dataMigrate.srcConnMaxLifetime || undefined,
      dst_max_open_conns: dataMigrate.dstMaxOpenConns || undefined,
      dst_max_idle_conns: dataMigrate.dstMaxIdleConns || undefined,
      dst_conn_max_lifetime: dataMigrate.dstConnMaxLifetime || undefined,
      excluded_objects: isPGMySQLData.value ? undefined : isDamengNative.value ? [] : pgExclusions.data,
  }
}
const nativeCheck = ref<DamengNativePreflight | null>(null)
const nativeCheckBusy = ref(false)
let nativeCheckAbort: AbortController | null = null
const partitionCheckIssues = computed(() => {
  const result = pgChecks.data?.partition_preflight
  return result && (isDamengDataPreflight.value || isPGXugu.value || isPGFamilyData.value && result.tables?.length || isSQLServerMySQL.value || isMySQLNative.value || isGBase8a.value || isOracleGaussDB.value || canScaleCharLength.value || canRestrictTableDrop.value || result.fatal_error || !result.ready || result.issues?.length || result.tables?.some(table => table.error)) ? result : null
})
watch(() => JSON.stringify(dataMigrationRequest()), () => {
  nativeCheckAbort?.abort()
  nativeCheckAbort = null
  nativeCheckBusy.value = false
  nativeCheck.value = null
})
async function runNativeCheck() {
  dataMigrate.configExpanded = true
  if (assessmentLoading.value || !isDamengNative.value || databaseSelectionBlocked('data')) return
  nativeCheckAbort?.abort()
  const controller = new AbortController()
  nativeCheckAbort = controller
  nativeCheckBusy.value = true
  const request = dataMigrationRequest()
  const key = JSON.stringify(request)
  try {
    const result = await preflightDamengNative(request, controller.signal)
    if (controller.signal.aborted || key !== JSON.stringify(dataMigrationRequest())) return
    nativeCheck.value = result.data
    return result.data
  } catch (error: any) {
    if (!controller.signal.aborted) Message.error(`达梦预检失败：${error?.response?.data?.error ?? error.message}`)
  } finally {
    if (nativeCheckAbort === controller) { nativeCheckAbort = null; nativeCheckBusy.value = false }
  }
}
function pgRequest(kind: PGCheckKind): PGPreflightRequest {
  if (kind === 'data') return dataMigrationRequest()
  const state = kind === 'views' ? viewMigrate : objMigrate
  return {
    ...scopedRequest(kind),
    src_conn_id: state.srcConnId!, dst_conn_id: state.dstConnId!, migrate_mode: 'all',
    src_database: state.srcDatabase || undefined, target_schema: state.dstSchema || undefined,
    lower_case_names: state.lowerCaseNames, change_owner: state.changeOwner,
    excluded_objects: pgExclusions[kind],
    ...(kind === 'views' ? { view_names: viewMigrate.selected, strip_view_schemas: viewPGXugu.value || isPGFamilyViews.value || isGBase8aViews.value ? undefined : viewMigrate.stripViewSchemas || undefined } : { migrate_objects: objMigrate.objects, table_names: omSelectedTables.value, ...omRoutineSelection.value, distributed: !isPGFamilyObjects.value && !objectOmitsOwnerAndDistribution.value && objMigrate.distributed }),
  }
}
async function ensurePGCheck(kind: PGCheckKind) {
  // Flush configuration watchers before considering a previous successful check.
  // The backend still builds and validates a fresh plan before executing migration.
  await nextTick()
  if (databaseSelectionBlocked(kind)) return
  if (preflightCanStart(pgChecks[kind]) && pgCheckRequests.get(kind) === JSON.stringify(pgRequest(kind))) return pgChecks[kind]
  return runPGCheck(kind)
}
function clearPGCheck(kind: PGCheckKind, clearExclusions = false) {
  if (kind === 'data') mongoCheck.value = null
  pgAbort.get(kind)?.abort()
  pgAbort.delete(kind)
  pgBusy[kind] = false
  pgChecks[kind] = null
  pgCheckRequests.delete(kind)
  if (kind !== 'views') pgSubmissions[kind] = null
  if (clearExclusions) pgExclusions[kind] = []
}
async function runPGCheck(kind: PGCheckKind) {
  migrationState(kind).configExpanded = true
  clearPGCheck(kind)
  if (isPGMySQLSelection(kind) || databaseSelectionBlocked(kind) || assessmentLoading.value) return
  if (taskScopes[kind] && (kind === 'data' ? !validDataMigrationSettings() : !viewMigrate.selected.length)) return
  if (pgTargetType(kind) === 'pg_family') {
    const state = migrationState(kind)
    if (!state.srcDatabase || !state.dstSchema) return
    if (kind === 'views' && !viewMigrate.selected.length) return
    if (kind === 'objects' && (!objMigrate.objects.length || omNeedsTables.value && !omSelectedTables.value.length ||
      omRoutineKinds.value.length && !objMigrate.routineNames.length)) return
    if (kind === 'data' && !validDataMigrationSettings()) return
  }
  if (kind === 'views' && (isMySQLNativeViews.value || isGBase8aViews.value) && !vmCanMigrate.value) return
  if (kind === 'objects' && (isMySQLNativeObjects.value || isGBase8aObjects.value) && !omCanMigrate.value) return
  if (kind === 'data' && (isMongoTarget.value || isMySQLNative.value || isGBase8a.value || isOracleGaussDB.value || canScaleCharLength.value || canRestrictTableDrop.value) && (!canStartMigration.value || !validDataMigrationSettings())) return
  const request = pgRequest(kind)
  const requestKey = JSON.stringify(request)
  const contextKey = databaseContextKey(kind)
  const controller = new AbortController(); pgAbort.set(kind, controller); pgBusy[kind] = true
  try {
    const result = await preflightDataMigration<PGPreflight | { ready: boolean; mongo_preflight: MongoPreflight }>(request, controller.signal)
    if (controller.signal.aborted || databaseSelectionBlocked(kind) || contextKey !== databaseContextKey(kind) || requestKey !== JSON.stringify(pgRequest(kind))) return
    if ('mongo_preflight' in result.data) {
      mongoCheck.value = result.data.mongo_preflight
      return
    }
    pgChecks[kind] = result.data
    pgCheckRequests.set(kind, requestKey)
    return result.data
  } catch (e: any) {
    if (!controller.signal.aborted) Message.error(`预检失败：${e?.response?.data?.error ?? e.message}`)
  } finally {
    if (pgAbort.get(kind) === controller) { pgBusy[kind] = false; pgAbort.delete(kind) }
  }
}
function objectKey(o: MigrationObjectRef) { return JSON.stringify([o.kind, o.table ?? '', o.name]) }
function excludePGObject(kind: PGCheckKind, object: MigrationObjectRef) {
  if (isPGMySQLSelection(kind)) return
  if (!pgExclusions[kind].some(o => objectKey(o) === objectKey(object))) pgExclusions[kind].push(object)
  pgChecks[kind] = null
}
function restorePGObject(kind: PGCheckKind, object: MigrationObjectRef) {
  if (isPGMySQLSelection(kind)) return
  pgExclusions[kind] = pgExclusions[kind].filter(o => objectKey(o) !== objectKey(object)); pgChecks[kind] = null
}
for (const kind of ['data', 'views', 'objects'] as PGCheckKind[]) {
  watch(() => migrationContextLocked(kind) || databaseSelectionBlocked(kind), blocked => {
    if (!blocked) return
    // A late refresh must not change a running migration or invalidate its completed report.
    for (const side of ['source', 'target']) {
      const key = `${kind}:${side}`
      if (metadataRequests.get(key)?.refresh) metadataRequests.delete(key)
    }
  }, { flush: 'sync' })
  watch(() => databaseContextKey(kind), () => {
    // Running workflows keep their result state; their context controls are locked.
    if (!migrationState(kind).running && !(kind === 'data' && dataMigrationStarting.value)) {
      clearMigrationResults(kind)
    }
  }, { flush: 'sync' })
  watch([() => databaseContextKey(kind), () => databaseSelectionBlocked(kind)], () => {
    clearPGCheck(kind, true)
    if (kind === 'data') {
      if (taskScopes.data) {
        dataMigrate.overwriteExisting = false
        dataMigrate.mongoWriteMode = 'protect'
        dataMigrate.restrictTableDrop = false
      }
      dataMigrationConfirmVisible.value = false
      distributions.value = []
      if (isPGFamilyData.value || isMySQLNative.value || isGBase8a.value) dataMigrate.overwriteExisting = false
    }
  }, { flush: 'sync' })
  watch(() => JSON.stringify(pgRequest(kind)), () => {
    clearPGCheck(kind)
  })
  watch(() => { const req = pgRequest(kind); return [req.src_conn_id, req.dst_conn_id, req.src_database, req.target_schema].join('|') }, () => { pgExclusions[kind] = [] })
}
// Signatures contain type names and may contain commas. Keep each option
// intact and discard any response for a previous connection or object kind.
watch(() => JSON.stringify([sourceObjectsContextKey('objects'), omRoutineKinds.value, databaseSelectionBlocked('objects')]), async (_, __, onCleanup) => {
  let current = true
  onCleanup(() => { current = false })
  objMigrate.routineNames = []
  objMigrate.routines = []
  objMigrate.loadingRoutines = false
  if (!omRoutineKinds.value.length || !objMigrate.srcConnId || !objMigrate.srcDatabase || databaseSelectionBlocked('objects')) return
  objMigrate.loadingRoutines = true
  try {
    const response = await listConnectionRoutines(objMigrate.srcConnId, objMigrate.srcDatabase, omRoutineKinds.value)
    if (current) objMigrate.routines = response.data ?? []
  } catch (error: any) {
    if (current) Message.error(`获取例程${isGBase8aObjects.value ? '名称' : '签名'}失败：${error?.response?.data?.error ?? error.message}`)
  } finally {
    if (current) objMigrate.loadingRoutines = false
  }
})
onUnmounted(() => { for (const controller of pgAbort.values()) controller.abort() })

const dataMigrateResultTab = ref('logs')
const objMigrateResultTab = ref('logs')
watch(() => dataMigrate.currentJobId, () => { dataMigrateResultTab.value = 'logs' })
watch(() => objMigrate.currentJobId, () => { objMigrateResultTab.value = 'logs' })

</script>

<style scoped>
.distribution-settings { display: grid; gap: 10px; justify-items: start; width: 100%; }
.distribution-row { display: grid; grid-template-columns: minmax(120px, 1fr) 112px minmax(150px, 1.5fr) auto; gap: 8px; width: 100%; align-items: start; }
.distribution-row .arco-btn { grid-column: -2 / -1; }
@media (max-width: 760px) {
  .distribution-row { display: flex; flex-wrap: wrap; }
}

.mongo-mapping { color: var(--color-text-2); font-size: 13px; line-height: 1.7; }
.mongo-mapping p { margin: 4px 0; }
/* 全局主题覆盖了所有 primary 按钮，在此保留删除重建的危险状态。 */
:global(.migration-confirm-modal .arco-btn-primary.arco-btn-status-danger) {
  background: rgb(var(--danger-6)) !important;
  border-color: rgb(var(--danger-6)) !important;
  box-shadow: none !important;
}
:global(.migration-confirm-modal .arco-btn-primary.arco-btn-status-danger:hover) {
  background: rgb(var(--danger-5)) !important;
  border-color: rgb(var(--danger-5)) !important;
}
:global(.migration-confirm-modal .arco-btn-primary.arco-btn-status-danger:active) {
  background: rgb(var(--danger-7)) !important;
  border-color: rgb(var(--danger-7)) !important;
}
.migration-confirm-summary {
  display: grid;
  gap: 12px;
  margin: 0 0 20px;
  font-size: 13px;
  line-height: 1.6;
}
.migration-confirm-summary > div {
  display: grid;
  grid-template-columns: 88px minmax(0, 1fr);
  gap: 12px;
}
.migration-confirm-summary dt {
  color: var(--color-text-3);
  white-space: nowrap;
}
.migration-confirm-summary dd {
  margin: 0;
  color: var(--color-text-1);
  overflow-wrap: anywhere;
}
.migration-confirm-address {
  display: block;
  color: var(--color-text-3);
  font-size: 12px;
}
/* 高级设置 —— 轻量分组标题，替代厚重的 a-divider */
.adv-section-title {
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text-1);
  margin-bottom: 10px;
}
.adv-section-title:not(:first-child) {
  margin-top: 16px;
}
.adv-section-note {
  font-weight: 400;
  font-size: 12px;
  color: var(--color-text-3);
  margin-left: 6px;
}
.adv-subtitle {
  font-size: 12px;
  color: var(--color-text-3);
  margin-bottom: 8px;
}
.adv-check {
  margin-bottom: 8px;
}
.adv-hint {
  font-size: 12px;
  color: var(--color-text-3);
  line-height: 1.5;
  margin-top: 4px;
}
.log-line {
  line-height: 1.6;
  white-space: pre-wrap;
  word-break: break-all;
}
.log-error { color: #f47174; }
.log-warn  { color: #e5c07b; }
.log-done  { color: #98c379; }
</style>

<style src="@/styles/migration-workspace.css"></style>
