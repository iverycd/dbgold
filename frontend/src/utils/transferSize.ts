export function scaledBytes(value: number | null): string {
  if (value === null) return '—'
  const rank = Math.max(0, Math.min(5, Math.floor(Math.log10(value || 1) / 3)))
  return `${(value / 1000 ** rank).toLocaleString('zh-CN', { maximumFractionDigits: 2 })} ${['B', 'KB', 'MB', 'GB', 'TB', 'PB'][rank]}`
}
