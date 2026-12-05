<script setup>
import { computed, onMounted, ref } from 'vue'
import './mm.css'
import { mmApi, mmPost } from './mmApi'

// 模型系列管理：新增 / 改名 / 调整排序 / 删除系列。
// 系列名称就是它的标识：模型归类、按系列的折扣规则都按名称引用，所以改名会连同这些引用一起改（后端在一个事务里完成）。

const emit = defineEmits(['unauthorized'])
const unauth = () => emit('unauthorized')

const seriesList = ref([])
const models = ref([])
const loading = ref(false)
const loaded = ref(false)
const error = ref('')
const message = ref('')
const expanded = ref({})

async function load() {
  error.value = ''
  loading.value = true
  try {
    const data = await mmApi('/api/mm/models', undefined, unauth)
    seriesList.value = data.series || []
    models.value = data.models || []
    loaded.value = true
  } catch (err) {
    error.value = '读取失败：' + err.message
  } finally {
    loading.value = false
  }
}

const modelsBySeries = computed(() => {
  const map = {}
  for (const m of models.value) {
    if (!map[m.seriesCode]) map[m.seriesCode] = []
    map[m.seriesCode].push(m.modelName)
  }
  return map
})

function toggleModels(s) {
  expanded.value = { ...expanded.value, [s.code]: !expanded.value[s.code] }
}

// ---------- 新增 / 编辑 ----------
const showForm = ref(false)
const formError = ref('')
const saving = ref(false)
const draft = ref({ code: '', name: '', sort: 100 })
const isEdit = computed(() => draft.value.code !== '')
const editing = computed(() => seriesList.value.find((s) => s.code === draft.value.code) || null)
const renaming = computed(() => isEdit.value && draft.value.name.trim() !== '' && draft.value.name.trim() !== draft.value.code)

function openCreate() {
  formError.value = ''
  message.value = ''
  const maxSort = seriesList.value.filter((s) => !s.builtin).reduce((mx, s) => Math.max(mx, s.sort), 0)
  draft.value = { code: '', name: '', sort: maxSort + 10 }
  showForm.value = true
}
function openEdit(s) {
  formError.value = ''
  message.value = ''
  draft.value = { code: s.code, name: s.code, sort: s.sort }
  showForm.value = true
}
function closeForm() {
  showForm.value = false
}

async function save() {
  formError.value = ''
  const name = draft.value.name.trim()
  if (!name) {
    formError.value = '系列名称不能为空'
    return
  }
  const sort = Number(draft.value.sort)
  if (!Number.isInteger(sort)) {
    formError.value = '排序必须是整数'
    return
  }
  saving.value = true
  try {
    if (isEdit.value) {
      await mmPost('/api/mm/series/update', { code: draft.value.code, name, sort }, unauth)
      message.value = renaming.value ? `已把系列「${draft.value.code}」改名为「${name}」` : '已保存'
    } else {
      await mmPost('/api/mm/series/save', { name, sort }, unauth)
      message.value = `已新增系列「${name}」`
    }
    closeForm()
    await load()
  } catch (err) {
    formError.value = err.message
  } finally {
    saving.value = false
  }
}

// ---------- 删除 ----------
async function remove(s) {
  error.value = ''
  message.value = ''
  const inUse = s.modelCount > 0 || s.ruleCount > 0
  let tip = `确定删除系列「${s.code}」？`
  if (inUse) {
    tip += '\n'
    if (s.modelCount > 0) tip += `\n· 该系列下的 ${s.modelCount} 个模型会回到「未分类」`
    if (s.ruleCount > 0) tip += `\n· 按该系列设置的 ${s.ruleCount} 条折扣规则（官方与客户，含子规则）会一并删除`
    tip += '\n\n已出账的账单不受影响。'
  }
  if (!window.confirm(tip)) return
  try {
    await mmPost('/api/mm/series/delete', { code: s.code, force: inUse }, unauth)
    message.value = `已删除系列「${s.code}」`
    await load()
  } catch (err) {
    // 列表过期时（别人刚往这个系列里加了模型 / 规则），后端会拒绝并说明现在的数量。
    error.value = '删除失败：' + err.message + (err.data && err.data.code === 'in_use' ? '。列表已刷新，请核对后重试。' : '')
    await load()
  }
}

onMounted(load)
defineExpose({ load })
</script>

<template>
  <div class="mm-card">
    <div class="mm-toolbar">
      <button type="button" class="mm-btn-primary" :disabled="!loaded" @click="openCreate">+ 新增系列</button>
      <button type="button" class="mm-btn" :disabled="loading" @click="load">{{ loading ? '读取中…' : '刷新' }}</button>
      <span class="mm-ok" v-if="message">{{ message }}</span>
    </div>
    <p class="mm-hint">
      系列用来给模型归类，并可以「按系列」设置折扣。改名会同步到该系列下的模型和按该系列设置的折扣规则；把模型归入系列请到「账单信息提取 → 模型归类」。
    </p>
    <p class="mm-error" v-if="error">{{ error }}</p>

    <table class="mm-table" v-if="seriesList.length > 0">
      <thead>
        <tr>
          <th>系列名称</th>
          <th class="num">排序</th>
          <th class="num">模型数</th>
          <th class="num">按系列的折扣规则数</th>
          <th>操作</th>
        </tr>
      </thead>
      <tbody>
        <template v-for="s in seriesList" :key="s.code">
          <tr>
            <td>
              <strong>{{ s.code }}</strong>
              <span class="mm-badge" v-if="s.builtin" style="margin-left: 6px">系统保留</span>
            </td>
            <td class="num">{{ s.sort }}</td>
            <td class="num">
              {{ s.modelCount }}
              <button type="button" class="mm-link" v-if="s.modelCount > 0" @click="toggleModels(s)">{{ expanded[s.code] ? '收起' : '查看' }}</button>
            </td>
            <td class="num">{{ s.ruleCount }}</td>
            <td class="ops">
              <button type="button" class="mm-link" @click="openEdit(s)">{{ s.builtin ? '改排序' : '编辑' }}</button>
              <button type="button" class="mm-link danger" v-if="!s.builtin" @click="remove(s)">删除</button>
            </td>
          </tr>
          <tr v-if="expanded[s.code]" class="sub">
            <td colspan="5">
              <span class="mm-hint">{{ (modelsBySeries[s.code] || []).join('、') }}</span>
            </td>
          </tr>
        </template>
      </tbody>
    </table>
    <span class="mm-hint" v-else-if="loaded">还没有系列。</span>
    <span class="mm-hint" v-else>正在读取系列…</span>

    <div class="mm-mask" v-if="showForm">
      <div class="mm-modal" role="dialog" aria-modal="true">
        <div class="mm-modal-head">
          <h3>{{ isEdit ? `编辑系列「${draft.code}」` : '新增系列' }}</h3>
          <button type="button" class="mm-modal-close" @click="closeForm" aria-label="关闭">×</button>
        </div>
        <div class="mm-modal-body">
          <div class="mm-grid">
            <label>
              <span>系列名称<em class="mm-req">*</em></span>
              <input v-model="draft.name" type="text" class="mm-input" :disabled="!!(editing && editing.builtin)" placeholder="如 M3、Hailuo、语音" />
            </label>
            <label>
              <span>排序（数字小的排前面）</span>
              <input v-model="draft.sort" type="number" class="mm-input" />
            </label>
          </div>
          <p class="mm-warn" v-if="renaming && editing">
            改名后，该系列下的 {{ editing.modelCount }} 个模型、按该系列设置的 {{ editing.ruleCount }} 条折扣规则会一起改到新名称；已出账的账单不受影响。
          </p>
          <p class="mm-error" v-if="formError">{{ formError }}</p>
        </div>
        <div class="mm-modal-foot">
          <button type="button" class="mm-btn" :disabled="saving" @click="closeForm">取消</button>
          <button type="button" class="mm-btn-primary" :disabled="saving" @click="save">{{ saving ? '保存中…' : '保存' }}</button>
        </div>
      </div>
    </div>
  </div>
</template>
