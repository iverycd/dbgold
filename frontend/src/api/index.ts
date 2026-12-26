import axios, { type InternalAxiosRequestConfig } from 'axios'

const api = axios.create({ baseURL: '/api', timeout: 30000 })

// Axios 在创建请求时复制默认请求头。即使另一个标签页刚刚切换账号，
// 已创建的请求也只能携带发起页面的凭据。
export function setApiToken(token: string | null) {
  api.defaults.headers.common.Authorization = token ? `Bearer ${token}` : undefined
}

function isCurrentSession(config: InternalAxiosRequestConfig) {
  const token = localStorage.getItem('token')
  return !!token && config.headers.Authorization === `Bearer ${token}`
}

api.interceptors.request.use((config) => {
  if (config.url === '/auth/login') {
    config.headers.delete('Authorization')
  } else if (config.headers.Authorization && !isCurrentSession(config)) {
    throw new Error('登录状态已变更，请刷新页面后重试')
  }
  return config
})

api.interceptors.response.use(
  (response) => response,
  (error) => {
    // 只处理当前登录的 401，避免旧请求清掉新账号的登录状态。
    if (error.response?.status === 401 && error.config && isCurrentSession(error.config)) {
      localStorage.removeItem('token')
      // 本窗口收不到自己的 storage 事件。允许查询页先清理会话并接管跳转。
      if (window.dispatchEvent(new Event('dbgold:session-expired', { cancelable: true }))) {
        window.location.href = '/login'
      }
    }
    return Promise.reject(error)
  }
)

export default api
