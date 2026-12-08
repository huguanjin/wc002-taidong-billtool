<script setup>
import { computed, ref } from 'vue'
import './mm.css'
import { copyText, selectElementText } from './clipboard'
import { groupDigits, mmPost, prevMonth } from './mmApi'

// 官方补偿与盈亏核算（仅内部）。
// 最上面是「应找官方补偿」：按官方折扣应付多少、账单实际收了多少、还差多少，以及一段可直接复制给官方的补偿说明。
// 这部分只依赖导入的官方账单与官方折扣，不需要绑定客户，也不需要出客户账单。下面才是客户结算与毛利。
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
const summaryTextFull = ref('')
const textAll = ref(false)
// 补偿说明默认每个账户最多列 15 项未生效明细；明细更多时可以勾选列全。
const hasMoreText = computed(() => !!summaryTextFull.value && summaryTextFull.value !== summaryText.value)
const shownText = computed(() => (textAll.value && hasMoreText.value ? summaryTextFull.value : summaryText.value))
const exportMsg = ref('')
const officialMsg = ref('')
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
  officialMsg.value = ''
  copyMsg.value = ''
  loading.value = true
  try {
    const data = await mmPost('/api/mm/recon', periodBody(), unauth)
    recon.value = data.recon
    summaryText.value = data.summaryText || ''
    summaryTextFull.value = data.summaryTextFull || ''
    textAll.value = false
    showAllGaps.value = {}
    // 换了账期，上次选的账户这次不一定有：回到「全部」，免得导出时报「没有该账户的数据」。
    if (!(data.recon.accounts || []).some((a) => a.account === officialScope.value)) officialScope.value = ''
  } catch (err) {
    recon.value = null
    summaryText.value = ''
    summaryTextFull.value = ''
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

// 发给官方的补偿明细表：只有官方口径，不含客户、客户折扣与毛利。
// 导出范围：'' = 账期里的全部账户，'cn' / 'os' = 只导国内 / 只导海外（国内、海外往往要分开发给不同的对接人）。
const officialScope = ref('')
const scopeAccounts = computed(() => (recon.value && recon.value.accounts) || [])
async function exportOfficial() {
  error.value = ''
  officialMsg.value = ''
  try {
    const data = await mmPost('/api/mm/recon/export-official', { ...periodBody(), account: officialScope.value }, unauth)
    officialMsg.value = `已生成「${data.fileName}」`
    window.location.href = data.downloadUrl
  } catch (err) {
    error.value = '导出失败：' + err.message
  }
}

async function copySummary() {
  copyMsg.value = ''
  const r = await copyText(shownText.value)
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

function outstandingText(acc) {
  const label = outstandingLabel(acc)
  return label === '官方已补齐' ? label : `${label} ${absText(acc.outstanding)} ${acc.currency}`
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
        <button type="button" class="mm-btn" :disabled="!recon" @click="exportXlsx">导出盈亏核算 xlsx（内部）</button>
        <span class="mm-ok" v-if="exportMsg">{{ exportMsg }}</span>
      </div>
      <span class="mm-hint">
        每月算一次应找官方补多少：只要导入了当月官方账单、维护好官方折扣即可，不需要绑定客户，也不用出客户账单。
        按官方折扣应付（承诺价）= 结算原价 × 官方折扣；券后 = 折后金额 − 已抵扣代金券；应补偿 = 券后 − 承诺价 + 账户级调账。
        账户级调账可能补的是往期费用（如 7 月的调账对应 6 月），单月会有错位，跨月请用「区间累计」。
        要发给官方请用下面的「导出补偿明细 xlsx」；「导出盈亏核算 xlsx（内部）」含客户与毛利，不要外发。
      </span>
      <p class="mm-error" v-if="error">{{ error }}</p>
    </div>

    <template v-if="recon">
      <div class="mm-card">
        <h3>应找官方补偿　{{ recon.periodStart }} 至 {{ recon.periodEnd }}</h3>
        <div class="mm-scroll">
          <table class="mm-table">
            <thead>
              <tr>
                <th>账户</th>
                <th class="num">结算原价</th>
                <th class="num">按官方折扣应付</th>
                <th class="num">账单折后金额</th>
                <th class="num">已抵扣代金券</th>
                <th class="num">券后（账单实收）</th>
                <th class="num">券后 − 应付</th>
                <th class="num">账户级调账</th>
                <th>结论</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="sumAcc in recon.accounts || []" :key="'s' + sumAcc.account">
                <td>{{ sumAcc.accountLabel }}（{{ sumAcc.currency }}）</td>
                <td class="num">{{ groupDigits(sumAcc.list) }}</td>
                <td class="num">{{ groupDigits(sumAcc.promised) }}</td>
                <td class="num">{{ groupDigits(sumAcc.disc) }}</td>
                <td class="num">{{ groupDigits(sumAcc.voucher) }}</td>
                <td class="num">{{ groupDigits(sumAcc.net) }}</td>
                <td class="num">{{ groupDigits(sumAcc.overPromise) }}</td>
                <td class="num">{{ groupDigits(sumAcc.adjustAmount) }}</td>
                <td>
                  <span class="mm-badge" :class="isPos(sumAcc.outstanding) ? 'bad' : 'ok'">
                    {{ outstandingText(sumAcc) }}
                  </span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <div class="mm-warn" v-for="(warnText, warnIdx) in recon.warnings || []" :key="'w' + warnIdx">⚠ {{ warnText }}</div>

        <template v-if="summaryText">
          <h3 style="margin-top: 14px">补偿说明（可直接复制发给官方）</h3>
          <div ref="summaryEl" class="mm-pre">{{ shownText }}</div>
          <div class="mm-toolbar" style="margin-top: 8px">
            <button type="button" class="mm-btn-primary" @click="copySummary">复制补偿说明</button>
            <label v-if="hasMoreText"><input v-model="textAll" type="checkbox" /> 列出全部未生效明细</label>
            <span class="mm-ok" v-if="copyMsg">{{ copyMsg }}</span>
            <label v-if="scopeAccounts.length > 1">
              导出范围
              <select v-model="officialScope" class="mm-select">
                <option value="">全部（{{ scopeAccounts.map((a) => a.accountLabel).join(' + ') }}）</option>
                <option v-for="sa in scopeAccounts" :key="'scope-' + sa.account" :value="sa.account">
                  仅{{ sa.accountLabel }}（{{ sa.currency }}）
                </option>
              </select>
            </label>
            <button type="button" class="mm-btn" @click="exportOfficial">导出补偿明细 xlsx（可发官方）</button>
            <span class="mm-ok" v-if="officialMsg">{{ officialMsg }}</span>
          </div>
          <span class="mm-hint">
            补偿说明和补偿明细表里只有官方口径（结算原价、承诺折扣、折后金额、代金券、调账），不含客户名称、客户折扣、客户结算与毛利。
            明细表含汇总、折扣未生效明细和逐行明细，承诺价与差额是公式，官方可以点开核对。
            <template v-if="scopeAccounts.length > 1">
              「导出范围」只影响补偿明细 xlsx：选「仅国内」或「仅海外」时文件里只有那一个账户，数字与整体导出时一致；上面的补偿说明文字始终是全部账户。
            </template>
          </span>
        </template>
      </div>

      <div class="mm-card" v-for="acc in recon.accounts || []" :key="acc.account">
        <h3>{{ acc.accountLabel }}账户（{{ acc.currency }}）明细与盈亏　{{ recon.periodStart }} 至 {{ recon.periodEnd }}</h3>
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
        <div class="mm-hint" v-for="(noteText, noteIdx) in acc.marginNotes || []" :key="'n' + noteIdx">{{ noteText }}（只影响客户结算与毛利，不影响官方补偿）</div>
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

    </template>
  </div>
</template>
