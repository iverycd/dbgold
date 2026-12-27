<template>
  <app-layout v-if="showLayout">
    <router-view :key="route.path === '/migration' ? String(route.query.assessment || '') : undefined" />
  </app-layout>
  <router-view v-else />
</template>

<script setup lang="ts">
import { computed, onMounted } from 'vue'
import { useRoute } from 'vue-router'
import { useAuthStore } from '@/stores/auth'
import AppLayout from '@/components/AppLayout.vue'

const auth = useAuthStore()
const route = useRoute()

const showLayout = computed(() => !!auth.token && route.matched.length > 0 && route.path !== '/login' && !route.meta.standalone)

onMounted(() => {
  if (auth.token) {
    auth.fetchMe()
  }
})
</script>
