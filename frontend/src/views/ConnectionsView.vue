<template>
  <div>
    <div style="display: flex; justify-content: space-between; align-items: center; margin-bottom: 16px">
      <h2 style="margin: 0">连接管理</h2>
      <a-button type="primary" @click="openCreate">
        <template #icon><icon-plus /></template>
        新建连接
      </a-button>
    </div>

    <div style="display: flex; flex-wrap: wrap; align-items: center; gap: 12px; margin-bottom: 12px">
      <a-select
        v-model="envFilter"
        placeholder="按环境筛选"
        allow-clear
        allow-search
        style="width: 180px"
        :options="envHistory"
      />
      <a-input-search
        v-model="searchKeyword"
        placeholder="搜索名称、主机或数据库"
        aria-label="搜索名称、主机或数据库"
        allow-clear
        style="width: 300px; max-width: 100%"
      />
    </div>

    <a-table
      :data="filteredConnections"
      :loading="loading"
      row-key="id"
      :pagination="pagination"
      @page-change="handlePageChange"
      @page-size-change="handlePageSizeChange"
    >
      <template #empty>暂无匹配的连接</template>
      <template #columns>
        <a-table-column title="名称" data-index="name" />
        <a-table-column title="类型" data-index="db_type" :width="100">
          <template #cell="{ record }">
            <a-tag :color="getDbTypeColor(record.db_type)" size="small">{{ getDbTypeLabel(record.db_type) }}</a-tag>
          </template>
        </a-table-column>
        <a-table-column title="环境" data-index="env" :width="100">
          <template #cell="{ record }">
            <a-tag v-if="record.env" :color="getEnvColor(record.env)" size="small">{{ record.env }}</a-tag>
            <span v-else style="color: var(--color-text-3)">-</span>
          </template>
        </a-table-column>
        <a-table-column title="主机" data-index="host" />
        <a-table-column title="端口" data-index="port" :width="80">
          <template #cell="{ record }">
            {{ isSQLServerInstance(record) ? '自动' : record.port }}
          </template>
        </a-table-column>
        <a-table-column title="数据库" data-index="database" />
        <a-table-column v-if="isAdmin" title="所属用户" data-index="owner_username" :width="120">
          <template #cell="{ record }">
            <a-tag size="small" color="arcoblue">{{ record.owner_username || '-' }}</a-tag>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="200">
          <template #cell="{ record }">
            <a-space>
              <a-button size="small" @click="openEdit(record)">编辑</a-button>
              <a-button size="small" status="success" :loading="testingId === record.id" @click="handleTest(record)">测试</a-button>
              <a-popconfirm content="确认删除此连接？" @ok="handleDelete(record.id)">
                <a-button size="small" status="danger">删除</a-button>
              </a-popconfirm>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <a-modal
      v-model:visible="modalVisible"
      :title="editingId ? '编辑连接' : '新建连接'"
      :mask-closable="false"
      @before-ok="handleSubmit"
      @cancel="modalVisible = false"
      :ok-loading="submitting"
    >
      <a-form :model="form" layout="vertical" ref="formRef" :class="{ 'mongo-connection': isMongo }">
        <a-form-item label="名称" field="name" :rules="[{ required: true, message: '请输入名称' }]">
          <a-input v-model="form.name" placeholder="连接名称" />
        </a-form-item>
        <a-form-item label="数据库类型" field="db_type" :rules="[{ required: true }]">
          <a-select v-model="form.db_type" placeholder="选择数据库类型">
            <a-option value="mysql">MySQL</a-option>
            <a-option value="postgres">PostgreSQL</a-option>
            <a-option value="oracle">Oracle</a-option>
            <a-option value="sqlserver">SQL Server</a-option>
            <a-option value="gaussdb">GaussDB</a-option>
            <a-option value="dameng">DaMeng（达梦）</a-option>
            <a-option value="seabox">SeaBox</a-option>
            <a-option value="highgo">HighGo（瀚高）</a-option>
            <a-option value="vastbase">Vastbase（海量数据库）</a-option>
            <a-option value="gbase">GBase（PG兼容）</a-option>
            <a-option value="gbase8a">GBase 8a（9.5.3.28）</a-option>
            <a-option value="kingbase">Kingbase（人大金仓）</a-option>
            <a-option value="xugu">Xugu（虚谷数据库）</a-option>
            <a-option value="oscar">Oscar（神通数据库）</a-option>
            <a-option value="mongodb">MongoDB</a-option>
          </a-select>
        </a-form-item>
        <a-row :gutter="12">
          <a-col :span="16">
            <a-form-item label="主机" field="host" :rules="[{ required: true }]">
              <a-input v-model="form.host" placeholder="localhost" />
              <template v-if="form.db_type === 'sqlserver'" #extra>支持主机地址或 主机\实例名</template>
              <template v-if="isMongo" #extra>填写主机名或 IP，请勿粘贴连接 URI。</template>
            </a-form-item>
          </a-col>
          <a-col :span="8">
            <a-form-item label="端口" field="port" :rules="[{ required: true }]">
              <a-input-number v-model="form.port" :disabled="isInstanceConnection" :min="1" :max="65535" style="width: 100%" />
              <template v-if="isInstanceConnection" #extra>按实例名连接，自动获取端口</template>
            </a-form-item>
          </a-col>
        </a-row>
        <template v-if="isMongo">
          <a-form-item label="附加节点" field="mongo_seeds">
            <a-input v-model="form.mongo_seeds" placeholder="可选，如 db2:27017,db3:27017" />
          </a-form-item>
          <a-row :gutter="12">
            <a-col :span="16">
              <a-form-item label="副本集名称" field="mongo_replica_set">
                <a-input v-model="form.mongo_replica_set" placeholder="可选，如 rs0" />
              </a-form-item>
            </a-col>
            <a-col :span="8">
              <a-form-item label="启用 TLS" field="mongo_tls">
                <a-switch v-model="form.mongo_tls" />
              </a-form-item>
            </a-col>
          </a-row>
        </template>
        <a-form-item :label="form.db_type === 'oracle' ? 'Service Name' : '数据库名'" field="database" :rules="[{ required: !isMongo && form.db_type !== 'mysql' && form.db_type !== 'dameng', message: '请输入数据库名' }]">
          <a-input v-model="form.database" :placeholder="isMongo ? '可在单次迁移时指定目标库' : form.db_type === 'oracle' ? 'Oracle Service Name（不是 Schema）' : '数据库名'" />
        </a-form-item>
        <a-form-item v-if="isMongo" label="认证库（authSource）" field="mongo_auth_source">
          <a-input v-model="form.mongo_auth_source" placeholder="默认 admin" />
        </a-form-item>
        <a-form-item label="用户名" field="username" :rules="[{ required: !isMongo || !!form.password }]">
          <a-input v-model="form.username" :placeholder="isMongo ? '无认证时，用户名和密码同时留空' : '用户名'" />
        </a-form-item>
        <a-form-item label="密码" field="password" :rules="[{ required: !canRetainPassword && (!isMongo || !!form.username) }]">
          <a-input-password v-model="form.password" :placeholder="canRetainPassword ? '留空不修改' : '密码'" />
          <template v-if="isMongo && editingId && !form.username" #extra>保存时将清除已有认证凭据。</template>
        </a-form-item>
        <a-form-item label="环境" field="env">
          <a-auto-complete
            v-model="form.env"
            :data="envHistory"
            placeholder="如：测试 / 仿真 / 生产，可自定义输入"
            allow-clear
          />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { ref, reactive, onMounted, watch, computed } from 'vue'
import { Message } from '@arco-design/web-vue'
import {
  listConnections,
  createConnection,
  updateConnection,
  deleteConnection,
  testConnection,
  type Connection,
} from '@/api/connections'
import { getDbTypeColor, getDbTypeLabel } from '@/utils/dbType'
import { useAuthStore } from '@/stores/auth'

const auth = useAuthStore()
const isAdmin = computed(() => auth.user?.role === 'admin')
const connections = ref<Connection[]>([])
const loading = ref(false)
const testingId = ref<number | null>(null)
const modalVisible = ref(false)
const submitting = ref(false)
const editingId = ref<number | null>(null)
const formRef = ref<{ validate: () => Promise<Record<string, unknown> | undefined> } | null>(null)

const defaultForm = () => ({
  name: '',
  db_type: 'mysql',
  host: 'localhost',
  port: 3306,
  database: '',
  username: '',
  password: '',
  env: '',
  mongo_seeds: '',
  mongo_auth_source: '',
  mongo_replica_set: '',
  mongo_tls: false,
})

const form = reactive(defaultForm())
const isMongo = computed(() => form.db_type === 'mongodb')
const canRetainPassword = computed(() => {
  const original = connections.value.find(c => c.id === editingId.value)
  if (!original || (original.db_type === 'mongodb') !== isMongo.value) return false
  return !isMongo.value || !!(form.username && original.username)
})
function isSQLServerInstance(connection: { db_type: string; host: string }): boolean {
  const separator = connection.host?.indexOf('\\') ?? -1
  return connection.db_type === 'sqlserver' && separator >= 0 && separator < connection.host.length - 1
}
const isInstanceConnection = computed(() => isSQLServerInstance(form))
watch(isInstanceConnection, (isInstance) => {
  // Keep a valid stored port for the existing API, even if it was cleared
  // before entering an instance name. The backend ignores it in this mode.
  if (isInstance && (!Number.isInteger(form.port) || form.port < 1 || form.port > 65535)) {
    form.port = 1433
  }
})
const envFilter = ref<string | undefined>(undefined)
const searchKeyword = ref('')
type PageSize = 20 | 50 | 100
const page = ref(1)
const pageSize = ref<PageSize>(20)

// envHistory：从已有连接里去重取出用过的环境值，供筛选下拉和表单联想使用
const envHistory = computed(() => {
  const set = new Set(connections.value.map((c) => c.env).filter((v): v is string => !!v))
  return Array.from(set).sort()
})

const filteredConnections = computed(() => {
  const keyword = searchKeyword.value.trim().toLowerCase()
  return connections.value.filter((c) => {
    if (envFilter.value && c.env !== envFilter.value) return false
    return !keyword || [c.name, c.host, c.database].some((value) =>
      (value ?? '').toLowerCase().includes(keyword),
    )
  })
})

const pagination = computed(() => ({
  current: page.value,
  pageSize: pageSize.value,
  total: filteredConnections.value.length,
  showTotal: true,
  showPageSize: true,
  pageSizeOptions: [20, 50, 100],
}))

// getEnvColor：环境是用户自定义文本，没有固定枚举，按内容哈希稳定映射到 Arco 标签色，
// 保证同一个环境名在列表里始终显示同一种颜色。
const ENV_COLORS = ['arcoblue', 'green', 'orange', 'red', 'purple', 'cyan', 'gold', 'magenta', 'lime', 'pinkpurple']
function getEnvColor(env: string): string {
  let hash = 0
  for (let i = 0; i < env.length; i++) {
    hash = (hash * 31 + env.charCodeAt(i)) >>> 0
  }
  return ENV_COLORS[hash % ENV_COLORS.length]
}

const defaultPortMap: Record<string, number> = {
  mysql: 3306,
  postgres: 5432,
  oracle: 1521,
  sqlserver: 1433,
  gaussdb: 5432,
  dameng: 5236,
  seabox: 7300,
  highgo: 5866,
  vastbase: 5432,
  gbase: 15400,
  gbase8a: 5258,
  kingbase: 54321,
  oscar: 2003,
  xugu: 5138,
  mongodb: 27017,
}

watch(() => form.db_type, (newType) => {
  if (editingId.value === null) {
    form.port = defaultPortMap[newType] ?? 3306
  }
})

watch([envFilter, searchKeyword], () => {
  page.value = 1
})

function handlePageChange(nextPage: number) {
  page.value = nextPage
}

function handlePageSizeChange(size: number) {
  pageSize.value = size === 50 || size === 100 ? size : 20
  page.value = 1
}

function ensureValidPage() {
  const maxPage = Math.max(1, Math.ceil(filteredConnections.value.length / pageSize.value))
  if (page.value > maxPage) page.value = maxPage
}

async function loadConnections() {
  loading.value = true
  try {
    const res = await listConnections()
    connections.value = res.data
    ensureValidPage()
  } catch {
    Message.error('加载连接列表失败')
  } finally {
    loading.value = false
  }
}

function openCreate() {
  editingId.value = null
  Object.assign(form, defaultForm())
  modalVisible.value = true
}

function openEdit(conn: Connection) {
  editingId.value = conn.id
  Object.assign(form, {
    name: conn.name,
    db_type: conn.db_type,
    host: conn.host,
    port: conn.port,
    database: conn.database,
    username: conn.username,
    password: '',
    env: conn.env || '',
    mongo_seeds: conn.mongo_seeds || '',
    mongo_auth_source: conn.mongo_auth_source || '',
    mongo_replica_set: conn.mongo_replica_set || '',
    mongo_tls: !!conn.mongo_tls,
  })
  modalVisible.value = true
}

async function handleSubmit(done: (closed: boolean) => void) {
  const valid = await formRef.value?.validate()
  if (valid) {
    done(false)
    return
  }
  submitting.value = true
  try {
    const { mongo_seeds, mongo_auth_source, mongo_replica_set, mongo_tls, ...common } = form
    const payload = isMongo.value ? { ...common, mongo_seeds, mongo_auth_source, mongo_replica_set, mongo_tls } : common
    if (editingId.value) {
      await updateConnection(editingId.value, payload)
      Message.success('更新成功')
    } else {
      await createConnection(payload)
      Message.success('创建成功')
    }
    done(true)
    await loadConnections()
  } catch (error: any) {
    Message.error(error?.response?.data?.error || '操作失败')
    done(false)
  } finally {
    submitting.value = false
  }
}

async function handleTest(conn: Connection) {
  testingId.value = conn.id
  try {
    await testConnection(conn.id)
    Message.success('连接成功')
  } catch (e: any) {
    const detail = e?.response?.data?.error
    Message.error(detail ? `连接失败：${detail}` : '连接失败')
  } finally {
    testingId.value = null
  }
}

async function handleDelete(id: number) {
  try {
    await deleteConnection(id)
    Message.success('删除成功')
    await loadConnections()
  } catch {
    Message.error('删除失败')
  }
}

onMounted(loadConnections)
</script>

<style scoped>
.mongo-connection { max-height: calc(100vh - 200px); overflow-y: auto; padding-right: 8px; }
.mongo-connection :deep(.arco-form-item) { margin-bottom: 12px; }
</style>
