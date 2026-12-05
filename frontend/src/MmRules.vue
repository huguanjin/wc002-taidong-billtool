<script setup>
import { computed, onMounted, ref, watch } from 'vue'
import './mm.css'
import { groupDigits, mmApi, mmPost, mmQuery, prevMonth } from './mmApi'

// 折扣维护。官方（达夫总）折扣与客户折扣共用这一个组件，靠 ownerType 区分：
//   official → 官方折扣：只能按模型 / 系列；
//   customer → 客户折扣：额外支持「客户默认折扣」，并展示与官方折扣的对比（倒挂预警）。
// 规则匹配优先级：模型级 > 系列级 > 默认；同一目标日期区间不允许重叠（保存即报错）。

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
const viewMode = ref('list')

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

// 时间轴：按目标分组，组内按生效日期排序，月中变更一目了然。
const timelineGroups = computed(() => {
  const map = new Map()
  for (const r of shownRules.value) {
    const key = r.scope + ':' + r.target
    if (!map.has(key)) map.set(key, { key, scope: r.scope, target: r.target || '（客户默认）', segs: [] })
    map.get(key).segs.push(r)
  }
  const out = [...map.values()]
  for (const g of out) g.segs.sort((a, b) => (a.startDate < b.startDate ? -1 : a.startDate > b.startDate ? 1 : 0))
  out.sort((a, b) => (a.scope + a.target < b.scope + b.target ? -1 : 1))
  return out
})

function rangeText(r) {
  return r.endDate ? `${r.startDate} ~ ${r.endDate}` : `${r.startDate} 起长期`
}

// ---------- 单条规则 ----------
const showForm = ref(false)
const formError = ref('')
const saving = ref(false)
const emptyDraft = () => ({ id: 0, scope: 'model', target: '', discount: '', startDate: '', endDate: '', note: '' })
const draft = ref(emptyDraft())

const scopeChoices = computed(() => (isCustomer.value ? ['model', 'series', 'default'] : ['model', 'series']))
const targetChoices = computed(() => {
  if (draft.value.scope === 'model') return models.value.map((m) => ({ value: m.modelName, label: `${m.modelName}（${m.classified ? m.seriesCode : '未分类'}）` }))
  if (draft.value.scope === 'series') return seriesList.value.map((s) => ({ value: s.code, label: s.name }))
  return []
})

function openCreate() {
  formError.value = ''
  message.value = ''
  draft.value = emptyDraft()
  showForm.value = true
}
function openEdit(r) {
  formError.value = ''
  message.value = ''
  draft.value = { id: r.id, scope: r.scope, target: r.target, discount: r.discount, startDate: r.startDate, endDate: r.endDate || '', note: r.note || '' }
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
  saving.value = true
  try {
    await mmPost('/api/mm/rules/save', { ...draft.value, ownerType: props.ownerType, customerId: isCustomer.value ? customerId.value : 0 }, unauth)
    message.value = draft.value.id > 0 ? '已更新规则' : '已新增规则'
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
  if (!window.confirm(`删除规则：${scopeLabel[r.scope]}「${name}」折扣 ${r.discount}（${rangeText(r)}）？\n已出账的账单快照不受影响。`)) return
  try {
    await mmPost('/api/mm/rules/delete', { id: r.id }, unauth)
    message.value = '已删除规则'
    await loadRules()
  } catch (err) {
    error.value = '删除失败：' + err.message
  }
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
    fill.value = { discount: '', startDate: data.coverage.periodStart, endDate: '' }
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
          <option value="model">按模型</option>
          <option value="series">按系列</option>
          <option value="default" v-if="isCustomer">默认</option>
        </select>
        <select v-model="stateFilter" class="mm-select">
          <option value="">全部状态</option>
          <option value="active">生效中</option>
          <option value="future">未生效</option>
          <option value="expired">已过期</option>
        </select>
        <input v-model="queryText" type="text" class="mm-input" placeholder="按目标关键字筛选" />
        <label><input v-model="viewMode" type="radio" value="list" /> 列表</label>
        <label><input v-model="viewMode" type="radio" value="timeline" /> 时间轴</label>
      </div>
      <p class="mm-hint">
        匹配优先级：模型级(30) &gt; 系列级(20) &gt; 默认(10)；同一目标的生效区间不能重叠，结束日期留空 = 长期有效（区间含首含尾）。折扣 1.00 = 原价。
      </p>
      <span class="mm-ok" v-if="message">{{ message }}</span>
      <p class="mm-error" v-if="error">{{ error }}</p>
      <div class="mm-hint" v-for="(note, ni) in copyNotes" :key="'cn' + ni">跳过：{{ note }}</div>
      <p class="mm-warn" v-if="isCustomer && invertedCount > 0">
        ⚠ 有 {{ invertedCount }} 条客户折扣的价格系数低于官方折扣（客户付的比官方成本还少，即倒挂），请核对。
      </p>

      <div class="mm-scroll" v-if="viewMode === 'list' && shownRules.length > 0">
        <table class="mm-table">
          <thead>
            <tr>
              <th>范围</th>
              <th>目标（模型 / 系列）</th>
              <th>所属系列</th>
              <th class="num">折扣</th>
              <th>生效区间</th>
              <th>状态</th>
              <th class="num">优先级</th>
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
            <tr v-for="r in shownRules" :key="r.id" :class="{ bad: r.inverted }">
              <td>{{ scopeLabel[r.scope] }}</td>
              <td>{{ r.target || '客户默认折扣' }}</td>
              <td>{{ r.seriesCode }}</td>
              <td class="num"><strong>{{ r.discount }}</strong></td>
              <td>{{ rangeText(r) }}</td>
              <td><span class="mm-badge" :class="r.state === 'active' ? 'ok' : ''">{{ stateLabel[r.state] }}</span></td>
              <td class="num">{{ r.priority }}</td>
              <td v-if="isCustomer" class="num">{{ r.officialDiscount || '—' }}<div class="mm-hint" v-if="r.officialNote">{{ r.officialNote }}</div></td>
              <td v-if="isCustomer" class="num">
                {{ r.spread || '—' }}
                <div class="mm-badge bad" v-if="r.inverted">倒挂（{{ r.invertedFrom }} 起）</div>
              </td>
              <td v-if="isCustomer" class="num">{{ r.custPer100 ? r.custPer100 + ' / ' + r.officialPer100 : '—' }}</td>
              <td>{{ r.updatedAt }}</td>
              <td>{{ r.updatedBy }}</td>
              <td>{{ r.note }}</td>
              <td class="ops">
                <button type="button" class="mm-link" @click="openEdit(r)">编辑</button>
                <button type="button" class="mm-link danger" @click="deleteRule(r)">删除</button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      <div class="mm-scroll" v-if="viewMode === 'timeline' && timelineGroups.length > 0">
        <table class="mm-table">
          <thead>
            <tr>
              <th>范围</th>
              <th>目标</th>
              <th>时间轴（按生效日期先后）</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="g in timelineGroups" :key="g.key">
              <td>{{ scopeLabel[g.scope] }}</td>
              <td>{{ g.target }}</td>
              <td>
                <div v-for="seg in g.segs" :key="seg.id">
                  <span class="mm-badge" :class="seg.state === 'active' ? 'ok' : ''">{{ stateLabel[seg.state] }}</span>
                  {{ rangeText(seg) }} → <strong>{{ seg.discount }}</strong>
                  <span class="mm-badge bad" v-if="seg.inverted">倒挂</span>
                  <span class="mm-hint" v-if="seg.note">　{{ seg.note }}</span>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <span class="mm-hint" v-if="shownRules.length === 0 && !loading">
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
          <h3>{{ draft.id > 0 ? `编辑规则 #${draft.id}` : '新增规则' }}</h3>
          <button type="button" class="mm-modal-close" @click="closeForm" aria-label="关闭">×</button>
        </div>
        <div class="mm-modal-body">
          <div class="mm-grid">
            <label>
              <span>范围</span>
              <select v-model="draft.scope" class="mm-select" @change="draft.target = ''">
                <option v-for="sc in scopeChoices" :key="sc" :value="sc">{{ sc === 'model' ? '按模型' : sc === 'series' ? '按系列' : '客户默认折扣（兜底）' }}</option>
              </select>
            </label>
            <label v-if="draft.scope !== 'default'">
              <span>{{ draft.scope === 'model' ? '模型' : '系列' }}<em class="mm-req">*</em></span>
              <select v-model="draft.target" class="mm-select">
                <option value="">请选择…</option>
                <option v-for="t in targetChoices" :key="t.value" :value="t.value">{{ t.label }}</option>
              </select>
            </label>
            <label>
              <span>折扣（0.01 ~ 1.00，1.00 = 原价）<em class="mm-req">*</em></span>
              <input v-model="draft.discount" type="text" class="mm-input" placeholder="如 0.8" />
            </label>
            <label>
              <span>生效开始日期<em class="mm-req">*</em></span>
              <input v-model="draft.startDate" type="date" class="mm-input" />
            </label>
            <label>
              <span>生效结束日期（留空 = 长期有效）</span>
              <input v-model="draft.endDate" type="date" class="mm-input" />
            </label>
          </div>
          <label style="font-size: 13px; color: #444">
            备注
            <textarea v-model="draft.note" class="mm-textarea" rows="2"></textarea>
          </label>
          <p class="mm-error" v-if="formError">{{ formError }}</p>
        </div>
        <div class="mm-modal-foot">
          <button type="button" class="mm-btn" :disabled="saving" @click="closeForm">取消</button>
          <button type="button" class="mm-btn-primary" :disabled="saving" @click="saveRule">{{ saving ? '保存中…' : '保存' }}</button>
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
              <span>折扣<em class="mm-req">*</em></span>
              <input v-model="batch.discount" type="text" class="mm-input" />
            </label>
            <label>
              <span>生效开始日期<em class="mm-req">*</em></span>
              <input v-model="batch.startDate" type="date" class="mm-input" />
            </label>
            <label>
              <span>生效结束日期（留空 = 长期）</span>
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
