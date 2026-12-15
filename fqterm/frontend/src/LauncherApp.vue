<script setup lang="ts">
// 启动器页面（?view=launcher，独立窗口，见 launcher.go）。
//
// 布局参考 PowerToys Run：顶部搜索条、左侧结果列表、右侧「当前项信息 + 操作菜单」。
// 手感三条不变：呼出即光标在册、输入即搜、回车即走。窗口是预建常驻的，所以
// 「再次呼出」不是重新挂载 —— 靠后端推的 launcher:show 事件重置输入并聚焦。
// IME 合成期间（拼音候选还挂着）绝不抢 ↑↓/Enter/Ctrl+数字：e.isComposing 那一跳是
// 中文用户的第一道体验关。
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import * as api from './api'

const q = ref('')
const items = ref<api.LauncherResult[]>([])
const sel = ref(0)
const info = ref<api.LauncherInfo>({ ready: false, count: 0, indexing: false, fileBackend: 'builtin', fileCount: 0 })
const err = ref('')
const box = ref<HTMLInputElement | null>(null)
const list = ref<HTMLDivElement | null>(null)

// 右栏操作菜单：内容由后端按条目类型现算（LauncherActions），快捷键提示也由后端
// 分配，前端只负责显示与回传 id。actSel 是键盘在菜单里走的游标。
const actions = ref<api.LauncherAction[]>([])
const actSel = ref(0)
// pane 记「键盘在左栏还是右栏」：←→ 在两栏之间切，↑↓/Enter 作用于当前栏。
// 只用一个游标不够 —— 右栏有菜单时 Enter 到底是「打开这条」还是「执行这个操作」
// 必须由焦点栏决定，不然同一个键在两个意图间摇摆。
const pane = ref<'list' | 'acts'>('list')
let actSeq = 0 // 与列表同款竞态护栏：只采纳最后一条的菜单

let composing = false
let timer: ReturnType<typeof setTimeout> | null = null
let seq = 0 // 竞态护栏：只采纳最后一次发出的搜索结果

const cur = computed<api.LauncherResult | undefined>(() => items.value[sel.value])

// 图标：无扩展名列表式的逐行去重（与 FileManagerView 同口径）。UWP 条目没有文件
// 实体，取不到图标，用首字母占位而不是塞一个假图标。
const iconCache = reactive<Record<string, string>>({})
const iconPending = new Set<string>()

function iconPath(it: api.LauncherResult): string {
  return it.target || it.path
}

function iconKey(it: api.LauncherResult): string {
  if (it.kind === 'uwp') return '__uwp__'
  return 'p:' + iconPath(it).toLowerCase()
}

function ensureIcon(it: api.LauncherResult) {
  const k = iconKey(it)
  if (it.kind === 'uwp' || k in iconCache || iconPending.has(k)) return
  iconPending.add(k)
  api.FileIcon(iconPath(it), false)
    .then((url) => { iconCache[k] = url || '' })
    .catch(() => { iconCache[k] = '' })
    .finally(() => iconPending.delete(k))
}

function iconOf(it: api.LauncherResult): string {
  return it.kind === 'uwp' ? '' : iconCache[iconKey(it)] || ''
}

// 副标题：应用的 .lnk 只给所在目录（完整 .lnk 名对用户没意义，名字已经在上一行），
// 文件给完整路径。UWP 的 path 是 shell:AppsFolder 动词，取父目录只会得到一串
// 对用户无意义的内部字串，直接标成「商店应用」。
function subOf(it: api.LauncherResult): string {
  if (it.kind === 'uwp') return '商店应用'
  const p = iconPath(it)
  if (it.kind === 'file') return p
  const i = Math.max(p.lastIndexOf('\\'), p.lastIndexOf('/'))
  return i > 0 ? p.slice(0, i) : p
}

function initialOf(it: api.LauncherResult): string {
  return (it.name || '?').trim().charAt(0).toUpperCase()
}

async function runSearch(immediate = false, keepSel = false) {
  if (timer) { clearTimeout(timer); timer = null }
  if (!immediate) {
    timer = setTimeout(() => { timer = null; void runSearch(true) }, 80)
    return
  }
  const my = ++seq
  try {
    const r = await api.LauncherSearch(q.value)
    if (my !== seq) return
    const prevPath = cur.value?.path
    items.value = r
    // keepSel 给后台索引更新用：用户可能正在上下选，列表刷新后停在原处
    // 比跳回第一条更不吓人（越界了就归零，不然选中态会丢）。按路径找回选中项，
    // 因为索引刷新可能插进新条目，光靠下标会跳到别的应用上。
    if (keepSel && prevPath) {
      const i = r.findIndex((x) => x.path === prevPath)
      sel.value = i >= 0 ? i : 0
    } else {
      sel.value = keepSel && sel.value < r.length ? sel.value : 0
    }
    for (const it of r) ensureIcon(it)
    void loadActions()
  } catch { /* 后端还没就绪就保留旧列表，不让输入框闪成空白 */ }
}

async function loadActions() {
  const it = cur.value
  const my = ++actSeq
  if (!it) { actions.value = []; actSel.value = 0; return }
  try {
    const list = await api.LauncherActions(it.path)
    if (my !== actSeq) return
    actions.value = list
    // 换条目后游标归零；原来停在末项，新清单短了就归零（不能指着不存在的项）。
    if (actSel.value >= list.length) {
      actSel.value = 0
      pane.value = 'list'
    }
  } catch {
    if (my !== actSeq) return
    actions.value = []
    actSel.value = 0
    pane.value = 'list'
  }
}

function onInput() {
  err.value = ''
  if (!composing) void runSearch()
}

function onCompositionEnd() {
  composing = false
  onInput()
}

function onKeydown(e: KeyboardEvent) {
  if (e.isComposing || composing) return // 合成期间整条交给 IME
  // Ctrl+数字 = 右栏第 N 项操作（Ctrl+0 是第十项）。必须在 Enter 分支之前拦，
  // 否则 Ctrl+Enter 的提权启动会跟它抢。
  if (e.ctrlKey && !e.shiftKey && !e.altKey && /^[0-9]$/.test(e.key)) {
    e.preventDefault()
    const n = e.key === '0' ? 9 : Number(e.key) - 1
    void runAction(actions.value[n]?.id)
    return
  }
  switch (e.key) {
    case 'ArrowDown':
      e.preventDefault()
      if (pane.value === 'acts') actSel.value = Math.min(actSel.value + 1, Math.max(0, actions.value.length - 1))
      else move(1)
      break
    case 'ArrowUp':
      e.preventDefault()
      if (pane.value === 'acts') actSel.value = Math.max(actSel.value - 1, 0)
      else move(-1)
      break
    // ←→ 在两栏之间切：右栏有菜单时才能进去（没菜单就原地不动）。
    case 'ArrowRight':
      e.preventDefault()
      if (actions.value.length) pane.value = 'acts'
      break
    case 'ArrowLeft':
      e.preventDefault()
      pane.value = 'list'
      break
    case 'Enter':
      // Ctrl+Enter = 以管理员身份启动（UAC 由系统弹）；Shift+Enter = 把这条路径发到
      // 文件管理器左栏定位选中；Alt+Enter = 同上并在右栏预览。IME 拦在上头，
      // 合成期间不会走到这里。焦点在右栏时 Enter 执行选中的操作。
      e.preventDefault()
      if (pane.value === 'acts') void runAction(actions.value[actSel.value]?.id)
      else if (e.shiftKey) void reveal(false)
      else if (e.altKey) void reveal(true)
      else void launch(e.ctrlKey)
      break
    case 'Escape':
      // 后端窗口级绑定与失焦钩子也会收，这里自己再走一遍直连路径，不赌命中。
      e.preventDefault()
      void api.LauncherHide().catch(() => {})
      break
  }
}

function move(d: number) {
  if (!items.value.length) return
  sel.value = (sel.value + d + items.value.length) % items.value.length
  actSel.value = 0
  pane.value = 'list'
  void loadActions()
  nextTick(() => {
    const el = list.value?.children[sel.value]
    el?.scrollIntoView({ block: 'nearest' })
  })
}

function pick(i: number) {
  if (i === sel.value) return
  sel.value = i
  actSel.value = 0
  pane.value = 'list'
  void loadActions()
}

async function launch(elevate = false) {
  const it = cur.value
  if (!it) return
  try {
    await api.LauncherInvoke(it.path, elevate)
  } catch (e) {
    err.value = String(e)
  }
}

// reveal：不启动应用，而是把当前命中项的路径交给主窗口的文件管理器标签。后端会
// 收起启动器、把主窗提到前台，再广播定位事件（Shift+Enter 只选中、Alt+Enter 额外预览）。
async function reveal(preview = false) {
  const it = cur.value
  if (!it) return
  try {
    await api.LauncherReveal(it.path, preview)
  } catch (e) {
    err.value = String(e)
  }
}

// 执行右栏操作。失败原因留在底栏 —— 提权被取消、剪贴板被占用这些都很常见，
// 静默失败会让用户以为点了没反应。
async function runAction(id?: string) {
  const it = cur.value
  if (!it || !id) return
  err.value = ''
  try {
    await api.LauncherRunAction(it.path, id)
  } catch (e) {
    err.value = String(e)
  }
}

function reset() {
  q.value = ''
  err.value = ''
  actSel.value = 0
  pane.value = 'list'
  void runSearch(true)
  // 底部计数跟着每次呼出走：onMounted 那一次很可能落在索引完成之前，
  // 窗口是常驻的，不重拉就会永远停在「0 个应用」。
  api.LauncherStatus().then((v) => { info.value = v }).catch(() => {})
  nextTick(() => box.value?.focus())
}

function onWindowFocus() { box.value?.focus() }

let offShow: (() => void) | null = null
let offIdx: (() => void) | null = null
onMounted(() => {
  offShow = api.onLauncherShow(reset)
  // 后台文件块刷新了（Everything 模式下是呼出时拉的快照，回退态是目录监听发现增删）：
  // 索引已更新，这里静默重查当前输入。
  // keepSel：用户可能正在上下选，列表更新后停在原地更不吓人。
  offIdx = api.onLauncherIndexChanged(() => {
    if (timer) { clearTimeout(timer); timer = null }
    void runSearch(true, true)
    api.LauncherStatus().then((v) => { info.value = v }).catch(() => {})
  })
  api.LauncherStatus().then((v) => { info.value = v }).catch(() => {})
  box.value?.focus()
  window.addEventListener('focus', onWindowFocus)
})
onBeforeUnmount(() => {
  offShow?.()
  offIdx?.()
  window.removeEventListener('focus', onWindowFocus)
  if (timer) clearTimeout(timer)
})
</script>

<template>
  <div class="lk">
    <!-- 搜索条：`>` 是「命令面板」的视觉暗示，放大镜给一个「这是搜索」的落点。
         三栏布局下搜索条不再居中悬浮，而是贴着窗口顶边占满整行。 -->
    <div class="head">
      <span class="prompt">&gt;</span>
      <svg class="mag" viewBox="0 0 24 24" aria-hidden="true">
        <circle cx="10.5" cy="10.5" r="6.5" fill="none" stroke="currentColor" stroke-width="2" />
        <path d="M15.5 15.5 L21 21" stroke="currentColor" stroke-width="2" stroke-linecap="round" />
      </svg>
      <input
        ref="box"
        v-model="q"
        class="search"
        type="text"
        placeholder="搜索应用与文件…"
        spellcheck="false"
        @input="onInput"
        @keydown="onKeydown"
        @compositionstart="composing = true"
        @compositionend="onCompositionEnd"
      />
      <span class="count">{{ info.count }}</span>
    </div>

    <div class="body">
      <!-- 左栏：结果列表。图标 + 主标题 + 副标题（应用给所在目录、文件给全路径）。 -->
      <div ref="list" class="list">
        <div
          v-for="(it, i) in items"
          :key="it.path"
          class="row"
          :class="{ on: i === sel }"
          @mouseenter="pick(i)"
          @click="launch()"
        >
          <span class="ico">
            <img v-if="iconOf(it)" :src="iconOf(it)" alt="" draggable="false" />
            <span v-else class="glyph">{{ initialOf(it) }}</span>
          </span>
          <span class="txt">
            <span class="nm">{{ it.name }}</span>
            <span class="sub">{{ subOf(it) }}</span>
          </span>
        </div>
        <div v-if="!items.length" class="empty">
          <template v-if="info.indexing">正在建立索引…</template>
          <template v-else-if="!info.ready">索引还没就绪，稍后再按一次热键。</template>
          <template v-else-if="q">没有匹配「{{ q }}」的结果。</template>
          <template v-else>没有找到应用，也没搜到文件（开始菜单与桌面是空的？额外目录见设置）。<a class="rb" @click="() => { api.LauncherRebuild().catch(() => {}) }">重建索引</a></template>
        </div>
      </div>

      <!-- 右栏：上「当前项信息」，下「操作菜单」。 -->
      <div class="side">
        <template v-if="cur">
          <div class="info">
            <span class="ico big">
              <img v-if="iconOf(cur)" :src="iconOf(cur)" alt="" draggable="false" />
              <span v-else class="glyph">{{ initialOf(cur) }}</span>
            </span>
            <span class="txt">
              <span class="nm">{{ cur.name }}</span>
              <span class="sub">{{ subOf(cur) }}</span>
            </span>
          </div>

          <div class="acts-head">
            <span>操作</span>
            <span class="acts-n">{{ actions.length }}</span>
          </div>
          <div class="acts">
            <div
              v-for="(a, i) in actions"
              :key="a.id"
              class="act"
              :class="{ on: i === actSel, focus: i === actSel && pane === 'acts' }"
              @mouseenter="actSel = i"
              @click="runAction(a.id)"
            >
              <span class="act-label">{{ a.label }}</span>
              <span class="act-hint">{{ a.hint }}</span>
            </div>
            <div v-if="!actions.length" class="acts-empty">这条没有可用操作</div>
          </div>
        </template>
        <div v-else class="side-empty">选一条结果查看它的操作</div>
      </div>
    </div>

    <div class="foot">
      <span class="hint">↑↓ 选择 · ←→ 操作栏 · Enter 打开 · Ctrl+数字 操作 · Shift+Enter 定位 · Esc 收起</span>
      <span v-if="err" class="fail">{{ err }}</span>
      <span v-else class="backend">{{ info.fileBackend === 'everything' ? 'Everything 索引' : '内置扫描' }} · {{ info.fileCount }} 个文件</span>
    </div>
  </div>
</template>

<style>
/* 无边框窗体：整页就是一块浮起来的深色面板。body 留透明边距不做圆角 ——
   Wails frameless 的圆角要窗口级透明，首版不为此开这个口子。 */
html, body { margin: 0; height: 100%; background: #1e2024; overflow: hidden; }
</style>

<style scoped>
.lk { display: flex; flex-direction: column; height: 100vh; color: #d5d9e0; font: 14px/1.5 "Segoe UI", "Microsoft YaHei", sans-serif; background: #1e2024; }

/* 顶部搜索条 */
.head { display: flex; align-items: center; gap: 9px; padding: 13px 16px; border-bottom: 1px solid #2b2f36; }
.prompt { color: #6f7783; font-size: 17px; font-weight: 600; }
.mag { width: 17px; height: 17px; flex: none; color: #6f7783; }
.search { flex: 1; min-width: 0; background: transparent; border: none; outline: none; color: #eef1f6; font-size: 18px; }
.search::placeholder { color: #5c636e; }
.count { flex: none; color: #5c636e; font-size: 12px; }

/* 三栏主体的左右两片 */
.body { flex: 1; display: flex; min-height: 0; }
.list { flex: 0 0 512px; overflow-y: auto; padding: 6px 8px 10px; border-right: 1px solid #2b2f36; }

.row { display: flex; align-items: center; gap: 10px; padding: 7px 9px; border-radius: 6px; cursor: default; }
.row.on { background: #2f343d; }
.ico { flex: none; width: 26px; height: 26px; display: flex; align-items: center; justify-content: center; }
.ico img { width: 24px; height: 24px; object-fit: contain; }
.ico.big { width: 40px; height: 40px; }
.ico.big img { width: 38px; height: 38px; }
.glyph { width: 24px; height: 24px; border-radius: 5px; background: #3a4049; color: #c7cdd7; font-size: 12px; display: flex; align-items: center; justify-content: center; }
.ico.big .glyph { width: 38px; height: 38px; font-size: 17px; }

.txt { display: flex; flex-direction: column; min-width: 0; }
.nm { font-size: 14.5px; color: #e7eaf0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sub { font-size: 11.5px; color: #79808c; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

.empty { padding: 26px 16px; color: #8a919e; text-align: center; }
.rb { color: #6ea8fe; cursor: pointer; text-decoration: underline; }

/* 右栏 */
.side { flex: 1; min-width: 0; display: flex; flex-direction: column; padding: 10px 12px 6px; }
.info { display: flex; align-items: center; gap: 12px; padding: 4px 2px 12px; border-bottom: 1px solid #2b2f36; }
.acts-head { display: flex; align-items: center; justify-content: space-between; padding: 10px 2px 6px; color: #8a919e; font-size: 12px; }
.acts-n { color: #5c636e; }
.acts { flex: 1; overflow-y: auto; }
.act { display: flex; align-items: center; gap: 10px; padding: 6px 9px; border-radius: 5px; cursor: default; }
/* 参考图里菜单首项本身就带底色（“当前会执行哪一条”随时可见）；焦点真在右栅时
   再多一道描边，键盘用户才知道 Enter 现在作用在哪。 */
.act.on { background: #272b33; }
.act.on.focus { background: #343a44; box-shadow: inset 0 0 0 1px #4a5563; }
.act-label { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 13.5px; color: #dfe3ea; }
.act-hint { flex: none; color: #6b7280; font-size: 11.5px; }
.acts-empty { padding: 14px 4px; color: #6b7280; font-size: 12.5px; }
.side-empty { margin: auto; color: #5c636e; font-size: 12.5px; }

/* 底栏 */
.foot { display: flex; justify-content: space-between; align-items: center; gap: 12px; padding: 6px 14px 9px; color: #5d6470; font-size: 12px; border-top: 1px solid #262a31; }
.hint { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.fail { color: #e07171; max-width: 46%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.backend { flex: none; color: #565d68; }
</style>
