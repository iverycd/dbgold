<template>
  <div class="scope-fields">
    <div v-if="!endpoint.fixed || endpoint.catalog" class="scope-field">
      <span>{{ endpoint.fixed ? '连接服务' : '数据库' }}</span>
      <a-input v-if="endpoint.fixed" :model-value="endpoint.catalog" readonly />
      <a-select v-else :model-value="endpoint.catalog || undefined" :options="catalogs"
        :aria-label="label + '数据库'" placeholder="选择或输入数据库" allow-search allow-create allow-clear
        :loading="endpoint.loadingCatalogs" :disabled="disabled || !endpoint.id"
        @change="endpoint.selectCatalog(String($event ?? ''))" />
      <small v-if="endpoint.catalogError" role="alert">
        {{ endpoint.catalogError }} <a-link :disabled="disabled" @click="endpoint.loadCatalogs()">重试</a-link>
      </small>
    </div>
    <div v-if="!endpoint.single" class="scope-field">
      <span>Schema</span>
      <div class="scope-picker">
        <a-select :model-value="endpoint.schema || undefined" :options="endpoint.schemas"
          :aria-label="label + ' Schema'" placeholder="选择或输入 Schema" allow-search allow-create allow-clear
          :loading="endpoint.loadingSchemas" :disabled="!canRead || endpoint.loadingSchemas"
          @change="endpoint.selectSchema(String($event ?? ''))" />
        <a-button v-if="endpoint.id" :disabled="!canRead || endpoint.loadingSchemas" :aria-label="'刷新' + label + ' Schema'"
          title="刷新 Schema" @click="endpoint.loadSchemas()"><template #icon><icon-refresh /></template></a-button>
      </div>
      <small v-if="endpoint.schemaError" role="alert">
        {{ endpoint.schemaError }} <a-link :disabled="!canRead || endpoint.loadingSchemas" @click="endpoint.loadSchemas()">重试</a-link>
      </small>
    </div>
  </div>
</template>
<script setup lang="ts">
import { computed } from 'vue'
import type { ScopeEndpoint } from '@/composables/migrationScope'

const props = defineProps<{ endpoint: ScopeEndpoint; label: string; disabled?: boolean }>()
const canRead = computed(() => !props.disabled && !!props.endpoint.id && (props.endpoint.fixed || !!props.endpoint.catalog.trim()))
const catalogs = computed(() => [...new Set([props.endpoint.catalog, ...props.endpoint.catalogs].filter(Boolean))])
</script>
<style scoped>
.scope-fields { display:flex; flex-wrap:wrap; gap:12px; margin-top:12px; }
.scope-field { display:grid; flex:1 1 148px; min-width:0; gap:6px; align-content:start; color:var(--color-text-2); font-size:13px; }
.scope-picker { display:flex; gap:6px; min-width:0; }
.scope-picker .arco-select { flex:1; min-width:0; }
small { color:rgb(var(--danger-6)); overflow-wrap:anywhere; font-size:12px; }
</style>
