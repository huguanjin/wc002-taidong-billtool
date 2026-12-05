<script setup>
import { computed, onMounted, ref } from 'vue'
import './mm.css'
import { accountLabel, groupDigits, mmApi, mmPost, mmQuery } from './mmApi'

// 账单信息提取：上传官方账单 → 解析预览 → 导入（同时提取 Key / 模型主数据）。
// 另含：导入批次、Key 主数据、模型归类。

const emit = defineEmits(['unauthorized'])
const unauth = () => emit('unauthorized')

const tab = ref('import')

// ---------- 导入 ----------
const fileInput = ref(null)
const pickedNames = ref([])
const parsing = ref(false)
const importError = ref('')
const previews = ref([])
const results = ref([])
const committing = ref(false)

function onPick(e) {
  pickedNames.value = e.target.files ? Array.from(e.target.files).map((f) => f.name) : []
}

async function parseFiles() {
  importError.value = ''
  results.value = []
  const files = fileInput.value && fileInput.value.files ? Array.from(fileInput.value.files) : []
  if (files.length === 0) {
    importError.value = '请先选择官方账单 .xlsx 文件（可多选）'
    return
  }
  const fd = new FormData()
  for (const f of files) fd.append('files', f)
  parsing.value = true
  try {
    const data = await mmApi('/api/mm/import/preview', { method: 'POST', body: fd }, unauth)
    previews.value = (data.files || []).map((f) => ({
      ...f,
      done: false,
      busy: false,
      message: '',
      sheets: (f.sheets || []).map((s) => ({
        ...s,
        start: s.periodStart,
        end: s.periodEnd,
        overwrite: false,
        include: !(s.check && s.check.existing),
      })),
    }))
  } catch (err) {
    importError.value = '解析失败：' + err.message
  } finally {
    parsing.value = false
  }
}

// 同账户同账期、来自别的文件的批次：导入即覆盖（按月覆盖，不累加）。
const replacesOf = (s) => (s.check && s.check.replaces) || []

function sheetState(s) {
  if (s.needPeriod && (!s.start || !s.end)) return '请确认账期'
  if (s.check && s.check.existing) return s.overwrite ? '将覆盖已导入批次' : '已导入'
  if (replacesOf(s).length > 0) return '将覆盖该账期原有批次'
  return '待导入'
}

function canCommit(file) {
  if (file.done || file.busy || file.error) return false
  const picked = file.sheets.filter((s) => s.include || s.overwrite)
  if (picked.length === 0) return false
  return picked.every((s) => s.start && s.end)
}

async function commitFile(file) {
  file.message = ''
  const sheets = file.sheets
    .filter((s) => s.include || s.overwrite)
    .map((s) => ({ account: s.account, periodStart: s.start, periodEnd: s.end, overwrite: !!s.overwrite }))
  file.busy = true
  committing.value = true
  try {
    const data = await mmPost('/api/mm/import/commit', { fileHash: file.fileHash, fileName: file.fileName, sheets }, unauth)
    results.value = results.value.concat((data.results || []).map((r) => ({ ...r, fileName: file.fileName })))
    file.done = true
    file.message = '导入完成'
    await Promise.all([loadImports(), loadModels()])
  } catch (err) {
    file.message = '导入失败：' + err.message
  } finally {
    file.busy = false
    committing.value = false
  }
}

// ---------- 批次 ----------
const imports = ref([])
const importsError = ref('')
const batchMsg = ref('')

async function loadImports() {
  importsError.value = ''
  try {
    const data = await mmApi('/api/mm/imports', undefined, unauth)
    imports.value = data.imports || []
  } catch (err) {
    importsError.value = '读取失败：' + err.message
  }
}

const fileGroups = computed(() => {
  const map = new Map()
  for (const im of imports.value) {
    if (!map.has(im.fileHash)) map.set(im.fileHash, { fileHash: im.fileHash, fileName: im.fileName, rows: [] })
    map.get(im.fileHash).rows.push(im)
  }
  return [...map.values()]
})

async function deleteImport(im) {
  batchMsg.value = ''
  const tip = `确定删除批次 #${im.id}（${accountLabel(im.account)} ${im.period}，${im.rowCount} 行）？\n\n明细会一并删除；已出账的账单快照不受影响。`
  if (!window.confirm(tip)) return
  try {
    await mmPost('/api/mm/import/delete', { id: im.id }, unauth)
    batchMsg.value = `已删除批次 #${im.id}`
    await loadImports()
  } catch (err) {
    importsError.value = '删除失败：' + err.message
  }
}

async function writeBack(group) {
  batchMsg.value = ''
  importsError.value = ''
  try {
    const data = await mmPost('/api/mm/writeback', { fileHash: group.fileHash }, unauth)
    batchMsg.value = `已生成「${data.fileName}」，原文件未改动`
    window.location.href = data.downloadUrl
  } catch (err) {
    importsError.value = '回写失败：' + err.message
  }
}

// ---------- Key 主数据 ----------
const keys = ref([])
const keyQuery = ref('')
const keyUnbound = ref(false)
const keysLoading = ref(false)
const keysError = ref('')

async function loadKeys() {
  keysError.value = ''
  keysLoading.value = true
  try {
    const data = await mmApi('/api/mm/keys' + mmQuery({ q: keyQuery.value.trim(), unbound: keyUnbound.value ? '1' : '' }), undefined, unauth)
    keys.value = data.keys || []
  } catch (err) {
    keysError.value = '读取失败：' + err.message
  } finally {
    keysLoading.value = false
  }
}

// ---------- 模型归类 ----------
const models = ref([])
const seriesList = ref([])
const unclassifiedCount = ref(0)
const modelsError = ref('')
const modelsMsg = ref('')
const onlyUnclassified = ref(true)
const selected = ref({})
const targetSeries = ref('')
const keyword = ref('')

async function loadModels() {
  modelsError.value = ''
  try {
    const data = await mmApi('/api/mm/models', undefined, unauth)
    models.value = data.models || []
    seriesList.value = data.series || []
    unclassifiedCount.value = data.unclassified || 0
  } catch (err) {
    modelsError.value = '读取失败：' + err.message
  }
}

const shownModels = computed(() => {
  const kw = keyword.value.trim().toLowerCase()
  return models.value.filter((m) => {
    if (onlyUnclassified.value && m.classified) return false
    if (kw && !m.modelName.toLowerCase().includes(kw)) return false
    return true
  })
})
const selectedNames = computed(() => Object.keys(selected.value).filter((k) => selected.value[k]))
const assignableSeries = computed(() => seriesList.value.filter((s) => s.code !== '未分类'))

function selectShown() {
  const next = { ...selected.value }
  for (const m of shownModels.value) next[m.modelName] = true
  selected.value = next
}
function clearSelected() {
  selected.value = {}
}

// 表头全选框：只作用于当前筛选出来的模型，再点一次取消这些模型的勾选（不影响筛选之外已勾选的）。
const shownSelectedCount = computed(() => shownModels.value.filter((m) => selected.value[m.modelName]).length)
const allShownSelected = computed(() => shownModels.value.length > 0 && shownSelectedCount.value === shownModels.value.length)
const someShownSelected = computed(() => shownSelectedCount.value > 0 && !allShownSelected.value)
function toggleAllShown(e) {
  const next = { ...selected.value }
  for (const m of shownModels.value) next[m.modelName] = e.target.checked
  selected.value = next
}

async function classify() {
  modelsMsg.value = ''
  modelsError.value = ''
  if (selectedNames.value.length === 0 || !targetSeries.value) {
    modelsError.value = '请先勾选模型并选择要归入的系列'
    return
  }
  try {
    const data = await mmPost('/api/mm/models/classify', { models: selectedNames.value, seriesCode: targetSeries.value }, unauth)
    modelsMsg.value = `已归类 ${data.changed} 个模型`
    selected.value = {}
    await loadModels()
  } catch (err) {
    modelsError.value = '归类失败：' + err.message
  }
}

const newSeriesCode = ref('')
async function addSeries() {
  modelsError.value = ''
  const code = newSeriesCode.value.trim()
  if (!code) return
  try {
    await mmPost('/api/mm/series/save', { code, name: code, sort: 100 }, unauth)
    newSeriesCode.value = ''
    await loadModels()
  } catch (err) {
    modelsError.value = '新增系列失败：' + err.message
  }
}

function openModels() {
  tab.value = 'models'
}

onMounted(() => {
  loadImports()
  loadModels()
  loadKeys()
})
defineExpose({ loadImports })
</script>

<template>
  <div>
    <div class="mm-tabs">
      <button type="button" class="mm-tab" :class="{ active: tab === 'import' }" @click="tab = 'import'">导入官方账单</button>
      <button type="button" class="mm-tab" :class="{ active: tab === 'batches' }" @click="tab = 'batches'">导入批次</button>
      <button type="button" class="mm-tab" :class="{ active: tab === 'keys' }" @click="tab = 'keys'">Key 主数据</button>
      <button type="button" class="mm-tab" :class="{ active: tab === 'models' }" @click="tab = 'models'">
        模型归类<span class="mm-badge warn" v-if="unclassifiedCount > 0" style="margin-left: 6px">{{ unclassifiedCount }} 未分类</span>
      </button>
    </div>

    <!-- 导入 -->
    <div v-show="tab === 'import'">
      <div class="mm-card">
        <h3>上传官方账单</h3>
        <div class="mm-toolbar">
          <input ref="fileInput" type="file" accept=".xlsx" multiple @change="onPick" />
          <button type="button" class="mm-btn-primary" :disabled="parsing" @click="parseFiles">{{ parsing ? '解析中…' : '解析文件' }}</button>
        </div>
        <span class="mm-hint">
          支持一次选多个文件（月度、累计都可以）。表头行自动识别，账期从说明行或文件名解析；解析不到会请你手动确认，不会猜。
          同一账户同一账期再次导入（哪怕是官方重新给的新文件）会覆盖原有批次，不会累加。
        </span>
        <p class="mm-error" v-if="importError">{{ importError }}</p>
      </div>

      <div class="mm-card" v-for="file in previews" :key="file.fileHash || file.fileName">
        <h3>{{ file.fileName }}</h3>
        <p class="mm-error" v-if="file.error">{{ file.error }}</p>
        <table class="mm-table" v-if="file.sheets.length > 0">
          <thead>
            <tr>
              <th>账户</th>
              <th>币种</th>
              <th>账期（可改）</th>
              <th class="num">行数</th>
              <th class="num">结算原价合计</th>
              <th class="num">Key 数</th>
              <th class="num">模型数</th>
              <th>状态</th>
              <th>导入</th>
            </tr>
          </thead>
          <tbody>
            <template v-for="sheet in file.sheets" :key="sheet.account">
              <tr :class="{ warn: sheet.needPeriod }">
                <td>{{ sheet.accountLabel }}</td>
                <td>{{ sheet.currency }}</td>
                <td>
                  <input v-model="sheet.start" type="date" class="mm-input" />
                  ~
                  <input v-model="sheet.end" type="date" class="mm-input" />
                  <div class="mm-hint" v-if="sheet.needPeriod">解析不到账期，请手动确认</div>
                  <div class="mm-hint" v-else>来源：{{ sheet.periodSource === 'filename' ? '文件名' : '说明行' }}</div>
                </td>
                <td class="num">{{ sheet.rowCount }}</td>
                <td class="num">
                  {{ groupDigits(sheet.listTotal) }}
                  <div class="mm-hint" v-if="sheet.acctAdjustRows > 0">含账户级调账 {{ groupDigits(sheet.acctAdjustNet) }}</div>
                </td>
                <td class="num">{{ sheet.keyCount }}</td>
                <td class="num">{{ sheet.modelCount }}</td>
                <td>
                  <span class="mm-badge" :class="(sheet.check && sheet.check.existing) || replacesOf(sheet).length > 0 ? 'warn' : 'ok'">{{ sheetState(sheet) }}</span>
                </td>
                <td>
                  <label v-if="sheet.check && sheet.check.existing">
                    <input v-model="sheet.overwrite" type="checkbox" /> 覆盖（批次 #{{ sheet.check.existing.id }}）
                  </label>
                  <label v-else><input v-model="sheet.include" type="checkbox" /> 导入</label>
                </td>
              </tr>
              <tr v-if="sheet.warnings.length > 0 || sheet.acctAdjustRows > 0 || replacesOf(sheet).length > 0 || (sheet.check && sheet.check.overlaps && sheet.check.overlaps.length > 0)">
                <td colspan="9">
                  <div class="mm-hint" v-if="sheet.acctAdjustRows > 0">
                    含 {{ sheet.acctAdjustRows }} 行账户级调账（官方补偿，金额 {{ groupDigits(sheet.acctAdjustNet) }}）：不属于任何 Key，不进客户账单，在「盈亏核算」里冲抵官方多收的部分。
                  </div>
                  <div class="mm-warn" v-for="rp in replacesOf(sheet)" :key="'r' + rp.id">
                    ⚠ 该账期已有导入批次 #{{ rp.id }}（{{ rp.fileName }}，{{ rp.rowCount }} 行，{{ rp.importedAt }}）：导入后将被本文件覆盖，不会累加；已出账的账单快照不受影响。
                  </div>
                  <div class="mm-warn" v-for="(w, wi) in sheet.warnings" :key="'w' + wi">⚠ {{ w }}</div>
                  <div class="mm-warn" v-for="ov in (sheet.check && sheet.check.overlaps) || []" :key="'o' + ov.id">
                    ⚠ 与已导入的批次 #{{ ov.id }}（{{ ov.fileName }}，{{ ov.period }}）账期重叠，出账时会被阻断，请确认是否需要先删除其一
                  </div>
                </td>
              </tr>
            </template>
          </tbody>
        </table>
        <div class="mm-toolbar" style="margin-top: 10px" v-if="file.sheets.length > 0">
          <button type="button" class="mm-btn-primary" :disabled="!canCommit(file)" @click="commitFile(file)">
            {{ file.busy ? '导入中…' : file.done ? '已导入' : '确认导入' }}
          </button>
          <span :class="file.message.startsWith('导入失败') ? 'mm-error' : 'mm-ok'" v-if="file.message">{{ file.message }}</span>
        </div>
      </div>

      <div class="mm-card" v-if="results.length > 0">
        <h3>导入结果</h3>
        <table class="mm-table">
          <thead>
            <tr>
              <th>文件</th>
              <th>账户</th>
              <th>币种</th>
              <th>账期</th>
              <th class="num">行数</th>
              <th class="num">结算原价合计</th>
              <th class="num">Key 数</th>
              <th class="num">模型数</th>
              <th>Key 提取</th>
              <th>新模型</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="res in results" :key="res.importId">
              <td>
                {{ res.fileName }}<span class="mm-badge warn" v-if="res.overwritten || (res.replaced || []).length > 0" style="margin-left: 4px">已覆盖</span>
                <div class="mm-hint" v-for="old in res.replaced || []" :key="'rp' + old.id">覆盖了批次 #{{ old.id }}（{{ old.fileName }}，{{ old.rowCount }} 行）</div>
              </td>
              <td>{{ accountLabel(res.account) }}</td>
              <td>{{ res.currency }}</td>
              <td>{{ res.period }}</td>
              <td class="num">{{ res.rowCount }}</td>
              <td class="num">
                {{ groupDigits(res.listTotal) }}
                <div class="mm-hint" v-if="res.acctAdjustRows > 0">含账户级调账 {{ res.acctAdjustRows }} 行 {{ groupDigits(res.acctAdjustNet) }}</div>
              </td>
              <td class="num">{{ res.keyCount }}</td>
              <td class="num">{{ res.modelCount }}</td>
              <td>
                新增 {{ res.keys.new }} ／ 名称变更 {{ res.keys.changed }} ／ 无变化 {{ res.keys.unchanged }}
                <div class="mm-hint" v-for="ch in res.keys.changedKeys" :key="ch.keyId">{{ ch.keyId }}：{{ ch.oldName }} → {{ ch.newName }}</div>
              </td>
              <td>
                {{ res.newModels.length }} 个
                <button type="button" class="mm-link" v-if="res.newModels.length > 0" @click="openModels">去归类</button>
              </td>
            </tr>
          </tbody>
        </table>
        <p class="mm-warn" v-if="unclassifiedCount > 0">
          还有 {{ unclassifiedCount }} 个模型是「未分类」：系列级折扣对它们不生效，请到
          <button type="button" class="mm-link" @click="openModels">模型归类</button> 处理。
        </p>
      </div>
    </div>

    <!-- 批次 -->
    <div v-show="tab === 'batches'" class="mm-card">
      <div class="mm-toolbar">
        <button type="button" class="mm-btn" @click="loadImports">刷新</button>
        <span class="mm-ok" v-if="batchMsg">{{ batchMsg }}</span>
      </div>
      <p class="mm-error" v-if="importsError">{{ importsError }}</p>
      <div v-for="group in fileGroups" :key="group.fileHash" style="margin-bottom: 16px">
        <div class="mm-toolbar">
          <strong>{{ group.fileName }}</strong>
          <button type="button" class="mm-btn" @click="writeBack(group)">回写官方账单（价格维护版）</button>
        </div>
        <table class="mm-table">
          <thead>
            <tr>
              <th>批次</th>
              <th>账户</th>
              <th>币种</th>
              <th>账期</th>
              <th class="num">行数</th>
              <th class="num">结算原价合计</th>
              <th class="num">总览结算原价</th>
              <th class="num">Key / 模型</th>
              <th>导入时间</th>
              <th>操作人</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="im in group.rows" :key="im.id">
              <td>#{{ im.id }}</td>
              <td>{{ accountLabel(im.account) }}</td>
              <td>{{ im.currency }}</td>
              <td>{{ im.period }}</td>
              <td class="num">{{ im.rowCount }}</td>
              <td class="num">{{ groupDigits(im.listTotal) }}</td>
              <td class="num">{{ im.overviewTotal ? groupDigits(im.overviewTotal) : '—' }}</td>
              <td class="num">{{ im.keyCount }} / {{ im.modelCount }}</td>
              <td>{{ im.importedAt }}</td>
              <td>{{ im.importedBy }}</td>
              <td><button type="button" class="mm-link danger" @click="deleteImport(im)">删除</button></td>
            </tr>
          </tbody>
        </table>
      </div>
      <span class="mm-hint" v-if="fileGroups.length === 0">还没有导入任何官方账单。</span>
    </div>

    <!-- Key 主数据 -->
    <div v-show="tab === 'keys'" class="mm-card">
      <div class="mm-toolbar">
        <input v-model="keyQuery" type="text" class="mm-input" placeholder="按 Key ID / 名称搜索" @keyup.enter="loadKeys" />
        <label><input v-model="keyUnbound" type="checkbox" @change="loadKeys" /> 只看有消费但未绑定客户的</label>
        <button type="button" class="mm-btn" :disabled="keysLoading" @click="loadKeys">{{ keysLoading ? '读取中…' : '查询' }}</button>
      </div>
      <p class="mm-error" v-if="keysError">{{ keysError }}</p>
      <div class="mm-scroll">
        <table class="mm-table" v-if="keys.length > 0">
          <thead>
            <tr>
              <th>Key ID</th>
              <th>名称（现名 / 曾用名）</th>
              <th>首次消费</th>
              <th>最近消费</th>
              <th>归属客户</th>
              <th>消费汇总</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="k in keys" :key="k.keyId">
              <td class="mono">{{ k.keyId }}</td>
              <td>{{ k.displayName }}</td>
              <td>{{ k.firstPeriod }}</td>
              <td>{{ k.lastPeriod }}</td>
              <td>
                <span v-if="k.customerName">{{ k.customerName }}</span>
                <span class="mm-badge warn" v-else>未绑定</span>
              </td>
              <td>
                <div v-for="u in k.usage" :key="u.account">{{ accountLabel(u.account) }} {{ u.rows }} 行 / {{ groupDigits(u.listTotal) }} {{ u.currency }}</div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <span class="mm-hint" v-if="keys.length === 0 && !keysLoading">没有符合条件的 Key。</span>
    </div>

    <!-- 模型归类 -->
    <div v-show="tab === 'models'" class="mm-card">
      <p class="mm-warn" v-if="unclassifiedCount > 0">
        有 {{ unclassifiedCount }} 个新模型还是「未分类」：系列级折扣对它们不生效，请勾选后选择系列批量归类。
      </p>
      <div class="mm-toolbar">
        <input v-model="keyword" type="text" class="mm-input" placeholder="按模型名关键字筛选，如 H3" />
        <label><input v-model="onlyUnclassified" type="checkbox" /> 只看未分类</label>
        <button type="button" class="mm-btn" @click="selectShown">勾选当前列表（{{ shownModels.length }}）</button>
        <button type="button" class="mm-btn" @click="clearSelected">清空勾选</button>
      </div>
      <div class="mm-toolbar">
        <span>已选 {{ selectedNames.length }} 个，归入</span>
        <select v-model="targetSeries" class="mm-select">
          <option value="">选择系列…</option>
          <option v-for="s in assignableSeries" :key="s.code" :value="s.code">{{ s.name }}（{{ s.modelCount }}）</option>
        </select>
        <button type="button" class="mm-btn-primary" @click="classify">批量归类</button>
        <input v-model="newSeriesCode" type="text" class="mm-input" placeholder="新增系列名称" style="width: 140px" />
        <button type="button" class="mm-btn" @click="addSeries">新增系列</button>
      </div>
      <p class="mm-error" v-if="modelsError">{{ modelsError }}</p>
      <span class="mm-ok" v-if="modelsMsg">{{ modelsMsg }}</span>
      <div class="mm-scroll">
        <table class="mm-table" v-if="shownModels.length > 0">
          <thead>
            <tr>
              <th>
                <label style="display: flex; align-items: center; gap: 4px; white-space: nowrap">
                  <input
                    type="checkbox"
                    :checked="allShownSelected"
                    :indeterminate.prop="someShownSelected"
                    @change="toggleAllShown"
                  />
                  全选
                </label>
              </th>
              <th>模型</th>
              <th>系列</th>
              <th>计量单位</th>
              <th class="num">明细行数</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="m in shownModels" :key="m.modelName" :class="{ warn: !m.classified }">
              <td><input v-model="selected[m.modelName]" type="checkbox" /></td>
              <td>{{ m.modelName }}</td>
              <td>
                <span class="mm-badge warn" v-if="!m.classified">未分类</span>
                <span v-else>{{ m.seriesCode }}</span>
              </td>
              <td>{{ m.unitType }}</td>
              <td class="num">{{ m.lineCount }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <span class="mm-hint" v-if="shownModels.length === 0">没有符合条件的模型。</span>
    </div>
  </div>
</template>
