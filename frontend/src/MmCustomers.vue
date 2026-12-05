<script setup>
import { computed, onMounted, ref } from 'vue'
import './mm.css'
import { accountLabel, groupDigits, mmApi, mmPost, mmQuery } from './mmApi'

// 客户管理：新增 / 编辑 / 停用客户，绑定 Key（一个 Key 只能归属一个客户），未绑定 Key 清单。

const emit = defineEmits(['unauthorized'])
const unauth = () => emit('unauthorized')

const customers = ref([])
const loading = ref(false)
const error = ref('')
const message = ref('')
const selectedId = ref(0)

async function loadCustomers() {
  error.value = ''
  loading.value = true
  try {
    const data = await mmApi('/api/mm/customers?withKeys=1', undefined, unauth)
    customers.value = data.customers || []
    if (selectedId.value && !customers.value.some((c) => c.id === selectedId.value)) selectedId.value = 0
  } catch (err) {
    error.value = '读取失败：' + err.message
  } finally {
    loading.value = false
  }
}

const selected = computed(() => customers.value.find((c) => c.id === selectedId.value) || null)
// 没绑定任何 Key 的客户，接口里 keys 可能缺失（空数组会被省略），必须兜底，否则整页渲染报错变空白。
const selectedKeys = computed(() => (selected.value && selected.value.keys) || [])
const activeCustomers = computed(() => customers.value.filter((c) => c.status === 'active'))

// ---------- 客户表单 ----------
const showForm = ref(false)
const formError = ref('')
const saving = ref(false)
const emptyDraft = () => ({ id: 0, name: '', currency: '', fxRate: '', status: 'active', note: '' })
const draft = ref(emptyDraft())

function openCreate() {
  formError.value = ''
  draft.value = emptyDraft()
  showForm.value = true
}
function openEdit(c) {
  formError.value = ''
  draft.value = { id: c.id, name: c.name, currency: c.currency, fxRate: c.fxRate || '', status: c.status, note: c.note || '' }
  showForm.value = true
}
function closeForm() {
  showForm.value = false
}

async function saveCustomer() {
  formError.value = ''
  if (!draft.value.name.trim()) {
    formError.value = '客户名称不能为空'
    return
  }
  saving.value = true
  try {
    const data = await mmPost('/api/mm/customers/save', draft.value, unauth)
    message.value = draft.value.id > 0 ? '已保存客户' : '已新增客户'
    selectedId.value = data.customer.id
    closeForm()
    await loadCustomers()
  } catch (err) {
    formError.value = '保存失败：' + err.message
  } finally {
    saving.value = false
  }
}

async function toggleStatus(c) {
  error.value = ''
  const next = c.status === 'active' ? 'disabled' : 'active'
  if (next === 'disabled' && !window.confirm(`停用客户「${c.name}」？停用后不能再绑定新的 Key，历史账单不受影响。`)) return
  try {
    await mmPost('/api/mm/customers/save', { id: c.id, name: c.name, currency: c.currency, fxRate: c.fxRate || '', status: next, note: c.note || '' }, unauth)
    message.value = next === 'active' ? '已启用' : '已停用'
    await loadCustomers()
  } catch (err) {
    error.value = '操作失败：' + err.message
  }
}

// ---------- Key 绑定 ----------
const bindError = ref('')
const bindMsg = ref('')
const searchQ = ref('')
const searchResult = ref([])
const searched = ref('') // 最近一次实际查询用的关键字，用来在无结果时给出明确提示
const pasteText = ref('')
let searchSeq = 0
let searchTimer = null

async function searchKeys() {
  bindError.value = ''
  const kw = searchQ.value.trim()
  const seq = ++searchSeq
  try {
    const data = await mmApi('/api/mm/keys' + mmQuery({ q: kw, limit: 50 }), undefined, unauth)
    if (seq !== searchSeq) return // 已有更新的查询，丢弃过期结果
    searchResult.value = data.keys || []
    searched.value = kw
  } catch (err) {
    bindError.value = '搜索失败：' + err.message
  }
}

// 边输入边搜（防抖），不用每次都点「搜索」。
function onSearchInput() {
  clearTimeout(searchTimer)
  searchTimer = setTimeout(searchKeys, 250)
}

function describeBind(result) {
  if (!result) return ''
  const parts = []
  if (result.bound && result.bound.length) parts.push(`已绑定 ${result.bound.length} 个`)
  if (result.already && result.already.length) parts.push(`${result.already.length} 个本来就在该客户名下`)
  return parts.join('，')
}

async function bind(keyIds, text) {
  bindError.value = ''
  bindMsg.value = ''
  if (!selected.value) {
    bindError.value = '请先在左侧选择客户'
    return
  }
  try {
    const data = await mmPost('/api/mm/customer-keys/bind', { customerId: selected.value.id, keys: keyIds || [], text: text || '' }, unauth)
    const extra = data.result && data.result.message ? '；' + data.result.message : ''
    bindMsg.value = describeBind(data.result) + extra
    pasteText.value = ''
    await Promise.all([loadCustomers(), searchKeys(), loadUnbound()])
  } catch (err) {
    // 冲突时后端会说明 Key 现在归属哪个客户。
    bindError.value = err.message
  }
}

async function unbind(k) {
  bindError.value = ''
  if (!selected.value) return
  if (!window.confirm(`解绑 Key「${k.displayName}」？该 Key 的历史账单与已出账单不受影响。`)) return
  try {
    await mmPost('/api/mm/customer-keys/unbind', { customerId: selected.value.id, keys: [k.keyId] }, unauth)
    bindMsg.value = '已解绑'
    await Promise.all([loadCustomers(), searchKeys(), loadUnbound()])
  } catch (err) {
    bindError.value = '解绑失败：' + err.message
  }
}

// ---------- 未绑定客户的 Key ----------
const unbound = ref([])
const assignTo = ref({})

async function loadUnbound() {
  try {
    const data = await mmApi('/api/mm/keys?unbound=1&limit=500', undefined, unauth)
    unbound.value = data.keys || []
  } catch (err) {
    error.value = '读取未绑定 Key 失败：' + err.message
  }
}

async function assignKey(k) {
  bindError.value = ''
  bindMsg.value = ''
  const cid = assignTo.value[k.keyId]
  if (!cid) {
    bindError.value = '请先为该 Key 选择客户'
    return
  }
  try {
    await mmPost('/api/mm/customer-keys/bind', { customerId: Number(cid), keys: [k.keyId] }, unauth)
    bindMsg.value = `已把 ${k.displayName} 分配给客户`
    await Promise.all([loadCustomers(), loadUnbound(), searchKeys()])
  } catch (err) {
    bindError.value = err.message
  }
}

onMounted(() => {
  loadCustomers()
  loadUnbound()
  searchKeys()
})
defineExpose({ loadCustomers })
</script>

<template>
  <div>
    <div class="mm-card">
      <div class="mm-toolbar">
        <button type="button" class="mm-btn-primary" @click="openCreate">+ 新增客户</button>
        <button type="button" class="mm-btn" :disabled="loading" @click="loadCustomers">{{ loading ? '读取中…' : '刷新' }}</button>
        <span class="mm-ok" v-if="message">{{ message }}</span>
      </div>
      <p class="mm-error" v-if="error">{{ error }}</p>
      <table class="mm-table" v-if="customers.length > 0">
        <thead>
          <tr>
            <th>客户</th>
            <th>结算币种</th>
            <th>汇率</th>
            <th class="num">绑定 Key 数</th>
            <th>状态</th>
            <th>备注</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="c in customers" :key="c.id" :class="{ warn: c.id === selectedId }">
            <td><strong>{{ c.name }}</strong></td>
            <td>{{ c.currency ? '统一折算为 ' + c.currency : '按原币种（国内 CNY / 海外 USD）' }}</td>
            <td>{{ c.fxRate || '—' }}</td>
            <td class="num">{{ c.keyCount }}</td>
            <td><span class="mm-badge" :class="c.status === 'active' ? 'ok' : ''">{{ c.status === 'active' ? '启用' : '已停用' }}</span></td>
            <td>{{ c.note }}</td>
            <td>
              <button type="button" class="mm-link" @click="selectedId = c.id">管理 Key</button>
              <button type="button" class="mm-link" @click="openEdit(c)">编辑</button>
              <button type="button" class="mm-link danger" @click="toggleStatus(c)">{{ c.status === 'active' ? '停用' : '启用' }}</button>
            </td>
          </tr>
        </tbody>
      </table>
      <span class="mm-hint" v-else-if="!loading">还没有客户，点击「新增客户」。</span>
    </div>

    <div class="mm-card" v-if="selected">
      <h3>「{{ selected.name }}」的 Key（{{ selectedKeys.length }}）</h3>
      <p class="mm-error" v-if="bindError">{{ bindError }}</p>
      <span class="mm-ok" v-if="bindMsg">{{ bindMsg }}</span>
      <table class="mm-table" v-if="selectedKeys.length > 0">
        <thead>
          <tr>
            <th>Key ID</th>
            <th>名称</th>
            <th>最近消费</th>
            <th>消费汇总</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="bk in selectedKeys" :key="bk.keyId">
            <td class="mono">{{ bk.keyId }}</td>
            <td>{{ bk.displayName }}</td>
            <td>{{ bk.lastPeriod }}</td>
            <td>
              <div v-for="u in bk.usage" :key="u.account">{{ accountLabel(u.account) }} {{ u.rows }} 行 / {{ groupDigits(u.listTotal) }} {{ u.currency }}</div>
            </td>
            <td><button type="button" class="mm-link danger" @click="unbind(bk)">解绑</button></td>
          </tr>
        </tbody>
      </table>

      <h3 style="margin-top: 16px">绑定 Key</h3>
      <div class="mm-toolbar">
        <input v-model="searchQ" type="text" class="mm-input" placeholder="搜索 Key ID / 名称（空格分隔多个关键字）" style="width: 280px" @input="onSearchInput" @keyup.enter="searchKeys" />
        <button type="button" class="mm-btn" @click="searchKeys">搜索</button>
      </div>
      <span class="mm-hint" v-if="searchResult.length === 0">
        {{ searched ? `没有找到包含「${searched}」的 Key（需要是名称或 Key ID 中连续出现的字符，如 Dataeyes 搜 data 可以，搜 date 不行）` : '还没有 Key 主数据，请先导入官方账单。' }}
      </span>
      <div class="mm-scroll" v-if="searchResult.length > 0">
        <table class="mm-table">
          <thead>
            <tr>
              <th>Key ID</th>
              <th>名称</th>
              <th>当前归属</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="sk in searchResult" :key="sk.keyId">
              <td class="mono">{{ sk.keyId }}</td>
              <td>{{ sk.displayName }}</td>
              <td>
                <span v-if="sk.customerName">{{ sk.customerName }}</span>
                <span class="mm-badge warn" v-else>未绑定</span>
              </td>
              <td>
                <button type="button" class="mm-link" :disabled="sk.customerId === selected.id" @click="bind([sk.keyId], '')">
                  {{ sk.customerId === selected.id ? '已绑定' : sk.customerName ? '尝试绑定（将被拒绝）' : '绑定' }}
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <div style="margin-top: 10px">
        <textarea v-model="pasteText" class="mm-textarea" rows="3" placeholder="批量绑定：粘贴 Key ID 列表（换行、逗号或空格分隔，可带 ID: 前缀）"></textarea>
        <div class="mm-toolbar" style="margin-top: 6px">
          <button type="button" class="mm-btn-primary" @click="bind([], pasteText)">批量绑定</button>
          <span class="mm-hint">已被其他客户绑定的 Key 会被拒绝并提示现有归属；其余照常绑定。</span>
        </div>
      </div>
    </div>

    <div class="mm-card">
      <h3>未绑定客户的 Key（有消费但未归属，{{ unbound.length }}）</h3>
      <div class="mm-scroll" v-if="unbound.length > 0">
        <table class="mm-table">
          <thead>
            <tr>
              <th>Key ID</th>
              <th>名称</th>
              <th>最近消费</th>
              <th>消费汇总</th>
              <th>分配给客户</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="uk in unbound" :key="uk.keyId">
              <td class="mono">{{ uk.keyId }}</td>
              <td>{{ uk.displayName }}</td>
              <td>{{ uk.lastPeriod }}</td>
              <td>
                <div v-for="u in uk.usage" :key="u.account">{{ accountLabel(u.account) }} {{ u.rows }} 行 / {{ groupDigits(u.listTotal) }} {{ u.currency }}</div>
              </td>
              <td>
                <select v-model="assignTo[uk.keyId]" class="mm-select">
                  <option value="">选择客户…</option>
                  <option v-for="ac in activeCustomers" :key="ac.id" :value="ac.id">{{ ac.name }}</option>
                </select>
                <button type="button" class="mm-link" @click="assignKey(uk)">分配</button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <span class="mm-hint" v-else>所有有消费的 Key 都已归属客户。</span>
    </div>

    <div class="mm-mask" v-if="showForm">
      <div class="mm-modal" role="dialog" aria-modal="true">
        <div class="mm-modal-head">
          <h3>{{ draft.id > 0 ? `编辑客户 #${draft.id}` : '新增客户' }}</h3>
          <button type="button" class="mm-modal-close" @click="closeForm" aria-label="关闭">×</button>
        </div>
        <div class="mm-modal-body">
          <div class="mm-grid">
            <label>
              <span>客户名称<em class="mm-req">*</em></span>
              <input v-model="draft.name" type="text" class="mm-input" />
            </label>
            <label>
              <span>结算币种</span>
              <select v-model="draft.currency" class="mm-select">
                <option value="">不指定（国内 CNY、海外 USD 各按原币种）</option>
                <option value="CNY">统一折算为 CNY（人民币）</option>
                <option value="USD">统一折算为 USD（美元）</option>
              </select>
            </label>
            <label v-if="draft.currency">
              <span>汇率（1 单位外币 = ? {{ draft.currency }}）</span>
              <input v-model="draft.fxRate" type="text" class="mm-input" placeholder="另一币种的消费折算用，如 7.2" />
            </label>
            <label>
              <span>状态</span>
              <select v-model="draft.status" class="mm-select">
                <option value="active">启用</option>
                <option value="disabled">停用</option>
              </select>
            </label>
          </div>
          <label style="font-size: 13px; color: #444">
            备注
            <textarea v-model="draft.note" class="mm-textarea" rows="2"></textarea>
          </label>
          <p class="mm-hint">
            默认不指定结算币种：客户同时有国内公户和海外公户，账单里国内（CNY）、海外（USD）分 sheet 各按原币种结算，永不合并。
            只有国内或只有海外公户、想统一按一种币种结算的客户，才选择结算币种并填写汇率，账单里会单列「汇率」和折算后金额。
          </p>
          <p class="mm-error" v-if="formError">{{ formError }}</p>
        </div>
        <div class="mm-modal-foot">
          <button type="button" class="mm-btn" :disabled="saving" @click="closeForm">取消</button>
          <button type="button" class="mm-btn-primary" :disabled="saving" @click="saveCustomer">{{ saving ? '保存中…' : '保存' }}</button>
        </div>
      </div>
    </div>
  </div>
</template>
