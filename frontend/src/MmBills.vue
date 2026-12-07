<script setup>
import { computed, onMounted, ref } from 'vue'
import './mm.css'
import { copyText, selectElementText } from './clipboard'
import { accountLabel, groupDigits, mmApi, mmPost, mmQuery, prevMonth } from './mmApi'

// 客户账单出具：选客户 → 选账期（单月 / 区间累计）→ 预览 → 出账。
// 出账前校验：阻断项必须修复，需确认项勾选「已确认」后才放行；毛利等内部预警只在这个页面可见，不进客户账单。

const emit = defineEmits(['unauthorized'])
const unauth = () => emit('unauthorized')

const tab = ref('issue')
const customers = ref([])
const customerId = ref(0)
const periodMode = ref('month')
const month = ref(prevMonth())
const periodStart = ref('')
const periodEnd = ref('')
const includeZero = ref(false)

const loading = ref(false)
const error = ref('')
const data = ref(null)
const confirmed = ref({})
const issuing = ref(false)
const issued = ref(null)

const exportMsg = ref('')
const summaryText = ref('')
const summaryEl = ref(null)
const copyMsg = ref('')

async function loadCustomers() {
  try {
    const res = await mmApi('/api/mm/customers', undefined, unauth)
    customers.value = (res.customers || []).filter((c) => c.status === 'active')
    if (!customerId.value && customers.value.length > 0) customerId.value = customers.value[0].id
  } catch (err) {
    error.value = '读取客户失败：' + err.message
  }
}

function reqBody() {
  return {
    customerId: customerId.value,
    month: periodMode.value === 'month' ? month.value : '',
    periodStart: periodMode.value === 'range' ? periodStart.value : '',
    periodEnd: periodMode.value === 'range' ? periodEnd.value : '',
    includeZero: includeZero.value,
  }
}

async function runPreview() {
  error.value = ''
  issued.value = null
  exportMsg.value = ''
  summaryText.value = ''
  if (!customerId.value) {
    error.value = '请先选择客户'
    return
  }
  loading.value = true
  try {
    data.value = await mmPost('/api/mm/bills/preview', reqBody(), unauth)
    confirmed.value = {}
  } catch (err) {
    data.value = null
    error.value = err.message
  } finally {
    loading.value = false
  }
}

const preview = computed(() => (data.value ? data.value.preview : null))
const failedChecks = computed(() => (preview.value ? preview.value.checks.filter((c) => !c.passed) : []))
const confirmChecks = computed(() => (preview.value ? preview.value.checks.filter((c) => !c.passed && c.level === 'confirm') : []))
const allConfirmed = computed(() => confirmChecks.value.every((c) => confirmed.value[c.code]))
const canIssue = computed(() => !!preview.value && preview.value.canIssue && allConfirmed.value && !issuing.value)

function checkClass(c) {
  if (c.passed) return ''
  return 'fail-' + c.level
}
function checkMark(c) {
  if (c.passed) return '✓'
  return c.level === 'block' ? '✗' : c.level === 'confirm' ? '!' : 'i'
}
function levelText(c) {
  if (c.passed) return ''
  return c.level === 'block' ? '必须修复' : c.level === 'confirm' ? '需确认' : '内部提示'
}

async function issue() {
  error.value = ''
  if (!canIssue.value) return
  const ver = preview.value.nextVersion
  const tip =
    ver > 1
      ? `该客户该账期已有账单，将生成 v${ver}，旧版本作废（快照保留，可做差异对比）。确定出账？`
      : '确定出账？出账后会冻结快照，之后修改折扣不影响本账单。'
  if (!window.confirm(tip)) return
  issuing.value = true
  try {
    const res = await mmPost('/api/mm/bills/issue', { ...reqBody(), confirm: confirmChecks.value.filter((c) => confirmed.value[c.code]).map((c) => c.code) }, unauth)
    issued.value = res
    await loadBatches()
    await runPreviewKeepIssued(res)
  } catch (err) {
    error.value = err.message
    if (err.data && err.data.preview) data.value = { ...(data.value || {}), preview: err.data.preview }
  } finally {
    issuing.value = false
  }
}

async function runPreviewKeepIssued(res) {
  try {
    data.value = await mmPost('/api/mm/bills/preview', reqBody(), unauth)
  } catch (err) {
    error.value = err.message
  }
  issued.value = res
}

async function exportBatch(batchId) {
  error.value = ''
  exportMsg.value = ''
  copyMsg.value = ''
  try {
    const res = await mmPost('/api/mm/bills/export', { batchId }, unauth)
    summaryText.value = res.summaryText
    exportMsg.value = `已生成「${res.fileName}」`
    window.location.href = res.downloadUrl
  } catch (err) {
    error.value = '导出失败：' + err.message
  }
}

async function copySummary() {
  copyMsg.value = ''
  const r = await copyText(summaryText.value)
  if (r === 'ok') copyMsg.value = '已复制'
  else {
    selectElementText(summaryEl.value)
    copyMsg.value = '复制失败，文本已选中，请按 Ctrl+C'
  }
}

// ---------- 历史账单 ----------
const batches = ref([])
const batchFilter = ref(0)
const batchError = ref('')
const detail = ref(null)
const detailLoading = ref(false)

async function loadBatches() {
  batchError.value = ''
  try {
    const res = await mmApi('/api/mm/bills' + mmQuery({ customerId: batchFilter.value }), undefined, unauth)
    batches.value = res.batches || []
  } catch (err) {
    batchError.value = '读取失败：' + err.message
  }
}

async function openDetail(b) {
  batchError.value = ''
  exportMsg.value = ''
  summaryText.value = ''
  detailLoading.value = true
  try {
    detail.value = await mmApi('/api/mm/bills/detail' + mmQuery({ batchId: b.batchId }), undefined, unauth)
    summaryText.value = detail.value.summaryText
  } catch (err) {
    batchError.value = '读取账单失败：' + err.message
  } finally {
    detailLoading.value = false
  }
}

async function voidBatch(b) {
  batchError.value = ''
  const reason = window.prompt(`作废「${b.customerName} ${b.periodLabel} v${b.version}」？请输入作废原因：`, '')
  if (reason === null) return
  try {
    await mmPost('/api/mm/bills/void', { batchId: b.batchId, reason }, unauth)
    await loadBatches()
  } catch (err) {
    batchError.value = '作废失败：' + err.message
  }
}

function statusText(s) {
  return s === 'issued' ? '有效' : s === 'void' ? '已作废' : s === 'draft' ? '草稿' : s
}

// ---------- 差异对比 ----------
const diffA = ref(0)
const diffB = ref(0)
const diff = ref(null)
const diffError = ref('')

async function runDiff() {
  diffError.value = ''
  diff.value = null
  if (!diffA.value || !diffB.value || diffA.value === diffB.value) {
    diffError.value = '请选择两个不同的版本'
    return
  }
  try {
    const res = await mmApi('/api/mm/bills/diff' + mmQuery({ a: diffA.value, b: diffB.value }), undefined, unauth)
    diff.value = res.diff
  } catch (err) {
    diffError.value = '对比失败：' + err.message
  }
}

const batchChoices = computed(() => batches.value.map((b) => ({ id: b.batchId, label: `${b.customerName} ${b.periodLabel} v${b.version}（${statusText(b.status)}）` })))

function kindText(k) {
  return k === 'added' ? '新增' : k === 'removed' ? '删除' : '变更'
}

// ---------- 审计 ----------
const audit = ref([])
const auditAction = ref('')
const auditTarget = ref('')
const auditError = ref('')

async function loadAudit() {
  auditError.value = ''
  try {
    const res = await mmApi('/api/mm/audit' + mmQuery({ action: auditAction.value.trim(), target: auditTarget.value.trim(), limit: 200 }), undefined, unauth)
    audit.value = res.entries || []
  } catch (err) {
    auditError.value = '读取失败：' + err.message
  }
}

function openTab(name) {
  tab.value = name
  if (name === 'history') loadBatches()
  if (name === 'audit') loadAudit()
}

onMounted(async () => {
  await loadCustomers()
  loadBatches()
})
defineExpose({ loadBatches })
</script>

<template>
  <div>
    <div class="mm-tabs">
      <button type="button" class="mm-tab" :class="{ active: tab === 'issue' }" @click="openTab('issue')">出账</button>
      <button type="button" class="mm-tab" :class="{ active: tab === 'history' }" @click="openTab('history')">已出账单 / 版本对比</button>
      <button type="button" class="mm-tab" :class="{ active: tab === 'audit' }" @click="openTab('audit')">审计日志</button>
    </div>

    <!-- 出账 -->
    <div v-show="tab === 'issue'">
      <div class="mm-card">
        <div class="mm-toolbar">
          <label>
            客户
            <select v-model="customerId" class="mm-select">
              <option :value="0">选择客户…</option>
              <option v-for="c in customers" :key="c.id" :value="c.id">{{ c.name }}{{ c.currency ? '（折算 ' + c.currency + '）' : '' }}</option>
            </select>
          </label>
          <label><input v-model="periodMode" type="radio" value="month" /> 单月</label>
          <label><input v-model="periodMode" type="radio" value="range" /> 区间累计</label>
          <input v-if="periodMode === 'month'" v-model="month" type="month" class="mm-input" />
          <span v-if="periodMode === 'range'">
            <input v-model="periodStart" type="date" class="mm-input" /> ~ <input v-model="periodEnd" type="date" class="mm-input" />
          </span>
          <label><input v-model="includeZero" type="checkbox" /> 零金额行也列入账单</label>
          <button type="button" class="mm-btn-primary" :disabled="loading" @click="runPreview">{{ loading ? '计算中…' : '预览' }}</button>
        </div>
        <span class="mm-hint">
          客户结算 = 结算原价 × 客户折扣（绝不拿折后金额再乘折扣）。国内 CNY、海外 USD 分别汇总，不合并。
        </span>
        <p class="mm-error" v-if="error">{{ error }}</p>
      </div>

      <div v-if="preview">
        <div class="mm-card" v-for="acc in preview.accounts" :key="acc.account">
          <h3>{{ acc.accountLabel }}账户（{{ acc.currency }}）</h3>
          <div class="mm-stats">
            <div class="mm-stat"><div class="k">参与行数</div><div class="v">{{ acc.rows }}</div></div>
            <div class="mm-stat"><div class="k">结算原价合计</div><div class="v">{{ groupDigits(acc.listTotal) }}</div></div>
            <div class="mm-stat"><div class="k">客户结算合计</div><div class="v">{{ groupDigits(acc.settleTotal) }}</div></div>
            <div class="mm-stat"><div class="k">综合折扣</div><div class="v">{{ acc.discRate }}</div></div>
            <div class="mm-stat"><div class="k">优惠金额</div><div class="v">{{ groupDigits(acc.saved) }}</div></div>
            <div class="mm-stat" v-if="acc.fxRate">
              <div class="k">按汇率 {{ acc.fxRate }} 折算 {{ acc.settleCurrency }}</div>
              <div class="v">{{ groupDigits(acc.converted) }}</div>
            </div>
            <div class="mm-stat" v-if="acc.adjustRows > 0">
              <div class="k">调账 / 退款（{{ acc.adjustRows }} 行，不进合计）</div>
              <div class="v">{{ groupDigits(acc.adjustSettle) }}</div>
            </div>
            <div class="mm-stat" v-if="acc.zeroExcluded > 0">
              <div class="k">零金额排除行数</div>
              <div class="v">{{ acc.zeroExcluded }}</div>
            </div>
          </div>
          <p class="mm-warn" v-if="acc.negMargin">⚠ 内部预警：该账户毛利为负（{{ groupDigits(acc.margin) }} {{ acc.currency }}），仅内部可见。</p>

          <h3>按 Key 汇总</h3>
          <table class="mm-table">
            <thead>
              <tr>
                <th>Key ID</th>
                <th>名称</th>
                <th class="num">行数</th>
                <th class="num">结算原价</th>
                <th class="num">客户结算</th>
                <th class="num">综合折扣</th>
                <th class="num">内部：成本</th>
                <th class="num">内部：毛利</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="k in acc.byKey" :key="k.keyId" :class="{ bad: k.negMargin }">
                <td class="mono">{{ k.keyId }}</td>
                <td>{{ k.keyName }}</td>
                <td class="num">{{ k.rows }}</td>
                <td class="num">{{ groupDigits(k.list) }}</td>
                <td class="num">{{ groupDigits(k.settle) }}</td>
                <td class="num">{{ k.discRate }}</td>
                <td class="num">{{ groupDigits(k.cost) }}</td>
                <td class="num">{{ groupDigits(k.margin) }}</td>
              </tr>
            </tbody>
          </table>

          <h3 style="margin-top: 14px">按模型汇总（折扣明细）</h3>
          <div class="mm-scroll">
            <table class="mm-table">
              <thead>
                <tr>
                  <th>模型</th>
                  <th>系列</th>
                  <th class="num">行数</th>
                  <th class="num">结算原价</th>
                  <th class="num">客户结算</th>
                  <th class="num">综合折扣</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="m in acc.byModel" :key="m.model">
                  <td>{{ m.model }}</td>
                  <td>{{ m.series }}</td>
                  <td class="num">{{ m.rows }}</td>
                  <td class="num">{{ groupDigits(m.list) }}</td>
                  <td class="num">{{ groupDigits(m.settle) }}</td>
                  <td class="num">{{ m.discRate }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <div class="mm-card">
          <h3>出账前校验</h3>
          <div class="mm-stats">
            <div class="mm-stat"><div class="k">导入行数</div><div class="v">{{ preview.counts.imported }}</div></div>
            <div class="mm-stat"><div class="k">出账行数</div><div class="v">{{ preview.counts.billed }}</div></div>
            <div class="mm-stat"><div class="k">零金额排除</div><div class="v">{{ preview.counts.zeroExcluded }}</div></div>
            <div class="mm-stat"><div class="k">未绑定客户</div><div class="v">{{ preview.counts.unassigned }}</div></div>
            <div class="mm-stat"><div class="k">其他客户</div><div class="v">{{ preview.counts.otherCust }}</div></div>
            <div class="mm-stat" v-if="preview.counts.acctAdjust > 0">
              <div class="k">账户级调账</div>
              <div class="v">{{ preview.counts.acctAdjust }}</div>
            </div>
          </div>
          <ul class="mm-check-list">
            <li v-for="ck in preview.checks" :key="ck.code" :class="checkClass(ck)">
              <div>
                <strong>{{ checkMark(ck) }} {{ ck.title }}</strong>
                <span class="mm-badge" :class="ck.level === 'block' ? 'bad' : 'warn'" v-if="!ck.passed" style="margin-left: 8px">{{ levelText(ck) }}</span>
              </div>
              <div>{{ ck.message }}</div>
              <ul class="items" v-if="ck.items.length > 0">
                <li v-for="(it, ii) in ck.items" :key="ii" style="border: none; padding: 0; margin: 0">{{ it }}</li>
              </ul>
              <label v-if="!ck.passed && ck.level === 'confirm'" style="margin-top: 6px; display: block">
                <input v-model="confirmed[ck.code]" type="checkbox" /> 我已知晓并确认放行
              </label>
            </li>
          </ul>

          <div v-if="data.manualCompare && data.manualCompare.compared > 0">
            <h3>与人工维护版比对</h3>
            <p :class="data.manualCompare.diffs === 0 ? 'mm-ok' : 'mm-warn'">
              共比对 {{ data.manualCompare.compared }} 行，客户结算金额差异 {{ data.manualCompare.diffs }} 行。
            </p>
            <div class="mm-scroll" v-if="data.manualCompare.items.length > 0">
              <table class="mm-table">
                <thead>
                  <tr>
                    <th>日期</th>
                    <th>Key</th>
                    <th>模型</th>
                    <th class="num">结算原价</th>
                    <th class="num">引擎折扣</th>
                    <th class="num">人工折扣</th>
                    <th class="num">引擎结算</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="dl in data.manualCompare.items" :key="dl.lineNo" class="warn">
                    <td>{{ dl.bizDate }}</td>
                    <td class="mono">{{ dl.keyId }}</td>
                    <td>{{ dl.model }}</td>
                    <td class="num">{{ dl.list }}</td>
                    <td class="num">{{ dl.q }}</td>
                    <td class="num">{{ dl.manualCust }}</td>
                    <td class="num">{{ dl.r }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>

          <div class="mm-toolbar" style="margin-top: 12px">
            <button type="button" class="mm-btn-primary" :disabled="!canIssue" @click="issue">
              {{ issuing ? '出账中…' : preview.nextVersion > 1 ? `重出 v${preview.nextVersion}` : '出账 v1' }}
            </button>
            <span class="mm-error" v-if="!preview.canIssue">存在「必须修复」的校验项，无法出账。</span>
            <span class="mm-warn" v-else-if="!allConfirmed">请先勾选需确认项。</span>
          </div>
          <div v-if="issued" style="margin-top: 8px">
            <p class="mm-ok">
              已出账：{{ preview.customerName }} {{ issued.periodLabel }} v{{ issued.version }}（批次 #{{ issued.batchId }}），快照已冻结。
            </p>
            <div class="mm-toolbar">
              <button type="button" class="mm-btn-primary" @click="exportBatch(issued.batchId)">导出客户版 xlsx</button>
              <span class="mm-ok" v-if="exportMsg">{{ exportMsg }}</span>
            </div>
          </div>
        </div>

        <div class="mm-card">
          <h3>明细预览（前 {{ data.lines.length }} / 共 {{ data.linesTotal }} 行）</h3>
          <div class="mm-scroll">
            <table class="mm-table">
              <thead>
                <tr>
                  <th>日期</th>
                  <th>Key</th>
                  <th>账户</th>
                  <th>接口</th>
                  <th>模型</th>
                  <th class="num">总用量</th>
                  <th class="num">结算原价</th>
                  <th class="num">客户折扣</th>
                  <th class="num">客户结算</th>
                  <th>折扣备注</th>
                  <th>标记</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="ln in data.lines" :key="ln.lineNo" :class="{ bad: ln.custUnmatched, warn: ln.flag === 'adjust' }">
                  <td>{{ ln.bizDate }}</td>
                  <td>{{ ln.keyName }}</td>
                  <td>{{ accountLabel(ln.account) }}</td>
                  <td>{{ ln.method }}</td>
                  <td>{{ ln.model }}</td>
                  <td class="num">{{ ln.totalQty }}</td>
                  <td class="num">{{ ln.list }}</td>
                  <td class="num">{{ ln.q }}</td>
                  <td class="num">{{ ln.r }}</td>
                  <td>{{ ln.custNote }}</td>
                  <td>
                    <span class="mm-badge bad" v-if="ln.custUnmatched">未配置</span>
                    <span class="mm-badge warn" v-if="ln.flag === 'adjust'">调账</span>
                    <span class="mm-badge" v-if="ln.flag === 'zero'">零金额</span>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>

      <div class="mm-card" v-if="summaryText">
        <h3>账单说明文本</h3>
        <div ref="summaryEl" class="mm-pre">{{ summaryText }}</div>
        <div class="mm-toolbar" style="margin-top: 8px">
          <button type="button" class="mm-btn" @click="copySummary">复制说明文本</button>
          <span class="mm-ok" v-if="copyMsg">{{ copyMsg }}</span>
        </div>
      </div>
    </div>

    <!-- 历史 -->
    <div v-show="tab === 'history'">
      <div class="mm-card">
        <div class="mm-toolbar">
          <label>
            客户
            <select v-model="batchFilter" class="mm-select" @change="loadBatches">
              <option :value="0">全部</option>
              <option v-for="fc in customers" :key="fc.id" :value="fc.id">{{ fc.name }}</option>
            </select>
          </label>
          <button type="button" class="mm-btn" @click="loadBatches">刷新</button>
        </div>
        <p class="mm-error" v-if="batchError">{{ batchError }}</p>
        <table class="mm-table" v-if="batches.length > 0">
          <thead>
            <tr>
              <th>批次</th>
              <th>客户</th>
              <th>账期</th>
              <th>版本</th>
              <th>状态</th>
              <th>各账户（结算原价 / 客户结算）</th>
              <th>出账时间</th>
              <th>操作人</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="b in batches" :key="b.batchId" :class="{ warn: b.status === 'void' }">
              <td>#{{ b.batchId }}</td>
              <td>{{ b.customerName }}</td>
              <td>{{ b.periodLabel }}</td>
              <td>v{{ b.version }}</td>
              <td><span class="mm-badge" :class="b.status === 'issued' ? 'ok' : ''">{{ statusText(b.status) }}</span></td>
              <td>
                <div v-for="bl in b.bills" :key="bl.billId">
                  {{ bl.accountLabel }} {{ groupDigits(bl.totalList) }} / {{ groupDigits(bl.totalSettle) }} {{ bl.currency }}
                </div>
              </td>
              <td>{{ b.issuedAt }}</td>
              <td>{{ b.createdBy }}</td>
              <td class="ops">
                <button type="button" class="mm-link" @click="openDetail(b)">查看</button>
                <button type="button" class="mm-link" v-if="b.status === 'issued'" @click="exportBatch(b.batchId)">导出</button>
                <button type="button" class="mm-link danger" v-if="b.status === 'issued'" @click="voidBatch(b)">作废</button>
              </td>
            </tr>
          </tbody>
        </table>
        <span class="mm-hint" v-else>还没有已出账单。</span>
        <span class="mm-ok" v-if="exportMsg">{{ exportMsg }}</span>
      </div>

      <div class="mm-card" v-if="detail">
        <h3>
          {{ detail.info.customerName }} {{ detail.info.periodLabel }} v{{ detail.info.version }}
          <span class="mm-badge" :class="detail.info.status === 'issued' ? 'ok' : ''">{{ statusText(detail.info.status) }}</span>
        </h3>
        <div class="mm-stats" v-for="da in detail.accounts" :key="da.account">
          <div class="mm-stat"><div class="k">{{ da.accountLabel }}（{{ da.currency }}）结算原价</div><div class="v">{{ groupDigits(da.listTotal) }}</div></div>
          <div class="mm-stat"><div class="k">客户结算</div><div class="v">{{ groupDigits(da.settleTotal) }}</div></div>
          <div class="mm-stat"><div class="k">综合折扣</div><div class="v">{{ da.discRate }}</div></div>
          <div class="mm-stat"><div class="k">行数</div><div class="v">{{ da.rows }}</div></div>
        </div>
        <div class="mm-scroll">
          <table class="mm-table">
            <thead>
              <tr>
                <th>日期</th>
                <th>Key</th>
                <th>账户</th>
                <th>模型</th>
                <th class="num">结算原价</th>
                <th class="num">客户折扣</th>
                <th class="num">客户结算</th>
                <th>折扣备注</th>
                <th>标记</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="dn in detail.lines" :key="dn.lineNo" :class="{ bad: dn.custUnmatched }">
                <td>{{ dn.bizDate }}</td>
                <td>{{ dn.keyName }}</td>
                <td>{{ accountLabel(dn.account) }}</td>
                <td>{{ dn.model }}</td>
                <td class="num">{{ dn.list }}</td>
                <td class="num">{{ dn.q }}</td>
                <td class="num">{{ dn.r }}</td>
                <td>{{ dn.custNote }}</td>
                <td>
                  <span class="mm-badge bad" v-if="dn.custUnmatched">未配置</span>
                  <span class="mm-badge warn" v-if="dn.flag === 'adjust'">调账</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <span class="mm-hint">仅显示前 {{ detail.lines.length }} / 共 {{ detail.linesTotal }} 行；完整明细请导出 xlsx。</span>
      </div>

      <div class="mm-card">
        <h3>版本差异对比（行级）</h3>
        <div class="mm-toolbar">
          <select v-model="diffA" class="mm-select">
            <option :value="0">版本 A（旧）…</option>
            <option v-for="ca in batchChoices" :key="ca.id" :value="ca.id">{{ ca.label }}</option>
          </select>
          <span>对比</span>
          <select v-model="diffB" class="mm-select">
            <option :value="0">版本 B（新）…</option>
            <option v-for="cb in batchChoices" :key="cb.id" :value="cb.id">{{ cb.label }}</option>
          </select>
          <button type="button" class="mm-btn-primary" @click="runDiff">对比</button>
        </div>
        <p class="mm-error" v-if="diffError">{{ diffError }}</p>
        <div v-if="diff">
          <div class="mm-stats">
            <div class="mm-stat"><div class="k">新增行</div><div class="v">{{ diff.added }}</div></div>
            <div class="mm-stat"><div class="k">删除行</div><div class="v">{{ diff.removed }}</div></div>
            <div class="mm-stat"><div class="k">金额 / 折扣变更行</div><div class="v">{{ diff.changed }}</div></div>
            <div class="mm-stat"><div class="k">无变化行</div><div class="v">{{ diff.unchanged }}</div></div>
          </div>
          <table class="mm-table">
            <thead>
              <tr>
                <th>账户</th>
                <th class="num">A 结算原价</th>
                <th class="num">B 结算原价</th>
                <th class="num">A 客户结算</th>
                <th class="num">B 客户结算</th>
                <th class="num">客户结算差额（B−A）</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="dt in diff.totals" :key="dt.account">
                <td>{{ dt.accountLabel }}（{{ dt.currency }}）</td>
                <td class="num">{{ groupDigits(dt.listA) }}</td>
                <td class="num">{{ groupDigits(dt.listB) }}</td>
                <td class="num">{{ groupDigits(dt.settleA) }}</td>
                <td class="num">{{ groupDigits(dt.settleB) }}</td>
                <td class="num"><strong>{{ groupDigits(dt.settleDelta) }}</strong></td>
              </tr>
            </tbody>
          </table>
          <div class="mm-scroll" v-if="diff.rows.length > 0">
            <table class="mm-table">
              <thead>
                <tr>
                  <th>变化</th>
                  <th>日期</th>
                  <th>Key</th>
                  <th>模型</th>
                  <th class="num">A 原价</th>
                  <th class="num">B 原价</th>
                  <th class="num">A 折扣</th>
                  <th class="num">B 折扣</th>
                  <th class="num">A 结算</th>
                  <th class="num">B 结算</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(dr, di) in diff.rows" :key="di" :class="dr.kind === 'changed' ? 'warn' : 'bad'">
                  <td>{{ kindText(dr.kind) }}</td>
                  <td>{{ dr.bizDate }}</td>
                  <td>{{ dr.keyName }}</td>
                  <td>{{ dr.model }}</td>
                  <td class="num">{{ dr.listA }}</td>
                  <td class="num">{{ dr.listB }}</td>
                  <td class="num">{{ dr.qA }}</td>
                  <td class="num">{{ dr.qB }}</td>
                  <td class="num">{{ dr.rA }}</td>
                  <td class="num">{{ dr.rB }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>
    </div>

    <!-- 审计 -->
    <div v-show="tab === 'audit'" class="mm-card">
      <div class="mm-toolbar">
        <input v-model="auditAction" type="text" class="mm-input" placeholder="操作前缀，如 rule. / bill. / import." />
        <input v-model="auditTarget" type="text" class="mm-input" placeholder="对象关键字" />
        <button type="button" class="mm-btn" @click="loadAudit">查询</button>
      </div>
      <p class="mm-error" v-if="auditError">{{ auditError }}</p>
      <div class="mm-scroll" style="max-height: 640px">
        <table class="mm-table" v-if="audit.length > 0">
          <thead>
            <tr>
              <th>时间</th>
              <th>操作人</th>
              <th>操作</th>
              <th>对象</th>
              <th>变更前</th>
              <th>变更后</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="ae in audit" :key="ae.id">
              <td>{{ ae.at }}</td>
              <td>{{ ae.actor }}</td>
              <td>{{ ae.action }}</td>
              <td>{{ ae.target }}</td>
              <td class="mono">{{ ae.before }}</td>
              <td class="mono">{{ ae.after }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <span class="mm-hint" v-if="audit.length === 0">没有审计记录。</span>
    </div>
  </div>
</template>
