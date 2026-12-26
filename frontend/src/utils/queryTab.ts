const QUERY_TAB_NAME = 'dbgold-query-center'

export function openQueryTab(href: string, token: string | null, warn: (message: string) => void) {
  if (!token || token !== localStorage.getItem('token')) {
    warn('登录状态已变更，请刷新页面后再打开查询中心。')
    return
  }

  const target = new URL(href, window.location.href)
  const switchManually = () => warn('请在浏览器中手动切换到查询中心标签页。')
  try {
    // An empty URL looks up the named tab without reloading its database sessions.
    let tab = window.open('', QUERY_TAB_NAME)
    if (tab && !tab.closed && tab.location.href !== 'about:blank' &&
        (tab.location.origin !== target.origin || tab.location.pathname !== target.pathname)) {
      // The user navigated away. Leave their page intact and reclaim the name once.
      tab.name = ''
      tab = window.open('', QUERY_TAB_NAME)
    }
    if (!tab || tab.closed) {
      warn('查询中心未能打开，请允许本站打开新标签页后重试。')
      return
    }
    if (tab.location.href === 'about:blank') {
      tab.opener = null
      tab.location.replace(target.href)
    }
    tab.focus()
    // Browsers may ignore focus() without throwing.
    window.setTimeout(() => {
      if (tab.closed || !document.hasFocus()) return
      try {
        if (!tab.document.hasFocus()) switchManually()
      } catch {
        // The tab has navigated to a different origin.
      }
    }, 500)
  } catch {
    switchManually()
  }
}

export function releaseQueryTab() {
  if (window.name === QUERY_TAB_NAME) window.name = ''
}
