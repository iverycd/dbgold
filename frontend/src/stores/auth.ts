import { defineStore } from 'pinia'
import { ref, watch } from 'vue'
import { setApiToken } from '@/api'
import { login as apiLogin, getMe } from '@/api/auth'
import type { User } from '@/api/auth'

export const useAuthStore = defineStore('auth', () => {
  const token = ref<string | null>(localStorage.getItem('token'))
  const user = ref<User | null>(null)
  watch(token, setApiToken, { immediate: true, flush: 'sync' })

  async function login(username: string, password: string) {
    const res = await apiLogin(username, password)
    token.value = res.data.token
    user.value = { ...res.data.user, enabled: true, created_at: '' }
    localStorage.setItem('token', res.data.token)
  }

  async function fetchMe() {
    const requestedToken = token.value
    if (!requestedToken) return
    try {
      const res = await getMe()
      if (token.value === requestedToken && localStorage.getItem('token') === requestedToken) {
        user.value = res.data
      }
    } catch {
      if (token.value === requestedToken) logout()
    }
  }

  function logout() {
    if (token.value && localStorage.getItem('token') === token.value) localStorage.removeItem('token')
    token.value = null
    user.value = null
  }

  return { token, user, login, fetchMe, logout }
})
