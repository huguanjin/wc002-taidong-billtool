// 把官方折扣规则整理成一段可以直接发给别人的说明文字。纯函数：折扣一律按后端给的字符串处理，
// 「折」的换算用小数点右移（字符串操作），不经过浮点数，避免 0.78 显示成 7.800000000000001 折。

const OPEN_START = '1970-01-01' // 规则不填开始日期时后端存的值

// "0.7800" → "0.78"；"1.0000" → "1"；"0.0000" → "0"
export function trimFactor(s) {
  let t = String(s === undefined || s === null ? '' : s).trim()
  if (t.includes('.')) t = t.replace(/0+$/, '').replace(/\.$/, '')
  return t === '' ? '0' : t
}

// 价格系数 → 「折」：0.78 → 7.8折，0.05 → 0.5折，0 → 免费，1 → 原价。异常值返回空串。
export function zheText(s) {
  const t = trimFactor(s)
  if (t === '0') return '免费'
  if (t === '1') return '原价'
  const m = t.match(/^0\.(\d+)$/)
  if (!m) return ''
  const digits = m[1]
  const rest = digits.slice(1)
  return `${digits[0]}${rest ? '.' + rest : ''}折`
}

export function discountLabel(s) {
  const zhe = zheText(s)
  return zhe ? `${trimFactor(s)}（${zhe}）` : trimFactor(s)
}

function rangeText(r) {
  const open = r.startDate === OPEN_START || !r.startDate
  if (open && !r.endDate) return ''
  if (open) return `至 ${r.endDate} 止`
  return r.endDate ? `${r.startDate} ~ ${r.endDate}` : `${r.startDate} 起`
}

function stateOf(r, asOf) {
  if (r.startDate && r.startDate > asOf) return 'future'
  if (r.endDate && asOf > r.endDate) return 'expired'
  return 'active'
}

const STATE_LABEL = { future: '未生效', expired: '已过期', active: '' }

const INTRO = '折扣为价格系数：0.8 即 8 折，0 为免费，1 为原价；临时优惠在其生效日期内优先于常规折扣。'

function signed(s) {
  const t = trimFactor(s)
  return t !== '0' && !t.startsWith('-') ? `+${t}` : t
}

// 官方 / 客户共用的排版。cfg.title 是标题行；cfg.withDefault 是否列「客户默认折扣」；cfg.extraOf(rule) 给每条规则追加的内容（如「，官方 0.8（8折）」）。
function build(rules, opts, cfg) {
  const { asOf, includeExpired = false, seriesOrder = [] } = opts
  const order = (t) => {
    const i = seriesOrder.indexOf(t)
    return i < 0 ? seriesOrder.length : i
  }
  const byTarget = (a, b) => order(a.target) - order(b.target) || (a.target < b.target ? -1 : a.target > b.target ? 1 : 0)
  const byStart = (a, b) => (a.startDate < b.startDate ? -1 : a.startDate > b.startDate ? 1 : 0)
  const scopes = cfg.withDefault ? ['default', 'series', 'model'] : ['series', 'model']

  const usable = rules
    .filter((r) => scopes.includes(r.scope))
    .map((r) => ({ r, state: stateOf(r, asOf) }))
    .filter((x) => x.state !== 'expired' || includeExpired)

  const lines = [cfg.title, INTRO]

  const baseSection = (title, scope) => {
    const items = usable
      .filter((x) => x.r.scope === scope && x.r.kind !== 'override')
      .sort((a, b) => byTarget(a.r, b.r) || byStart(a.r, b.r))
    if (items.length === 0) return
    lines.push('', `【${title}】`)
    for (const { r, state } of items) {
      const note = [rangeText(r), STATE_LABEL[state]].filter(Boolean).join('，')
      lines.push(`${r.target || '客户默认折扣'}：${discountLabel(r.discount)}${cfg.extraOf(r)}${note ? `（${note}）` : ''}`)
    }
  }
  baseSection('默认', 'default')
  baseSection('按系列', 'series')
  baseSection('按模型', 'model')

  // 临时优惠：折扣、起止日期、备注（以及要显示的官方折扣 / 差）都相同的合并成一行。
  const subs = usable.filter((x) => x.r.kind === 'override')
  if (subs.length > 0) {
    const groups = new Map()
    for (const { r, state } of subs) {
      const key = [r.scope, trimFactor(r.discount), r.startDate, r.endDate, r.note || '', cfg.extraOf(r)].join('|')
      if (!groups.has(key)) groups.set(key, { r, state, targets: [] })
      groups.get(key).targets.push(r)
    }
    const out = [...groups.values()]
    for (const g of out) g.targets.sort(byTarget)
    out.sort((a, b) => byStart(a.r, b.r) || byTarget(a.targets[0], b.targets[0]))
    lines.push('', '【临时优惠】')
    for (const g of out) {
      const names = g.targets.map((t) => t.target).join('、')
      const who = g.r.scope === 'series' ? `系列 ${names}` : g.r.scope === 'model' ? `模型 ${names}` : '客户默认折扣'
      const when = rangeText(g.r) || '长期'
      const tags = [STATE_LABEL[g.state]].filter(Boolean).join('，')
      const note = g.r.note ? `（${g.r.note}）` : ''
      lines.push(`${who}：${when}，折扣 ${discountLabel(g.r.discount)}${cfg.extraOf(g.r)}${note}${tags ? `【${tags}】` : ''}`)
    }
  }

  if (lines.length === 2) lines.push('', '暂无折扣规则。')
  return lines.join('\n')
}

/**
 * 官方折扣说明。
 * @param rules 规则列表（接口返回的字段：scope / kind / target / discount / startDate / endDate / note）
 * @param opts.asOf 以哪一天为「当前」，YYYY-MM-DD
 * @param opts.includeExpired 是否列出已过期的规则
 * @param opts.seriesOrder 系列的显示顺序（系列名数组），不在里面的排后面
 */
export function buildOfficialDiscountText(rules, opts = {}) {
  return build(rules, opts, { title: `MiniMax 官方折扣（截至 ${opts.asOf}）`, withDefault: false, extraOf: () => '' })
}

/**
 * 客户折扣说明。官方折扣与折扣差是内部口径，默认都不出现，勾选了才写进去。
 * @param opts.customerName 客户名称
 * @param opts.showOfficial 每条规则后面附上官方折扣
 * @param opts.showSpread 每条规则后面附上折扣差（客户折扣 − 官方折扣）
 */
export function buildCustomerDiscountText(rules, opts = {}) {
  const { customerName = '', showOfficial = false, showSpread = false } = opts
  const extraOf = (r) => {
    if (r.scope === 'default') return '' // 默认折扣没有对应的官方折扣
    const parts = []
    if (showOfficial) parts.push(r.officialDiscount ? `官方 ${discountLabel(r.officialDiscount)}` : '官方未配置')
    if (showSpread && r.spread) parts.push(`差 ${signed(r.spread)}`)
    return parts.length ? `，${parts.join('，')}` : ''
  }
  const who = customerName ? `${customerName} ` : ''
  return build(rules, opts, { title: `MiniMax ${who}客户折扣（截至 ${opts.asOf}）`, withDefault: true, extraOf })
}