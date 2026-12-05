<script setup>
import { ref } from 'vue'
import './mm.css'
import { copyText, selectElementText } from './clipboard'
import { groupDigits, mmPost, prevMonth } from './mmApi'

// 盈亏核算（官方对账，仅内部）：整个账期的承诺价、券后、客户结算、毛利，以及官方还应补偿多少。
// 金额都是后端给的字符串，这里只展示，不做数值运算。

const emit = defineEmits(['unauthorized'])
const unauth = () => emit('unauthorized')

const periodMode = ref('month')
const month = ref(prevMonth())
const periodStart = ref('')
const periodEnd = ref('')
const loading = ref(false)
const error = ref('')
const recon = ref(null)
const summaryText = ref('')
const exportMsg = ref('')
const copyMsg = ref('')
const summaryEl = ref(null)
const showAllGaps = ref({})

const GAP_PREVIEW = 20

function periodBody() {
  return {
    month: periodMode.value === 'month' ? month.value : '',
    periodStart: periodMode.value === 'range' ? periodStart.value : '',
    periodEnd: periodMode.value === 'range' ? periodEnd.value : '',
  }
}

async function run() {
  error.value = ''
  exportMsg.value = ''
  copyMsg.value = ''
  loading.value = true
  try {
    const data = await mmPost('/api/mm/recon', periodBody(), unauth)
    recon.value = data.recon
    summaryText.value = data.summaryText || ''
    showAllGaps.value = {}
  } catch (err) {
    recon.value = null
    summaryText.value = ''
    error.value = '核算失败：' + err.message
  } finally {
    loading.value = false
  }
}

async function exportXlsx() {
  error.value = ''
  exportMsg.value = ''
  try {
    const data = await mmPost('/api/mm/recon/export', periodBody(), unauth)
    exportMsg.value = `已生成「${data.fileName}」`
    window.location.href = data.downloadUrl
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

// 金额的正负只看字符串前缀，不转数字。
const isNeg = (s) => typeof s === 'string' && s.startsWith('-') && /[1-9]/.test(s)
const isPos = (s) => typeof s === 'string' && !s.startsWith('-') && /[1-9]/.test(s)
const absText = (s) => groupDigits(String(s || '').replace(/^-/, ''))
// 比率（4 位小数的字符串）→ 百分比，纯字符串移位：'0.0400' → '4.00%'。
function pct(rate) {
  if (!rate) return '—'
  const neg = rate.startsWith('-')
  const [intPart, frac = ''] = (neg ? rate.slice(1) : rate).split('.')
  const digits = (intPart + (frac + '0000').slice(0, 4)).replace(/^0+(?=\d)/, '').padStart(3, '0')
  return (neg ? '-' : '') + digits.slice(0, -2) + '.' + digits.slice(-2) + '%'
}

function outstandingLabel(acc) {
  if (isPos(acc.outstanding)) return '官方仍应补偿'
  if (isNeg(acc.outstanding)) return '官方已多补'
  return '官方已补齐'
}

function shownGaps(acc) {
  const gaps = acc.gaps || []
  return showAllGaps.value[acc.account] ? gaps : gaps.slice(0, GAP_PREVIEW)
}
function toggleGaps(acc) {
  showAllGaps.value = { ...showAllGaps.value, [acc.account]: !showAllGaps.value[acc.account] }
}
</script>

<template>
  <div>
    <div class="mm-card">
      <div class="mm-toolbar">
        <label><input v-model="periodMode" type="radio" value="month" /> 单月</label>
        <label><input v-model="periodMode" type="radio" value="range" /> 区间累计</label>
        <input v-if="periodMode === 'month'" v-model="month" type="month" class="mm-input" />
        <span v-if="periodMode === 'range'">
          <input v-model="periodStart" type="date" class="mm-input" /> ~ <input v-model="periodEnd" type="date" class="mm-input" />
        </span>
        <button type="button" class="mm-btn-primary" :disabled="loading" @click="run">{{ loading ? '核算中…' : '核算' }}</button>
        <button type="button" class="mm-btn" :disabled="!recon" @click="exportXlsx">导出盈亏核算 xlsx</button>
        <span class="mm-ok" v-if="exportMsg">{{ exportMsg }}</span>
      </div>
      <span class="mm-hint">
        仅内部使用，含成本与毛利。达夫承诺价 = 结算原价 × 官方折扣；券后 = 折后金额 − 已抵扣代金券；
        官方仍应补偿 = 券后 − 承诺价 + 账户级调账。账户级调账可能补的是往期费用（如 7 月的调账对应 6 月），单月会有错位，跨月请用「区间累计」。
      </span>
      <p class="mm-error" v-if="error">{{ error }}</p>
    </div>

    <template v-if="recon">
      <div class="mm-card" v-if="(recon.warnings || []).length > 0">
        <h3>需要留意</h3>
        <div class="mm-warn" v-for="(warnText, warnIdx) in recon.warnings" :key="'w' + warnIdx">⚠ {{ warnText }}</div>
      </div>

      <div class="mm-card" v-for="acc in recon.accounts || []" :key="acc.account">
        <h3>{{ acc.accountLabel }}账户（{{ acc.currency }}）　{{ recon.periodStart }} 至 {{ recon.periodEnd }}</h3>
        <div class="mm-stats">
          <div class="mm-stat"><div class="k">结算原价</div><div class="v">{{ groupDigits(acc.list) }}</div></div>
          <div class="mm-stat"><div class="k">达夫承诺价</div><div class="v">{{ groupDigits(acc.promised) }}</div></div>
          <div class="mm-stat"><div class="k">折后金额</div><div class="v">{{ groupDigits(acc.disc) }}</div></div>
          <div class="mm-stat"><div class="k">已抵扣代金券</div><div class="v">{{ groupDigits(acc.voucher) }}</div></div>
          <div class="mm-stat"><div class="k">券后消耗</div><div class="v">{{ groupDigits(acc.net) }}</div></div>
          <div class="mm-stat"><div class="k">券后超承诺价</div><div class="v">{{ groupDigits(acc.overPromise) }}</div></div>
          <div class="mm-stat"><div class="k">账户级调账（{{ acc.adjustRows }} 行）</div><div class="v">{{ groupDigits(acc.adjustAmount) }}</div></div>
          <div class="mm-stat">
            <div class="k">{{ outstandingLabel(acc) }}</div>
            <div class="v" :style="isPos(acc.outstanding) ? 'color:#c0392b' : ''">{{ absText(acc.outstanding) }}</div>
          </div>
        </div>
        <div class="mm-stats">
          <div class="mm-stat"><div class="k">客户结算金额</div><div class="v">{{ groupDigits(acc.settle) }}</div></div>
          <div class="mm-stat">
            <div class="k">毛利（客户结算 − 券后）</div>
            <div class="v" :style="isNeg(acc.margin) ? 'color:#c0392b' : ''">{{ groupDigits(acc.margin) }}</div>
          </div>
          <div class="mm-stat"><div class="k">毛利率</div><div class="v">{{ pct(acc.marginRate) }}</div></div>
          <div class="mm-stat"><div class="k">折扣差（折后 − 承诺）</div><div class="v">{{ groupDigits(acc.discGap) }}</div></div>
          <div class="mm-stat"><div class="k">账单净额（含调账）</div><div class="v">{{ groupDigits(acc.netWithAdjust) }}</div></div>
        </div>
        <span class="mm-hint" v-if="acc.adjustRows > 0">
          账户级调账：<span v-for="(adj, adjIdx) in acc.adjusts" :key="'a' + adjIdx">{{ adj.bizDate }} {{ adj.model }} {{ groupDigits(adj.amount) }}；</span>
          不归属任何 Key，不进客户账单。
        </span>

        <h3 style="margin-top: 14px">分 Key 盈亏</h3>
        <div class="mm-scroll">
          <table class="mm-table">
            <thead>
              <tr>
                <th>Key 名称</th>
                <th>Key ID</th>
                <th>客户</th>
                <th class="num">行数</th>
                <th class="num">结算原价</th>
                <th class="num">折后金额</th>
                <th class="num">代金券</th>
                <th class="num">券后消耗</th>
                <th class="num">达夫承诺价</th>
                <th class="num">客户结算</th>
                <th class="num">毛利</th>
                <th class="num">毛利率</th>
                <th class="num">券后超承诺价</th>
                <th>判定</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="keyRow in acc.keys || []" :key="keyRow.keyId" :class="{ bad: keyRow.verdict === '亏损' }">
                <td>{{ keyRow.keyName }}</td>
                <td class="mono">{{ keyRow.keyId }}</td>
                <td>{{ keyRow.customerName || '—' }}</td>
                <td class="num">{{ keyRow.rows }}</td>
                <td class="num">{{ groupDigits(keyRow.list) }}</td>
                <td class="num">{{ groupDigits(keyRow.disc) }}</td>
                <td class="num">{{ groupDigits(keyRow.voucher) }}</td>
                <td class="num">{{ groupDigits(keyRow.net) }}</td>
                <td class="num">{{ groupDigits(keyRow.promised) }}</td>
                <td class="num">{{ keyRow.customerId ? groupDigits(keyRow.settle) : '—' }}</td>
                <td class="num">{{ keyRow.customerId ? groupDigits(keyRow.margin) : '—' }}</td>
                <td class="num">{{ keyRow.customerId ? pct(keyRow.marginRate) : '—' }}</td>
                <td class="num">{{ groupDigits(keyRow.overPromise) }}</td>
                <td>
                  <span class="mm-badge" :class="keyRow.verdict === '亏损' ? 'bad' : keyRow.verdict === '盈利' ? 'ok' : 'warn'">{{ keyRow.verdict }}</span>
                </td>
              </tr>
              <tr class="sum">
                <td colspan="3">业务 Key 小计</td>
                <td class="num">{{ acc.rows }}</td>
                <td class="num">{{ groupDigits(acc.list) }}</td>
                <td class="num">{{ groupDigits(acc.disc) }}</td>
                <td class="num">{{ groupDigits(acc.voucher) }}</td>
                <td class="num">{{ groupDigits(acc.net) }}</td>
                <td class="num">{{ groupDigits(acc.promised) }}</td>
                <td class="num">{{ groupDigits(acc.settle) }}</td>
                <td class="num">{{ groupDigits(acc.margin) }}</td>
                <td class="num">{{ pct(acc.marginRate) }}</td>
                <td class="num">{{ groupDigits(acc.overPromise) }}</td>
                <td></td>
              </tr>
            </tbody>
          </table>
        </div>

        <h3 style="margin-top: 14px">
          折扣未生效
          <span class="mm-hint" v-if="(acc.gaps || []).length > 0">
            共 {{ acc.gapRows }} 行，结算原价 {{ groupDigits(acc.gapList) }}，折扣差 {{ groupDigits(acc.gapTotal) }}
          </span>
        </h3>
        <span class="mm-hint" v-if="(acc.gaps || []).length === 0">没有实际折扣高于承诺折扣（超过 0.5 个百分点）的行。</span>
        <div class="mm-scroll" v-if="(acc.gaps || []).length > 0">
          <table class="mm-table">
            <thead>
              <tr>
                <th>Key 名称</th>
                <th>客户</th>
                <th>模型</th>
                <th class="num">承诺折扣</th>
                <th class="num">实际折扣</th>
                <th class="num">未生效行数</th>
                <th class="num">未生效结算原价</th>
                <th class="num">折扣差</th>
                <th>未生效区间</th>
                <th>折扣生效日</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="gapRow in shownGaps(acc)" :key="gapRow.keyId + gapRow.model">
                <td>{{ gapRow.keyName }}</td>
                <td>{{ gapRow.customerName || '—' }}</td>
                <td>{{ gapRow.model }}</td>
                <td class="num">{{ gapRow.promised }}</td>
                <td class="num">{{ gapRow.actualRate }}</td>
                <td class="num">{{ gapRow.rows }}</td>
                <td class="num">{{ groupDigits(gapRow.list) }}</td>
                <td class="num">{{ groupDigits(gapRow.gap) }}</td>
                <td>{{ gapRow.first }} ~ {{ gapRow.last }}</td>
                <td>{{ gapRow.effectiveFrom || '账期内未生效' }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <button type="button" class="mm-link" v-if="(acc.gaps || []).length > GAP_PREVIEW" @click="toggleGaps(acc)">
          {{ showAllGaps[acc.account] ? '收起' : `展开全部 ${acc.gaps.length} 项` }}
        </button>
      </div>

      <div class="mm-card" v-if="summaryText">
        <h3>对账说明（可复制，发给官方要补偿时用）</h3>
        <div ref="summaryEl" class="mm-pre">{{ summaryText }}</div>
        <div class="mm-toolbar" style="margin-top: 8px">
          <button type="button" class="mm-btn" @click="copySummary">复制说明文本</button>
          <span class="mm-ok" v-if="copyMsg">{{ copyMsg }}</span>
        </div>
      </div>
    </template>
  </div>
</template>
