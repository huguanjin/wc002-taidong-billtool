// MiniMax 账单页面共用的请求与展示工具。
// 金额一律由后端给出字符串（4 位小数），前端只做展示，不做任何数值运算（避免 float 误差）。

export async function mmApi(url, options, onUnauthorized) {
  const resp = await fetch(url, options)
  const data = await resp.json().catch(() => ({}))
  if (!resp.ok) {
    if (resp.status === 401 && onUnauthorized) onUnauthorized()
    const err = new Error(data.error || `请求失败（${resp.status}）`)
    err.status = resp.status
    err.data = data
    throw err
  }
  return data
}

export function mmPost(url, body, onUnauthorized) {
  return mmApi(
    url,
    { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) },
    onUnauthorized,
  )
}

export function mmQuery(params) {
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(params || {})) {
    if (v !== undefined && v !== null && v !== '' && v !== 0) q.set(k, v)
  }
  const s = q.toString()
  return s ? '?' + s : ''
}

// 千分位分组（纯字符串操作，不转数字）。
export function groupDigits(s) {
  if (s === undefined || s === null || s === '') return ''
  const str = String(s)
  const neg = str.startsWith('-')
  const body = neg ? str.slice(1) : str
  const dot = body.indexOf('.')
  const intPart = dot >= 0 ? body.slice(0, dot) : body
  const frac = dot >= 0 ? body.slice(dot) : ''
  return (neg ? '-' : '') + intPart.replace(/\B(?=(\d{3})+(?!\d))/g, ',') + frac
}

export function accountLabel(acc) {
  return acc === 'cn' ? '国内' : acc === 'os' ? '海外' : acc
}

export function currentMonth() {
  const d = new Date()
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}`
}

export function prevMonth() {
  const d = new Date()
  d.setDate(1)
  d.setMonth(d.getMonth() - 1)
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}`
}
