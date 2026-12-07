<script setup>
import { computed, onMounted, ref, watch } from 'vue'
import './mm.css'
import { groupDigits, mmApi, mmPost, mmQuery, prevMonth } from './mmApi'
import { copyText } from './clipboard'
import { buildCustomerDiscountText, buildOfficialDiscountText } from './mmDiscountText'

// 折扣维护。官方（达夫总）折扣与客户折扣共用这一个组件，靠 ownerType 区分：
//   official → 官方折扣：只能按模型 / 系列；
//   customer → 客户折扣：额外支持「客户默认折扣」，并展示与官方折扣的对比（倒挂预警）。
// 每个模型 / 系列一条长期规则；临时调整作为「子规则」挂在它下面（子规则优先，到期自动恢复）。
// 规则匹配优先级：子规则 > 模型级 > 系列级 > 默认；同一目标同类规则的日期区间不允许重叠（保存即报错）。

const props = defineProps({ ownerType: { type: String, default: 'official' } })
const emit = defineEmits(['unauthorized'])
const unauth = () => emit('unauthorized')

const isCustomer = computed(() => props.ownerType === 'customer')
const customers = ref([])
const customerId = ref(0)
const models = ref([])
const seriesList = ref([])
const rules = ref([])
const loading = ref(false)
const error = ref('')
const message = ref('')

const scopeFilter = ref('')
const queryText = ref('')
const stateFilter = ref('')

const scopeLabel = { model: '模型', series: '系列', default: '默认' }
const stateLabel = { active: '生效中', expired: '已过期', future: '未生效' }

async function loadBase() {
  try {
    const [m, c] = await Promise.all([
      mmApi('/api/mm/models', undefined, unauth),
      isCustomer.value ? mmApi('/api/mm/customers', undefined, unauth) : Promise.resolve({ customers: [] }),
    ])
    models.value = m.models || []
    seriesList.value = m.series || []
    customers.value = (c.customers || []).filter((x) => x.status === 'active')
    if (isCustomer.value && !customerId.value && customers.value.length > 0) customerId.value = customers.value[0].id
  } catch (err) {
    error.value = '读取基础数据失败：' + err.message
  }
}

async function loadRules() {
  error.value = ''
  if (isCustomer.value && !customerId.value) {
    rules.value = []
    return
  }
  loading.value = true
  try {
    const data = await mmApi(
      '/api/mm/rules' + mmQuery({ ownerType: props.ownerType, customerId: isCustomer.value ? customerId.value : '' }),
      undefined,
      unauth,
    )
    rules.value = data.rules || []
  } catch (err) {
    error.value = '读取失败：' + err.message
  } finally {
    loading.value = false
  }
}

watch(customerId, () => {
  message.value = ''
  loadRules()
  coverage.value = null
})

const shownRules = computed(() => {
  const q = queryText.value.trim().toLowerCase()
  return rules.value.filter((r) => {
    if (scopeFilter.value && r.scope !== scopeFilter.value) return false
    if (stateFilter.value && r.state !== stateFilter.value) return false
    if (q && !(r.target || '').toLowerCase().includes(q)) return false
    return true
  })
})

const invertedCount = computed(() => rules.value.filter((r) => r.inverted).length)

const byStart = (a, b) => (a.startDate < b.startDate ? -1 : a.startDate > b.startDate ? 1 : a.id - b.id)
const groupKey = (r) => r.scope + ':' + r.target
const scopeOrder = { default: 0, series: 1, model: 2 }

// 按目标分组：每个模型 / 系列一行长期折扣，它的子规则（临时调整）按生效日期排在下面。
const ruleGroups = computed(() => {
  const map = new Map()
  for (const r of shownRules.value) {
    const key = groupKey(r)
    if (!map.has(key)) map.set(key, { key, scope: r.scope, target: r.target, label: r.target || '客户默认折扣', bases: [], subs: [] })
    const g = map.get(key)
    if (r.kind === 'override') g.subs.push(r)
    else g.bases.push(r)
  }
  const out = [...map.values()]
  for (const g of out) {
    g.bases.sort(byStart)
    g.subs.sort(byStart)
    g.baseCount = g.bases.length
    g.rows = g.bases.map((rule) => ({ rule, sub: false })).concat(g.subs.map((rule) => ({ rule, sub: true })))
  }
  out.sort((a, b) => scopeOrder[a.scope] - scopeOrder[b.scope] || (a.target < b.target ? -1 : a.target > b.target ? 1 : 0))
  return out
})

const OPEN_START = '1970-01-01' // 总折扣不填开始日期时后端存的值
function rangeText(r) {
  const open = r.startDate === OPEN_START
  if (open && !r.endDate) return '长期有效'
  if (open) return `截止 ${r.endDate}`
  return r.endDate ? `${r.startDate} ~ ${r.endDate}` : `${r.startDate} 起长期`
}

// ---------- 单条规则 ----------
const showForm = ref(false)
const formError = ref('')
const saving = ref(false)
const emptyDraft = () => ({ id: 0, scope: 'series', kind: 'base', target: '', targets: [], discount: '', startDate: '', endDate: '', note: '' })
const draft = ref(emptyDraft())
const targetFilter = ref('')

const scopeChoices = computed(() => (isCustomer.value ? ['series', 'model', 'default'] : ['series', 'model']))
const targetChoices = computed(() => {
  if (draft.value.scope === 'model') return models.value.map((m) => ({ value: m.modelName, label: `${m.modelName}（${m.classified ? m.seriesCode : '未分类'}）` }))
  if (draft.value.scope === 'series') return seriesList.value.map((s) => ({ value: s.code, label: s.name }))
  return []
})

// 新增长期折扣时模型 / 系列可多选；编辑已有规则、新建子规则时目标固定。
const isSub = computed(() => draft.value.kind === 'override')
const multiTarget = computed(() => draft.value.id === 0 && draft.value.scope !== 'default' && !isSub.value)
// 子规则表单里展示它挂在哪条长期折扣下面。
const parentText = computed(() => {
  if (!isSub.value) return ''
  const d = draft.value
  const name = d.scope === 'default' ? '客户默认折扣' : `${scopeLabel[d.scope]}「${d.target}」`
  const bases = rules.value.filter((r) => r.kind !== 'override' && r.scope === d.scope && r.target === d.target)
  const cur = bases.find((r) => r.state === 'active') || bases[0]
  return cur ? `${name}，长期折扣 ${cur.discount}` : `${name}（还没有长期折扣）`
})
const filteredTargetChoices = computed(() => {
  const kw = targetFilter.value.trim().toLowerCase()
  return targetChoices.value.filter((t) => !kw || t.label.toLowerCase().includes(kw))
})
const allFilteredPicked = computed(
  () => filteredTargetChoices.value.length > 0 && filteredTargetChoices.value.every((t) => draft.value.targets.includes(t.value)),
)
function toggleAllFiltered(e) {
  const shown = filteredTargetChoices.value.map((t) => t.value)
  const rest = draft.value.targets.filter((v) => !shown.includes(v))
  draft.value.targets = e.target.checked ? rest.concat(shown) : rest
}
function onScopeChange() {
  draft.value.target = ''
  draft.value.targets = []
  targetFilter.value = ''
}

function openCreate() {
  formError.value = ''
  message.value = ''
  draft.value = emptyDraft()
  targetFilter.value = ''
  showForm.value = true
}
// 给只有子规则的目标补一条长期折扣。
function openCreateFor(g) {
  openCreate()
  draft.value.scope = g.scope
  if (g.scope !== 'default') draft.value.targets = [g.target]
}
// 在某条长期折扣下新建子规则：目标沿用，只需填折扣和起止日期。
function openSub(g) {
  formError.value = ''
  message.value = ''
  draft.value = { ...emptyDraft(), scope: g.scope, kind: 'override', target: g.target }
  showForm.value = true
}
function openEdit(r) {
  formError.value = ''
  message.value = ''
  draft.value = {
    id: r.id,
    scope: r.scope,
    kind: r.kind || 'base',
    target: r.target,
    targets: [],
    discount: r.discount,
    startDate: r.startDate === OPEN_START ? '' : r.startDate,
    endDate: r.endDate || '',
    note: r.note || '',
  }
  showForm.value = true
}
function closeForm() {
  showForm.value = false
}

async function saveRule() {
  formError.value = ''
  if (isCustomer.value && !customerId.value) {
    formError.value = '请先选择客户'
    return
  }
  const owner = { ownerType: props.ownerType, customerId: isCustomer.value ? customerId.value : 0 }
  if (isSub.value && (!draft.value.startDate || !draft.value.endDate)) {
    formError.value = '子规则必须填写生效开始日期和结束日期'
    return
  }
  saving.value = true
  try {
    if (multiTarget.value) {
      if (draft.value.targets.length === 0) {
        formError.value = `请至少选择一个${draft.value.scope === 'model' ? '模型' : '系列'}`
        return
      }
      const d = draft.value
      const data = await mmPost(
        '/api/mm/rules/batch',
        { ...owner, scope: d.scope, kind: 'base', targets: d.targets, discount: d.discount, startDate: d.startDate, endDate: d.endDate, note: d.note },
        unauth,
      )
      message.value = `已新增 ${data.created} 条规则`
    } else {
      await mmPost('/api/mm/rules/save', { ...draft.value, ...owner }, unauth)
      message.value = (draft.value.id > 0 ? '已更新' : '已新增') + (isSub.value ? '子规则' : '规则')
    }
    closeForm()
    await loadRules()
  } catch (err) {
    formError.value = err.message
  } finally {
    saving.value = false
  }
}

async function deleteRule(r) {
  error.value = ''
  message.value = ''
  const name = r.target || '客户默认折扣'
  const isOverride = r.kind === 'override'
  // 删最后一条长期折扣时，它名下的子规则会一并删除（子规则不能脱离长期折扣单独存在）。
  const siblings = rules.value.filter((x) => x.id !== r.id && groupKey(x) === groupKey(r))
  const orphanSubs = !isOverride && !siblings.some((x) => x.kind !== 'override') ? siblings.filter((x) => x.kind === 'override').length : 0
  let tip = `删除${isOverride ? '子规则' : '规则'}：${scopeLabel[r.scope]}「${name}」折扣 ${r.discount}（${rangeText(r)}）？`
  if (orphanSubs > 0) tip += `\n\n它下面的 ${orphanSubs} 条子规则会一并删除。`
  tip += '\n已出账的账单快照不受影响。'
  if (!window.confirm(tip)) return
  try {
    const data = await mmPost('/api/mm/rules/delete', { id: r.id, cascade: orphanSubs > 0 }, unauth)
    message.value = data.count > 1 ? `已删除规则及其 ${data.count - 1} 条子规则` : '已删除'
    await loadRules()
  } catch (err) {
    error.value = '删除失败：' + err.message
  }
}

// ---------- 复制折扣说明（官方 / 客户） ----------
const showCopy = ref(false)
const copyIncludeExpired = ref(true)
// 客户折扣说明里，官方折扣与折扣差是内部口径，默认不写进去，勾选才显示。
const copyShowOfficial = ref(false)
const copyShowSpread = ref(false)
const copyBody = ref('')
const copyFeedback = ref('')
const copyTextarea = ref(null)

function todayText() {
  const d = new Date()
  const p = (n) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`
}
function rebuildCopyText() {
  copyFeedback.value = ''
  const opts = {
    asOf: todayText(),
    includeExpired: copyIncludeExpired.value,
    seriesOrder: seriesList.value.map((s) => s.code),
  }
  if (!isCustomer.value) {
    copyBody.value = buildOfficialDiscountText(rules.value, opts)
    return
  }
  const cust = customers.value.find((c) => c.id === customerId.value)
  copyBody.value = buildCustomerDiscountText(rules.value, {
    ...opts,
    customerName: cust ? cust.name : '',
    showOfficial: copyShowOfficial.value,
    showSpread: copyShowSpread.value,
  })
}
function openCopy() {
  copyIncludeExpired.value = true // 默认列出已过期的，需要时取消勾选
  copyShowOfficial.value = false
  copyShowSpread.value = false
  rebuildCopyText()
  showCopy.value = true
}
async function doCopy() {
  const r = await copyText(copyBody.value)
  if (r === 'ok') {
    copyFeedback.value = '已复制'
    return
  }
  if (copyTextarea.value) copyTextarea.value.select()
  copyFeedback.value = '复制失败，文字已选中，请按 Ctrl+C'
}

// ---------- 按系列批量 ----------
const showBatch = ref(false)
const batch = ref({ seriesCode: '', discount: '', startDate: '', endDate: '', note: '' })
const batchError = ref('')

function openBatch() {
  batchError.value = ''
  message.value = ''
  batch.value = { seriesCode: '', discount: '', startDate: '', endDate: '', note: '' }
  showBatch.value = true
}

async function saveBatch() {
  batchError.value = ''
  if (!batch.value.seriesCode) {
    batchError.value = '请选择系列'
    return
  }
  saving.value = true
  try {
    const data = await mmPost(
      '/api/mm/rules/series-batch',
      { ...batch.value, ownerType: props.ownerType, customerId: isCustomer.value ? customerId.value : 0 },
      unauth,
    )
    message.value = `已为该系列的全部模型建立 ${data.created} 条规则`
    showBatch.value = false
    await loadRules()
  } catch (err) {
    batchError.value = err.message
  } finally {
    saving.value = false
  }
}

// ---------- 复制 ----------
const copyMonth = ref(prevMonth())
const copyNotes = ref([])

async function copyToNextMonth() {
  error.value = ''
  message.value = ''
  copyNotes.value = []
  if (!copyMonth.value) {
    error.value = '请选择要复制的月份'
    return
  }
  try {
    const data = await mmPost(
      '/api/mm/rules/copy-month',
      { ownerType: props.ownerType, customerId: isCustomer.value ? customerId.value : 0, month: copyMonth.value },
      unauth,
    )
    message.value = `已把 ${copyMonth.value} 的规则平移到下个月：新建 ${data.created} 条，跳过 ${data.skipped.length} 条（长期有效的规则下月本来就生效，不需要复制）`
    copyNotes.value = data.skipped
    await loadRules()
  } catch (err) {
    error.value = '复制失败：' + err.message
  }
}

const showCopyOfficial = ref(false)
const copyOfficial = ref({ month: prevMonth(), ratio: '' })
const showCopyCustomer = ref(false)
const copyCustomer = ref({ fromCustomerId: 0, month: '' })
const copyError = ref('')

function openCopyOfficial() {
  copyError.value = ''
  copyOfficial.value = { month: prevMonth(), ratio: '' }
  showCopyOfficial.value = true
}
function openCopyCustomer() {
  copyError.value = ''
  copyCustomer.value = { fromCustomerId: 0, month: '' }
  showCopyCustomer.value = true
}

async function doCopyOfficial() {
  copyError.value = ''
  try {
    const data = await mmPost(
      '/api/mm/rules/copy-official',
      { customerId: customerId.value, month: copyOfficial.value.month, ratio: copyOfficial.value.ratio },
      unauth,
    )
    message.value = `已从官方折扣复制：新建 ${data.created} 条，跳过 ${data.skipped.length} 条（已有重叠规则）。复制后可逐条修改。`
    copyNotes.value = data.skipped
    showCopyOfficial.value = false
    await loadRules()
  } catch (err) {
    copyError.value = err.message
  }
}

async function doCopyCustomer() {
  copyError.value = ''
  if (!copyCustomer.value.fromCustomerId) {
    copyError.value = '请选择来源客户'
    return
  }
  try {
    const data = await mmPost(
      '/api/mm/rules/copy-customer',
      { fromCustomerId: Number(copyCustomer.value.fromCustomerId), toCustomerId: customerId.value, month: copyCustomer.value.month },
      unauth,
    )
    message.value = `已从其他客户复制：新建 ${data.created} 条，跳过 ${data.skipped.length} 条（已有重叠规则）`
    copyNotes.value = data.skipped
    showCopyCustomer.value = false
    await loadRules()
  } catch (err) {
    copyError.value = err.message
  }
}

const otherCustomers = computed(() => customers.value.filter((c) => c.id !== customerId.value))

// ---------- 覆盖率 ----------
const coverageMonth = ref(prevMonth())
const coverage = ref(null)
const coverageError = ref('')
const coverageLoading = ref(false)
const fillSelected = ref({})
const fill = ref({ discount: '', startDate: '', endDate: '' })
const fillMsg = ref('')

async function loadCoverage() {
  coverageError.value = ''
  fillMsg.value = ''
  if (isCustomer.value && !customerId.value) {
    coverageError.value = '请先选择客户'
    return
  }
  coverageLoading.value = true
  try {
    const data = await mmApi(
      '/api/mm/coverage' + mmQuery({ ownerType: props.ownerType, customerId: isCustomer.value ? customerId.value : '', month: coverageMonth.value }),
      undefined,
      unauth,
    )
    coverage.value = data.coverage
    fillSelected.value = {}
    fill.value = { discount: '', startDate: '', endDate: '' }
  } catch (err) {
    coverageError.value = '读取失败：' + err.message
  } finally {
    coverageLoading.value = false
  }
}

const uncoveredModels = computed(() => (coverage.value ? coverage.value.models.filter((m) => m.uncovered > 0) : []))
const fillNames = computed(() => Object.keys(fillSelected.value).filter((k) => fillSelected.value[k]))

function selectAllUncovered() {
  const next = {}
  for (const m of uncoveredModels.value) next[m.model] = true
  fillSelected.value = next
}

async function fillRules() {
  coverageError.value = ''
  fillMsg.value = ''
  if (fillNames.value.length === 0) {
    coverageError.value = '请先勾选要补配的模型'
    return
  }
  try {
    const data = await mmPost(
      '/api/mm/rules/batch',
      {
        ownerType: props.ownerType,
        customerId: isCustomer.value ? customerId.value : 0,
        models: fillNames.value,
        discount: fill.value.discount,
        startDate: fill.value.startDate,
        endDate: fill.value.endDate,
        note: '覆盖率页批量补配',
      },
      unauth,
    )
    fillMsg.value = `已补配 ${data.created} 个模型`
    await Promise.all([loadRules(), loadCoverage()])
  } catch (err) {
    coverageError.value = '补配失败：' + err.message
  }
}

onMounted(async () => {
  await loadBase()
  await loadRules()
})
defineExpose({ loadRules })
</script>

<template>
  <div>
    <div class="mm-card">
      <div class="mm-toolbar" v-if="isCustomer">
        <label>
          客户
          <select v-model="customerId" class="mm-select">
            <option :value="0">选择客户…</option>
            <option v-for="c in customers" :key="c.id" :value="c.id">{{ c.name }}</option>
          </select>
        </label>
        <button type="button" class="mm-btn" :disabled="!customerId" @click="openCopyOfficial">从官方折扣一键复制</button>
        <button type="button" class="mm-btn" :disabled="!customerId" @click="openCopyCustomer">从其他客户复制</button>
      </div>
      <div class="mm-toolbar">
        <button type="button" class="mm-btn-primary" :disabled="isCustomer && !customerId" @click="openCreate">+ 新增规则</button>
        <button type="button" class="mm-btn" :disabled="isCustomer && !customerId" @click="openBatch">按系列批量设置</button>
        <button type="button" class="mm-btn" :disabled="rules.length === 0 || (isCustomer && !customerId)" @click="openCopy">复制折扣说明</button>
        <label>
          复制
          <input v-model="copyMonth" type="month" class="mm-input" />
          的规则到下月
        </label>
        <button type="button" class="mm-btn" :disabled="isCustomer && !customerId" @click="copyToNextMonth">复制</button>
        <button type="button" class="mm-btn" :disabled="loading" @click="loadRules">{{ loading ? '读取中…' : '刷新' }}</button>
      </div>
      <div class="mm-toolbar">
        <select v-model="scopeFilter" class="mm-select">
          <option value="">全部范围</option>
          <option value="series">按系列</option>
          <option value="model">按模型</option>
          <option value="default" v-if="isCustomer">默认</option>
        </select>
        <select v-model="stateFilter" class="mm-select">
          <option value="">全部状态</option>
          <option value="active">生效中</option>
          <option value="future">未生效</option>
          <option value="expired">已过期</option>
        </select>
        <input v-model="queryText" type="text" class="mm-input" placeholder="按目标关键字筛选" />
      </div>
      <p class="mm-hint">
        每个模型 / 系列建一条规则即可，默认长期有效。某段时间官方有临时调整时，点该规则右侧的「+ 子规则」填折扣和起止日期：子规则在这几天内优先生效，到期自动恢复，原规则不用改。优先级：子规则 &gt; 模型级 &gt; 系列级 &gt; 默认；折扣 1.00 = 原价，0 = 免费。
      </p>
      <span class="mm-ok" v-if="message">{{ message }}</span>
      <p class="mm-error" v-if="error">{{ error }}</p>
      <div class="mm-hint" v-for="(note, ni) in copyNotes" :key="'cn' + ni">跳过：{{ note }}</div>
      <p class="mm-warn" v-if="isCustomer && invertedCount > 0">
        ⚠ 有 {{ invertedCount }} 条客户折扣的价格系数低于官方折扣（客户付的比官方成本还少，即倒挂），请核对。
      </p>

      <div class="mm-scroll" style="max-height: 640px" v-if="ruleGroups.length > 0">
        <table class="mm-table">
          <thead>
            <tr>
              <th>范围</th>
              <th>目标（模型 / 系列）</th>
              <th>所属系列</th>
              <th class="num">折扣</th>
              <th>生效区间</th>
              <th>状态</th>
              <th v-if="isCustomer" class="num">官方折扣</th>
              <th v-if="isCustomer" class="num">差（客户−官方）</th>
              <th v-if="isCustomer" class="num">每 100 原价：客户付 / 官方成本</th>
              <th>更新时间</th>
              <th>操作人</th>
              <th>备注</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <template v-for="g in ruleGroups" :key="g.key">
              <tr v-if="g.baseCount === 0" class="warn">
                <td>{{ scopeLabel[g.scope] }}</td>
                <td><strong>{{ g.label }}</strong></td>
                <td :colspan="isCustomer ? 10 : 7">只有子规则、没有长期折扣：子规则日期之外这个目标没有本级折扣。</td>
                <td class="ops"><button type="button" class="mm-link" @click="openCreateFor(g)">补长期折扣</button></td>
              </tr>
              <tr v-for="row in g.rows" :key="row.rule.id" :class="{ bad: row.rule.inverted, sub: row.sub }">
                <td>{{ row.sub ? '' : scopeLabel[g.scope] }}</td>
                <td>
                  <span class="mm-sub-mark" v-if="row.sub">└ 子规则</span>
                  <strong v-else>{{ g.label }}</strong>
                </td>
                <td>{{ row.sub ? '' : row.rule.seriesCode }}</td>
                <td class="num"><strong>{{ row.rule.discount }}</strong></td>
                <td>{{ rangeText(row.rule) }}</td>
                <td><span class="mm-badge" :class="row.rule.state === 'active' ? 'ok' : ''">{{ stateLabel[row.rule.state] }}</span></td>
                <td v-if="isCustomer" class="num">
                  {{ row.rule.officialDiscount || '—' }}
                  <div class="mm-hint" v-if="row.rule.officialNote">{{ row.rule.officialNote }}</div>
                </td>
                <td v-if="isCustomer" class="num">
                  {{ row.rule.spread || '—' }}
                  <div class="mm-badge bad" v-if="row.rule.inverted">倒挂（{{ row.rule.invertedFrom }} 起）</div>
                </td>
                <td v-if="isCustomer" class="num">{{ row.rule.custPer100 ? row.rule.custPer100 + ' / ' + row.rule.officialPer100 : '—' }}</td>
                <td>{{ row.rule.updatedAt }}</td>
                <td>{{ row.rule.updatedBy }}</td>
                <td>{{ row.rule.note }}</td>
                <td class="ops">
                  <button type="button" class="mm-link" v-if="!row.sub" @click="openSub(g)">+ 子规则</button>
                  <button type="button" class="mm-link" @click="openEdit(row.rule)">编辑</button>
                  <button type="button" class="mm-link danger" @click="deleteRule(row.rule)">删除</button>
                </td>
              </tr>
            </template>
          </tbody>
        </table>
      </div>      <span class="mm-hint" v-if="shownRules.length === 0 && !loading">
        {{ isCustomer && !customerId ? '请先选择客户。' : '没有符合条件的规则。' }}
      </span>
    </div>

    <div class="mm-card">
      <h3>折扣覆盖率</h3>
      <div class="mm-toolbar">
        <label>
          账期
          <input v-model="coverageMonth" type="month" class="mm-input" />
        </label>
        <button type="button" class="mm-btn" :disabled="coverageLoading" @click="loadCoverage">{{ coverageLoading ? '统计中…' : '统计覆盖率' }}</button>
        <span class="mm-hint">本月有消费的模型里，多少条已配规则、多少条还走原价（1.0）。</span>
      </div>
      <p class="mm-error" v-if="coverageError">{{ coverageError }}</p>
      <div v-if="coverage">
        <div class="mm-stats">
          <div class="mm-stat"><div class="k">有消费的模型</div><div class="v">{{ coverage.totalModels }}</div></div>
          <div class="mm-stat"><div class="k">已全部覆盖</div><div class="v">{{ coverage.fullModels }}</div></div>
          <div class="mm-stat"><div class="k">部分日期未覆盖</div><div class="v">{{ coverage.partialModels }}</div></div>
          <div class="mm-stat"><div class="k">完全未配置（走原价）</div><div class="v">{{ coverage.noneModels }}</div></div>
          <div class="mm-stat"><div class="k">行覆盖率</div><div class="v">{{ coverage.rate }}%</div></div>
        </div>
        <div v-if="uncoveredModels.length > 0">
          <p class="mm-warn">未配置清单（{{ uncoveredModels.length }}）：</p>
          <div class="mm-scroll">
            <table class="mm-table">
              <thead>
                <tr>
                  <th></th>
                  <th>模型</th>
                  <th>系列</th>
                  <th class="num">总行数</th>
                  <th class="num">未命中行数</th>
                  <th>未命中日期</th>
                  <th class="num">结算原价</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="um in uncoveredModels" :key="um.model" :class="um.status === 'none' ? 'bad' : 'warn'">
                  <td><input v-model="fillSelected[um.model]" type="checkbox" /></td>
                  <td>{{ um.model }}</td>
                  <td>{{ um.series }}</td>
                  <td class="num">{{ um.rows }}</td>
                  <td class="num">{{ um.uncovered }}</td>
                  <td>{{ um.firstMiss }} ~ {{ um.lastMiss }}</td>
                  <td class="num">{{ groupDigits(um.list) }} {{ um.currencies }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <div class="mm-toolbar" style="margin-top: 8px">
            <button type="button" class="mm-btn" @click="selectAllUncovered">全选</button>
            <span>已选 {{ fillNames.length }} 个，折扣</span>
            <input v-model="fill.discount" type="text" class="mm-input" style="width: 80px" placeholder="如 0.8" />
            <span>从</span>
            <input v-model="fill.startDate" type="date" class="mm-input" />
            <span>到</span>
            <input v-model="fill.endDate" type="date" class="mm-input" />
            <button type="button" class="mm-btn-primary" @click="fillRules">批量补配</button>
            <span class="mm-ok" v-if="fillMsg">{{ fillMsg }}</span>
          </div>
        </div>
        <span class="mm-ok" v-else>本月有消费的模型都已配置折扣。</span>
      </div>
    </div>

    <div class="mm-mask" v-if="showForm">
      <div class="mm-modal" role="dialog" aria-modal="true">
        <div class="mm-modal-head">
          <h3 v-if="isSub">{{ draft.id > 0 ? `编辑子规则 #${draft.id}` : '新建子规则' }}</h3>
          <h3 v-else>{{ draft.id > 0 ? `编辑规则 #${draft.id}` : '新增规则' }}</h3>
          <button type="button" class="mm-modal-close" @click="closeForm" aria-label="关闭">×</button>
        </div>
        <div class="mm-modal-body">
          <p v-if="isSub" style="font-size: 13px; margin: 10px 0 0">所属规则：<strong>{{ parentText }}</strong></p>
          <p v-else-if="draft.id > 0" style="font-size: 13px; margin: 10px 0 0">
            目标：<strong>{{ draft.scope === 'default' ? '客户默认折扣' : scopeLabel[draft.scope] + '「' + draft.target + '」' }}</strong>
          </p>
          <div class="mm-grid">
            <label v-if="!isSub && draft.id === 0">
              <span>范围</span>
              <select v-model="draft.scope" class="mm-select" @change="onScopeChange">
                <option v-for="sc in scopeChoices" :key="sc" :value="sc">{{ sc === 'model' ? '按模型' : sc === 'series' ? '按系列' : '客户默认折扣（兜底）' }}</option>
              </select>
            </label>
            <div v-if="multiTarget" style="grid-column: 1 / -1">
              <div class="mm-toolbar" style="margin-bottom: 4px">
                <span style="font-size: 13px; color: #444">
                  {{ draft.scope === 'model' ? '模型' : '系列' }}（可多选，已选 {{ draft.targets.length }}）<em class="mm-req">*</em>
                </span>
                <input v-model="targetFilter" type="text" class="mm-input" placeholder="关键字筛选" style="width: 160px" />
                <label style="flex-direction: row; align-items: center; gap: 4px; white-space: nowrap">
                  <input type="checkbox" :checked="allFilteredPicked" @change="toggleAllFiltered" />
                  全选当前列表（{{ filteredTargetChoices.length }}）
                </label>
              </div>
              <div class="mm-scroll" style="max-height: 180px; border: 1px solid #e2e2e2; border-radius: 4px; padding: 6px 10px">
                <label v-for="tc in filteredTargetChoices" :key="tc.value" style="flex-direction: row; align-items: center; gap: 6px">
                  <input v-model="draft.targets" type="checkbox" :value="tc.value" />
                  {{ tc.label }}
                </label>
                <span class="mm-hint" v-if="filteredTargetChoices.length === 0">没有符合条件的选项</span>
              </div>
              <span class="mm-hint">所选目标各建一条同折扣的长期规则；任何一个与已有规则冲突则整批不保存。</span>
            </div>
            <label>
              <span>折扣（0 ~ 1.00，0 = 免费，1.00 = 原价）<em class="mm-req">*</em></span>
              <input v-model="draft.discount" type="text" class="mm-input" placeholder="如 0.8" />
            </label>
            <label>
              <span>生效开始日期<em class="mm-req" v-if="isSub">*</em><span class="mm-hint" v-else>（留空 = 一直有效）</span></span>
              <input v-model="draft.startDate" type="date" class="mm-input" />
            </label>
            <label>
              <span>生效结束日期<em class="mm-req" v-if="isSub">*</em><span class="mm-hint" v-else>（留空 = 长期有效）</span></span>
              <input v-model="draft.endDate" type="date" class="mm-input" />
            </label>
          </div>
          <p class="mm-hint" v-if="isSub">
            子规则只在所填日期内（含首尾两天）替代长期折扣，到期自动恢复，长期折扣不用改；同一规则下的子规则日期不能重叠。
          </p>
          <p class="mm-hint" v-else>
            规则默认长期有效，日期一般不用填。某段时间有临时调整时，保存后在列表里点该规则的「+ 子规则」。
          </p>
          <label style="font-size: 13px; color: #444">
            备注
            <textarea v-model="draft.note" class="mm-textarea" rows="2"></textarea>
          </label>
          <p class="mm-hint" v-if="isCustomer">
            客户折扣的备注会显示在该客户账单明细的「折扣备注」列和账单说明里（如「官方免费体验」），是写给客户看的；
            不要写官方给我们的折扣、成本、代金券等内部信息，否则出账会被拦下。不需要给客户看就留空。
          </p>
          <p class="mm-error" v-if="formError">{{ formError }}</p>
        </div>
        <div class="mm-modal-foot">
          <button type="button" class="mm-btn" :disabled="saving" @click="closeForm">取消</button>
          <button type="button" class="mm-btn-primary" :disabled="saving" @click="saveRule">{{ saving ? '保存中…' : '保存' }}</button>
        </div>
      </div>
    </div>
    <div class="mm-mask" v-if="showCopy">
      <div class="mm-modal wide" role="dialog" aria-modal="true">
        <div class="mm-modal-head">
          <h3>{{ isCustomer ? '复制客户折扣说明' : '复制官方折扣说明' }}</h3>
          <button type="button" class="mm-modal-close" @click="showCopy = false" aria-label="关闭">×</button>
        </div>
        <div class="mm-modal-body">
          <p class="mm-hint">按当前折扣规则生成的说明文字，可以直接复制，也可以先在下面修改。</p>
          <div class="mm-toolbar" style="margin-bottom: 0">
            <label>
              <input v-model="copyIncludeExpired" type="checkbox" @change="rebuildCopyText" />
              同时列出已过期的规则
            </label>
            <label v-if="isCustomer">
              <input v-model="copyShowOfficial" type="checkbox" @change="rebuildCopyText" />
              显示官方折扣
            </label>
            <label v-if="isCustomer">
              <input v-model="copyShowSpread" type="checkbox" @change="rebuildCopyText" />
              显示折扣差（客户 − 官方）
            </label>
          </div>
          <p class="mm-hint" v-if="isCustomer">官方折扣和折扣差是内部口径，发给客户时请不要勾选。</p>
          <textarea ref="copyTextarea" v-model="copyBody" class="mm-textarea" rows="16" style="margin-top: 8px; line-height: 1.6"></textarea>
        </div>
        <div class="mm-modal-foot">
          <span class="mm-ok" v-if="copyFeedback" style="margin-right: auto">{{ copyFeedback }}</span>
          <button type="button" class="mm-btn" @click="showCopy = false">关闭</button>
          <button type="button" class="mm-btn-primary" @click="doCopy">复制</button>
        </div>
      </div>
    </div>

    <div class="mm-mask" v-if="showBatch">
      <div class="mm-modal" role="dialog" aria-modal="true">
        <div class="mm-modal-head">
          <h3>按系列批量设置</h3>
          <button type="button" class="mm-modal-close" @click="showBatch = false" aria-label="关闭">×</button>
        </div>
        <div class="mm-modal-body">
          <p class="mm-hint">为所选系列下的每个模型各建一条模型级规则；任何一个模型有日期冲突则整批不保存。</p>
          <div class="mm-grid">
            <label>
              <span>系列<em class="mm-req">*</em></span>
              <select v-model="batch.seriesCode" class="mm-select">
                <option value="">请选择…</option>
                <option v-for="s in seriesList" :key="s.code" :value="s.code">{{ s.name }}（{{ s.modelCount }} 个模型）</option>
              </select>
            </label>
            <label>
              <span>折扣（0 ~ 1.00）<em class="mm-req">*</em></span>
              <input v-model="batch.discount" type="text" class="mm-input" />
            </label>
            <label>
              <span>生效开始日期<span class="mm-hint">（留空 = 一直有效）</span></span>
              <input v-model="batch.startDate" type="date" class="mm-input" />
            </label>
            <label>
              <span>生效结束日期<span class="mm-hint">（留空 = 长期）</span></span>
              <input v-model="batch.endDate" type="date" class="mm-input" />
            </label>
          </div>
          <label style="font-size: 13px; color: #444">
            备注
            <input v-model="batch.note" type="text" class="mm-input" style="width: 100%" />
          </label>
          <p class="mm-error" v-if="batchError">{{ batchError }}</p>
        </div>
        <div class="mm-modal-foot">
          <button type="button" class="mm-btn" :disabled="saving" @click="showBatch = false">取消</button>
          <button type="button" class="mm-btn-primary" :disabled="saving" @click="saveBatch">{{ saving ? '保存中…' : '批量创建' }}</button>
        </div>
      </div>
    </div>

    <div class="mm-mask" v-if="showCopyOfficial">
      <div class="mm-modal" role="dialog" aria-modal="true">
        <div class="mm-modal-head">
          <h3>从官方折扣复制</h3>
          <button type="button" class="mm-modal-close" @click="showCopyOfficial = false" aria-label="关闭">×</button>
        </div>
        <div class="mm-modal-body">
          <p class="mm-hint">复制与所选月份有重叠的官方规则，生效区间原样保留（月中生效的不会丢）。复制后可逐条修改；与已有规则重叠的会跳过。</p>
          <div class="mm-grid">
            <label>
              <span>月份</span>
              <input v-model="copyOfficial.month" type="month" class="mm-input" />
            </label>
            <label>
              <span>折算比例（留空 = 直接同值）</span>
              <input v-model="copyOfficial.ratio" type="text" class="mm-input" placeholder="客户折扣 = 官方折扣 × 比例，如 1.0256" />
            </label>
          </div>
          <p class="mm-error" v-if="copyError">{{ copyError }}</p>
        </div>
        <div class="mm-modal-foot">
          <button type="button" class="mm-btn" @click="showCopyOfficial = false">取消</button>
          <button type="button" class="mm-btn-primary" @click="doCopyOfficial">复制</button>
        </div>
      </div>
    </div>

    <div class="mm-mask" v-if="showCopyCustomer">
      <div class="mm-modal" role="dialog" aria-modal="true">
        <div class="mm-modal-head">
          <h3>从其他客户复制折扣配置</h3>
          <button type="button" class="mm-modal-close" @click="showCopyCustomer = false" aria-label="关闭">×</button>
        </div>
        <div class="mm-modal-body">
          <div class="mm-grid">
            <label>
              <span>来源客户<em class="mm-req">*</em></span>
              <select v-model="copyCustomer.fromCustomerId" class="mm-select">
                <option :value="0">请选择…</option>
                <option v-for="oc in otherCustomers" :key="oc.id" :value="oc.id">{{ oc.name }}</option>
              </select>
            </label>
            <label>
              <span>仅复制某月（留空 = 全部历史规则）</span>
              <input v-model="copyCustomer.month" type="month" class="mm-input" />
            </label>
          </div>
          <p class="mm-error" v-if="copyError">{{ copyError }}</p>
        </div>
        <div class="mm-modal-foot">
          <button type="button" class="mm-btn" @click="showCopyCustomer = false">取消</button>
          <button type="button" class="mm-btn-primary" @click="doCopyCustomer">复制</button>
        </div>
      </div>
    </div>
  </div>
</template>
