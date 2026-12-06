// 渲染冒烟测试：把真实的组件在 Node 里服务端渲染一遍，再加一道「模板里用到的名字都存在」的静态检查。
//
// 为什么需要它：`vite build` 对下面几类错误一概放行，它们都只在**渲染期**才抛异常，
// 表现是整个页面白屏（组件被 Vue 卸载），而这个页面已经因此白屏过两次——
//   · v-if 与 v-for 写在同一个元素上（v-if 先执行，此时循环变量还不存在）
//   · 兄弟节点引用了 v-for 的别名（别名只在带 v-for 的那个元素里有效）
//   · 模板里用了脚本里不存在的名字（拼错的函数名 / 变量名）
// check-vue-templates.mjs 用文本规则挡前两类；这里补上「真的渲染一遍」，并补上第三类的静态检查。
//
// 渲染用的是 SSR：不需要浏览器，也不需要 jsdom。组件内部状态（tasks、runResults ……）
// 在 created 钩子里直接写进 setupState，就能把页面推到「核对窗口打开」「被补录拦下」之类
// 平时要点好几步才能到的状态，逐个渲染一遍。
//
// 用法：node scripts/smoke-render.mjs   （npm run build 会自动先跑它）

import { readFileSync, readdirSync } from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { createServer } from 'vite'
import { createSSRApp } from 'vue'
import { renderToString } from 'vue/server-renderer'
import { compileScript, compileTemplate, parse } from 'vue/compiler-sfc'

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')
const srcDir = path.join(root, 'src')

let failures = 0
const fail = (msg) => {
  failures++
  console.error('  ✗ ' + msg)
}
const pass = (msg) => console.log('  ✓ ' + msg)

// 卡死比失败更糟（CI 会一直挂着），给一个总的兜底超时。
setTimeout(() => {
  console.error('渲染冒烟测试超时（90s），强制退出')
  process.exit(2)
}, 90_000).unref()

// ---------------------------------------------------------------------------
// 检查一：模板里引用的名字，脚本里都得有。
//
// 用与 plugin-vue 相同的方式编译模板（带上 <script setup> 的 bindings）：
// 能在脚本里找到的名字会被编成 $setup.xxx，**找不到的编成 _ctx.xxx**。
// 所以编出来的渲染函数里凡是出现 _ctx.xxx，就是模板用了脚本里不存在的名字。
// ---------------------------------------------------------------------------
function unresolvedNames(file) {
  const source = readFileSync(file, 'utf8')
  const { descriptor, errors } = parse(source, { filename: file })
  if (errors.length) throw errors[0]
  if (!descriptor.template) return []
  const id = 'smoke'
  const script = compileScript(descriptor, { id, inlineTemplate: false })
  const tpl = compileTemplate({
    source: descriptor.template.content,
    filename: file,
    id,
    compilerOptions: { bindingMetadata: script.bindings, prefixIdentifiers: true },
  })
  if (tpl.errors.length) throw tpl.errors[0]

  // $emit / $slots 一类是 Vue 自带的实例属性；window / document 是浏览器全局。
  const allowed = new Set(['window', 'document', 'navigator', 'console', 'location'])
  const names = new Set()
  for (const m of tpl.code.matchAll(/_ctx\.([A-Za-z_]\w*)/g)) names.add(m[1])
  return [...names].filter((n) => !allowed.has(n))
}

console.log('检查一：模板引用的名字在脚本里都存在')
const sfcFiles = readdirSync(srcDir).filter((f) => f.endsWith('.vue'))
for (const f of sfcFiles) {
  try {
    const missing = unresolvedNames(path.join(srcDir, f))
    if (missing.length > 0) fail(`${f}：模板用到了脚本里不存在的名字 → ${missing.join(', ')}`)
    else pass(f)
  } catch (err) {
    fail(`${f}：编译失败 → ${err.message}`)
  }
}

// ---------------------------------------------------------------------------
// 检查二：把组件推到各种状态，逐个渲染，要求不抛异常、不出现渲染期告警。
// ---------------------------------------------------------------------------

// 这些告警都意味着「渲染期访问了不存在的东西」，是白屏的前兆。
const FATAL_WARN = /was accessed during render but is not defined|Cannot read prop|is not a function|is not defined/

const vite = await createServer({
  root,
  logLevel: 'error',
  appType: 'custom',
  server: { middlewareMode: true, hmr: false, ws: false, watch: null },
  optimizeDeps: { noDiscovery: true, include: [] },
})

async function loadSfc(name) {
  return (await vite.ssrLoadModule('/src/' + name)).default
}

// render 渲染一次组件。state 里的键直接写进它的 setupState（相当于用户已经操作到了那一步）。
async function render(Component, state = {}) {
  const warnings = []
  const app = createSSRApp(Component)
  app.config.warnHandler = (msg) => warnings.push(msg)
  app.config.errorHandler = (err) => {
    throw err
  }
  app.mixin({
    created() {
      // 只对根组件写状态。不能用 this.$.type === Component 判断：
      // 经过 vite 加载的 SFC，运行时拿到的组件对象与导入的默认导出并不是同一个引用。
      if (this.$.parent) return
      for (const [k, v] of Object.entries(state)) this.$.setupState[k] = v
    },
  })
  const html = await renderToString(app)
  return { html, warnings }
}

// scenario 跑一个场景：渲染 → 检查无异常无致命告警 → 检查页面内容。
async function scenario(label, Component, state, { has = [], hasNot = [], regex = [], notRegex = [] } = {}) {
  let out
  try {
    out = await render(Component, state)
  } catch (err) {
    fail(`${label}：渲染抛异常 → ${err && err.message}`)
    return
  }
  const bad = out.warnings.filter((w) => FATAL_WARN.test(w))
  if (bad.length > 0) {
    fail(`${label}：渲染期告警 → ${bad[0].split('\n')[0]}`)
    return
  }
  const problems = []
  for (const s of has) if (!out.html.includes(s)) problems.push(`缺少「${s}」`)
  for (const s of hasNot) if (out.html.includes(s)) problems.push(`不该出现「${s}」`)
  for (const [re, why] of regex) if (!re.test(out.html)) problems.push(why)
  for (const [re, why] of notRegex) if (re.test(out.html)) problems.push(why)
  if (problems.length > 0) fail(`${label}：${problems.join('；')}`)
  else pass(label)
}

// ---- 造数据：形状与后端真实返回一致 ----

const task = (over = {}) => ({
  id: 1, customerId: 1, customerName: '龙树', name: '龙数9月',
  periodYear: 2026, periodMonth: 9,
  startAt: '2026-09-01T00:00:00', endAt: '2026-09-30T23:59:59',
  generateSanitized: true, generateCost: true, checkCost: true, reviewUpstream: true,
  useManualDiscount: false, billTemplate: '',
  settleCny: 732.4869, costCny: 66.656, profitCny: 665.8311, costedSettleCny: 732.4869,
  costComplete: true, lastRunAt: '2026-10-07T10:00:00Z', runCount: 1,
  summaryText: '客户：龙树\n账期：2026-09', ...over,
})

const reviewChannel = (over = {}) => ({
  channelId: 858, name: 'GLM-858', known: true, upstreamRatio: 0.4, isDomestic: false,
  groups: ['GLM'], models: ['glm-5.2', 'glm-5.1'], rows: 2925, amountCny: 405.94,
  allDomesticModels: true, anyDomesticModels: true, ...over,
})

const reviewResult = (over = {}) => ({
  taskId: 1, ok: false, needsUpstreamReview: true, taskName: '龙数9月',
  customerName: '龙树', customerId: 1, periodYear: 2026, periodMonth: 9,
  channelCheck: {
    needsUpstreamReview: true, totalRows: 7909,
    // no_upstream_ratio 在预检里是「渠道数」不是「行数」，核对窗口必须不拿它造句。
    uncostableRows: { no_upstream_ratio: 2, no_channel: 3 },
    reviewChannels: [
      reviewChannel(),
      reviewChannel({
        channelId: 669, name: 'MiniMax-669', upstreamRatio: 0.55, isDomestic: true,
        groups: ['M3'], models: ['MiniMax-M3'], rows: 1651, amountCny: 65.96,
      }),
      reviewChannel({
        channelId: 1234, name: '渠道 1234（不在渠道清单里）', known: false, upstreamRatio: null,
        groups: [], models: [], rows: 3, amountCny: 0.1,
        allDomesticModels: false, anyDomesticModels: false,
      }),
    ],
  },
  ...over,
})

const blockedResult = (over = {}) => ({
  taskId: 2, ok: false, needsChannelRatios: true, taskName: '孙鹏9月', customerId: 2,
  customerName: '孙鹏对公',
  channelCheck: {
    totalRows: 100, missingGroupRatioRows: 0, uncostableRows: { no_upstream_ratio: 1 },
    missing: [{
      channelId: 858, name: 'GLM-858', known: true, groups: ['GLM'], rowCount: 2925,
      isDomestic: false, models: ['glm-5.2'], allDomesticModels: true, anyDomesticModels: true,
    }],
  },
  ...over,
})

const okResult = (over = {}) => ({
  taskId: 3, ok: true, taskName: '巨日禄9月', billUrl: '/api/download/j/bill',
  costSummary: '客户：巨日禄\n上游成本：¥1', ...over,
})

console.log('检查二：BillTasks.vue 各状态渲染')
const BillTasks = await loadSfc('BillTasks.vue')

await scenario('空页面', BillTasks, {}, { has: ['账单导出任务'] })

await scenario('计划列表（含摘要展开行，v-for 作用域）', BillTasks, {
  tasks: [task(), task({ id: 2, name: '第二条', reviewUpstream: false, checkCost: false, billTemplate: 'simple', summaryText: '' })],
  expandedSummary: 1,
}, {
  has: ['龙数9月', '第二条', '客户：龙树'],
  // 「核对」标记只出现在勾了核对且开了成本核算的那一条上。
  regex: [[/class="tag"[^>]*>核对<\/span>/, '勾了核对的计划应带「核对」标记']],
})

// 分页：25 条计划 + 每页 20 → 第 1 页 20 行、分页条给出总数，且**只渲染当前页**。
const manyTasks = Array.from({ length: 25 }, (_, i) =>
  task({ id: i + 1, name: '计划' + (i + 1), generatedAt: `2026-10-${String(i + 1).padStart(2, '0')}T10:00:00Z` })
)
await scenario('计划列表：分页只渲染当前页', BillTasks, { tasks: manyTasks, pageSize: 20, page: 1 }, {
  has: ['共 25 条计划，第 1–20 条', '1 / 2', '计划25'],
  // 第 25 条不在第一页：它创建于 10 月 25 日，倒序后排在最后。
  hasNot: ['>计划1<'],
})

await scenario('计划列表：翻到第二页只剩 5 条', BillTasks, { tasks: manyTasks, pageSize: 20, page: 2 }, {
  has: ['共 25 条计划，第 21–25 条', '2 / 2', '计划1'],
})

await scenario('计划表单：勾了核对 → 说明文字出现', BillTasks, {
  showPlanForm: true,
  customers: [{ id: 1, name: '龙树', usernames: 'longshu' }],
  planForm: { id: 0, customerId: 1, name: '', startAt: '', endAt: '', generateSanitized: true,
    generateCost: true, checkCost: true, reviewUpstream: true, useManualDiscount: false, billTemplate: '' },
}, { has: ['执行时核对上游倍率与国模标识', '每次执行都会在导出日志后停下来'] })

await scenario('计划表单：成本核算关闭 → 核对开关禁用且不出说明', BillTasks, {
  showPlanForm: true,
  customers: [{ id: 1, name: '龙树', usernames: 'longshu' }],
  planForm: { id: 0, customerId: 1, name: '', startAt: '', endAt: '', generateSanitized: true,
    generateCost: true, checkCost: false, reviewUpstream: true, useManualDiscount: false, billTemplate: '' },
}, {
  has: ['执行时核对上游倍率与国模标识'],
  hasNot: ['每次执行都会在导出日志后停下来'],
  regex: [[/<input[^>]*type="checkbox"[^>]*disabled[^>]*>\s*执行时核对/, '成本核算关闭时核对开关应为禁用']],
})

await scenario('计划表单：简易模板 + 严格区分按次计费 → 说明出现', BillTasks, {
  showPlanForm: true,
  customers: [{ id: 1, name: '龙树', usernames: 'longshu' }],
  planForm: { id: 0, customerId: 1, name: '', startAt: '', endAt: '', generateSanitized: true,
    generateCost: true, checkCost: true, reviewUpstream: false, strictPerCall: true,
    useManualDiscount: false, billTemplate: 'simple' },
}, { has: ['成本严格区分按次计费模型', '单次调用费用'] })

await scenario('计划表单：标准模板不显示严格按次开关', BillTasks, {
  showPlanForm: true,
  customers: [{ id: 1, name: '龙树', usernames: 'longshu' }],
  planForm: { id: 0, customerId: 1, name: '', startAt: '', endAt: '', generateSanitized: true,
    generateCost: true, checkCost: true, reviewUpstream: false, strictPerCall: true,
    useManualDiscount: false, billTemplate: '' },
}, { hasNot: ['成本严格区分按次计费模型'] })

await scenario('被拦：按次计费模型待维护上游计费方式（草稿混着已选/未选）', BillTasks, {
  tasks: [task()],
  runResults: [blockedResult({
    channelCheck: {
      totalRows: 10, uncostableRows: { no_percall_config: 3 }, missing: [],
      missingPerCall: [
        { channelId: 925, channelName: 'OAI-925', model: 'vid-1', rows: 3, units: 3, sitePrice: 0.12,
          groups: ['oai'], amountCny: 12.5, avgSiteCny: 0.1 },
        { channelId: 940, channelName: '', model: 'vid-2', rows: 1, units: 1, sitePrice: 0.3,
          groups: [], amountCny: 1 },
      ],
    },
  })],
  blockedPerCallDraft: { '925|vid-1': { mode: 'per_call', fee: '0.5' } },
}, {
  has: ['按次计费模型的上游计费方式', 'vid-1', 'vid-2', 'OAI-925', '按次计费模型未维护上游计费方式'],
  notRegex: [[/执行失败 \d+ 条/, '被拦下不是失败']],
})

await scenario('核对窗口打开', BillTasks, {
  tasks: [task()],
  runResults: [reviewResult()],
  reviewOpen: true,
  // 倍率草稿故意混着字符串与数字：type=number 的 v-model 会给出 number，
  // 模板里的函数若直接 .trim() 就会在这里抛 TypeError（白屏）。
  reviewRatioDraft: { 858: '0.4', 669: 0.55, 1234: '' },
  reviewDomesticDraft: { 858: false, 669: true, 1234: false },
}, {
  has: [
    '核对上游渠道倍率与国模标识', 'GLM-858', 'MiniMax-669', '不在渠道清单里',
    '0.57 折', // 渠道 858：海外口径，0.4 ÷ 7
    '5.5 折', //  渠道 669：国模口径，0.55 就是 5.5 折
    '日志里只跑国产模型，通常应标为国模渠道', // 858 看起来该标国模却没标
    '还没维护倍率，必须填写', // 1234
    '3 行日志里取不到渠道号',
  ],
  hasNot: [
    '需要先补录', // 也不是缺倍率被拦
    '2 行渠道未维护', // 预检里这一类是渠道数，不能套进「N 行」
  ],
  notRegex: [[/执行失败 \d+ 条/, '不该出现「执行失败 N 条」标题']], // 停在核对上不是失败
  regex: [
    [/<button[^>]*btn-primary[^>]*disabled[^>]*>\s*确认无误/, '有渠道没填倍率时「继续」应禁用'],
  ],
})

await scenario('核对窗口：标了国模但模型名识别不出国产厂商 → 警示 7 倍风险', BillTasks, {
  tasks: [task()],
  runResults: [reviewResult({
    channelCheck: {
      needsUpstreamReview: true, totalRows: 10, uncostableRows: {},
      reviewChannels: [reviewChannel({
        channelId: 5, name: '豆包渠道', upstreamRatio: 0.4, isDomestic: true,
        models: ['doubao-pro-32k'], allDomesticModels: false, anyDomesticModels: false,
      })],
    },
  })],
  reviewOpen: true,
  reviewRatioDraft: { 5: '0.4' },
  reviewDomesticDraft: { 5: true },
}, {
  // 标准明细对识别不出的国产模型会把人民币刊例当美金再乘汇率，所以提示里要点明这个后果。
  has: ['豆包渠道', 'doubao-pro-32k', '按模型名识别不出国产厂商的模型', '偏高约 7 倍'],
})

await scenario('核对窗口：全部填好、有改动 → 按钮变成「保存修改并继续」且可点', BillTasks, {
  tasks: [task()],
  runResults: [reviewResult()],
  reviewOpen: true,
  // 渠道 1234 补上倍率；渠道 858 勾上国模（与库里现状不同 → 有改动）。
  reviewRatioDraft: { 858: '0.4', 669: '0.55', 1234: '0.6' },
  reviewDomesticDraft: { 858: true, 669: true, 1234: false },
}, {
  has: ['保存修改并继续执行', '2 个渠道的改动', '4 折'],
  regex: [[/<button[^>]*btn-primary(?![^>]*disabled)[^>]*>\s*保存修改并继续执行/, '填完且有改动时按钮应可点']],
})

await scenario('核对窗口关闭 → 结果区留重新打开的入口', BillTasks, {
  tasks: [task()], runResults: [reviewResult()], reviewOpen: false,
}, {
  has: ['等待核对上游倍率与国模标识（1 条）', '打开核对窗口', '还没有出账'],
  hasNot: ['modal-mask'],
  notRegex: [[/执行失败 \d+ 条/, '不该出现「执行失败 N 条」标题']],
})

await scenario('被缺倍率拦下：补录面板带国模勾选与提示', BillTasks, {
  tasks: [task()],
  runResults: [blockedResult()],
  blockedRatioDraft: { 858: 0.4 }, // number，同上
  blockedDomesticDraft: { 858: false },
}, {
  has: ['需要先补录（1 条）', '国模渠道', '折合官方折扣', '0.57 折', '待保存', '日志里只跑国产模型，通常应标为国模渠道'],
  notRegex: [[/执行失败 \d+ 条/, '不该出现「执行失败 N 条」标题']],
})

await scenario('成功 + 被拦 + 待核对 同时出现', BillTasks, {
  tasks: [task()],
  runResults: [okResult(), blockedResult(), reviewResult()],
  reviewOpen: true,
  reviewRatioDraft: { 858: '0.4', 669: '0.55', 1234: '' },
  reviewDomesticDraft: { 858: false, 669: true, 1234: false },
  blockedRatioDraft: {}, blockedDomesticDraft: { 858: false },
}, {
  has: ['执行成功 1 条', '需要先补录（1 条）', '核对上游渠道倍率与国模标识', '巨日禄9月'],
  notRegex: [[/执行失败 \d+ 条/, '不该出现「执行失败 N 条」标题']],
})

await scenario('脏数据：核对清单缺字段、草稿没初始化 → 不得抛异常', BillTasks, {
  runResults: [{
    taskId: 9, ok: false, needsUpstreamReview: true,
    channelCheck: { needsUpstreamReview: true, reviewChannels: [{ channelId: 9 }, { channelId: 10, upstreamRatio: 'x' }] },
  }],
  reviewOpen: true,
  // 草稿一个都没有——模板里所有取值函数都得带兜底。
  reviewRatioDraft: {}, reviewDomesticDraft: {},
}, { has: ['核对上游渠道倍率与国模标识', '还没维护倍率，必须填写'] })

console.log('检查二：ChannelRatios.vue 各状态渲染')
const ChannelRatios = await loadSfc('ChannelRatios.vue')

await scenario('渠道页：国模列与折合折扣', ChannelRatios, {
  channelsLoaded: true,
  channels: [
    { channelId: 858, name: 'GLM-858', channelType: 1, status: 1, upstreamRatio: 0.4, note: '', isDomestic: true },
    { channelId: 101, name: 'AZ', channelType: 1, status: 1, upstreamRatio: 1.8, note: '', isDomestic: false },
    { channelId: 7, name: '新渠道', channelType: 1, status: 1, upstreamRatio: null, note: '', isDomestic: false },
  ],
  ratioDraft: { 858: 0.4, 101: '1.8', 7: '' }, // 同样混着 number 与 string
  ratioNotes: { 858: '', 101: '', 7: '' },
  domesticDraft: { 858: true, 101: false, 7: false },
}, {
  has: ['国模渠道', '折合官方折扣', '4 折', '2.57 折'], // 858 国模 0.4→4 折；101 海外 1.8÷7=0.257→2.57 折
})

await scenario('渠道页：草稿为空也不得抛异常', ChannelRatios, {
  channelsLoaded: true,
  channels: [{ channelId: 1, name: 'x', upstreamRatio: null }],
  ratioDraft: {}, ratioNotes: {}, domesticDraft: {},
}, { has: ['渠道成本倍率维护'] })

console.log('检查二：ChannelModelBilling.vue 各状态渲染')
const ChannelModelBilling = await loadSfc('ChannelModelBilling.vue')

await scenario('上游计费方式页：清单与核对结果（含未维护、混合草稿类型）', ChannelModelBilling, {
  items: [
    { channelId: 1, channelName: 'A', model: 'gpt-image-2', mode: 'per_call', perCallCny: 0.1, updatedAt: '2026-10-10T10:00:00Z' },
    { channelId: 3, channelName: 'C', model: 'gpt-image-2', mode: 'per_token', perCallCny: 0, updatedAt: '2026-10-10T10:00:00Z' },
  ],
  logFiles: [{ name: '日志查询_x.tsv', path: '/d/x.tsv' }],
  selectedLog: '/d/x.tsv',
  status: {
    pendingCount: 1, totalRows: 4,
    items: [
      { channelId: 2, channelName: 'B', model: 'gpt-image-2', status: 'none', rows: 1, units: 1, amountCny: 0.14, avgSiteCny: 0.14, groups: ['g'] },
      { channelId: 1, channelName: 'A', model: 'gpt-image-2', status: 'per_call', perCallCny: 0.1, rows: 2, units: 2, amountCny: 0.2, avgSiteCny: 0.1, groups: [], estCostCny: 0.2 },
    ],
  },
  draft: { '1|gpt-image-2': { mode: 'per_call', fee: 0.12 } }, // 单次费用草稿是 number（type=number 的 v-model）
}, {
  has: ['上游计费方式维护', '未维护 1 项', '未维护', '按次', '按量', '¥0.2', 'gpt-image-2'],
})

await scenario('上游计费方式页：空状态不得抛异常', ChannelModelBilling, { items: [], status: null }, {
  has: ['还没有维护过'],
})

console.log('检查二：MiniMax 账单页面渲染')
const MmCustomers = await loadSfc('MmCustomers.vue')

// 回归：新增一个还没绑定 Key 的客户后，接口里的 keys 可能缺失（空数组被省略），页面曾因此整页白屏。
await scenario('MiniMax 客户管理：选中的客户没有 keys 字段 → 不得抛异常', MmCustomers, {
  customers: [{ id: 1, name: '新客户', currency: '', fxRate: '', status: 'active', note: '', keyCount: 0 }],
  selectedId: 1,
  showKeys: true,
  unbound: [],
}, { has: ['新客户', '按原币种', '已绑定（0）', '还没有绑定任何 Key'] })

const mmKey = (keyId, displayName, over = {}) => ({ keyId, displayName, latestName: displayName, customerId: 0, customerName: '', usage: [], ...over })
await scenario('MiniMax 管理 Key 弹窗：模糊搜索 date 能匹配 Dataeyes，归属别人的不可勾选', MmCustomers, {
  customers: [{ id: 1, name: '数眼', currency: '', fxRate: '', status: 'active', note: '', keyCount: 0, keys: [] }],
  selectedId: 1,
  showKeys: true,
  unbound: [],
  allKeys: [
    mmKey('2067165316965737074', 'Dataeyes'),
    mmKey('2124158788138181274', 'dataeyes-112226', { customerId: 2, customerName: '别家' }),
    mmKey('2065349946021781603', 'wcnb'),
  ],
  searchQ: 'date',
}, {
  has: ['Dataeyes', 'dataeyes-112226', '已归属「别家」', '共 2 个匹配', '全选可绑定的（1）'],
  hasNot: ['wcnb'],
})

const MmRules = await loadSfc('MmRules.vue')
const mmRule = (id, over = {}) => ({
  id, ownerType: 'official', customerId: 0, scope: 'series', kind: 'base', target: 'Hailuo', discount: '0.2300',
  startDate: '1970-01-01', endDate: '', priority: 20, note: '', state: 'active', seriesCode: '', updatedAt: '', updatedBy: 'admin', ...over,
})
await scenario('MiniMax 折扣维护：子规则挂在长期规则下面，只有子规则的目标给出提示', MmRules, {
  rules: [
    mmRule(1),
    mmRule(2, { kind: 'override', discount: '0.1500', startDate: '2026-11-20', endDate: '2026-11-22', priority: 120, state: 'expired' }),
    mmRule(3, { kind: 'override', target: 'M3', discount: '0.5000', startDate: '2026-11-01', endDate: '2026-11-03', priority: 120, state: 'expired' }),
  ],
}, {
  has: ['Hailuo', '长期有效', '└ 子规则', '2026-11-20 ~ 2026-11-22', '+ 子规则', '只有子规则、没有长期折扣', '补长期折扣'],
  hasNot: ['规则类型', '总折扣'],
  regex: [[/Hailuo[\s\S]*0\.2300[\s\S]*0\.1500/, '子规则应排在它的长期规则之后']],
})
await scenario('MiniMax 折扣维护：新建子规则表单不选类型、不选目标', MmRules, {
  rules: [mmRule(1)],
  showForm: true,
  draft: { id: 0, scope: 'series', kind: 'override', target: 'Hailuo', targets: [], discount: '', startDate: '', endDate: '', note: '' },
}, {
  has: ['新建子规则', '所属规则', '系列「Hailuo」，长期折扣 0.2300'],
  hasNot: ['规则类型', '可多选'],
})
const mmText = await vite.ssrLoadModule('/src/mmDiscountText.js')
const textRules = [
  mmRule(1, { target: 'H3', discount: '0.8000', startDate: '2026-01-01' }),
  mmRule(2, { target: 'H3', kind: 'override', discount: '0.0000', startDate: '2026-08-12', endDate: '2026-08-16', note: '官方免费体验' }),
  mmRule(3, { target: 'H3-Lite', discount: '0.6000' }),
  mmRule(4, { target: 'H3-Lite', kind: 'override', discount: '0.0000', startDate: '2026-08-12', endDate: '2026-08-16', note: '官方免费体验' }),
  mmRule(5, { target: 'M3', discount: '0.7800' }),
  mmRule(6, { target: 'tts语音系列', discount: '0.3500' }),
  mmRule(7, { target: 'M2.7', discount: '0.0500' }),
  mmRule(8, { target: 'M3', kind: 'override', discount: '0.5000', startDate: '2026-12-20', endDate: '2026-12-25' }),
  mmRule(9, { scope: 'model', target: 'speech-2.8-hd', discount: '1.0000' }),
  mmRule(10, { target: 'H3', startDate: '2025-01-01', endDate: '2025-12-31', discount: '0.9000' }),
  mmRule(11, { scope: 'default', target: '', discount: '0.5000' }),
]
const textOpts = { asOf: '2026-12-05', seriesOrder: ['M3', 'M2.7', 'H3', 'H3-Lite', 'tts语音系列'] }
const eq = (label, got, want) => (got === want ? pass(label) : fail(`${label}：\n--- 实际\n${got}\n--- 期望\n${want}`))
eq('折扣说明：折的换算不经过浮点', ['0.7800', '0.0500', '0.3500', '0.8', '1.0000', '0.0000', '0.123'].map(mmText.zheText).join(','), '7.8折,0.5折,3.5折,8折,原价,免费,1.23折')
eq('折扣说明：默认只列当前与未生效的，同一段免费体验合并；已过期与客户默认规则不列', mmText.buildOfficialDiscountText(textRules, textOpts), [
  'MiniMax 官方折扣（截至 2026-12-05）',
  '折扣为价格系数：0.8 即 8 折，0 为免费，1 为原价；临时优惠在其生效日期内优先于常规折扣。',
  '',
  '【按系列】',
  'M3：0.78（7.8折）',
  'M2.7：0.05（0.5折）',
  'H3：0.8（8折）（2026-01-01 起）',
  'H3-Lite：0.6（6折）',
  'tts语音系列：0.35（3.5折）',
  '',
  '【按模型】',
  'speech-2.8-hd：1（原价）',
  '',
  '【临时优惠】',
  '系列 M3：2026-12-20 ~ 2026-12-25，折扣 0.5（5折）【未生效】',
].join('\n'))
eq('折扣说明：勾选「包含已过期」后列出过期的常规折扣与临时优惠', mmText.buildOfficialDiscountText(textRules, { ...textOpts, includeExpired: true }), [
  'MiniMax 官方折扣（截至 2026-12-05）',
  '折扣为价格系数：0.8 即 8 折，0 为免费，1 为原价；临时优惠在其生效日期内优先于常规折扣。',
  '',
  '【按系列】',
  'M3：0.78（7.8折）',
  'M2.7：0.05（0.5折）',
  'H3：0.9（9折）（2025-01-01 ~ 2025-12-31，已过期）',
  'H3：0.8（8折）（2026-01-01 起）',
  'H3-Lite：0.6（6折）',
  'tts语音系列：0.35（3.5折）',
  '',
  '【按模型】',
  'speech-2.8-hd：1（原价）',
  '',
  '【临时优惠】',
  '系列 H3、H3-Lite：2026-08-12 ~ 2026-08-16，折扣 0（免费）（官方免费体验）【已过期】',
  '系列 M3：2026-12-20 ~ 2026-12-25，折扣 0.5（5折）【未生效】',
].join('\n'))
eq('折扣说明：没有规则', mmText.buildOfficialDiscountText([], textOpts), 'MiniMax 官方折扣（截至 2026-12-05）\n折扣为价格系数：0.8 即 8 折，0 为免费，1 为原价；临时优惠在其生效日期内优先于常规折扣。\n\n暂无折扣规则。')
const custRule = (id, over = {}) => mmRule(id, { ownerType: 'customer', customerId: 1, officialDiscount: '', spread: '', ...over })
const custRules = [
  custRule(1, { scope: 'default', target: '', discount: '0.8000' }),
  custRule(2, { target: 'H3', discount: '0.8500', officialDiscount: '0.8000', spread: '0.0500' }),
  custRule(3, { target: 'M3', discount: '0.8000', officialDiscount: '0.7800', spread: '0.0200' }),
  custRule(4, { target: 'X', discount: '0.7000' }), // 官方没配置
  custRule(5, { target: 'H3', kind: 'override', discount: '0.0000', startDate: '2026-08-12', endDate: '2026-08-16', note: '免费体验', officialDiscount: '0.0000', spread: '0.0000' }),
  custRule(6, { target: 'M3', kind: 'override', discount: '0.5000', startDate: '2026-12-20', endDate: '2026-12-25', officialDiscount: '0.5300', spread: '-0.0300' }),
]
const custOpts = { asOf: '2026-12-05', seriesOrder: ['M3', 'H3', 'X'], customerName: '数眼' }
const INTRO = '折扣为价格系数：0.8 即 8 折，0 为免费，1 为原价；临时优惠在其生效日期内优先于常规折扣。'
const custPlain = mmText.buildCustomerDiscountText(custRules, custOpts)
eq('客户折扣说明：默认不含官方折扣与折扣差，含默认折扣，已过期不列', custPlain, [
  'MiniMax 数眼 客户折扣（截至 2026-12-05）', INTRO, '',
  '【默认】', '客户默认折扣：0.8（8折）', '',
  '【按系列】', 'M3：0.8（8折）', 'H3：0.85（8.5折）', 'X：0.7（7折）', '',
  '【临时优惠】', '系列 M3：2026-12-20 ~ 2026-12-25，折扣 0.5（5折）【未生效】',
].join('\n'))
eq('客户折扣说明：默认文字里没有任何「官方」字样', String(custPlain.includes('官方')), 'false')
eq('客户折扣说明：勾选官方折扣和折扣差', mmText.buildCustomerDiscountText(custRules, { ...custOpts, showOfficial: true, showSpread: true }), [
  'MiniMax 数眼 客户折扣（截至 2026-12-05）', INTRO, '',
  '【默认】', '客户默认折扣：0.8（8折）', '',
  '【按系列】', 'M3：0.8（8折），官方 0.78（7.8折），差 +0.02', 'H3：0.85（8.5折），官方 0.8（8折），差 +0.05', 'X：0.7（7折），官方未配置', '',
  '【临时优惠】', '系列 M3：2026-12-20 ~ 2026-12-25，折扣 0.5（5折），官方 0.53（5.3折），差 -0.03【未生效】',
].join('\n'))
eq('客户折扣说明：只勾选折扣差，含已过期', mmText.buildCustomerDiscountText(custRules, { ...custOpts, includeExpired: true, showSpread: true }), [
  'MiniMax 数眼 客户折扣（截至 2026-12-05）', INTRO, '',
  '【默认】', '客户默认折扣：0.8（8折）', '',
  '【按系列】', 'M3：0.8（8折），差 +0.02', 'H3：0.85（8.5折），差 +0.05', 'X：0.7（7折）', '',
  '【临时优惠】', '系列 H3：2026-08-12 ~ 2026-08-16，折扣 0（免费），差 0（免费体验）【已过期】', '系列 M3：2026-12-20 ~ 2026-12-25，折扣 0.5（5折），差 -0.03【未生效】',
].join('\n'))
await scenario('MiniMax 折扣维护：官方页有「复制折扣说明」按钮', MmRules, { rules: [mmRule(1)] }, { has: ['复制折扣说明'] })
await scenario('MiniMax 折扣维护：复制弹窗展示说明文字', MmRules, {
  rules: [mmRule(1)], showCopy: true, copyBody: 'MiniMax 官方折扣（截至 2026-12-05）\nHailuo：0.23（2.3折）',
}, { has: ['复制官方折扣说明', '同时列出已过期的规则', 'Hailuo：0.23（2.3折）'] })
await scenario('MiniMax 折扣维护：新增规则表单没有类型选择', MmRules, { rules: [], showForm: true }, {  has: ['新增规则', '范围', '留空 = 一直有效'],
  hasNot: ['规则类型', '所属规则'],
})

const MmSeries = await loadSfc('MmSeries.vue')
await scenario('MiniMax 模型系列管理：列表、保留系列不可删、展开模型', MmSeries, {
  loaded: true,
  seriesList: [
    { code: 'M3', name: 'M3', sort: 10, modelCount: 2, ruleCount: 3, builtin: false },
    { code: '空系列', name: '空系列', sort: 70, modelCount: 0, ruleCount: 0, builtin: false },
    { code: '未分类', name: '未分类', sort: 999, modelCount: 1, ruleCount: 0, builtin: true },
  ],
  models: [
    { modelName: 'MiniMax-M3-512k', seriesCode: 'M3' },
    { modelName: 'MiniMax-M3-1m', seriesCode: 'M3' },
    { modelName: 'asr-1.0', seriesCode: '未分类' },
  ],
  expanded: { M3: true },
}, {
  has: ['+ 新增系列', 'M3', '空系列', '系统保留', '改排序', 'MiniMax-M3-512k、MiniMax-M3-1m'],
  regex: [[/(删除[\s\S]*){2}/, '两个普通系列各有一个删除按钮']],
  notRegex: [[/(>删除<[\s\S]*){3}/, '保留系列「未分类」不该有删除按钮']],
})
await scenario('MiniMax 模型系列管理：改名时提示影响范围', MmSeries, {
  loaded: true,
  seriesList: [{ code: 'M3', name: 'M3', sort: 10, modelCount: 2, ruleCount: 3, builtin: false }],
  showForm: true,
  draft: { code: 'M3', name: 'M3 系列', sort: 10 },
}, { has: ['编辑系列「M3」', '2 个模型', '3 条折扣规则'] })
await scenario('MiniMax 模型系列管理：空状态不得抛异常', MmSeries, { loaded: true, seriesList: [], models: [] }, { has: ['还没有系列'] })

const MmImport = await loadSfc('MmImport.vue')
const mmSheet = (over = {}) => ({
  account: 'cn', accountLabel: '国内', currency: 'CNY', start: '2026-07-01', end: '2026-07-31', periodSource: 'sheet', needPeriod: false,
  rowCount: 450, listTotal: '34620.2408', keyCount: 9, modelCount: 12, warnings: [], include: true, overwrite: false,
  acctAdjustRows: 0, acctAdjustNet: '0.0000', check: { existing: null, replaces: [], overlaps: [] }, ...over,
})
await scenario('MiniMax 导入：账户级调账单列；同账期已有批次 → 提示将覆盖而不是累加', MmImport, {
  previews: [{ fileName: '网川云_2026年7月.xlsx', fileHash: 'h', done: false, busy: false, message: '', sheets: [mmSheet({
    acctAdjustRows: 1, acctAdjustNet: '-3847.2100',
    check: { existing: null, overlaps: [], replaces: [{ id: 3, fileName: '旧版.xlsx', rowCount: 449, importedAt: '2026-08-02 10:00:00' }] },
  })] }],
}, {
  has: ['含账户级调账 -3,847.2100', '不属于任何 Key', '将覆盖该账期原有批次', '批次 #3（旧版.xlsx，449 行', '不会累加'],
  hasNot: ['出账时会被阻断'],
})
await scenario('MiniMax 导入：没有调账、没有同账期批次 → 不出多余提示', MmImport, {
  previews: [{ fileName: 'a.xlsx', fileHash: 'h', done: false, busy: false, message: '', sheets: [mmSheet()] }],
}, { has: ['待导入'], hasNot: ['账户级调账', '将覆盖该账期原有批次'] })
await scenario('MiniMax 导入结果：覆盖了哪个批次、调账多少', MmImport, {
  results: [{ importId: 9, fileName: '更正.xlsx', account: 'cn', currency: 'CNY', period: '2026-07-01~2026-07-31', rowCount: 450, listTotal: '34620.2408',
    keyCount: 9, modelCount: 12, overwritten: false, acctAdjustRows: 1, acctAdjustNet: '-3847.2100',
    keys: { new: 0, changed: 0, unchanged: 9, changedKeys: [] }, newModels: [], replaced: [{ id: 3, fileName: '旧版.xlsx', rowCount: 449 }] }],
}, { has: ['已覆盖', '覆盖了批次 #3（旧版.xlsx，449 行）', '含账户级调账 1 行 -3,847.2100'] })
await scenario('MiniMax 导入结果：老接口没带 replaced 字段 → 不得抛异常', MmImport, {
  results: [{ importId: 9, fileName: 'a.xlsx', account: 'cn', currency: 'CNY', period: 'p', rowCount: 1, listTotal: '1.0000', keyCount: 1, modelCount: 1,
    keys: { new: 1, changed: 0, unchanged: 0, changedKeys: [] }, newModels: [] }],
}, { has: ['a.xlsx'], hasNot: ['已覆盖'] })

const MmRecon = await loadSfc('MmRecon.vue')
const reconAcc = (over = {}) => ({
  account: 'cn', accountLabel: '国内', currency: 'CNY', rows: 3, list: '250.0000', disc: '217.0000', voucher: '8.0000', net: '209.0000',
  promised: '195.0000', overPromise: '14.0000', discGap: '22.0000', settle: '160.0000', boundNet: '170.0000', margin: '-10.0000', marginRate: '-0.0625',
  unboundKeys: 1, adjustRows: 1, adjustAmount: '-15.0000', netWithAdjust: '194.0000', outstanding: '-1.0000',
  keys: [
    { keyId: '2067165316965737074', keyName: 'Dataeyes', customerId: 1, customerName: '数眼', rows: 2, list: '200.0000', disc: '178.0000', voucher: '8.0000',
      net: '170.0000', promised: '156.0000', settle: '160.0000', margin: '-10.0000', marginRate: '-0.0625', overPromise: '14.0000', verdict: '亏损' },
    { keyId: '2065349946021781603', keyName: 'wcnb', customerId: 0, customerName: '', rows: 1, list: '50.0000', disc: '39.0000', voucher: '0.0000',
      net: '39.0000', promised: '39.0000', settle: '0.0000', margin: '0.0000', marginRate: '', overPromise: '0.0000', verdict: '未绑定' },
  ],
  gaps: [{ keyId: '2067165316965737074', keyName: 'Dataeyes', customerName: '数眼', model: 'MiniMax-M3-512k', promised: '0.78', actualRate: '1.0000',
    rows: 1, list: '100.0000', gap: '22.0000', first: '2026-11-01', last: '2026-11-01', effectiveFrom: '2026-11-02' }],
  gapRows: 1, gapList: '100.0000', gapTotal: '22.0000',
  adjusts: [{ bizDate: '2026-11-30', method: '账单调整', model: '账单调整', amount: '-15.0000' }], ...over,
})
await scenario('MiniMax 盈亏核算：调账补过头 → 显示已多补；亏损 Key 标出，未绑定的不算毛利', MmRecon, {
  recon: { periodStart: '2026-11-01', periodEnd: '2026-11-30', warnings: ['国内账户有 2 个模型（5 行，结算原价 9.0000）没有配置官方折扣'],
    accounts: [reconAcc({ marginNotes: ['有 1 个 Key（1 行，券后 39.0000）没有绑定客户，不计入客户结算与毛利'] })] },
  summaryText: '【MiniMax 折扣补偿说明】短', summaryTextFull: '【MiniMax 折扣补偿说明】全',
}, {
  has: ['应找官方补偿', '按官方折扣应付', '官方已多补 1.0000 CNY', '达夫承诺价', '195.0000', '账户级调账（1 行）', '-15.0000', '2026-11-30 账单调整',
    '亏损', '未绑定', '-6.25%', '折扣未生效', '2026-11-01 ~ 2026-11-01', '2026-11-02',
    '⚠ 国内账户有 2 个模型', '补偿说明（可直接复制发给官方）', '【MiniMax 折扣补偿说明】短', '复制补偿说明', '列出全部未生效明细',
    '导出补偿明细 xlsx（可发官方）', '导出盈亏核算 xlsx（内部）',
    '没有绑定客户，不计入客户结算与毛利（只影响客户结算与毛利，不影响官方补偿）'],
  hasNot: ['官方仍应补偿 ', '【MiniMax 折扣补偿说明】全', '⚠ 有 1 个 Key'],
})
await scenario('MiniMax 盈亏核算：勾选后显示全部明细的补偿说明', MmRecon, {
  recon: { periodStart: '2026-11-01', periodEnd: '2026-11-30', warnings: [], accounts: [reconAcc()] },
  summaryText: '【MiniMax 折扣补偿说明】短', summaryTextFull: '【MiniMax 折扣补偿说明】全', textAll: true,
}, { has: ['【MiniMax 折扣补偿说明】全'], hasNot: ['【MiniMax 折扣补偿说明】短'] })
await scenario('MiniMax 盈亏核算：没补够 → 显示仍应补偿；没有未生效项时给出说明', MmRecon, {
  recon: { periodStart: '2026-11-01', periodEnd: '2026-11-30', warnings: [], accounts: [reconAcc({ outstanding: '14.0000', adjustRows: 0, adjustAmount: '0.0000', adjusts: [], gaps: [] })] },
  summaryText: '说明', summaryTextFull: '说明',
}, { has: ['官方仍应补偿 14.0000 CNY', '没有实际折扣高于承诺折扣', '复制补偿说明'], hasNot: ['官方已多补', '⚠', '列出全部未生效明细'] })
await scenario('MiniMax 盈亏核算：空页面与缺字段不得抛异常', MmRecon, { recon: { accounts: [{ account: 'os', accountLabel: '海外', currency: 'USD' }] } }, {
  has: ['海外（USD）', '海外账户（USD）明细与盈亏', '官方已补齐'], hasNot: ['复制补偿说明'],
})
await scenario('MiniMax 盈亏核算：未核算时只有工具栏', MmRecon, {}, { has: ['核算', '导出盈亏核算 xlsx（内部）', '不需要绑定客户'], hasNot: ['分 Key 盈亏', '应找官方补偿', '导出补偿明细 xlsx（可发官方）'] })

console.log('检查二：App.vue 各状态渲染')
const App = await loadSfc('App.vue')

await scenario('登录页：未登录状态', App, { authChecked: true, authenticated: false, loginError: '用户名或密码错误' }, {
  has: ['WCNB账单系统', '欢迎登录', '用户名', '密码', '用户名或密码错误'],
})

await scenario('出账页：登录后空状态', App, { authChecked: true, authenticated: true }, {
  // 没有 has 会让「什么都没渲染」也算通过（authChecked 不置位时就是这样），
  // 所以必须断言页面骨架真的出来了。
  has: ['WCNB账单系统', '生成账单'],
})

await scenario('出账页：渠道检查结果里的国模列', App, {
  authChecked: true,
  authenticated: true,
  checkChannelsDone: true,
  usedChannels: [
    { channelId: 858, name: 'GLM-858', upstreamRatio: 0.4, isDomestic: true },
    { channelId: 101, name: 'AZ', upstreamRatio: 1.8, isDomestic: false },
    { channelId: 7, name: '新渠道', upstreamRatio: null, isDomestic: false },
  ],
  usedRatioDraft: { 858: 0.4, 101: '1.8', 7: '' }, // number 与 string 混着
  usedDomesticDraft: { 858: true, 101: false, 7: false },
  usedGroupChannels: { GLM: [858] },
  usedReviewById: {
    858: { channelId: 858, models: ['glm-5.2'], allDomesticModels: true, anyDomesticModels: true },
    101: { channelId: 101, models: ['glm-5.1'], allDomesticModels: true, anyDomesticModels: true },
  },
}, {
  has: [
    '国模渠道', '折合官方折扣', 'glm-5.2',
    '4 折', //     858：国模，0.4 就是 4 折
    '2.57 折', //  101：海外，1.8 ÷ 7 = 0.257 → 2.57 折
    '日志里只跑国产模型，通常应标为国模渠道', // 101 只跑国产模型却没标国模
  ],
})

await scenario('出账页：渠道检查数据缺字段 → 不得抛异常', App, {
  authChecked: true,
  authenticated: true,
  checkChannelsDone: true,
  usedChannels: [{ channelId: 1 }, { channelId: 2, upstreamRatio: 'x' }],
  usedRatioDraft: {}, usedDomesticDraft: {}, usedReviewById: {},
}, { has: ['WCNB账单系统'] })

// ---------------------------------------------------------------------------
// 检查三：交互逻辑。
//
// 渲染只能证明「页面不崩」，证明不了「点下去之后对不对」。这里把组件里真实的函数跑一遍
// （fetch 用桩替掉，记录发出的请求），重点验证：
//   · 核对 / 补录之后的重跑一定带 skipUpstreamReview——否则每次重跑又停回同一个弹窗，永远出不了账；
//   · 首次执行不带它——否则核对永远被跳过，开关形同虚设；
//   · 草稿只补缺、不覆盖；改动检测与保存请求的形状（带 isDomestic、不带 note）。
// ---------------------------------------------------------------------------

// mount 渲染一次，并把根组件的 setupState 带回来，之后可以直接调用组件里的函数、读写它的状态。
async function mount(Component, state = {}) {
  let vm = null
  const app = createSSRApp(Component)
  app.config.errorHandler = (err) => {
    throw err
  }
  app.mixin({
    created() {
      if (this.$.parent) return
      vm = this.$.setupState
      for (const [k, v] of Object.entries(state)) vm[k] = v
    },
  })
  await renderToString(app)
  return vm
}

// stubFetch 把全局 fetch 换成桩：记录每次请求，按路径返回预设的响应；没预设的路径直接报错，
// 这样「不该发的请求发了」会当场暴露，而不是悄悄通过。
function stubFetch(routes) {
  const calls = []
  globalThis.fetch = async (url, opts = {}) => {
    const body = opts.body ? JSON.parse(opts.body) : undefined
    calls.push({ url, method: opts.method || 'GET', body })
    if (!(url in routes)) throw new Error('未预期的请求：' + url)
    const payload = typeof routes[url] === 'function' ? routes[url](body) : routes[url]
    return { ok: true, status: 200, json: async () => payload }
  }
  return calls
}

const same = (label, got, want) => {
  const g = JSON.stringify(got)
  const w = JSON.stringify(want)
  if (g === w) pass(label)
  else fail(`${label}：期望 ${w}，实际 ${g}`)
}

console.log('检查三：BillTasks.vue 交互逻辑')
{
  // 分页与勾选：全选只作用于当前页，别的页上的勾选不能被冲掉，
  // 否则「勾一个表头框 → 删除选中」会把几百条计划一起删掉。
  const many = Array.from({ length: 25 }, (_, i) => task({ id: i + 1, generatedAt: `2026-10-${String(i + 1).padStart(2, '0')}T10:00:00Z` }))
  const vm = await mount(BillTasks, { tasks: many, pageSize: 20, page: 1, selectedTasks: [1] })
  same('第 1 页条数', vm.pagedTasks.length, 20)
  same('总页数', vm.pageCount, 2)
  // 倒序：25 号创建最晚，排第一。
  same('按创建时间倒序（新的在最上面）', vm.pagedTasks[0].id, 25)
  vm.toggleAll(true)
  // 预置勾的是第 2 页的 1 号：全选当前页后应是 20 条 + 保留的 1 条。
  same('表头勾选框只选中当前页，并保留其它页已有的勾选', vm.selectedTasks.length, 21)
  same('第 2 页的 1 号仍在勾选里', vm.selectedTasks.includes(1), true)
  vm.toggleAll(false)
  same('取消只取消当前页的，第 2 页那条留着', vm.selectedTasks, [1])

  // 删到最后一页清空后，页码要夹回有效范围，不能渲染出一张空表。
  vm.page = 5
  same('页码越界时夹到最后一页', vm.currentPage, 2)
  vm.tasks = many.slice(0, 3)
  same('计划变少后页码自动夹回', vm.currentPage, 1)
}

{
  const vm = await mount(BillTasks, {
    runResults: [blockedResult({
      channelCheck: {
        missing: [],
        missingPerCall: [
          { channelId: 925, model: 'a', groups: [] },
          { channelId: 940, model: 'b', groups: [] },
        ],
      },
    }), blockedResult({
      taskId: 9,
      channelCheck: { missing: [], missingPerCall: [{ channelId: 925, model: 'a', groups: [] }] },
    })],
    blockedPerCallDraft: {
      '925|a': { mode: 'per_call', fee: '0.5' },
      '940|b': { mode: 'per_token', fee: '' },
    },
  })
  same('按次草稿整理：同一 (渠道,模型) 跨计划只提交一次，按量费用记 0', vm.blockedPerCallItems().items, [
    { channelId: 925, model: 'a', mode: 'per_call', perCallCny: 0.5 },
    { channelId: 940, model: 'b', mode: 'per_token', perCallCny: 0 },
  ])
  vm.blockedPerCallDraft = { '925|a': { mode: 'per_call', fee: '0' }, '940|b': { mode: '', fee: '' } }
  same('按次的单次费用为 0 会被拒绝（否则成本被读成上游免费）', typeof vm.blockedPerCallItems().error, 'string')
  vm.blockedPerCallDraft = { '925|a': { mode: '', fee: '' } }
  same('一个都没选 → 没有可提交项', vm.blockedPerCallItems().items, [])
}


{
  const vm = await mount(BillTasks, {
    runResults: [
      reviewResult(),
      blockedResult({
        taskId: 2,
        channelCheck: { missing: [{ channelId: 777, name: 'n', isDomestic: true, groups: [], models: [] }] },
      }),
    ],
    reviewRatioDraft: { 858: '9' }, // 用户已经改过的
  })
  vm.seedChannelDrafts()
  same('草稿只补缺不覆盖：用户改过的 858 保持不变', vm.reviewRatioDraft[858], '9')
  same('草稿补缺：669 取库里的倍率', vm.reviewRatioDraft[669], '0.55')
  same('草稿补缺：未维护的 1234 是空串', vm.reviewRatioDraft[1234], '')
  same('国模草稿取库里现状', [vm.reviewDomesticDraft[858], vm.reviewDomesticDraft[669]], [false, true])
  same('补录面板的国模勾选同样取库里现状（先标了国模的不能被冲掉）', vm.blockedDomesticDraft[777], true)
}

{
  const vm = await mount(BillTasks, {
    // 同一批渠道出现在两条计划里：改一次就够，提交时不能重复。
    runResults: [reviewResult(), reviewResult({ taskId: 5 })],
    reviewRatioDraft: { 858: '0.4', 669: '0.55', 1234: '0.6' },
    reviewDomesticDraft: { 858: true, 669: true, 1234: false },
  })
  const { items } = vm.reviewChangedItems()
  same('只提交有改动的渠道，同一渠道跨计划只算一次', items, [
    { channelId: 858, upstreamRatio: 0.4, isDomestic: true },
    { channelId: 1234, upstreamRatio: 0.6, isDomestic: false },
  ])
  same('不带 note：后端把没传的 note 当「保持原值」', items.some((i) => 'note' in i), false)
  same('改动数', vm.reviewDirtyCount, 2)

  vm.reviewRatioDraft = { 858: '-1', 669: '0.55', 1234: '0.6' }
  same('非法倍率会报错而不是静默提交', typeof vm.reviewChangedItems().error, 'string')

  // 0.40 与库里的 0.4 是同一个数，不能被当成改动而白白提交一次。
  vm.reviewRatioDraft = { 858: '0.40', 669: '0.55', 1234: '0.6' }
  vm.reviewDomesticDraft = { 858: false, 669: true, 1234: false }
  same('0.40 与 0.4 不算改动（1234 补了倍率才是）', vm.reviewChangedItems().items.map((i) => i.channelId), [1234])
}

{
  const vm = await mount(BillTasks, {})
  same('国模 0.4 → 4 折', vm.discountText('0.4', true), '4 折')
  same('海外 0.4 → 0.57 折', vm.discountText('0.4', false), '0.57 折')
  same('倍率为空 → —', vm.discountText('', true), '—')
  same('非数字 → —', vm.discountText('abc', false), '—')
  same('number 类型的草稿（type=number 的 v-model）也能处理', vm.discountText(0.4, true), '4 折')
  vm.discountBaseFactor = 8
  same('换算基数取自后端、不是写死的 7', vm.discountText('0.4', false), '0.5 折')
}

{
  // 首次执行：不带 skipUpstreamReview，停在核对上时自动弹窗。
  const calls = stubFetch({
    '/api/validate-bill-tasks': { validations: [{ taskId: 1, taskName: '龙数9月', error: '' }], runnable: 1, blocked: 0 },
    '/api/run-bill-tasks': { results: [reviewResult()], okCount: 0, failCount: 0, discountBaseFactor: 8 },
    '/api/bill-tasks': { tasks: [task()], summaries: [] },
  })
  const vm = await mount(BillTasks, { selectedTasks: [1], tasks: [task()] })
  await vm.runSelected()
  const run = calls.find((c) => c.url === '/api/run-bill-tasks')
  same('首次执行不带 skipUpstreamReview（否则核对永远被跳过）', run.body, { taskIds: [1] })
  same('停在核对上 → 自动弹出核对窗口', vm.reviewOpen, true)
  same('后端给的换算基数被采用', vm.discountBaseFactor, 8)
  same('草稿已用库里现状初始化', [vm.reviewRatioDraft[858], vm.reviewDomesticDraft[669]], ['0.4', true])
  same('提示里说明有计划在等待核对，而不是「0 条全部成功」', /等待核对\/补录/.test(vm.message), true)
}

{
  // 核对后继续：先保存改动，再带 skipUpstreamReview 重跑。
  const calls = stubFetch({
    '/api/channel-ratios': { saved: 2 },
    '/api/run-bill-tasks': { results: [okResult({ taskId: 1 })], okCount: 1, failCount: 0 },
    '/api/bill-tasks': { tasks: [], summaries: [] },
  })
  const vm = await mount(BillTasks, {
    runResults: [reviewResult()],
    reviewOpen: true,
    reviewRatioDraft: { 858: '0.4', 669: '0.55', 1234: '0.6' },
    reviewDomesticDraft: { 858: true, 669: true, 1234: false },
  })
  await vm.continueReview()
  const save = calls.find((c) => c.url === '/api/channel-ratios')
  same('先保存改动（带 isDomestic、不带 note）', save.body.items, [
    { channelId: 858, upstreamRatio: 0.4, isDomestic: true },
    { channelId: 1234, upstreamRatio: 0.6, isDomestic: false },
  ])
  const rerun = calls.find((c) => c.url === '/api/run-bill-tasks')
  same('重跑必须带 skipUpstreamReview，否则每次重跑都停回同一个弹窗', rerun.body, { taskIds: [1], skipUpstreamReview: true })
  same('保存发生在重跑之前', calls.map((c) => c.url).slice(0, 2), ['/api/channel-ratios', '/api/run-bill-tasks'])
  same('核对窗口已关闭', vm.reviewOpen, false)
  same('重跑结果并回了 runResults', vm.runResults.map((r) => r.ok), [true])
}

{
  // 没有任何改动：不该发保存请求，只重跑。
  const calls = stubFetch({
    '/api/run-bill-tasks': { results: [okResult({ taskId: 1 })], okCount: 1, failCount: 0 },
    '/api/bill-tasks': { tasks: [], summaries: [] },
  })
  const clean = reviewResult()
  clean.channelCheck.reviewChannels = clean.channelCheck.reviewChannels.slice(0, 2) // 去掉没维护的那个
  const vm = await mount(BillTasks, {
    runResults: [clean],
    reviewOpen: true,
    reviewRatioDraft: { 858: '0.4', 669: '0.55' },
    reviewDomesticDraft: { 858: false, 669: true },
  })
  await vm.continueReview()
  same('确认无误：不发保存请求，只发重跑', calls.map((c) => c.url), ['/api/run-bill-tasks', '/api/bill-tasks'])
  same('重跑带 skipUpstreamReview', calls[0].body, { taskIds: [1], skipUpstreamReview: true })
}

{
  // 还有渠道没填倍率：什么请求都不该发，窗口不关。
  const calls = stubFetch({})
  const vm = await mount(BillTasks, {
    runResults: [reviewResult()],
    reviewOpen: true,
    reviewRatioDraft: { 858: '0.4', 669: '0.55', 1234: '' },
    reviewDomesticDraft: { 858: false, 669: true, 1234: false },
  })
  same('未维护的渠道数', vm.reviewMissingCount, 1)
  await vm.continueReview()
  same('还有渠道没填倍率时不发任何请求', calls.length, 0)
  same('给出原因', /还有 1 个渠道没填上游倍率/.test(vm.reviewError), true)
  same('窗口不关', vm.reviewOpen, true)
}

{
  // 缺倍率补录后继续：同样带 skipUpstreamReview；保存带 isDomestic、不带 note。
  const calls = stubFetch({
    '/api/channel-ratios': { saved: 1 },
    '/api/run-bill-tasks': { results: [okResult({ taskId: 2 })], okCount: 1, failCount: 0 },
    '/api/bill-tasks': { tasks: [], summaries: [] },
  })
  const vm = await mount(BillTasks, {
    runResults: [blockedResult()],
    blockedRatioDraft: { 858: 0.4 }, // number
    blockedDomesticDraft: { 858: true },
  })
  await vm.continueAfterFix()
  same('补录保存的形状', calls.find((c) => c.url === '/api/channel-ratios').body.items,
    [{ channelId: 858, upstreamRatio: 0.4, isDomestic: true }])
  same('补录后重跑同样带 skipUpstreamReview', calls.find((c) => c.url === '/api/run-bill-tasks').body,
    { taskIds: [2], skipUpstreamReview: true })
}

console.log('检查三：ChannelRatios.vue 交互逻辑')
{
  const calls = stubFetch({
    '/api/channel-ratios': { saved: 1 },
    '/api/channels': { channels: [], discountBaseFactor: 7 },
  })
  const vm = await mount(ChannelRatios, {
    channelsLoaded: true,
    channels: [
      { channelId: 1, name: 'a', upstreamRatio: 0.4, note: '', isDomestic: false },
      { channelId: 2, name: 'b', upstreamRatio: 1.8, note: '', isDomestic: false },
    ],
    ratioDraft: { 1: '0.4', 2: '1.8' },
    ratioNotes: { 1: '', 2: '' },
    domesticDraft: { 1: true, 2: false }, // 只勾了 1 的国模，倍率没动
  })
  same('只改国模勾选也算改动（保存按钮上的数）', vm.pendingCount, 1)
  await vm.saveChannelRatios()
  same('保存的内容带 isDomestic', calls.find((c) => c.url === '/api/channel-ratios').body.items,
    [{ channelId: 1, upstreamRatio: 0.4, note: '', isDomestic: true }])
}

console.log('检查三：ChannelModelBilling.vue 交互逻辑')
{
  const calls = stubFetch({
    '/api/save-channel-model-billing': { saved: 2, deleted: 0 },
    '/api/channel-model-billing': { items: [] },
  })
  const vm = await mount(ChannelModelBilling, {
    items: [
      { channelId: 1, model: 'm', mode: 'per_call', perCallCny: 0.1 },
      { channelId: 3, model: 'm', mode: 'per_token', perCallCny: 0 },
    ],
    status: { pendingCount: 1, totalRows: 3, items: [
      { channelId: 2, model: 'm', status: 'none', units: 1, amountCny: 1, groups: [] },
      { channelId: 1, model: 'm', status: 'per_call', perCallCny: 0.1, units: 1, amountCny: 1, groups: [] },
    ] },
    draft: {
      '1|m': { mode: 'per_call', fee: '0.2' }, // 清单与核对里是同一项：只提交一次
      '2|m': { mode: 'per_call', fee: '0.3' }, // 未维护 → 新补
      '3|m': { mode: 'per_token', fee: '' }, // 没动
    },
  })
  same('待保存数按键去重（同一项在两张表里只算一次）', vm.pendingCount, 2)
  same('只提交有改动的；按量费用记 0', vm.saveItems().items, [
    { channelId: 1, model: 'm', mode: 'per_call', perCallCny: 0.2 },
    { channelId: 2, model: 'm', mode: 'per_call', perCallCny: 0.3 },
  ])
  vm.draft = { '2|m': { mode: 'per_call', fee: '0' } }
  same('按次的单次费用为 0 会被拒绝（否则成本被读成上游免费）', typeof vm.saveItems().error, 'string')
  vm.draft = { '2|m': { mode: '', fee: '' } }
  same('未维护且没选方式 → 不提交', vm.saveItems().items, [])
  vm.draft = { '2|m': { mode: 'per_token', fee: '' } }
  same('未维护 → 选按量也算改动', vm.pendingCount, 1)

  vm.draft = { '2|m': { mode: 'per_call', fee: '0.3' }, '1|m': { mode: 'per_call', fee: '0.2' } }
  await vm.save()
  same('保存请求发往 save 接口', calls[0].url, '/api/save-channel-model-billing')
  same('保存后清空草稿', Object.keys(vm.draft).length, 0)
}

console.log('检查三：App.vue 交互逻辑')
{
  const calls = stubFetch({ '/api/channel-ratios': { saved: 1 } })
  const vm = await mount(App, {
    authChecked: true, authenticated: true,
    usedChannels: [{ channelId: 1, upstreamRatio: 0.4, isDomestic: false }],
    usedRatioDraft: { 1: '' }, // 倍率框是空的，只勾了国模
    usedDomesticDraft: { 1: true },
  })
  same('只改国模勾选也算「有改动」', vm.usedUnsavedCount, 1)
  await vm.saveUsedRatios()
  same('倍率框为空时沿用库里原值，不能借此取消维护；带 isDomestic、不带 note',
    calls.find((c) => c.url === '/api/channel-ratios').body.items,
    [{ channelId: 1, upstreamRatio: 0.4, isDomestic: true }])
}

await vite.close()

console.log(failures === 0 ? '\n渲染冒烟测试全部通过' : `\n渲染冒烟测试失败：${failures} 项`)
process.exit(failures === 0 ? 0 : 1)
