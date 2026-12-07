<script setup>
import { computed, onMounted, ref } from 'vue'
import { copyText, selectElementText } from './clipboard'

// 账单导出任务：**可维护的计划** + 选择性批量执行。
//
// 与上一版的区别：任务不再是「填参数 → 立刻跑」的一次性动作，而是先建好计划
// （客户 + 时段 + 勾选），再勾选执行。一个客户可以有多条计划——
// 月度对账一条，按周导的每周一条——这也是唯一键从 (客户, 账期) 改成任务自身的原因。

const emit = defineEmits(['unauthorized'])

const customers = ref([])
const tasks = ref([])
const summaries = ref([])
const settings = ref(null)
const jobRetentionHours = ref(6)

const loading = ref(false)
const savingPlan = ref(false)
const validating = ref(false)
const running = ref(false)
const savingSettings = ref(false)
const showSettings = ref(false)
const showPlanForm = ref(false)
const error = ref('')
const message = ref('')

// 计划表单。id 为 0 表示新建。
//
// startAt/endAt 是**北京时间墙上时间**字符串（"YYYY-MM-DDTHH:mm:ss"），
// 直接绑定 <input type="datetime-local">，中间不经过任何 Date 转换——
// 后端按 +08:00 解释并回存，前端按原样展示，两边看到的是同一个时刻。
const planForm = ref({
  id: 0,
  customerId: 0,
  name: '',
  startAt: '',
  endAt: '',
  generateSanitized: true,
  // 成本核算：执行前检查本任务日志用到的渠道有没有维护上游倍率，
  // 缺了就拦下让用户就地补录。默认勾选（与后端 CreateBillTask 的默认值一致）。
  //
  // 与 generateCost 是两件事：checkCost 管「成本要不要算得对」，
  // generateCost 管「要不要那张独立的成本利润表」。简易模板没有那张表，
  // 但它的账单上有成本三列——所以简易模板下 generateCost 无意义、checkCost 照样有用。
  checkCost: true,
  // 执行时是否停下来核对上游渠道倍率与国模标识（见 BillTask.ReviewUpstream）。
  // 默认不勾：它会打断每一次执行，只有需要逐期核对上游数据的计划才开。
  // 依附于 checkCost——没开成本核算就没有上游成本可核对。
  reviewUpstream: false,
  // 严格区分按次计费（见 BillTask.StrictPerCall）：站内按次计费的模型，
  // 上游怎么收费要单独维护。默认不勾，目前只对简易账单的成本三列生效。
  strictPerCall: false,
  // 是否套用该客户手工维护的「分组 → 折扣」（线下谈定、没同步到 new-api 的）。
  // 默认不勾：折扣直接决定收客户多少钱，不该在用户没表态时自动套用人工数值。
  useManualDiscount: false,
  generateCost: true,
  // 出账模板：'' = 标准明细账单，'simple' = 简易汇总账单。
  // 存在计划上而不是全局设置里：同一个部署里两类客户都可能存在。
  billTemplate: '',
})

// 勾选与批量执行结果
const selectedTasks = ref([])
const runResults = ref([])
const validationResults = ref([])
// runResults 里带下载链接的那几条，用于展示
//
// 「执行失败」必须把两种等待用户输入的中间态排除掉：缺倍率被拦、停在核对窗口上。
// 它们都是 ok=false 但**不是失败**——漏排任何一种，用户会在失败列表里看到一条没有
// 错误原因的记录，以为任务坏了。
const runFailures = computed(() =>
  runResults.value.filter((r) => !r.ok && !r.needsChannelRatios && !r.needsUpstreamReview)
)
const runSuccesses = computed(() => runResults.value.filter((r) => r.ok))
// 被成本核算预检拦下的那几条。**不是失败**：没有产物，但用户补录倍率后重跑即可，
// 所以不能混进「执行失败」里——那会让用户以为任务坏了，去查根本不存在的 bug。
const runBlocked = computed(() => runResults.value.filter((r) => r.needsChannelRatios))
// 停在「核对上游倍率与国模标识」上的那几条（计划勾了核对）。同样不是失败，也没有出账。
const runReview = computed(() => runResults.value.filter((r) => r.needsUpstreamReview))

// 复制按钮的状态，按任务 ID 记（见 copySummary）。
const copyStates = ref({})

const settingsDraft = ref({
  priceSource: 'db',
  exchangeRate: 7,
  discount: '',
  domesticMarkers: '',
  sanitizedFormat: 'tsv',
})

const hasCustomers = computed(() => customers.value.length > 0)
const isEditingPlan = computed(() => planForm.value.id > 0)

// ---- 计划列表分页 ----
//
// 任务一多，整页一张表既难找也难读。分页在**前端**做而不是后端分页：
// 「按月汇总」是按当前结果集算的（见 handleBillTasks），后端一旦分页，
// 汇总就会只剩当前页的数字，跟用户看到的表格对不上。计划列表的规模是
// 几百条这个量级，整份拉回来再切页完全够用。
const PAGE_SIZES = [20, 50, 100]
const page = ref(1)
const pageSize = ref(20)

// 列表再按创建时间倒序排一遍：后端已经 ORDER BY generated_at DESC 了，
// 这里不依赖它的顺序，是因为分页切片必须建立在**确定的**顺序上——
// 前后端任何一方的排序被改动，翻页就会出现同一条计划出现在两页、或某条被跳过。
const sortedTasks = computed(() =>
  [...tasks.value].sort((a, b) => {
    const ta = Date.parse(a.generatedAt || '') || 0
    const tb = Date.parse(b.generatedAt || '') || 0
    if (tb !== ta) return tb - ta
    return (b.id || 0) - (a.id || 0)
  })
)
const pageCount = computed(() => Math.max(1, Math.ceil(sortedTasks.value.length / pageSize.value)))
// 当前页兜底：删掉最后一页的最后一条后，page 会短暂大于总页数。
// 用计算属性夹住而不是 watch 回写，是为了不在渲染期改状态。
const currentPage = computed(() => Math.min(Math.max(1, page.value), pageCount.value))
const pagedTasks = computed(() => {
  const start = (currentPage.value - 1) * pageSize.value
  return sortedTasks.value.slice(start, start + pageSize.value)
})
const pageRangeText = computed(() => {
  if (sortedTasks.value.length === 0) return '共 0 条计划'
  const start = (currentPage.value - 1) * pageSize.value + 1
  const end = Math.min(currentPage.value * pageSize.value, sortedTasks.value.length)
  return `共 ${sortedTasks.value.length} 条计划，第 ${start}–${end} 条`
})

function goPage(p) {
  page.value = Math.min(Math.max(1, p), pageCount.value)
}

// 全选只作用于**当前页**。表头那个勾选框在分页之后不能代表全部任务：
// 用户勾了它、翻页后看到别的计划没被勾，会以为勾选丢了；
// 更要紧的是「删除选中」——勾一个框删掉全部计划是灾难。
const allSelected = computed(
  () => pagedTasks.value.length > 0 && pagedTasks.value.every((t) => selectedTasks.value.includes(t.id))
)

// 有勾选但还没执行过的计划数——用它提示「先执行再下载」。
const selectedCount = computed(() => selectedTasks.value.length)

const hasMissingCost = computed(() =>
  summaries.value.some((s) => (s.missingCostCount || 0) > 0 || (s.partialCostCount || 0) > 0)
)

const hasUnrun = computed(() => summaries.value.some((s) => (s.unrunCount || 0) > 0))

async function loadAll() {
  error.value = ''
  loading.value = true
  try {
    await Promise.all([loadCustomers(), loadTasks(), loadSettings()])
  } finally {
    loading.value = false
  }
}

async function loadCustomers() {
  const resp = await fetch('/api/customers')
  const data = await resp.json()
  if (!resp.ok) {
    if (resp.status === 401) emit('unauthorized')
    error.value = data.error || `读取客户失败（${resp.status}）`
    return
  }
  customers.value = data.customers || []
}

async function loadTasks() {
  const resp = await fetch('/api/bill-tasks')
  const data = await resp.json()
  if (!resp.ok) {
    if (resp.status === 401) emit('unauthorized')
    error.value = data.error || `读取任务失败（${resp.status}）`
    return
  }
  tasks.value = data.tasks || []
  summaries.value = data.summaries || []
  if (data.jobRetentionHours) jobRetentionHours.value = data.jobRetentionHours

  // 列表刷新后丢掉已经不存在的勾选项，避免执行到已删除的计划。
  const present = new Set(tasks.value.map((t) => t.id))
  selectedTasks.value = selectedTasks.value.filter((id) => present.has(id))
}

async function loadSettings() {
  const resp = await fetch('/api/bill-task-settings')
  const data = await resp.json()
  if (!resp.ok) {
    if (resp.status === 401) emit('unauthorized')
    error.value = data.error || `读取默认参数失败（${resp.status}）`
    return
  }
  const s = data.settings || {}
  settings.value = s
  settingsDraft.value = {
    priceSource: s.priceSource || 'db',
    exchangeRate: s.exchangeRate || 7,
    discount: s.discount === null || s.discount === undefined ? '' : String(s.discount),
    domesticMarkers: s.domesticMarkers || '',
    sanitizedFormat: s.sanitizedFormat || 'tsv',
  }
}

async function saveSettings() {
  error.value = ''
  message.value = ''
  savingSettings.value = true
  try {
    // 折扣留空 = 不强制，按分组自动反推。空串要转成 null，不能发 0——
    // 0 会被当成「折扣为零」把结算额算成 0。
    const raw = String(settingsDraft.value.discount ?? '').trim()
    let discount = null
    if (raw !== '') {
      const n = Number(raw)
      if (!Number.isFinite(n) || n <= 0) {
        error.value = '折扣必须大于 0，留空表示按分组自动反推'
        return
      }
      discount = n
    }

    const resp = await fetch('/api/bill-task-settings', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        priceSource: settingsDraft.value.priceSource,
        exchangeRate: Number(settingsDraft.value.exchangeRate) || 7,
        discount,
        domesticMarkers: settingsDraft.value.domesticMarkers,
        sanitizedFormat: settingsDraft.value.sanitizedFormat,
      }),
    })
    const data = await resp.json()
    if (!resp.ok) {
      if (resp.status === 401) emit('unauthorized')
      error.value = data.error || `保存失败（${resp.status}）`
      return
    }
    settings.value = data.settings
    message.value = '默认出账参数已保存'
  } catch (err) {
    error.value = '保存失败：' + err.message
  } finally {
    savingSettings.value = false
  }
}

// ---- 计划表单 ----

// 快捷预设：只帮用户少敲几个数字，与账期解析无关（那在服务端按 +08:00 做）。
//
// 用本地日期算「上月/上周」是**可以**的：用户所在时区就是他理解「今天」的时区，
// 预设只是把这几个数字填进输入框，真正的时间语义由后端按 +08:00 解释。
// 起止分别补 00:00:00 / 23:59:59，与「整天」的直觉一致（闭区间，末日最后一秒也含）。
function applyPreset(kind) {
  const today = new Date()
  const fmt = (d) => {
    const p = (n) => String(n).padStart(2, '0')
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`
  }
  const dayStart = (d) => `${fmt(d)}T00:00:00`
  const dayEnd = (d) => `${fmt(d)}T23:59:59`

  if (kind === 'lastMonth') {
    const first = new Date(today.getFullYear(), today.getMonth() - 1, 1)
    const last = new Date(today.getFullYear(), today.getMonth(), 0)
    planForm.value.startAt = dayStart(first)
    planForm.value.endAt = dayEnd(last)
  } else if (kind === 'lastWeek') {
    // 上一整周（周一~周日）。getDay() 的 0 是周日，换算成 ISO 的周一为起点。
    const dow = (today.getDay() + 6) % 7
    const thisMonday = new Date(today.getFullYear(), today.getMonth(), today.getDate() - dow)
    const lastMonday = new Date(thisMonday.getFullYear(), thisMonday.getMonth(), thisMonday.getDate() - 7)
    const lastSunday = new Date(thisMonday.getFullYear(), thisMonday.getMonth(), thisMonday.getDate() - 1)
    planForm.value.startAt = dayStart(lastMonday)
    planForm.value.endAt = dayEnd(lastSunday)
  } else if (kind === 'monthToDate') {
    planForm.value.startAt = dayStart(new Date(today.getFullYear(), today.getMonth(), 1))
    planForm.value.endAt = dayEnd(today)
  } else if (kind === 'today') {
    planForm.value.startAt = dayStart(today)
    planForm.value.endAt = dayEnd(today)
  }
}

function resetPlanForm() {
  planForm.value = {
    id: 0,
    customerId: planForm.value.customerId || 0,
    name: '',
    startAt: '',
    endAt: '',
    generateSanitized: planForm.value.generateSanitized,
    generateCost: planForm.value.generateCost,
    checkCost: planForm.value.checkCost,
    reviewUpstream: planForm.value.reviewUpstream,
    strictPerCall: planForm.value.strictPerCall,
    useManualDiscount: planForm.value.useManualDiscount,
    billTemplate: planForm.value.billTemplate,
  }
}

function startEditPlan(t) {
  error.value = ''
  message.value = ''
  showPlanForm.value = true
  // startAt/endAt 由后端给出北京时间墙上时间，原样回填，不做时区换算——
  // 换算一次就可能偏 8 小时，而且用户看不出哪里错了。
  planForm.value = {
    id: t.id,
    customerId: t.customerId,
    name: t.name || '',
    startAt: t.startAt || '',
    endAt: t.endAt || '',
    generateSanitized: !!t.generateSanitized,
    generateCost: !!t.generateCost,
    // 老计划没有这个字段（库里的列是后加的，默认 true），undefined 时按勾选算。
    checkCost: t.checkCost === undefined || t.checkCost === null ? true : !!t.checkCost,
    // 核对开关是后加的，老计划没有这个字段：按未勾选算（与后端迁移的默认 false 一致）。
    reviewUpstream: !!t.reviewUpstream,
    strictPerCall: !!t.strictPerCall,
    // 这个字段相反：老计划迁移时默认 true（保住既有口径），新建默认 false。
    // 但后端已经把这个默认值落在库里了，页面只需原样反映，不再自己兜底——
    // 兜底成 false 会让已在用线下折扣的老计划显示成未勾选，而实际出账仍生效。
    useManualDiscount: !!t.useManualDiscount,
    billTemplate: t.billTemplate || '',
  }
  window.scrollTo({ top: 0, behavior: 'smooth' })
}

async function savePlan() {
  error.value = ''
  message.value = ''
  if (!planForm.value.customerId) {
    error.value = '请选择客户'
    return
  }
  const hasStart = String(planForm.value.startAt || '').trim() !== ''
  const hasEnd = String(planForm.value.endAt || '').trim() !== ''
  if (hasStart !== hasEnd) {
    error.value = '开始时间与结束时间必须同时填写'
    return
  }

  savingPlan.value = true
  try {
    const resp = await fetch('/api/save-bill-task', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        id: planForm.value.id || 0,
        customerId: planForm.value.customerId,
        name: planForm.value.name,
        startAt: planForm.value.startAt,
        endAt: planForm.value.endAt,
        generateSanitized: planForm.value.generateSanitized,
        generateCost: planForm.value.generateCost,
        checkCost: planForm.value.checkCost,
        reviewUpstream: planForm.value.reviewUpstream,
        strictPerCall: planForm.value.strictPerCall,
        useManualDiscount: planForm.value.useManualDiscount,
        billTemplate: planForm.value.billTemplate,
      }),
    })
    const data = await resp.json()
    if (!resp.ok) {
      if (resp.status === 401) emit('unauthorized')
      error.value = data.error || `保存失败（${resp.status}）`
      return
    }
    message.value = isEditingPlan.value ? '计划已更新' : '计划已新增'
    resetPlanForm()
    showPlanForm.value = false
    await loadTasks()
  } catch (err) {
    error.value = '保存失败：' + err.message
  } finally {
    savingPlan.value = false
  }
}

async function deletePlan(t) {
  error.value = ''
  message.value = ''
  const ran = t.lastRunAt
    ? `\n该计划已执行过 ${t.runCount || 1} 次，删除会同时丢掉它的结算额/成本/利润统计（不影响已下载的文件）。`
    : ''
  if (!window.confirm(`确定删除计划「${t.name || t.customerName}」？${ran}`)) return
  try {
    const resp = await fetch('/api/delete-bill-task', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ id: t.id }),
    })
    const data = await resp.json()
    if (!resp.ok) {
      if (resp.status === 401) emit('unauthorized')
      error.value = data.error || `删除失败（${resp.status}）`
      return
    }
    message.value = '计划已删除'
    await loadTasks()
  } catch (err) {
    error.value = '删除失败：' + err.message
  }
}

// ---- 勾选与执行 ----

// 表头勾选框：勾上 = 选中当前页全部，取消 = 只取消当前页的（别的页保持原样）。
// 混在其它页里的已选项必须留住——用户可能先在第 1 页勾了几条、再翻到第 2 页勾。
function toggleAll(checked) {
  const ids = pagedTasks.value.map((t) => t.id)
  if (checked) {
    const set = new Set([...selectedTasks.value, ...ids])
    selectedTasks.value = [...set]
  } else {
    const drop = new Set(ids)
    selectedTasks.value = selectedTasks.value.filter((id) => !drop.has(id))
  }
}

async function validateSelected() {
  error.value = ''
  message.value = ''
  validationResults.value = []
  if (selectedTasks.value.length === 0) {
    error.value = '请先勾选要执行的任务'
    return false
  }

  validating.value = true
  try {
    const resp = await fetch('/api/validate-bill-tasks', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ taskIds: selectedTasks.value }),
    })
    const data = await resp.json()
    if (!resp.ok) {
      if (resp.status === 401) emit('unauthorized')
      error.value = data.error || `校验失败（${resp.status}）`
      return false
    }
    validationResults.value = data.validations || []
    if (data.blocked > 0) {
      // 有问题的先摆出来让用户改，不往下跑——批量执行是同步的，
      // 跑到一半才报错，前面几条已经真地导了日志、出了账。
      message.value = `有 ${data.blocked} 条计划暂时不能执行，请按下面的原因修改后再执行。`
      return false
    }
    return true
  } catch (err) {
    error.value = '校验失败：' + err.message
    return false
  } finally {
    validating.value = false
  }
}

async function runSelected() {
  if (!(await validateSelected())) return

  error.value = ''
  runResults.value = []
  // 上一轮的补录草稿要清掉：换了批次之后，那些渠道/分组可能根本不在这一批里，
  // 留着会让「保存并继续执行」提交一批与当前结果无关的数值。
  // 折扣草稿同样清掉——它比倍率更危险：提交上去就直接改了这个客户的报价。
  blockedRatioDraft.value = {}
  blockedDiscountDraft.value = {}
  blockedDomesticDraft.value = {}
  blockedError.value = ''
  blockedMsg.value = ''
  // 核对窗口的状态同理：换了批次，上一轮的草稿不能带进来。
  reviewOpen.value = false
  reviewRatioDraft.value = {}
  reviewDomesticDraft.value = {}
  reviewError.value = ''
  const ids = [...selectedTasks.value]
  running.value = true
  try {
    const resp = await fetch('/api/run-bill-tasks', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ taskIds: ids }),
    })
    const data = await resp.json()
    if (!resp.ok) {
      if (resp.status === 401) emit('unauthorized')
      error.value = data.error || `执行失败（${resp.status}）`
      return
    }
    runResults.value = data.results || []
    if (Number(data.discountBaseFactor) > 0) discountBaseFactor.value = Number(data.discountBaseFactor)
    // 有计划停在核对上：用后端给的当前配置初始化草稿，并直接弹出核对窗口。
    seedChannelDrafts()
    if (runReview.value.length > 0) reviewOpen.value = true
    // 等待用户输入的计划（核对 / 补录）不算成功也不算失败，要单独说一句，
    // 否则「0 条全部成功」会让人以为什么都没发生。
    const pending = runResults.value.filter((r) => r.needsUpstreamReview || r.needsChannelRatios).length
    const pendingText = pending > 0 ? `，${pending} 条等待核对/补录` : ''
    message.value = data.failCount > 0
      ? `执行完成：成功 ${data.okCount} 条，失败 ${data.failCount} 条${pendingText}`
      : `执行完成：${data.okCount} 条成功${pendingText}`
    await loadTasks()
  } catch (err) {
    error.value = '执行失败：' + err.message
  } finally {
    running.value = false
  }
}

// 单条执行：复用批量接口，只传一个 id。少一套代码路径，行为必然一致。
async function runOne(t) {
  selectedTasks.value = [t.id]
  await runSelected()
}

async function deleteSelected() {
  const ids = [...selectedTasks.value]
  if (ids.length === 0) return
  if (!window.confirm(`确定删除选中的 ${ids.length} 条计划？\n（只删统计记录，不影响已下载的文件）`)) return
  error.value = ''
  message.value = ''
  const failed = []
  let okCount = 0
  try {
    for (const id of ids) {
      const resp = await fetch('/api/delete-bill-task', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id }),
      })
      if (!resp.ok) {
        const data = await resp.json().catch(() => ({}))
        if (resp.status === 401) emit('unauthorized')
        failed.push(`${id}：${data.error || resp.status}`)
        continue
      }
      okCount++
    }
  } catch (err) {
    failed.push('请求失败：' + err.message)
  }
  if (failed.length > 0) {
    error.value = `删除完成 ${okCount} 条，失败 ${failed.length} 条：${failed.join('；')}`
  } else {
    message.value = `已删除 ${okCount} 条计划`
  }
  selectedTasks.value = []
  await loadTasks()
}

// ---- 被预检拦下后就地补录上游倍率 ----

// 待补录的倍率草稿，键是渠道 ID。按任务分不开：同一批执行里两条任务可能都缺
// 同一个渠道的倍率，那个渠道只需要填一次，所以草稿是全局的一份而不是按任务一份。
const blockedRatioDraft = ref({})
// 待补录渠道的「国模渠道」勾选草稿，键同样是渠道 ID，全局一份（理由同上）。
// 初值取库里现有的标识（见 seedChannelDrafts），不能默认 false——
// 先标了国模、倍率还没填的渠道，勾要保持住。
const blockedDomesticDraft = ref({})
const savingBlockedRatios = ref(false)
const blockedError = ref('')
const blockedMsg = ref('')

// 待补录的线下折扣草稿，键是分组名。
// 与渠道倍率草稿一样是全局一份：同一批里两条任务可能共用同一个分组，
// 那个分组只需要填一次。
const blockedDiscountDraft = ref({})

// blockedDiscountTask 取被拦任务的客户 ID 与分组，供保存折扣用。
// 折扣是按「客户 + 分组」存的，所以必须带上客户 ID——不能只提交分组名。
function blockedDiscountCustomers() {
  const out = []
  for (const r of runBlocked.value) {
    const groups = r.channelCheck?.missingDiscountGroups || []
    if (groups.length === 0) continue
    const customerId = r.customerId || r.task?.customerId
    if (!customerId) continue
    out.push({ taskId: r.taskId, customerId, groups })
  }
  return out
}

// saveBlockedDiscounts 保存线下折扣。成功后返回 true。
//
// 走 /api/save-group-discounts 这个既有接口：它内部复用出账同一套 ParseDiscountText，
// 前端不自己解析——两边解析规则一旦有差，会出现「页面显示 0.6、账单按 6 算」。
async function saveBlockedDiscounts() {
  for (const c of blockedDiscountCustomers()) {
    const items = []
    for (const g of c.groups) {
      const raw = String(blockedDiscountDraft.value[g] ?? '').trim()
      if (raw === '') continue
      items.push({ groupKey: g, discount: raw, note: '' })
    }
    if (items.length === 0) continue
    try {
      const resp = await fetch('/api/save-group-discounts', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ customerId: c.customerId, items, merge: true }),
      })
      const data = await resp.json()
      if (!resp.ok) {
        if (resp.status === 401) emit('unauthorized')
        blockedError.value = data.error || `保存折扣失败（${resp.status}）`
        return false
      }
    } catch (err) {
      blockedError.value = '保存折扣失败：' + err.message
      return false
    }
  }
  return true
}

// ---- 严格区分按次计费：就地补录上游计费方式 ----
//
// 草稿键是「渠道号|模型」，值是 { mode: '' | 'per_call' | 'per_token', fee: '' }。
// mode 初值留空而不是默认某一项：按次与按量的成本差很大，必须由人明确选，
// 默认值会让没看清的人直接点继续就把成本估歪。全局一份（同一批里两条计划可能共用同一组合）。
const blockedPerCallDraft = ref({})

function perCallKey(it) {
  return `${it.channelId}|${it.model}`
}

// perCallDraftOf 取草稿，不存在时给空草稿。模板渲染期调用，必须带兜底、不能抛异常。
function perCallDraftOf(it) {
  return blockedPerCallDraft.value[perCallKey(it)] || { mode: '', fee: '' }
}

function setPerCallMode(it, mode) {
  const k = perCallKey(it)
  blockedPerCallDraft.value = { ...blockedPerCallDraft.value, [k]: { ...perCallDraftOf(it), mode } }
}

function setPerCallFee(it, fee) {
  const k = perCallKey(it)
  blockedPerCallDraft.value = { ...blockedPerCallDraft.value, [k]: { ...perCallDraftOf(it), fee } }
}

// blockedPerCallSections 每个被拦任务里待维护上游计费方式的 (渠道, 模型)。
const blockedPerCallSections = computed(() =>
  runBlocked.value
    .filter((r) => (r.channelCheck?.missingPerCall || []).length > 0)
    .map((r) => ({
      taskId: r.taskId,
      taskName: r.taskName || r.task?.name || `任务 ${r.taskId}`,
      items: r.channelCheck.missingPerCall,
    }))
)
const blockedHasPerCallWork = computed(() => blockedPerCallSections.value.length > 0)

// blockedPerCallItems 把草稿整理成接口要的形态，顺手校验。
// 没选计费方式的跳过（用户可能只想先补其中几个）；选了按次就必须填大于 0 的单次费用，
// 0 会被读成「上游免费」，成本虚低而不报任何错。
function blockedPerCallItems() {
  const seen = new Set()
  const items = []
  for (const sec of blockedPerCallSections.value) {
    for (const it of sec.items) {
      const k = perCallKey(it)
      if (seen.has(k)) continue
      seen.add(k)
      const d = perCallDraftOf(it)
      if (d.mode === '') continue
      if (d.mode === 'per_call') {
        const fee = Number(String(d.fee ?? '').trim())
        if (!Number.isFinite(fee) || fee <= 0) {
          return { error: `渠道 ${it.channelId} 的模型 ${it.model} 选了按次计费，单次费用必须是大于 0 的数字` }
        }
        items.push({ channelId: it.channelId, model: it.model, mode: 'per_call', perCallCny: fee })
      } else {
        items.push({ channelId: it.channelId, model: it.model, mode: 'per_token', perCallCny: 0 })
      }
    }
  }
  return { items }
}

// saveBlockedPerCall 保存上游计费方式。成功返回 true。
async function saveBlockedPerCall() {
  const { items, error: err } = blockedPerCallItems()
  if (err) {
    blockedError.value = err
    return false
  }
  if (items.length === 0) {
    blockedError.value = '请先为至少一个按次计费的模型选择上游计费方式'
    return false
  }
  try {
    const resp = await fetch('/api/save-channel-model-billing', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ items }),
    })
    const data = await resp.json()
    if (!resp.ok) {
      if (resp.status === 401) emit('unauthorized')
      blockedError.value = data.error || `保存上游计费方式失败（${resp.status}）`
      return false
    }
    blockedPerCallDraft.value = {}
    return true
  } catch (e) {
    blockedError.value = '保存上游计费方式失败：' + e.message
    return false
  }
}

// blockedHasDiscountWork 被拦任务里是否有待填的折扣分组。
const blockedHasDiscountWork = computed(() => blockedDiscountGroups.value.length > 0)

// blockedRatioItems 把草稿整理成接口要的形态，顺手校验。
// 空串表示「这次不填」，跳过而不是报错——用户可能只想先补其中几个。
//
// 不带 note：后端把没传的 note 当作「保持原值」，这里只该动倍率与国模标识，
// 不该顺手把用户在渠道页写的备注清掉。
function blockedRatioItems() {
  const items = []
  for (const r of runBlocked.value) {
    for (const ch of r.channelCheck?.missing || []) {
      const raw = String(blockedRatioDraft.value[ch.channelId] ?? '').trim()
      if (raw === '') continue
      const num = Number(raw)
      if (!Number.isFinite(num) || num < 0) {
        return { error: `渠道 ${ch.channelId} 的倍率必须是非负数字` }
      }
      items.push({
        channelId: ch.channelId,
        upstreamRatio: num,
        isDomestic: !!blockedDomesticDraft.value[ch.channelId],
      })
    }
  }
  return { items }
}

// blockedDiscountGroups 全部被拦任务里「缺线下折扣」的分组。
//
// 与「缺渠道倍率」是两件不同的事：这个要填的是**折扣**（客户侧，
// 决定收多少钱），那个填的是**上游倍率**（成本侧，决定花多少钱）。
// 两者都要「就地补录后继续」，但填进的是不同的表，所以分开渲染。
const blockedDiscountGroups = computed(() => {
  const out = []
  for (const r of runBlocked.value) {
    const groups = r.channelCheck?.missingDiscountGroups || []
    if (groups.length === 0) continue
    out.push({ taskId: r.taskId, taskName: r.taskName || r.task?.name || `任务 ${r.taskId}`, groups })
  }
  return out
})

// blockedMissingChannels 被拦任务里待补录的渠道（不含纯折扣拦截那类）。
const blockedMissingChannels = computed(() =>
  runBlocked.value.filter((r) => (r.channelCheck?.missing || []).length > 0)
)

// blockedGrouped 把待补录的渠道按**分组**归拢，供界面分节展示。
//
// 分组来自本次日志实际观测到的 group 列（后端算好随检查结果一起给），
// 不是渠道表里那个「能服务哪些分组」的候选集合——后者可能整组对不上。
// 一个渠道可能出现在多个分组下，所以它会在几节里都出现：
// 这不是重复，而是事实——那个渠道确实同时服务这几个分组。
const blockedGrouped = computed(() => {
  const out = []
  for (const r of runBlocked.value) {
    const missing = r.channelCheck?.missing || []
    const byGroup = {}
    for (const ch of missing) {
      const groups = ch.groups && ch.groups.length > 0 ? ch.groups : ['（日志未记录分组）']
      for (const g of groups) {
        if (!byGroup[g]) byGroup[g] = []
        byGroup[g].push(ch)
      }
    }
    const sections = Object.keys(byGroup)
      .sort()
      .map((g) => ({
        group: g,
        // 组内按「影响行数」降序：渠道多的时候，先补影响面最大的那个，
        // 而不是按渠道号大小排——用户关心的是补哪个划算。
        channels: byGroup[g].slice().sort((a, b) => (b.rowCount || 0) - (a.rowCount || 0)),
      }))
    out.push({
      taskId: r.taskId,
      taskName: r.taskName || r.task?.name || `任务 ${r.taskId}`,
      channelCheck: r.channelCheck,
      sections,
    })
  }
  return out
})

// blockedSkipNotices 每个被拦任务一条「还差什么、各多少行」的说明。
//
// 这里先把空说明滤掉，模板里就只用 v-for、不必再写 v-if。
// **不能把 v-if 与 v-for 写在同一个元素上**（Vue 3 里 v-if 优先执行，
// 此时循环变量还不存在，访问它会抛异常、整页卸载成白屏）——
// 这个页面就因为这个白屏过一次，所以过滤一律放 computed 里做。
const blockedSkipNotices = computed(() =>
  blockedGrouped.value
    .map((b) => ({ taskId: b.taskId, taskName: b.taskName, text: skipReasonText(b.channelCheck?.uncostableRows) }))
    .filter((x) => x.text)
)

// blockedUnknownCount 全部被拦任务里「渠道清单里查不到」的渠道数。
//
// 这些渠道**照样能填倍率**（倍率表以 channel_id 为主键，与清单无关），
// 只是不在清单里、拿不到渠道名。从前这里把它们当成"补不了"而不给输入框，
// 结果是清单快照没拉到的渠道永远算不出成本——用户看得到账单上的缺失，
// 界面上却没有地方可填。
const blockedUnknownCount = computed(() => {
  const set = new Set()
  for (const r of runBlocked.value) {
    for (const m of r.channelCheck?.missing || []) {
      if (m.known === false) set.add(m.channelId)
    }
  }
  return set.size
})

// blockedMissGroupRatio 全部被拦任务里 group_ratio 缺失的行数。
const blockedMissGroupRatio = computed(() =>
  runBlocked.value.reduce((sum, r) => sum + (r.channelCheck?.missingGroupRatioRows || 0), 0)
)

// 算不出成本的行数按原因分类（键见后端 CostSkipReason）。
// 分开是必要的：缺倍率能补、缺渠道号只能查日志，混成一句「392 行未计入成本」
// 用户不知道该干什么——那正是这次修的问题。
// 键与后端 billing.CostSkipReason 一一对应。
// 注意没有「渠道不在清单里」这一类：在不在清单里不影响能否补录，
// 只影响页面上显示不显示得出渠道名（见 below 的 known 标记）。
const SKIP_REASON_LABELS = {
  no_upstream_ratio: '渠道未维护上游倍率',
  no_channel: '日志里取不到渠道号',
  multi_channel: '一行经多个渠道无法分摊',
  no_group_ratio: '缺分组倍率（group_ratio）',
  no_percall_config: '按次计费模型未维护上游计费方式',
}

// blockedSkipReasons 把各任务的原因表合并成一个列表，按固定顺序展示。
function skipReasonText(rowReasons) {
  const order = [
    'no_upstream_ratio',
    'no_channel',
    'multi_channel',
    'no_group_ratio',
    'no_percall_config',
  ]
  const parts = []
  for (const k of order) {
    const n = rowReasons?.[k]
    if (n > 0) parts.push(`${n} 行${SKIP_REASON_LABELS[k] || k}`)
  }
  return parts.join('、')
}

// blockedUnknownCount 全部被拦任务里取不到渠道号的任务数（noChannelInfo）。
const blockedNoChannelInfo = computed(() =>
  runBlocked.value.filter((r) => r.channelCheck?.noChannelInfo).length
)

// saveBlockedRatios 保存草稿里填好的倍率。保存成功返回 true。
async function saveBlockedRatios() {
  blockedError.value = ''
  blockedMsg.value = ''
  const { items, error } = blockedRatioItems()
  if (error) {
    blockedError.value = error
    return false
  }
  if (items.length === 0) {
    blockedError.value = '请先填写至少一个渠道的倍率'
    return false
  }

  savingBlockedRatios.value = true
  try {
    const resp = await fetch('/api/channel-ratios', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ items }),
    })
    const data = await resp.json()
    if (!resp.ok) {
      if (resp.status === 401) emit('unauthorized')
      blockedError.value = data.error || `保存失败（${resp.status}）`
      return false
    }
    blockedMsg.value = `已保存 ${data.saved} 个渠道的倍率`
    blockedRatioDraft.value = {}
    return true
  } catch (err) {
    blockedError.value = '保存失败：' + err.message
    return false
  } finally {
    savingBlockedRatios.value = false
  }
}

// rerunPending 保存补录/核对之后，重跑指定的几条计划，并把结果并回 runResults。
//
// **会重新导出日志**：渠道集合要导出后才知道，所以检查必然发生在导出之后，
// 「继续」只能是重跑整条链路。这是刻意的取舍——换来的是不需要一套跨请求的
// 中间态机制。界面上必须说清楚，别让用户以为点了继续就完全不重来。
//
// 一律带 skipUpstreamReview：走到这里说明用户已经看过核对窗口（或这条计划本来就没勾核对）。
// 不带的话，重跑又会停回同一个窗口，永远出不了账。
async function rerunPending(ids) {
  error.value = ''
  running.value = true
  try {
    const resp = await fetch('/api/run-bill-tasks', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ taskIds: ids, skipUpstreamReview: true }),
    })
    const data = await resp.json()
    if (!resp.ok) {
      if (resp.status === 401) emit('unauthorized')
      error.value = data.error || `继续执行失败（${resp.status}）`
      return false
    }
    // 只替换这几条的结果，别动其它条：用户可能同时跑了别的计划，
    // 整份覆盖会把它们的结果连下载链接一起抹掉。
    const byId = new Map((data.results || []).map((r) => [r.taskId, r]))
    const merged = runResults.value.map((r) => (byId.has(r.taskId) ? byId.get(r.taskId) : r))
    // 不在原结果里的（理论上不会出现）补在后面，免得静默丢掉。
    for (const [id, r] of byId) {
      if (!runResults.value.some((x) => x.taskId === id)) merged.push(r)
    }
    runResults.value = merged
    // 重跑后可能又冒出新的待补录渠道，给它们补上草稿初值（已有的不动）。
    seedChannelDrafts()
    await loadTasks()
    return true
  } catch (err) {
    error.value = '继续执行失败：' + err.message
    return false
  } finally {
    running.value = false
  }
}

// continueAfterFix 保存倍率 / 折扣后重跑被拦下的那几条计划。
async function continueAfterFix() {
  blockedError.value = ''
  blockedMsg.value = ''

  // 两类补录都要处理，且**顺序无妨**（写的是两张不同的表）。
  // 各自只提交填了值的那部分；一个都没填时要提示，而不是直接重跑——
  // 重跑一定还会被同一批缺口拦下，白导一次日志。
  const discountWork = blockedHasDiscountWork.value
  const ratioWork = blockedMissingChannels.value.length > 0
  const perCallWork = blockedHasPerCallWork.value

  if (discountWork) {
    if (!(await saveBlockedDiscounts())) return
  }
  if (ratioWork) {
    if (!(await saveBlockedRatios())) return
  }
  if (perCallWork) {
    if (!(await saveBlockedPerCall())) return
  }
  if (!discountWork && !ratioWork && !perCallWork) {
    blockedError.value = '没有需要保存的补录内容'
    return
  }

  const ids = runBlocked.value.map((r) => r.taskId)
  if (ids.length === 0) return
  await rerunPending(ids)
}

// ---- 核对上游倍率与国模标识 ----
//
// 计划勾了「执行时核对」时，执行会在导出日志之后、出账之前停下来，把这份日志用到的渠道
// 连同当前的上游倍率与国模标识弹给用户过目：确认无误直接继续，要改就改完再继续。
// 用意是让人**每次都**有机会看一眼——国模标识标错一个渠道，成本就差 7 倍，账面上看不出来。

// 「折合官方折扣」的换算基数：海外渠道 倍率 ÷ 基数，国模渠道直接是倍率。
// 真正的值由后端随执行结果带回（见 runSelected），页面里不另写一个裸 7；
// 这里的 7 只是响应缺字段时的兜底。
const discountBaseFactor = ref(7)

const reviewOpen = ref(false)
// 核对草稿，键是渠道 ID。与补录草稿同理是全局一份：同一批里两条计划可能共用一个渠道，
// 那个渠道只需要看一次、改一次。
const reviewRatioDraft = ref({})
const reviewDomesticDraft = ref({})
const savingReview = ref(false)
const reviewError = ref('')

// normNum 数字归一化后再比较，避免 "0.60" 与 0.6 被当成改动。
// 统一 String()：type=number 的 v-model 会给到 number，直接 .trim() 会在渲染期抛 TypeError，
// 表现是整页白屏而不是某个输入框报错。
function normNum(v) {
  const t = String(v ?? '').trim()
  if (t === '') return ''
  const n = Number(t)
  return Number.isFinite(n) ? String(n) : t
}

// seedChannelDrafts 用后端给的当前配置给草稿起初值。**只补缺、不覆盖**：
// 重跑后新出现的渠道要有初值，而用户已经改过的不能被冲掉。
// 新一批执行开始时草稿会先清空（见 runSelected），那时「只补缺」就等于全量初始化。
function seedChannelDrafts() {
  const rd = { ...reviewRatioDraft.value }
  const dd = { ...reviewDomesticDraft.value }
  for (const r of runReview.value) {
    for (const ch of r.channelCheck?.reviewChannels || []) {
      if (!(ch.channelId in rd)) {
        rd[ch.channelId] = ch.upstreamRatio === null || ch.upstreamRatio === undefined ? '' : String(ch.upstreamRatio)
      }
      if (!(ch.channelId in dd)) dd[ch.channelId] = !!ch.isDomestic
    }
  }
  reviewRatioDraft.value = rd
  reviewDomesticDraft.value = dd

  // 缺倍率补录面板里的国模勾选同样要从库里现有的标识起步：
  // 先标了国模、倍率还没填的渠道，那个勾不能被默认的「未勾」冲掉。
  const bd = { ...blockedDomesticDraft.value }
  for (const r of runBlocked.value) {
    for (const ch of r.channelCheck?.missing || []) {
      if (!(ch.channelId in bd)) bd[ch.channelId] = !!ch.isDomestic
    }
  }
  blockedDomesticDraft.value = bd
}

function reviewPeriodText(r) {
  if (!r.periodYear || !r.periodMonth) return ''
  return `${r.periodYear}-${String(r.periodMonth).padStart(2, '0')}`
}

// reviewSections 每条停在核对上的计划一节。
//
// 说明文字里**去掉 no_upstream_ratio 这一类**：核对表里缺倍率的渠道本来就逐个高亮了，
// 而这一类的计数在预检里是「渠道数」不是「行数」，套进「N 行…」的句式会把渠道数读成行数。
const reviewSections = computed(() =>
  runReview.value.map((r) => {
    const rest = { ...(r.channelCheck?.uncostableRows || {}) }
    delete rest.no_upstream_ratio
    return {
      taskId: r.taskId,
      taskName: r.taskName || r.task?.name || `任务 ${r.taskId}`,
      customerName: r.customerName || r.task?.customerName || '',
      period: reviewPeriodText(r),
      totalRows: r.channelCheck?.totalRows || 0,
      notice: skipReasonText(rest),
      channels: r.channelCheck?.reviewChannels || [],
    }
  })
)

// 以下几个函数在模板渲染期被调用，**不能抛异常**——抛了整个组件会被 Vue 卸载，页面白屏。
// 所以取值一律带兜底（?? / ?.），数字一律 String() 归一后再处理。

function reviewDraftText(ch) {
  return String(reviewRatioDraft.value[ch.channelId] ?? '').trim()
}

function reviewIsMissing(ch) {
  return reviewDraftText(ch) === ''
}

// discountText 把一个倍率折合成「官方人民币刊例的几折」。
// 这个展示存在的理由就是让那 7 倍的差别肉眼可见：
// 同样填 0.4，国模渠道是 4 折，海外渠道是 0.57 折。
function discountText(rawRatio, domestic) {
  const raw = String(rawRatio ?? '').trim()
  if (raw === '') return '—'
  const num = Number(raw)
  if (!Number.isFinite(num)) return '—'
  const base = discountBaseFactor.value > 0 ? discountBaseFactor.value : 7
  const discount = domestic ? num : num / base
  return `${Math.round(discount * 1000) / 100} 折`
}

function reviewDiscountText(ch) {
  return discountText(reviewDraftText(ch), !!reviewDomesticDraft.value[ch.channelId])
}

function blockedDiscountText(ch) {
  return discountText(blockedRatioDraft.value[ch.channelId], !!blockedDomesticDraft.value[ch.channelId])
}

// channelHints 国模标识的一致性提示，只提示、从不自动改——标识该由人拍板。
// ch 需要带 models / allDomesticModels / anyDomesticModels（核对清单与待补录清单都有）。
function channelHints(ch, rawRatio, domestic) {
  const out = []
  const raw = String(rawRatio ?? '').trim()
  const num = raw === '' ? NaN : Number(raw)
  const models = ch.models || []
  if (!domestic && ch.allDomesticModels) {
    out.push({ key: 'shouldMark', kind: 'warn', text: '日志里只跑国产模型，通常应标为国模渠道' })
  }
  if (domestic && !ch.anyDomesticModels && models.length > 0) {
    // 判据是模型名（与账单里换算币种用的同一个）。写清识别范围，是因为标准明细对「识别不出」的
    // 国产模型会把人民币刊例当美金再乘汇率，成本偏高约 7 倍；简易汇总按渠道标识算，不受影响。
    out.push({
      key: 'shouldUnmark',
      kind: 'warn',
      text: '标了国模，但按模型名识别不出国产厂商的模型（识别：deepseek / glm / minimax / kimi / qwen / 可灵）；标准明细的成本会因此偏高约 7 倍，请确认',
    })
  }
  if (domestic && ch.anyDomesticModels && !ch.allDomesticModels) {
    out.push({ key: 'mixed', kind: 'info', text: '混有非国产模型，请确认按国模折扣算是否合适' })
  }
  if (domestic && Number.isFinite(num) && num > 1) {
    out.push({ key: 'over1', kind: 'warn', text: '国模倍率按折扣填（0.4 = 4 折），大于 1 表示成本高于官方刊例' })
  }
  return out
}

function reviewHints(ch) {
  const raw = reviewDraftText(ch)
  const out = []
  if (raw === '') {
    out.push({ key: 'missing', kind: 'warn', text: '还没维护倍率，必须填写' })
  }
  return out.concat(channelHints(ch, raw, !!reviewDomesticDraft.value[ch.channelId]))
}

// 缺倍率补录面板里的行本来就都是「未维护」，不再重复提示「还没维护」，只给国模相关的。
function blockedHints(ch) {
  return channelHints(ch, blockedRatioDraft.value[ch.channelId], !!blockedDomesticDraft.value[ch.channelId])
}

function modelsText(ch) {
  const models = ch.models || []
  if (models.length === 0) return '—'
  return models.length > 3 ? `${models.slice(0, 3).join('、')} 等 ${models.length} 个` : models.join('、')
}

// reviewChangedItems 把草稿与库里现状对比，整理成要保存的改动，顺手校验。
// 同一个渠道在几条计划里重复出现只算一次。不带 note：没传就保持原值。
function reviewChangedItems() {
  const items = []
  const seen = new Set()
  for (const sec of reviewSections.value) {
    for (const ch of sec.channels) {
      if (seen.has(ch.channelId)) continue
      seen.add(ch.channelId)
      const raw = reviewDraftText(ch)
      const flag = !!reviewDomesticDraft.value[ch.channelId]
      const before = ch.upstreamRatio === null || ch.upstreamRatio === undefined ? '' : String(ch.upstreamRatio)
      if (normNum(raw) === normNum(before) && flag === !!ch.isDomestic) continue
      let num = null
      if (raw !== '') {
        num = Number(raw)
        if (!Number.isFinite(num) || num < 0) {
          return { error: `渠道 ${ch.channelId} 的倍率必须是非负数字` }
        }
      }
      items.push({ channelId: ch.channelId, upstreamRatio: num, isDomestic: flag })
    }
  }
  return { items }
}

// 还没填倍率的渠道数（按渠道去重）。核对窗口里它们高亮，且必须填完才能继续——
// 否则继续之后马上又会被「缺倍率」再拦一次，用户得填两遍。
const reviewMissingCount = computed(() => {
  const missing = new Set()
  for (const sec of reviewSections.value) {
    for (const ch of sec.channels) {
      if (reviewIsMissing(ch)) missing.add(ch.channelId)
    }
  }
  return missing.size
})

// 有改动的渠道数；校验不过（填了非法值）时也算有改动，让按钮显示「保存并继续」去触发报错。
const reviewDirtyCount = computed(() => {
  const { items } = reviewChangedItems()
  return items ? items.length : 1
})

function openReview() {
  reviewError.value = ''
  reviewOpen.value = true
}

// closeReview 关掉窗口但不执行：这些计划仍停在核对上、没有出账，
// 结果区会留一条提示，可以随时重新打开。
function closeReview() {
  reviewOpen.value = false
}

// continueReview 有改动先保存，再重跑。
async function continueReview() {
  reviewError.value = ''
  const { items, error: itemsError } = reviewChangedItems()
  if (itemsError) {
    reviewError.value = itemsError
    return
  }
  if (reviewMissingCount.value > 0) {
    reviewError.value = `还有 ${reviewMissingCount.value} 个渠道没填上游倍率——先补上，否则继续后会被「缺倍率」再拦一次。`
    return
  }

  savingReview.value = true
  try {
    if (items.length > 0) {
      const resp = await fetch('/api/channel-ratios', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ items }),
      })
      const data = await resp.json()
      if (!resp.ok) {
        if (resp.status === 401) emit('unauthorized')
        reviewError.value = data.error || `保存失败（${resp.status}）`
        return
      }
    }
  } catch (err) {
    reviewError.value = '保存失败：' + err.message
    return
  } finally {
    savingReview.value = false
  }

  const ids = runReview.value.map((r) => r.taskId)
  reviewOpen.value = false
  await rerunPending(ids)
}

// summaryText 取该条结果的可复制文字。
//
// 两种模板给的摘要不同：标准模板是成本利润摘要（要成本表算出来才有值），
// 简易模板是账单摘要（金额来自站点实收额度）。空串表示这次没有可复制的内容——
// 比如标准模板但成本表被渠道倍率拦下了，此时不显示复制框，而不是显示一个空框。
//
// 两处来源：刚执行完的读本次响应（billSummary / costSummary），
// 历史任务读库里存的 task.summaryText（见后端 BillTask.SummaryText）。
// 后者是关键——产物只有 6 小时寿命，而结算人员往往是事后才要这段文字，
// 只认响应的话「关掉页面就再也拿不回来」。
function summaryText(r) {
  return r.billSummary || r.costSummary || r.summaryText || ''
}

// billWarnings 这次出账里需要人工核对的事项（后端 Summary.warnings，与账单备注列同源），
// 外加缺少定价的模型——那些行的金额是 0、没有计入合计。
// 账单照常生成了，所以这些不会报错；不在这里明示的话，没人会去翻 xlsx 的备注列。
function billWarnings(r) {
  const out = [...(r.summary?.warnings || [])]
  const missing = r.summary?.missingPriceModels || []
  if (missing.length > 0) {
    out.push(`以下 (模型/分组) 缺少定价，金额未计入合计：${missing.join('，')}`)
  }
  return out
}

// storedSummaries 已执行、且库里存了摘要的任务，按 taskId 索引，供计划列表展开显示。
const storedSummaries = computed(() => {
  const out = {}
  for (const t of tasks.value) {
    if (t.summaryText) out[t.id] = t.summaryText
  }
  return out
})

// expandedSummary 当前在计划列表里展开了摘要的任务 ID；0 表示都没展开。
const expandedSummary = ref(0)

function toggleSummary(t) {
  expandedSummary.value = expandedSummary.value === t.id ? 0 : t.id
}

// 展开区里复制，与执行结果区共用同一套状态与降级逻辑。
async function copyStored(t) {
  const state = await copyText(storedSummaries.value[t.id] || '')
  copyStates.value = { ...copyStates.value, [t.id]: state }
  if (state === 'fail') {
    selectElementText(summaryEls.get('stored-' + t.id))
  }
  setTimeout(() => {
    const next = { ...copyStates.value }
    delete next[t.id]
    copyStates.value = next
  }, 2000)
}

// 复制一条成功结果的摘要。
//
// 状态按任务 ID 记：批量执行后页面上会有好几条摘要，用单个全局状态的话
// 点其中一个，所有按钮会一起变成「已复制 ✓」——用户根本不知道复制了哪条。
async function copySummary(r) {
  const id = r.taskId
  const state = await copyText(summaryText(r))
  copyStates.value = { ...copyStates.value, [id]: state }
  if (state === 'fail') {
    // 连 execCommand 都不行（极老的浏览器）：把文字选中，让用户自己按 Ctrl+C。
    selectElementText(summaryEls.get(id))
  }
  setTimeout(() => {
    const next = { ...copyStates.value }
    delete next[id]
    copyStates.value = next
  }, 2000)
}

// summaryEls 任务 ID → 摘要 <pre> 元素。
//
// 不能再用 ref="copyRef"：它在 v-for 里，Vue 3 会把循环内的 ref 收集成**数组**，
// 拿它当单个元素用（selectNodeContents）会直接抛异常——这正是之前「点了没反应」的原因。
const summaryEls = new Map()
function setSummaryEl(el, id) {
  if (el) summaryEls.set(id, el)
  else summaryEls.delete(id)
}

// ---- 展示辅助 ----

function accountCount(c) {
  return String(c.usernames || '')
    .split(/[\n\r,，;；\t ]+/)
    .filter(Boolean).length
}

function periodLabel(t) {
  if (!t.periodYear || !t.periodMonth) return '-'
  return `${t.periodYear}-${String(t.periodMonth).padStart(2, '0')}`
}

// rangeLabel 显示计划时段。用后端给的北京时间墙上时间，只做字符串裁剪，
// 不 new Date()——那会按浏览器本地时区解释，服务端在 UTC 时显示会偏 8 小时。
//
// 起止都是 00:00:00 / 23:59:59 时只显示日期：整天区间写成「09-01 00:00:00 ~ 09-07
// 23:59:59」噪音太大，而这类区间恰恰是最常见的。
function rangeLabel(t) {
  const s = t.startAt || ''
  const e = t.endAt || ''
  if (!s || !e) return '未设置时段'
  const short = (v) => {
    const date = v.slice(0, 10)
    const time = v.slice(11, 19)
    if (time === '00:00:00' || time === '23:59:59') return date
    return `${date} ${time}`
  }
  return `${short(s)} ~ ${short(e)}`
}

// 三态：未执行 / 已执行未核算成本 / 已执行有成本。
// 前两者金额列都是空，含义完全不同，必须分开显示。
function taskState(t) {
  if (!t.lastRunAt) return 'unrun'
  if (t.costCny === null || t.costCny === undefined) return 'nocost'
  return 'done'
}

function qualityNote(t) {
  if (taskState(t) !== 'done') return ''
  return t.costComplete ? '' : '成本不全'
}

function fmtMoney(v) {
  if (v === undefined || v === null) return '-'
  return Number(v).toLocaleString('zh-CN', { minimumFractionDigits: 4, maximumFractionDigits: 4 })
}

function fmtNum(v) {
  if (v === undefined || v === null) return '-'
  return Number(v).toLocaleString('zh-CN', { maximumFractionDigits: 2 })
}

function fmtTime(v) {
  if (!v) return '-'
  return new Date(v).toLocaleString('zh-CN')
}

// 计划创建时间。generated_at 是 TIMESTAMPTZ，序列化成 RFC3339，
// 由浏览器按用户本地时区显示——与「时段」不同，后者存的是墙上时间字符串、不能解析成 Date。
function fmtCreatedAt(v) {
  if (!v) return '-'
  const d = new Date(v)
  if (Number.isNaN(d.getTime())) return '-'
  const pad = (n) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`
}

onMounted(loadAll)

defineExpose({ loadAll })
</script>

<template>
  <div class="card">
    <h2>账单导出任务</h2>
    <p class="hint">
      先建好计划（客户 + 时段 + 导出内容），再勾选执行。一个客户可以建多条计划——
      月度对账一条、按周导的每周一条。
    </p>
    <p class="hint">
      执行时会自动按客户账号从业务库导出该时段的日志，产出账单 / 脱敏日志 / 成本利润表，
      并把结算额、成本、利润记入下方汇总。生成的文件只保留 {{ jobRetentionHours }} 小时，
      过期后点「执行」重跑即可，统计记录不受影响。
    </p>

    <!-- 默认出账参数 -->
    <div class="section-head">
      <strong>默认出账参数</strong>
      <button type="button" class="btn-link" @click="showSettings = !showSettings">
        {{ showSettings ? '收起' : '展开修改' }}
      </button>
      <span class="hint inline" v-if="settings">
        单价来源 {{ settings.priceSource }} ｜ 汇率 {{ settings.exchangeRate }} ｜
        折扣 {{ settings.discount === null || settings.discount === undefined ? '自动反推' : settings.discount }}
      </span>
    </div>

    <div v-if="showSettings" class="settings-box">
      <div class="form-grid">
        <label>
          <span>单价来源</span>
          <select v-model="settingsDraft.priceSource">
            <option value="db">数据库实时价格</option>
            <option value="price_table">报价表（xlsx）</option>
            <option value="official">内置官方价</option>
          </select>
        </label>
        <label>
          <span>汇率（1 美金 = ? 人民币）</span>
          <input v-model="settingsDraft.exchangeRate" type="number" step="0.01" min="0" />
        </label>
        <label>
          <span>折扣（留空 = 按分组自动反推）</span>
          <input v-model="settingsDraft.discount" type="number" step="0.001" min="0" placeholder="自动反推" />
        </label>
        <label>
          <span>脱敏日志格式</span>
          <select v-model="settingsDraft.sanitizedFormat">
            <option value="tsv">tsv（纯文本，适合超大日志）</option>
            <option value="csv">csv</option>
            <option value="xlsx">xlsx</option>
          </select>
        </label>
        <label class="full">
          <span>国产/站内定价模型标识（一行一个，命中则不参与折扣反推）</span>
          <textarea v-model="settingsDraft.domesticMarkers" rows="2" placeholder="例如：&#10;国产模型&#10;doubao"></textarea>
        </label>
      </div>
      <button type="button" class="btn-primary" @click="saveSettings" :disabled="savingSettings">
        {{ savingSettings ? '保存中…' : '保存默认参数' }}
      </button>
      <p class="hint">单价来源选「数据库实时价格」前，需先在「生成账单」页点过「拉取最新数据库价格」。</p>
    </div>

    <!-- 新建/编辑计划 -->
    <div class="section-head">
      <strong>{{ isEditingPlan ? '编辑计划' : '新建计划' }}</strong>
      <button type="button" class="btn-link" @click="showPlanForm = !showPlanForm">
        {{ showPlanForm ? '收起' : '展开' }}
      </button>
      <button type="button" class="btn-link" v-if="isEditingPlan" @click="resetPlanForm(); showPlanForm = false">
        取消编辑
      </button>
    </div>

    <div v-if="showPlanForm" class="plan-box">
      <div class="form-grid">
        <label>
          <span>客户</span>
          <select v-model.number="planForm.customerId">
            <option :value="0" disabled>请选择客户</option>
            <option v-for="c in customers" :key="c.id" :value="c.id">
              {{ c.name }}（{{ accountCount(c) }} 个账号）
            </option>
          </select>
        </label>
        <label>
          <span>计划名称（可选）</span>
          <input v-model="planForm.name" type="text" placeholder="例如：9月第1周" />
        </label>
        <label>
          <span>开始时间</span>
          <input v-model="planForm.startAt" type="datetime-local" step="1" />
        </label>
        <label>
          <span>结束时间</span>
          <input v-model="planForm.endAt" type="datetime-local" step="1" />
        </label>
      </div>

      <div class="path-row">
        <span class="hint inline">快捷：</span>
        <button type="button" class="btn-browse" @click="applyPreset('lastMonth')">上月整月</button>
        <button type="button" class="btn-browse" @click="applyPreset('lastWeek')">上周（周一~周日）</button>
        <button type="button" class="btn-browse" @click="applyPreset('monthToDate')">本月至今</button>
        <button type="button" class="btn-browse" @click="applyPreset('today')">今天</button>
      </div>

      <div class="field">
        <label>账单模板</label>
        <select v-model="planForm.billTemplate">
          <option value="">标准明细账单（按 token 明细出账，含单价、折扣与结算额）</option>
          <option value="simple">简易汇总账单（按分组+模型汇总，金额取日志额度折算）</option>
        </select>
        <span class="hint" v-if="planForm.billTemplate === 'simple'">
          简易账单不做定价：金额 = 日志额度 ÷ 500000。不生成成本利润表，
          脱敏日志也是同一张汇总表。
        </span>
      </div>

      <div class="checkboxes">
        <label><input v-model="planForm.generateSanitized" type="checkbox" /> 生成脱敏日志</label>
        <!-- 成本核算在前、生成成本利润表在后，并把后者作为它的子项：
             用户的决策顺序就是「要不要核算成本」→「要不要那张表」。
             两者排序反过来会让人以为先勾的是表，而那张表只是核算的产物之一。 -->
        <label>
          <input v-model="planForm.checkCost" type="checkbox" /> 成本核算（执行前检查上游倍率）
        </label>
        <label v-if="planForm.billTemplate !== 'simple'" :class="{ muted: !planForm.checkCost }">
          <input v-model="planForm.generateCost" type="checkbox" :disabled="!planForm.checkCost" />
          生成成本利润表
        </label>
        <!-- 核对开关同样依附于成本核算：没开成本核算就没有上游成本可核对，
             所以关掉成本核算时它淡下去并禁用，与「生成成本利润表」同一个处理。 -->
        <label :class="{ muted: !planForm.checkCost }">
          <input v-model="planForm.reviewUpstream" type="checkbox" :disabled="!planForm.checkCost" />
          执行时核对上游倍率与国模标识
        </label>
        <!-- 严格区分按次计费同样依附于成本核算，且目前只对简易账单的成本三列生效。 -->
        <label v-if="planForm.billTemplate === 'simple'" :class="{ muted: !planForm.checkCost }">
          <input v-model="planForm.strictPerCall" type="checkbox" :disabled="!planForm.checkCost" />
          成本严格区分按次计费模型
        </label>
        <!-- 折扣与成本是两个方向：折扣决定**收客户多少钱**（客户侧），
             上游倍率决定**我们花多少钱**（成本侧）。所以并排放在同一层，
             而不是谁套谁——两者可以任意组合。 -->
        <label>
          <input v-model="planForm.useManualDiscount" type="checkbox" /> 使用自定义折扣（线下谈定）
        </label>
      </div>
      <p class="hint" v-if="planForm.useManualDiscount">
        出账会用该客户在「客户折扣」页按分组维护的折扣，覆盖按倍率自动反推的值。
        勾选后执行前会检查：这份日志里的分组若还有没维护线下折扣的，会先拦下，
        可以在本页就地补录后继续。<strong>继续执行会重新导一次日志。</strong>
      </p>
      <p class="hint" v-if="!planForm.checkCost">
        未开成本核算时不做上游倍率检查，账单里也不会出现成本与利润。
      </p>
      <p class="hint" v-else-if="planForm.billTemplate === 'simple'">
        执行前会检查本时段日志用到的渠道是否都维护了上游倍率；缺了会先拦下，
        可以在本页就地补录后继续。<strong>注意：继续执行会重新导一次日志</strong>
        （只读查询，不影响业务库），因为渠道集合要导出后才知道。
      </p>
      <p class="hint" v-else>
        执行前会检查本时段日志用到的渠道是否都维护了上游倍率；缺了会先拦下，
        可以在本页就地补录后继续。
      </p>
      <!-- 放在上面那条 v-if / v-else-if / v-else 链**之后**：链中间不能插别的元素，
           否则 v-else 会找不到它的 v-if。 -->
      <p class="hint" v-if="planForm.checkCost && planForm.strictPerCall && planForm.billTemplate === 'simple'">
        站内按次计费（日志 model_price &gt; 0）或图片生成/编辑类的模型，上游不一定按量收费，用倍率估成本会偏。
        勾选后这类模型所在的「渠道 + 模型」必须先维护上游计费方式：
        <strong>按次</strong>填单次调用费用（额度值），成本 = 调用次数 × 单次费用；
        <strong>按量</strong>沿用倍率估算。同一模型在不同渠道要分别维护，没维护的会先拦下，可在本页就地补录后继续
        （<strong>继续执行会重新导一次日志</strong>）。按次计费的渠道不再要求填上游倍率。
      </p>
      <p class="hint" v-if="planForm.checkCost && planForm.reviewUpstream">
        每次执行都会在导出日志后停下来，弹出本次日志用到的渠道及其上游倍率、国模标识，
        确认无误（或改完）再出账。<strong>国模渠道的倍率按折扣理解（0.4 = 4 折），
        其余渠道按「每美金刊例的成本」理解（0.4 ≈ 0.57 折）</strong>——同一个数差 7 倍，
        所以标识务必核对。<strong>继续执行会重新导一次日志。</strong>
      </p>

      <div class="path-row">
        <button type="button" class="btn-primary" @click="savePlan" :disabled="savingPlan">
          {{ savingPlan ? '保存中…' : isEditingPlan ? '保存修改' : '新增计划' }}
        </button>
        <span class="hint inline">时段可留空先建计划，之后再补。单次跨度上限 92 天。</span>
      </div>
      <p class="hint">
        时间按<strong>北京时间</strong>解释，起止两端都包含在内（结束那一刻的日志不会被漏掉）。
        归属账期按<strong>开始时间</strong>所在月计算，跨月计划（如 8/28~9/3）整个计入开始月。
      </p>
    </div>

    <p class="error" v-if="error">{{ error }}</p>
    <span class="hint" v-if="message">{{ message }}</span>

    <!-- 校验 / 执行结果 -->
    <div v-if="validationResults.length > 0" class="result-box">
      <strong>执行前校验</strong>
      <ul class="result-list">
        <li v-for="v in validationResults" :key="v.taskId" :class="{ bad: v.error }">
          <span class="name">{{ v.taskName }}</span>
          <span v-if="v.error" class="reason">{{ v.error }}</span>
          <span v-else class="ok">可执行</span>
        </li>
      </ul>
    </div>

    <div v-if="runFailures.length > 0" class="result-box bad">
      <strong>执行失败 {{ runFailures.length }} 条</strong>
      <ul class="result-list">
        <li v-for="r in runFailures" :key="r.taskId" class="bad">
          <span class="name">{{ r.taskName || ('任务 ' + r.taskId) }}</span>
          <span class="reason">{{ r.error }}</span>
        </li>
      </ul>
      <p class="hint">失败的计划保持原样，不会覆盖上次的结果。修正后重新勾选执行即可。</p>
    </div>

    <!-- 停在「核对上游倍率与国模标识」上的计划：核对窗口被关掉后在这里留一个入口，
         随时可以重新打开。这些计划**还没出账**，也不是失败。 -->
    <div v-if="runReview.length > 0 && !reviewOpen" class="result-box warn-box">
      <strong>等待核对上游倍率与国模标识（{{ runReview.length }} 条）</strong>
      <p class="hint">
        这些计划勾了「执行时核对」，已停在核对这一步，<strong>还没有出账</strong>。
      </p>
      <ul class="result-list">
        <li v-for="s in reviewSections" :key="'rvn-' + s.taskId">
          <span class="name">{{ s.taskName }}</span>
          <span class="hint inline">{{ s.channels.length }} 个渠道待核对</span>
        </li>
      </ul>
      <div class="path-row">
        <button type="button" class="btn-primary" @click="openReview" :disabled="running">打开核对窗口</button>
      </div>
    </div>

    <!-- 被成本核算预检拦下：不是失败，而是等待用户补录上游倍率。
         放在「执行失败」之后、「执行成功」之前：它比失败轻微（补一下就能跑），
         但比成功要紧（还没出账）。 -->
    <div v-if="runBlocked.length > 0" class="result-box warn-box">
      <strong>需要先补录（{{ runBlocked.length }} 条）</strong>
      <p class="hint">
        下面这些计划**没有出账**。原因有两类，缺什么就填什么，填完点「保存并继续执行」：
      </p>
      <ul class="result-list">
        <li v-if="blockedHasDiscountWork">
          <span class="name">线下折扣没维护全</span>
          <span class="reason">勾了「使用自定义折扣」，但日志里的分组还有没填的。
            不填会变成一半按线下折扣、一半按反推，客户核对时会问为什么不一致。</span>
        </li>
        <li v-if="blockedHasPerCallWork">
          <span class="name">按次计费模型的上游计费方式没维护</span>
          <span class="reason">勾了「成本严格区分按次计费模型」。上游按次还是按量要由你告诉我们，
            不填会按倍率估一个看着正常、实际可能很偏的成本。</span>
        </li>
        <li v-if="blockedMissingChannels.length > 0">
          <span class="name">上游倍率没维护全</span>
          <span class="reason">成本算不出来（不影响账单金额，只影响成本与利润）。</span>
        </li>
      </ul>

      <p class="error" v-if="blockedNoChannelInfo > 0">
        其中有 {{ blockedNoChannelInfo }} 条任务的日志里取不到渠道号（既没有 channel_id 列，
        other 里也没有 use_channel），这一份做不了检查。请用「导出日志明细」重新导出带
        channel_id 的日志，或到「生成账单」页手动处理。
      </p>
      <!-- 逐条列出「还差什么、各多少行」。只说总数会让人去翻日志，
           说清原因才知道是去补倍率还是去查导出方式。 -->
      <p class="hint" v-for="n in blockedSkipNotices" :key="'why-' + n.taskId">
        {{ n.taskName }}：{{ n.text }}
      </p>
      <p class="hint" v-if="blockedUnknownCount > 0">
        有 {{ blockedUnknownCount }} 个渠道不在本地渠道清单里（多半是新加的，还没点过「拉取渠道清单」）。
        它们**仍然可以补录倍率**——倍率表只认渠道号，不依赖清单，直接填就行。
      </p>

      <div v-for="b in blockedGrouped" :key="'blk-' + b.taskId" class="blocked-task">
        <strong>{{ b.taskName }}</strong>
        <p class="hint" v-if="b.channelCheck?.noChannelInfo">
          这份日志没有可用的渠道号，没法检查。请重新导出日志。
        </p>
        <div v-for="sec in b.sections" :key="b.taskId + '-' + sec.group" class="blocked-group">
          <div class="blocked-group-head">分组 {{ sec.group }}</div>
          <table>
            <thead>
              <tr>
                <th>渠道 ID</th>
                <th>渠道名称</th>
                <th>模型</th>
                <th>上游倍率</th>
                <th>国模渠道</th>
                <th>折合官方折扣</th>
                <th>状态</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="ch in sec.channels" :key="b.taskId + '-' + ch.channelId">
                <td>{{ ch.channelId }}</td>
                <td>
                  {{ ch.name }}
                  <span v-if="ch.known === false" class="tag warn">不在渠道清单里</span>
                </td>
                <td>{{ modelsText(ch) }}</td>
                <td>
                  <input
                    v-model="blockedRatioDraft[ch.channelId]"
                    type="number"
                    step="0.01"
                    min="0"
                    placeholder="未维护"
                    class="ratio-input"
                  />
                </td>
                <!-- 国模渠道的倍率按折扣理解（0.4 = 4 折），其余按「每美金刊例的成本」
                     （0.4 ≈ 0.57 折）。填倍率的同时就要决定它属于哪一类，所以放在同一行。 -->
                <td class="center">
                  <input v-model="blockedDomesticDraft[ch.channelId]" type="checkbox" />
                </td>
                <td>{{ blockedDiscountText(ch) }}</td>
                <td>
                  <!-- 同一个渠道可能在多个分组下重复出现，所以状态读的是**草稿**：
                       在一节里填了，另一节也会立刻显示已填，不会让人以为那边还没填。 -->
                  <span v-if="String(blockedRatioDraft[ch.channelId] ?? '').trim() !== ''">待保存</span>
                  <span v-else>未维护</span>
                  <!-- 影响行数：用户据此决定先补哪一个。 -->
                  <span v-if="ch.rowCount" class="hint inline">（影响 {{ ch.rowCount }} 行）</span>
                  <span
                    v-for="h in blockedHints(ch)"
                    :key="h.key"
                    class="tag hint-tag"
                    :class="h.kind"
                  >{{ h.text }}</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- 按次计费模型的上游计费方式：按「渠道 + 模型」填。 -->
      <div v-for="sec in blockedPerCallSections" :key="'pc-' + sec.taskId" class="blocked-task">
        <strong>{{ sec.taskName }} — 按次计费模型的上游计费方式</strong>
        <p class="hint">
          这些是日志里带「按次」迹象的模型（站内按次计价，或图片生成/编辑请求）。
          <strong>同一个模型在不同渠道上游的收费方式可能不同，请按渠道逐行选择</strong>：
          <strong>按次</strong>填上游每次调用的实际费用（额度值，即 quota ÷ 500000，数值上等于人民币），
          成本 = 次数 × 单次费用；<strong>按量</strong>沿用该渠道的上游倍率估算。
          「站内每次均价」是站内收客户的平均每次金额，上游单次费用应当低于它。
        </p>
        <div class="blocked-group">
          <table>
            <thead>
              <tr>
                <th>渠道</th>
                <th>模型</th>
                <th>分组</th>
                <th>次数</th>
                <th>站内金额</th>
                <th>站内每次均价</th>
                <th>上游计费方式</th>
                <th>单次费用（额度/次）</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="it in sec.items" :key="sec.taskId + '-' + it.channelId + '-' + it.model">
                <td>{{ it.channelId }} {{ it.channelName }}</td>
                <td class="left">{{ it.model }}</td>
                <td>{{ (it.groups || []).join('、') }}</td>
                <td>{{ it.units }}</td>
                <td>¥{{ it.amountCny }}</td>
                <td>{{ it.avgSiteCny ? it.avgSiteCny : '—' }}</td>
                <td>
                  <select
                    :value="perCallDraftOf(it).mode"
                    @change="setPerCallMode(it, $event.target.value)"
                  >
                    <option value="">请选择</option>
                    <option value="per_call">按次</option>
                    <option value="per_token">按量</option>
                  </select>
                </td>
                <td>
                  <input
                    v-if="perCallDraftOf(it).mode === 'per_call'"
                    :value="perCallDraftOf(it).fee"
                    @input="setPerCallFee(it, $event.target.value)"
                    type="number"
                    step="0.0001"
                    min="0"
                    placeholder="必填"
                    class="ratio-input"
                  />
                  <span v-else class="hint inline">—</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- 线下折扣：按「客户 + 分组」填。分组名取自本次日志实际出现的 group 列原值，
           与「客户折扣」页维护的键完全一致，所以两边填的是同一份数据。 -->
      <div v-for="b in blockedDiscountGroups" :key="'dsc-' + b.taskId" class="blocked-task">
        <strong>{{ b.taskName }} — 线下折扣</strong>
        <p class="hint">
          这些分组还没维护线下折扣。可填 <code>6折</code>、<code>60%</code> 或 <code>0.6</code>。
          维护后也会出现在「客户折扣」页，可随时二次修改。
        </p>
        <div class="blocked-group">
          <div class="blocked-group-head">分组</div>
          <table>
            <thead>
              <tr>
                <th>分组</th>
                <th>折扣</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="g in b.groups" :key="b.taskId + '-d-' + g">
                <td class="left">{{ g }}</td>
                <td>
                  <input
                    v-model="blockedDiscountDraft[g]"
                    type="text"
                    placeholder="如 6折 / 0.6"
                    class="discount-input"
                  />
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <div class="path-row">
        <button type="button" class="btn-primary" @click="continueAfterFix" :disabled="savingBlockedRatios || running">
          {{ savingBlockedRatios ? '保存中…' : running ? '执行中…' : '保存并继续执行' }}
        </button>
        <span class="hint inline">
          继续执行会<strong>重新导一次日志</strong>（只读查询，不影响业务库）——
          渠道集合要导出后才知道，所以检查必然在导出之后。
        </span>
      </div>
      <p class="error" v-if="blockedError">{{ blockedError }}</p>
      <span class="hint" v-if="blockedMsg">{{ blockedMsg }}</span>
    </div>

    <div v-if="runSuccesses.length > 0" class="result-box ok">
      <strong>执行成功 {{ runSuccesses.length }} 条</strong>
      <ul class="result-list">
        <li v-for="r in runSuccesses" :key="r.taskId">
          <span class="name">{{ r.taskName || r.task?.name || ('任务 ' + r.taskId) }}</span>
          <a class="btn small" :href="r.billUrl">下载账单</a>
          <a class="btn small" v-if="r.sanitizedUrl" :href="r.sanitizedUrl">脱敏日志</a>
          <a class="btn small" v-if="r.costUrl" :href="r.costUrl">成本利润表</a>
          <span v-if="r.costBlocked" class="tag warn">成本表被拦下（渠道倍率未维护）</span>
          <span v-if="r.summaryPersisted === false" class="tag warn">统计未落库</span>
        </li>
      </ul>
      <p class="hint">
        文件只保留 {{ jobRetentionHours }} 小时，请及时下载。
      </p>
      <div v-for="r in runSuccesses" :key="'sum-' + r.taskId">
        <div v-if="billWarnings(r).length > 0" class="bill-warnings">
          <strong>{{ r.taskName || ('任务 ' + r.taskId) }} 有 {{ billWarnings(r).length }} 项需要人工核对</strong>
          <span class="hint inline">（账单已生成，同样的说明写在账单「备注」列）</span>
          <ul>
            <li v-for="(w, i) in billWarnings(r)" :key="r.taskId + '-w-' + i">{{ w }}</li>
          </ul>
        </div>
        <!-- 两种摘要互斥：标准模板给成本利润摘要（要成本表算出来才有），
             简易模板给账单摘要（金额是站点实收额度）。共用同一段 UI 与复制逻辑，
             区别只在标题与取哪一段文字。 -->
        <div v-if="summaryText(r)" class="cost-summary">
          <div class="cost-summary-head">
            <strong>{{ r.taskName || ('任务 ' + r.taskId) }} {{ r.billSummary ? '账单' : '成本利润' }}摘要</strong>
            <button type="button" class="btn-browse" @click="copySummary(r)">
              {{ copyStates[r.taskId] === 'ok' ? '已复制 ✓' : copyStates[r.taskId] === 'fail' ? '复制失败，请手动选中' : '复制' }}
            </button>
          </div>
          <pre :ref="(el) => setSummaryEl(el, r.taskId)" class="cost-summary-text">{{ summaryText(r) }}</pre>
        </div>
      </div>
    </div>
  </div>

  <!-- 计划列表 -->
  <div class="card">
    <h2>计划列表</h2>
    <div class="path-row">
      <button type="button" class="btn-browse" v-if="selectedCount > 0" @click="validateSelected" :disabled="validating">
        {{ validating ? '校验中…' : `仅校验选中（${selectedCount}）` }}
      </button>
      <button type="button" class="btn-primary" v-if="selectedCount > 0" @click="runSelected" :disabled="running">
        {{ running ? '执行中…' : `执行选中（${selectedCount}）` }}
      </button>
      <button type="button" class="btn-browse" v-if="selectedCount > 0" @click="deleteSelected">
        {{ `删除选中（${selectedCount}）` }}
      </button>
      <span class="hint inline" v-if="running">
        正在逐条导出日志并出账，日志量大时可能需要几分钟，请不要关闭页面。
      </span>
    </div>

    <table v-if="tasks.length > 0">
      <thead>
        <tr>
          <th class="pick">
            <input type="checkbox" :checked="allSelected" @change="toggleAll($event.target.checked)" />
          </th>
          <th>计划</th>
          <th>客户</th>
          <th>创建时间</th>
          <th>模板</th>
          <th>成本核算</th>
          <th>时段</th>
          <th>账期</th>
          <th>状态</th>
          <th>结算额(¥)</th>
          <th>成本(¥)</th>
          <th>利润(¥)</th>
          <th>操作</th>
        </tr>
      </thead>
      <tbody>
        <!-- v-for 必须写在 <template> 上而不是那个 <tr> 上。
             一个任务现在要渲染**两行**（数据行 + 可展开的摘要行），
             若把 v-for 写在第一行上，第二行就是它的兄弟节点，
             拿不到循环变量 t —— 访问 t.id 会在渲染期抛异常，整页白屏。
             这也正是上一版的实际故障。 -->
        <template v-for="t in pagedTasks" :key="t.id">
          <tr :class="{ 'row-unrun': taskState(t) === 'unrun' }">
          <td class="pick">
            <input type="checkbox" v-model="selectedTasks" :value="t.id" />
          </td>
          <td class="name">{{ t.name || '（未命名）' }}</td>
          <td>{{ t.customerName }}</td>
          <!-- 创建时间：列表按它倒序，用户能从上往下看出「哪条是新加的」 -->
          <td class="created-at">{{ fmtCreatedAt(t.generatedAt) }}</td>
          <td>{{ t.billTemplate === 'simple' ? '简易汇总' : '标准明细' }}</td>
          <td>
            <span v-if="t.checkCost" class="ok">开</span>
            <span v-else class="hint inline">关</span>
            <!-- 勾了「执行时核对」的计划在这里做个标记，免得执行时突然弹窗让人意外。 -->
            <span v-if="t.checkCost && t.reviewUpstream" class="tag">核对</span>
          </td>
          <td>{{ rangeLabel(t) }}</td>
          <td>{{ periodLabel(t) }}</td>
          <td>
            <span v-if="taskState(t) === 'unrun'" class="tag">未执行</span>
            <span v-else-if="taskState(t) === 'nocost'" class="tag warn">未核算成本</span>
            <span v-else class="ok">已执行</span>
            <span v-if="qualityNote(t)" class="tag warn">{{ qualityNote(t) }}</span>
          </td>
          <td>{{ fmtMoney(t.settleCny) }}</td>
          <td>{{ fmtMoney(t.costCny) }}</td>
          <td :class="{ negative: t.profitCny !== null && t.profitCny !== undefined && t.profitCny < 0 }">
            {{ fmtMoney(t.profitCny) }}
          </td>
          <td class="ops">
            <button type="button" class="btn-link" @click="runOne(t)" :disabled="running">执行</button>
            <button type="button" class="btn-link" @click="startEditPlan(t)">编辑</button>
            <button type="button" class="btn-link danger" @click="deletePlan(t)">删除</button>
            <!-- 摘要存在库里，所以事后（超过 6 小时、产物已清理）也能拿回来，
                 这正是这个入口存在的理由。 -->
            <button
              type="button"
              class="btn-link"
              v-if="storedSummaries[t.id]"
              @click="toggleSummary(t)"
            >
              {{ expandedSummary === t.id ? '收起摘要' : '查看摘要' }}
            </button>
          </td>
        </tr>
        <!-- 展开行：摘要文字 + 复制按钮。用 tr 包一层 td colspan 而不是塞进操作列，
             否则多行的摘要会把那一列的宽度撑得没法看。
             它与上面那行同处一个 <template v-for> 里，所以 t 在作用域内。 -->
        <tr v-if="storedSummaries[t.id] && expandedSummary === t.id">
          <td colspan="13" class="stored-summary-cell">
            <div class="cost-summary">
              <div class="cost-summary-head">
                <strong>{{ t.name || t.customerName }} 摘要</strong>
                <button type="button" class="btn-browse" @click="copyStored(t)">
                  {{ copyStates[t.id] === 'ok' ? '已复制 ✓' : copyStates[t.id] === 'fail' ? '复制失败，请手动选中' : '复制' }}
                </button>
              </div>
              <pre :ref="(el) => setSummaryEl(el, 'stored-' + t.id)" class="cost-summary-text">{{ storedSummaries[t.id] }}</pre>
            </div>
          </td>
        </tr>
        </template>
      </tbody>
    </table>
    <div class="pager" v-if="sortedTasks.length > 0">
      <span class="pager-info">{{ pageRangeText }}</span>
      <div class="pager-controls">
        <label class="pager-size">
          每页
          <select v-model.number="pageSize" @change="goPage(1)">
            <option v-for="n in PAGE_SIZES" :key="n" :value="n">{{ n }}</option>
          </select>
          条
        </label>
        <button type="button" class="btn-browse" :disabled="currentPage <= 1" @click="goPage(currentPage - 1)">
          上一页
        </button>
        <span class="pager-page">{{ currentPage }} / {{ pageCount }}</span>
        <button type="button" class="btn-browse" :disabled="currentPage >= pageCount" @click="goPage(currentPage + 1)">
          下一页
        </button>
      </div>
    </div>
    <span class="hint" v-else-if="!loading">
      还没有计划，先在上面新建一条。
      <template v-if="!hasCustomers">（需要先到「客户信息」页新增客户并填好业务库账号）</template>
    </span>
    <span class="hint" v-else>正在读取计划…</span>
  </div>

  <!-- 按月汇总 -->
  <div class="card">
    <h2>按月汇总</h2>
    <p class="hint">
      只统计<strong>已执行</strong>的计划，未执行的单独列在「未跑」里。
      利润用「参与成本核算的结算额」减去成本，<strong>不是</strong>用全部账单结算额减成本——
      渠道上游倍率没维护时，那些行既没有成本、也不该计入利润，否则利润会虚高。
    </p>

    <table v-if="summaries.length > 0">
      <thead>
        <tr>
          <th>账期</th>
          <th>账单数</th>
          <th>账单结算额(¥)</th>
          <th>成本(¥)</th>
          <th>利润(¥)</th>
          <th>毛利率</th>
          <th>说明</th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="s in summaries" :key="s.year + '-' + s.month">
          <td>{{ s.year }}-{{ String(s.month).padStart(2, '0') }}</td>
          <td>{{ s.taskCount }}</td>
          <td>{{ fmtMoney(s.settleCny) }}</td>
          <td>{{ fmtMoney(s.costCny) }}</td>
          <td :class="{ negative: s.profitCny < 0 }">{{ fmtMoney(s.profitCny) }}</td>
          <td>{{ fmtNum(s.margin) }}%</td>
          <td class="note">
            <span v-if="s.missingCostCount > 0" class="tag warn">{{ s.missingCostCount }} 条无成本</span>
            <span v-if="s.partialCostCount > 0" class="tag warn">{{ s.partialCostCount }} 条成本不全</span>
            <span v-if="s.unrunCount > 0" class="tag">{{ s.unrunCount }} 条未跑</span>
            <span
              v-if="s.missingCostCount === 0 && s.partialCostCount === 0 && s.unrunCount === 0"
              class="tag ok"
            >成本完整</span>
          </td>
        </tr>
      </tbody>
    </table>
    <span class="hint" v-else-if="!loading">还没有已执行的计划，执行后这里会出现汇总。</span>

    <p class="hint" v-if="hasMissingCost">
      「无成本」表示该计划没有生成成本利润表（未勾选，或渠道倍率没维护被拦）；
      「成本不全」表示部分渠道没维护倍率、成本只覆盖了一部分行。
      这两种情况下的利润<strong>只覆盖有成本的那部分</strong>，不等于整体毛利。
    </p>
    <p class="hint" v-if="hasUnrun">
      标「未跑」的计划还没有执行过，不计入账单数与金额——它们的金额列是空的，
      计进去会出现「有账单但金额为 0」这种对不上的行。
    </p>
  </div>

  <!-- 核对上游渠道倍率与国模标识。
       计划勾了「执行时核对」时，执行会先停在这里；这是用户主动要求的人工确认，
       所以是弹窗而不是结果区里的一行字——它得打断，才起得到「每次都过一眼」的作用。 -->
  <div class="modal-mask" v-if="reviewOpen && runReview.length > 0" @click.self="closeReview">
    <div class="modal-box">
      <div class="modal-header">
        <h3>核对上游渠道倍率与国模标识</h3>
        <button type="button" class="btn-close" @click="closeReview" title="关闭（不执行）">×</button>
      </div>

      <div class="modal-body">
        <p class="hint">
          下面是本次日志用到的渠道，按金额从大到小排。<strong>国模渠道的倍率按折扣理解</strong>
          （0.4 = 4 折），<strong>其余渠道按「每美金刊例的成本」理解</strong>（0.4 ≈ 0.57 折）——
          同一个数差 7 倍，标错一个成本就整个失真。「折合官方折扣」列会随你的修改实时变化。
        </p>

        <div v-for="sec in reviewSections" :key="'rv-' + sec.taskId" class="blocked-task">
          <strong>{{ sec.taskName }}</strong>
          <span class="hint inline">
            <template v-if="sec.customerName">{{ sec.customerName }}　</template>
            <template v-if="sec.period">账期 {{ sec.period }}　</template>
            日志 {{ sec.totalRows }} 行，{{ sec.channels.length }} 个渠道
          </span>
          <!-- 补倍率解决不了的缺口（没渠道号、多渠道、缺 group_ratio）只说明、不拦：
               它们在账单上会如实报出「N 行未计入成本」。 -->
          <p class="hint" v-if="sec.notice">另有行算不出成本，与上面的倍率无关：{{ sec.notice }}</p>

          <table>
            <thead>
              <tr>
                <th>渠道 ID</th>
                <th>渠道名称</th>
                <th>分组</th>
                <th>模型</th>
                <th>请求数</th>
                <th>日志额度折算(¥)</th>
                <th>上游倍率</th>
                <th>国模渠道</th>
                <th>折合官方折扣</th>
                <th>提示</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="ch in sec.channels"
                :key="sec.taskId + '-' + ch.channelId"
                :class="{ 'row-missing': reviewIsMissing(ch) }"
              >
                <td>{{ ch.channelId }}</td>
                <td>
                  {{ ch.name }}
                  <span v-if="ch.known === false" class="tag warn">不在渠道清单里</span>
                </td>
                <td>{{ (ch.groups || []).join('、') || '—' }}</td>
                <td>{{ modelsText(ch) }}</td>
                <td>{{ ch.rows }}</td>
                <td>{{ fmtMoney(ch.amountCny) }}</td>
                <td>
                  <input
                    v-model="reviewRatioDraft[ch.channelId]"
                    type="number"
                    step="0.01"
                    min="0"
                    placeholder="未维护"
                    class="ratio-input"
                  />
                </td>
                <td class="center">
                  <input v-model="reviewDomesticDraft[ch.channelId]" type="checkbox" />
                </td>
                <td>{{ reviewDiscountText(ch) }}</td>
                <td class="left">
                  <span
                    v-for="h in reviewHints(ch)"
                    :key="h.key"
                    class="tag hint-tag"
                    :class="h.kind"
                  >{{ h.text }}</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <p class="error" v-if="reviewError">{{ reviewError }}</p>
      <div class="modal-footer">
        <span class="hint">
          继续执行会<strong>重新导一次日志</strong>（只读查询，不影响业务库）。
          <template v-if="reviewDirtyCount > 0">有 {{ reviewDirtyCount }} 个渠道的改动，会先保存。</template>
          <template v-else>没有改动。</template>
        </span>
        <span>
          <button type="button" class="btn-browse" @click="closeReview" :disabled="savingReview || running">
            取消（本次不执行）
          </button>
          <button
            type="button"
            class="btn-primary"
            @click="continueReview"
            :disabled="savingReview || running || reviewMissingCount > 0"
          >
            {{ savingReview ? '保存中…' : running ? '执行中…' : reviewDirtyCount > 0 ? '保存修改并继续执行' : '确认无误，继续执行' }}
          </button>
        </span>
      </div>
    </div>
  </div>
</template>

<style scoped>
/* 本组件自带样式副本——Vue 的 scoped 样式不会穿透到子组件内部节点。 */

.card {
  background: #fff;
  border: 1px solid #e2e2e2;
  border-radius: 8px;
  padding: 20px;
  margin-bottom: 20px;
}
.card h2 {
  margin-top: 0;
}

.hint {
  font-size: 12px;
  color: #888;
  display: block;
}
.hint.inline {
  display: inline;
  margin-left: 4px;
}

.section-head {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  margin: 14px 0 8px;
  padding-top: 12px;
  border-top: 1px solid #eee;
}

.settings-box,
.plan-box {
  padding: 12px;
  border: 1px solid #e2e2e2;
  border-radius: 6px;
  background: #fafbfc;
  margin-bottom: 14px;
}
.plan-box {
  border-color: #d6e2f7;
  background: #f7faff;
}

.form-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 10px 16px;
  margin: 10px 0;
}
.form-grid label {
  display: flex;
  flex-direction: column;
  gap: 4px;
  font-size: 13px;
  color: #444;
}
.form-grid label.full {
  grid-column: 1 / -1;
}
.form-grid input,
.form-grid select,
.form-grid textarea {
  padding: 5px 7px;
  border: 1px solid #ccc;
  border-radius: 4px;
  font-size: 13px;
  font-family: inherit;
  box-sizing: border-box;
  max-width: 420px;
}
.form-grid textarea {
  max-width: 100%;
  resize: vertical;
}

.checkboxes {
  display: flex;
  gap: 20px;
  flex-wrap: wrap;
  font-size: 13px;
  margin: 4px 0 8px;
}
.checkboxes label {
  display: flex;
  align-items: center;
  gap: 5px;
}
/* 子选项（生成成本利润表）在父开关关闭时淡下去：它还摆在那里，
   但一眼能看出当前不受生效。禁用态本身由 disabled 提供，
   这里只是把「为什么点不动」说得更明显一点。 */
.checkboxes label.muted {
  opacity: 0.5;
}

/* 被预检拦下的区块。用 warn 色而不是 error 红：这不是失败，
   页面配色不该让人以为任务坏了。 */
.warn-box {
  border-color: #f0c36d;
  background: #fffbf0;
}
.blocked-task {
  margin: 10px 0;
  padding: 8px 10px;
  background: #fff;
  border: 1px solid #f0c36d;
  border-radius: 6px;
}
.blocked-group {
  margin: 8px 0 4px;
}
.blocked-group-head {
  font-size: 13px;
  font-weight: 600;
  color: #8a6100;
  margin-bottom: 4px;
}
.ratio-input {
  width: 90px;
  padding: 2px 6px;
  border: 1px solid #ccc;
  border-radius: 4px;
}

/* 核对窗口。样式与 App.vue 里的文件浏览弹窗同款，但 scoped 样式不跨组件，
   所以在这里再写一份；宽度放大是因为核对表有十列。 */
.modal-mask {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.4);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 100;
}
.modal-box {
  background: #fff;
  border-radius: 8px;
  padding: 20px;
  width: 1180px;
  max-width: 96vw;
  max-height: 88vh;
  display: flex;
  flex-direction: column;
}
.modal-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 8px;
}
.modal-header h3 {
  margin: 0;
}
.btn-close {
  background: none;
  border: none;
  font-size: 22px;
  line-height: 1;
  cursor: pointer;
  color: #666;
}
.modal-body {
  overflow: auto;
  min-height: 0;
}
.modal-footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-top: 12px;
  flex-wrap: wrap;
}
.modal-footer button {
  margin-left: 8px;
}

/* 缺倍率的行高亮：必须填完才能继续，所以要一眼找得到。 */
.row-missing {
  background: #fff8e1;
}
td.left {
  text-align: left;
}
td.center {
  text-align: center;
}
/* 一致性提示是整句话，不能像普通标签那样被压成一个圆角胶囊。 */
.tag.hint-tag {
  display: block;
  margin: 0 0 3px;
  border-radius: 6px;
  white-space: normal;
  text-align: left;
}
.discount-input {
  width: 110px;
  padding: 2px 6px;
  border: 1px solid #ccc;
  border-radius: 4px;
}
.stored-summary-cell {
  padding: 8px 12px 12px;
  background: #fafafa;
}

.path-row {
  display: flex;
  gap: 10px;
  align-items: center;
  flex-wrap: wrap;
  margin: 8px 0;
}

.btn-browse {
  background: #f0f4ff;
  color: #2c6ef2;
  border: 1px solid #c7d7fb;
  border-radius: 6px;
  padding: 6px 14px;
  cursor: pointer;
  font-size: 13px;
  white-space: nowrap;
}
.btn-browse:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

.btn-primary {
  background: #2c6ef2;
  color: #fff;
  border: 1px solid #2c6ef2;
  border-radius: 6px;
  padding: 6px 16px;
  cursor: pointer;
  font-size: 13px;
  white-space: nowrap;
}
.btn-primary:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

.btn-link {
  background: none;
  border: none;
  color: #2c6ef2;
  cursor: pointer;
  font-size: 13px;
  padding: 0 6px;
  text-decoration: underline;
}
.btn-link.danger {
  color: #d92626;
}
.btn-link:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

.btn {
  display: inline-block;
  padding: 6px 14px;
  background: #fff;
  color: #2c6ef2;
  border: 1px solid #c7d7fb;
  border-radius: 6px;
  text-decoration: none;
  font-size: 13px;
}
.btn.small {
  padding: 2px 10px;
  font-size: 12px;
  margin-left: 6px;
}

.result-box {
  margin-top: 12px;
  padding: 10px 12px;
  border: 1px solid #d6e2f7;
  border-radius: 6px;
  background: #f7faff;
}
.result-box.bad {
  border-color: #f0c36d;
  background: #fffdf5;
}
.result-box.ok {
  border-color: #b7e0c2;
  background: #f4fbf6;
}
.bill-warnings {
  margin-top: 10px;
  padding: 8px 12px;
  border: 1px solid #f0c36d;
  border-radius: 6px;
  background: #fffdf5;
  font-size: 13px;
}
.bill-warnings ul {
  margin: 6px 0 0;
  padding-left: 18px;
}
.result-list {
  margin: 8px 0 0;
  padding-left: 18px;
  font-size: 13px;
}
.result-list li {
  margin-bottom: 4px;
  line-height: 1.7;
}
.result-list .name {
  font-weight: 600;
  margin-right: 8px;
}
.result-list .reason {
  color: #d92626;
}
.result-list .ok {
  color: #1f7a3d;
}

.cost-summary {
  margin-top: 10px;
  padding: 10px 12px;
  border: 1px solid #d6e2f7;
  border-radius: 6px;
  background: #fff;
}
.cost-summary-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 8px;
}
.cost-summary-text {
  margin: 0;
  padding: 8px 10px;
  border: 1px solid #e2e2e2;
  border-radius: 4px;
  background: #fff;
  font-family: inherit;
  font-size: 13px;
  line-height: 1.7;
  white-space: pre-wrap;
  word-break: break-all;
  cursor: text;
  user-select: text;
}

table {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
  margin-top: 12px;
}
th,
td {
  border: 1px solid #e2e2e2;
  padding: 6px 8px;
  text-align: right;
  vertical-align: top;
}
th {
  background: #fafbfc;
  font-weight: 600;
}
th.pick,
td.pick {
  width: 34px;
  text-align: center;
}
th:nth-child(2),
th:nth-child(3),
td:nth-child(2),
td:nth-child(3) {
  text-align: left;
}
td.name {
  font-weight: 600;
}
td.note,
td.ops {
  text-align: left;
}
td.ops {
  white-space: nowrap;
}
td.negative {
  color: #d92626;
}
td.created-at {
  text-align: left;
  white-space: nowrap;
  color: #666;
}

.pager {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 10px;
  margin-top: 12px;
  font-size: 13px;
  color: #555;
}
.pager-controls {
  display: flex;
  align-items: center;
  gap: 8px;
}
.pager-size select {
  margin: 0 4px;
  padding: 3px 6px;
  border: 1px solid #d8d8d8;
  border-radius: 4px;
}
.pager-page {
  min-width: 56px;
  text-align: center;
  color: #333;
}
.row-unrun {
  background: #fbfbfc;
  color: #666;
}

.tag {
  display: inline-block;
  margin: 0 4px 2px 0;
  padding: 1px 7px;
  border-radius: 10px;
  font-size: 12px;
  background: #eef4ff;
  color: #2c6ef2;
}
.tag.warn {
  background: #fff4e0;
  color: #b26a00;
}
.tag.ok {
  background: #e8f7ec;
  color: #1f7a3d;
}
.ok {
  color: #1f7a3d;
}

.error {
  color: #d92626;
  margin-top: 8px;
}
</style>
