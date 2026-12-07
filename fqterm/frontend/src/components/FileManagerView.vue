<script setup lang="ts">
// Total Commander 式双栏文件管理器标签（launcher 分支，M-x e 呼出）。
//
// 形状照 TC：上方驱动器栏，中间两栏并列、各带路径行 + 可排序表头 + 列表，
// Tab 切栏（活动蓝框 / 非活动橙框），底部状态行。键盘是全功能主路：
// 方向键移动、Enter 打开/进入、Backspace 回上级、Insert 多选、F5 复制 / F6 移动 /
// F7 新建目录 / F8 删除 / F2 重命名 / F3·Space 预览；Ctrl+C / Ctrl+V 在栏内复制文件或目录。
//
// 与 App.vue 的 M-x 键序列框架共存：裸方向键/Tab/Enter/Fn/Insert/Backspace 都不在
// 出厂序列里（那些要 M-x 前缀或 Shift+方向），keyseq 判 pass 放行到这里；输入浮层聚焦
// 时 isTextEditing 为真、这里也让路，所以两条路不打架。
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { Clipboard } from '@wailsio/runtime'
import * as api from '../api'
import { initials, nameMatches } from '../pinyin'

const props = defineProps<{ initialPath?: string; initialPanes?: string[]; initialActive?: number }>()
const emit = defineEmits<{ (e: 'state', s: { panes: string[]; active: number }): void }>()

interface Row {
  name: string
  path: string
  size: number
  mtime: number
  isDir: boolean
  hidden: boolean
  special?: 'up'
}

interface Pane {
  path: string
  rows: Row[]
  allRows: Row[]      // 未过滤的排序实体行（不含 . / ..）；rows 由它 + filter 派生
  filter: string      // 敲字母过滤串（字面或拼音首字母）
  editingPath: boolean // 地址栏原地编辑中
  cursor: number
  anchor: number      // Shift 连续多选的锚点（范围选择从这里算起）
  sel: Set<string>
  sortKey: 'name' | 'ext' | 'size' | 'mtime'
  sortAsc: boolean
  showHidden: boolean
  loading: boolean
  error: string
}

const root = ref<HTMLDivElement | null>(null)
const active = ref(0)
const pathDraft = ref('')      // 地址栏原地编辑的草稿（一次只编一栏）
// 地址栏自动完成：候选住在下拉里，base（最后一个分隔符前的目录）变了才回盘取。
const acOpen = ref(false)
const acItems = ref<{ name: string; isDir: boolean }[]>([])
const acIndex = ref(-1)
let acBase = ''
let acCache: { name: string; isDir: boolean }[] = []
const drives = ref<api.DriveInfo[]>([])
const status = ref('')
/* ---------- 收藏区（全局一份，所有文件管理器标签共用） ---------- */
const favs = ref<api.FMFav[]>([])
const favZone = ref<HTMLDivElement | HTMLDivElement[] | null>(null) // 收藏区容器：拖放命中判定 + 空白处右键
const favHover = ref(false)                     // 内部拖拽正悬在收藏区上
const favMenu = reactive({ show: false, x: 0, y: 0, index: -1 })
// 新增 / 改名共用的对话框：index = -1 是新增，>= 0 是改第几条。
const favDlg = reactive({ show: false, index: -1, name: '', path: '' })
const favNameInput = ref<HTMLInputElement | null>(null)
const plugins = ref<api.PluginTool[]>([])
const pluginsDir = ref('')
const menuOpen = ref(false)
const input = reactive({ show: false, title: '', value: '', kind: '' as '' | 'mkdir' | 'rename', target: '' })
const confirmDel = reactive({ show: false, paths: [] as string[], label: '', permanent: false })
// 复制/移动操作确认：发起前先问一遍；目标已有同名项时列出冲突，确认键升级为「覆盖」。
const confirmOp = reactive({ show: false, kind: '' as '' | 'copy' | 'move', src: [] as string[], dst: '', conflicts: [] as string[] })
// 确认框两按钮的焦点穿梭：默认停取消（防误回车覆盖），Tab/方向键可移到确认。
const opOkBtn = ref<HTMLButtonElement | null>(null)
const opCancelBtn = ref<HTMLButtonElement | null>(null)
const viewer = reactive({ show: false, title: '', text: '', path: '' })
// Ctrl+Q 就地预览：在“另一栏”盖一层渲染区，渲染当前光标项。
const previewOn = ref(false)
const preview = reactive({ kind: '', url: '', text: '', html: '', title: '', busy: false, err: '' })
let previewSeq = 0 // 快速切项时丢弃旧请求，避免旧响应盖新项

function mkPane(path: string): Pane {
  return { path, rows: [], allRows: [], filter: '', editingPath: false, cursor: 0, anchor: 0, sel: new Set(), sortKey: 'name', sortAsc: true, showHidden: false, loading: false, error: '' }
}
const panes = reactive<Pane[]>([mkPane(''), mkPane('')])
const other = computed(() => (active.value === 0 ? 1 : 0))
// 每栏「最后一次请求」代次：同一栏上两个 loadPane 并发时（外部 reveal 抢占挂载初始
// 加载、连发两次定位），只采纳最后发出的那份结果，旧响应回来就丢弃。
const loadGen = [0, 0]
// 每栏当前监听的目录（后端引用计数）；加载成功后随导航换旧挂新。
const watched = ['', '']
// 加载在途时收到外部改动事件先挂票，落地后补发——不抢在途代次（避免盖掉 reveal）。
const pendingRefresh = [false, false]
// 外部 reveal 请求（启动器 Shift/Alt+Enter）进过本栏即置位：onMounted 的默认加载必须
// 让位——FileHome+ListDir 比 reveal 的加载多半晚一跳落地，单靠代次会被它「迟到但赢」。
let revealTaken = false

// 会话快照上报：两栏路径都加载成功后才报（pane.path 只在成功时赋值），
// App.vue 收后防抖落盘 fmstate.json，下次启动还原标签/双栏。
watch([() => panes[0].path, () => panes[1].path, active], () => {
  if (panes[0].path && panes[1].path) emit('state', { panes: [panes[0].path, panes[1].path], active: active.value })
})

/* ---------- 路径工具 ---------- */

function atRoot(p: string): boolean {
  const q = p.replace(/[\\/]+$/, '')
  if (/^[A-Za-z]:$/.test(q)) return true
  return q === ''
}

function parentOf(p: string): string {
  // 虚拟路径（压缩包内）：包根退回压缩包所在的真实目录，包内砍末段、砍空回包根。
  const vi = p.indexOf('::')
  if (vi >= 0) {
    const arc = p.slice(0, vi)
    const inner = p.slice(vi + 2).replace(/[\\/]+$/, '')
    if (!inner) return parentOf(arc)
    const j = Math.max(inner.lastIndexOf('\\'), inner.lastIndexOf('/'))
    return arc + '::' + (j >= 0 ? inner.slice(0, j) : '')
  }
  if (atRoot(p)) return p
  const q = p.replace(/[\\/]+$/, '')
  const i = Math.max(q.lastIndexOf('\\'), q.lastIndexOf('/'))
  const sep = i >= 0 && q[i] === '\\' ? '\\' : '/'
  if (i <= 0) {
    const dm = q.match(/^([A-Za-z]:)/)
    return dm ? dm[1] + '\\' : sep
  }
  const base = q.slice(0, i)
  if (/^[A-Za-z]:$/.test(base)) return base + '\\'
  if (base === '') return sep
  return base
}

function joinPath(dir: string, name: string): string {
  if (/[\\:]$/.test(dir)) return dir + name
  return dir + '\\' + name // 展示无妨，后端按 OS 解析；实际新建都传绝对全路径
}

/* ---------- 加载与排序 ---------- */

function extOf(name: string): string {
  const i = name.lastIndexOf('.')
  return i > 0 ? name.slice(i + 1).toLowerCase() : ''
}

function sortRows(list: Row[], pane: Pane): Row[] {
  const dirs = list.filter((r) => r.isDir)
  const files = list.filter((r) => !r.isDir)
  const cmp = (a: Row, b: Row): number => {
    let d = 0
    switch (pane.sortKey) {
      case 'name': d = a.name.localeCompare(b.name, 'zh'); break
      case 'ext': d = extOf(a.name).localeCompare(extOf(b.name)) || a.name.localeCompare(b.name, 'zh'); break
      case 'size': d = a.size - b.size; break
      case 'mtime': d = a.mtime - b.mtime; break
    }
    return pane.sortAsc ? d : -d
  }
  dirs.sort(cmp)
  files.sort(cmp)
  return [...dirs, ...files]
}

async function loadPane(idx: number, path: string, keepName = '') {
  const pane = panes[idx]
  const gen = ++loadGen[idx] // 本次是该栏最新一轮；在途期间别人再发，旧结果回来不落地
  pane.loading = true
  pane.error = ''
  try {
    const entries = await api.FileListDir(path)
    if (gen !== loadGen[idx]) return // 在途期间该栏已有更新的加载，旧目录不许盖回
    const real: Row[] = entries
      .filter((e) => pane.showHidden || !e.hidden)
      .map((e) => ({ name: e.name, path: e.path, size: e.size, mtime: e.mtime, isDir: e.isDir, hidden: e.hidden }))
    pane.path = path
    syncWatch(idx, path)
    pane.allRows = sortRows(real, pane)
    pane.filter = ''
    applyFilter(pane)
    pane.sel = new Set()
    // 尽量把光标停回原来在看的那一项（切栏 / 刷新后位置不飘）。
    let ci = 0
    if (keepName) {
      const found = pane.rows.findIndex((r) => r.name === keepName)
      if (found >= 0) ci = found
    }
    pane.cursor = ci
    pane.anchor = ci
  } catch (e: any) {
    if (gen !== loadGen[idx]) return // 过期请求的失败也不写错误/状态
    pane.error = String(e?.message || e)
    status.value = pane.error
  } finally {
    if (gen === loadGen[idx]) {
      pane.loading = false
      if (idx === active.value) scrollCursor()
      if (pendingRefresh[idx]) {
        pendingRefresh[idx] = false
        void autoRefresh(idx)
      }
    }
  }
}

// 图标列：系统图标走后端 SHGetFileInfo 抠，回 base64 PNG data URL。一个目录动辄上千行，
// 逐行去要会有大量重复——按「图标身份」去重：目录共用一张、exe/lnk 这类自带图标的按
// 全路径各一张、其余按扩展名共用（与后端 fileIconKey 同口径）。iconCache 存 key→URL，
// 命中或已在途就不再发；拿不到也写空串，避免坏路径反复重试。
const perFileIconExts = new Set(['.exe', '.lnk', '.ico', '.dll', '.cpl', '.msc', '.scr', '.ocx', '.drv'])
const iconCache = reactive<Record<string, string>>({})
const iconPending = new Set<string>()

function iconKey(row: Row): string {
  if (row.isDir) return '__dir__'
  const dot = row.name.lastIndexOf('.')
  const ext = dot >= 0 ? row.name.slice(dot).toLowerCase() : ''
  if (perFileIconExts.has(ext) && !row.path.includes('::')) return 'path:' + row.path.toLowerCase()
  return 'ext:' + ext
}

function ensureIcon(row: Row) {
  const k = iconKey(row)
  if (k in iconCache || iconPending.has(k)) return
  iconPending.add(k)
  api.FileIcon(row.path, row.isDir)
    .then((url) => { iconCache[k] = url || '' })
    .catch(() => { iconCache[k] = '' })
    .finally(() => iconPending.delete(k))
}

function ensureIcons(rows: Row[]) {
  for (const r of rows) ensureIcon(r)
}

// 由 allRows + filter 派生当前可见的 rows：无过滤时带 .. 上级头（非根目录时），过滤时只留命中实体行。
// rows 仍是唯一的光标/选择索引基准，所以下游 moveCursor/activate 等一律不必改。
function applyFilter(pane: Pane) {
  if (pane.filter) {
    pane.rows = pane.allRows.filter((r) => nameMatches(r.name, pane.filter))
  } else {
    const head: Row[] = []
    if (!atRoot(pane.path)) head.push({ name: '..', path: parentOf(pane.path), size: 0, mtime: 0, isDir: true, hidden: false, special: 'up' })
    pane.rows = [...head, ...pane.allRows]
  }
  if (pane.cursor >= pane.rows.length) pane.cursor = Math.max(0, pane.rows.length - 1)
  ensureIcons(pane.rows) // 图标列：可见行去重后按需向后端要
}

// 敲字母过滤：改串后重派 rows，光标归到首个命中项。
function setFilter(pane: Pane, q: string) {
  pane.filter = q
  applyFilter(pane)
  pane.cursor = 0
  scrollCursor()
}

// Esc 取消过滤时保留当前实体项；完整列表前面多了 . / ..，必须按路径重新定位，
// 不能沿用过滤结果的索引，也不能像普通改过滤串那样把光标归零。
function clearFilter(pane: Pane) {
  const keepPath = pane.rows[pane.cursor]?.path || ''
  pane.filter = ''
  applyFilter(pane)
  const found = keepPath ? pane.rows.findIndex((r) => r.path === keepPath) : -1
  pane.cursor = found >= 0 ? found : 0
  pane.anchor = pane.cursor
  scrollCursor()
  root.value?.focus()
}

function reloadActive() {
  const p = panes[active.value]
  return loadPane(active.value, p.path, p.rows[p.cursor]?.name || '')
}

// 目录监听：加载成功后登记新目录兴趣、退掉旧目录（后端引用计数，
// 同目录两栏只监听一份）；虚拟路径（压缩包内）不监听。
function syncWatch(idx: number, path: string) {
  const old = watched[idx]
  if (old === path) return
  if (old) void api.FileUnwatchDir(old)
  watched[idx] = path.includes('::') ? '' : path
  if (watched[idx]) void api.FileWatchDir(watched[idx])
}

// 外部改动自动刷新：等价 F5，但保留选区（loadPane 本身会清 sel）。
async function autoRefresh(idx: number) {
  const pane = panes[idx]
  const keep = pane.rows[pane.cursor]?.name || ''
  const oldSel = new Set(pane.sel)
  await loadPane(idx, pane.path, keep)
  if (oldSel.size) pane.sel = new Set(pane.rows.filter((r) => !r.special && oldSel.has(r.path)).map((r) => r.path))
}

function onDirChanged(path: string) {
  for (let i = 0; i < 2; i++) {
    if (panes[i].path !== path) continue
    if (panes[i].loading) pendingRefresh[i] = true
    else void autoRefresh(i)
  }
}
let offDirChanged: (() => void) | null = null

function resort(pane: Pane) {
  const keep = pane.rows[pane.cursor]?.name || ''
  pane.allRows = sortRows(pane.allRows, pane)
  applyFilter(pane)
  const found = keep ? pane.rows.findIndex((r) => r.name === keep) : -1
  pane.cursor = found >= 0 ? found : 0
  scrollCursor()
}

// 点表头：先切到那一栏再排序；同列翻转升降序，换列默认升序。数据已在内存，不必回盘。
function sortKeyBy(idx: number, key: Pane['sortKey']) {
  active.value = idx
  const pane = panes[idx]
  if (pane.sortKey === key) pane.sortAsc = !pane.sortAsc
  else { pane.sortKey = key; pane.sortAsc = true }
  resort(pane)
  root.value?.focus()
}

function switchPaneTo(idx: number) {
  active.value = idx
  root.value?.focus()
  scrollCursor()
}

// 点栏空白 / 点行：模板里不能写 if 语句，逻辑挪到脚本。
// 点某栏先把活动切过去；点行时同时把该栏光标移到被点的行。
function paneClick(idx: number) {
  if (idx !== active.value) switchPaneTo(idx)
}

function rowClick(idx: number, ri: number, e?: MouseEvent) {
  if (swallowClick) {
    swallowClick = false
    return // 拖拽收尾的 click 不扰选区
  }
  const pane = panes[idx]
  if (e?.ctrlKey || e?.metaKey) {
    // Ctrl/⌘ + 左键：不连续多选，把这一项加入/移出选区，不影响其它已选项。
    const r = pane.rows[ri]
    if (r && !r.special) {
      if (pane.sel.has(r.path)) pane.sel.delete(r.path)
      else pane.sel.add(r.path)
    }
    pane.cursor = ri
    pane.anchor = ri
  } else if (e?.shiftKey) {
    // Shift + 左键：从锚点到点中的行连续多选。
    pane.cursor = ri
    selectRange(pane, pane.anchor, ri)
  } else {
    // 普通点击（修饰键已放开）：取消多选，光标/锚点落到该行。
    pane.sel.clear()
    pane.cursor = ri
    pane.anchor = ri
  }
  if (idx !== active.value) switchPaneTo(idx)
}

/* ---------- 出站拖拽（行拖给 Explorer 等外部应用） ---------- */
// 左键按住行 + 移动超阈 → 进入「内部拖拽」：鼠标还在文件管理器里时由组件自己跟，
// 这样才能落到收藏区（OLE 一启动鼠标就被系统接管，组件内再也收不到事件）。
// 鼠标移出文件管理器边界才交后端 OLE DoDragDrop（CF_HDROP）拖给外部应用。
// 结束后吞一次 click，避免扰选区。
let dragCand: { idx: number; ri: number; x: number; y: number } | null = null
let dragBusy = false
let swallowClick = false
interface DragItem { path: string; name: string; isDir: boolean }
let innerDrag: { items: DragItem[] } | null = null
const dragGhost = reactive({ show: false, x: 0, y: 0, label: '' })

function rowMouseDown(idx: number, ri: number, e: MouseEvent) {
  if (e.button !== 0 || e.ctrlKey || e.shiftKey || e.metaKey) return
  const r = panes[idx].rows[ri]
  if (!r || r.special) return
  dragCand = { idx, ri, x: e.clientX, y: e.clientY }
}

function inRect(el: HTMLElement | null, x: number, y: number): boolean {
  if (!el) return false
  const r = el.getBoundingClientRect()
  return x >= r.left && x <= r.right && y >= r.top && y <= r.bottom
}

// 收藏区在 <template v-for> 里，编译器给它的 ref 打了 ref_for（产物里是
// ref_for:!0），运行时拿到的是数组——vue-tsc 不感知 ref_for，类型看着仍是单个元素，
// 直接 .getBoundingClientRect() 会抛 TypeError，把 mousemove/mouseup 的后半截全吞掉。
// 这里统一取第一个。
function favZoneEl(): HTMLElement | null {
  const v = favZone.value
  if (Array.isArray(v)) return v[0] ?? null
  return v ?? null
}

function startOleDrag(items: DragItem[]) {
  dragBusy = true
  swallowClick = true
  void api
    .FileDragPaths(items.map((i) => i.path))
    .catch((err) => {
      status.value = String(err?.message || err)
    })
    .finally(() => {
      dragBusy = false
      setTimeout(() => {
        swallowClick = false
      }, 0)
    })
}

function onWinMouseMove(e: MouseEvent) {
  if (innerDrag) {
    dragGhost.x = e.clientX
    dragGhost.y = e.clientY
    favHover.value = inRect(favZoneEl(), e.clientX, e.clientY)
    if (!inRect(root.value, e.clientX, e.clientY)) {
      // 拖出文件管理器 → 交给后端 OLE（只有外部应用那一侧才接得住）。
      const items = innerDrag.items
      innerDrag = null
      dragGhost.show = false
      favHover.value = false
      startOleDrag(items)
    }
    return
  }
  if (!dragCand || dragBusy) return
  if (Math.abs(e.clientX - dragCand.x) < 6 && Math.abs(e.clientY - dragCand.y) < 6) return
  const { idx, ri } = dragCand
  dragCand = null
  const pane = panes[idx]
  const r = pane.rows[ri]
  if (!r || r.special) return
  let items: DragItem[]
  if (pane.sel.has(r.path) && pane.sel.size > 0) {
    // 拖已选中的行 → 拖整个选区；否则只拖这行并选中它。
    items = pane.rows.filter((x) => !x.special && pane.sel.has(x.path)).map((x) => ({ path: x.path, name: x.name, isDir: x.isDir }))
  } else {
    items = [{ path: r.path, name: r.name, isDir: r.isDir }]
    pane.sel = new Set([r.path])
    pane.cursor = ri
    pane.anchor = ri
  }
  if (idx !== active.value) switchPaneTo(idx)
  swallowClick = true
  innerDrag = { items }
  dragGhost.show = true
  dragGhost.x = e.clientX
  dragGhost.y = e.clientY
  dragGhost.label = items.length > 1 ? `${items.length} 项` : items[0].name
  favHover.value = inRect(favZoneEl(), e.clientX, e.clientY)
}

function onWinMouseUp(e: MouseEvent) {
  dragCand = null
  if (!innerDrag) return
  const items = innerDrag.items
  // 先收尾再判命中：命中判定万一出错，也不能把 ghost 和 innerDrag 留在屏幕上
  // （上一次就是因为先算 hit 抛错，才出现“拖过去没反应 + 残影”）。
  innerDrag = null
  dragGhost.show = false
  favHover.value = false
  if (inRect(favZoneEl(), e.clientX, e.clientY)) void addFavsByDrop(items)
  setTimeout(() => {
    swallowClick = false
  }, 0)
}

// 隐藏档切换：连带动作放进脚本，模板里只留一个调用。
function toggleHidden() {
  const p = panes[active.value]
  p.showHidden = !p.showHidden
  reloadActive()
}

// 盘符显示去掉尾随反斜杠（"C:\\" → "C:"）。
function driveLetter(d: api.DriveInfo): string {
  return d.root.replace(/[\\/]+$/, '')
}

/* ---------- 光标 / 选择 ---------- */

function curRow(pane: Pane): Row | null {
  return pane.rows[pane.cursor] ?? null
}

function selectedPaths(pane: Pane): string[] {
  const real = pane.rows.filter((r) => !r.special && pane.sel.has(r.path)).map((r) => r.path)
  if (real.length) return real
  const c = curRow(pane)
  return c && !c.special ? [c.path] : []
}

function moveCursor(d: number, keepSel = false) {
  const pane = panes[active.value]
  if (!pane.rows.length) return
  pane.cursor = Math.max(0, Math.min(pane.rows.length - 1, pane.cursor + d))
  pane.anchor = pane.cursor
  if (!keepSel) pane.sel.clear() // 放开修饰键后的普通移动/翻页取消多选（Insert 逐个累加除外）
  scrollCursor()
}

// 选中 [from,to] 闭区间内的实体行（跳过 . / ..）；作为 Shift 连续多选的原子操作。
function selectRange(pane: Pane, from: number, to: number) {
  pane.sel.clear()
  const a = Math.max(0, Math.min(from, to))
  const b = Math.min(pane.rows.length - 1, Math.max(from, to))
  for (let i = a; i <= b; i++) {
    const r = pane.rows[i]
    if (r && !r.special) pane.sel.add(r.path)
  }
}

// Shift + 方向键：移动光标但锚点不动，从锚点到新光标连续选中。
function moveCursorExt(d: number) {
  const pane = panes[active.value]
  if (!pane.rows.length) return
  pane.cursor = Math.max(0, Math.min(pane.rows.length - 1, pane.cursor + d))
  selectRange(pane, pane.anchor, pane.cursor)
  scrollCursor()
}

function scrollCursor() {
  nextTick(() => {
    const el = root.value?.querySelector(`#fm-row-${active.value}-${panes[active.value].cursor}`)
    el?.scrollIntoView({ block: 'nearest' })
  })
}

function toggleSelect() {
  const pane = panes[active.value]
  const r = curRow(pane)
  if (!r || r.special) return
  if (pane.sel.has(r.path)) pane.sel.delete(r.path)
  else pane.sel.add(r.path)
  moveCursor(1, true)
}

function selectAll() {
  const pane = panes[active.value]
  if (pane.sel.size) { pane.sel.clear(); return }
  for (const r of pane.rows) if (!r.special) pane.sel.add(r.path)
}

/* ---------- 导航动作 ---------- */

function activate(row: Row | null) {
  if (!row) return
  if (row.special === 'up') { void loadPane(active.value, row.path, ''); return }
  if (row.isDir) { void loadPane(active.value, row.path, ''); return }
  // 压缩包：Enter 不交系统打开，而是进包根（虚拟路径，后端 ListDir 认 "::"）。
  if (/\.(zip|7z|rar|tar|tgz|tbz2|tar\.gz|tar\.bz2)$/i.test(row.name)) {
    void loadPane(active.value, row.path + '::', '')
    return
  }
  void api.FileOpenPath(row.path).catch((e) => { status.value = String(e?.message || e) })
}

function goUp() {
  const pane = panes[active.value]
  if (atRoot(pane.path)) return
  void loadPane(active.value, parentOf(pane.path), '')
}

async function goHome() {
  const home = await api.FileHome().catch(() => props.initialPath || '')
  void loadPane(active.value, home || props.initialPath || '', '')
}

function switchPane() {
  active.value = other.value
  root.value?.focus()
  scrollCursor()
}

/* ---------- 文件操作 ---------- */

// 文件管理器内部剪贴板：Ctrl+C 把选区（文件 + 目录）存在这里，Ctrl+V 再复制到活动栏
// 当前目录。与系统剪贴板分工：内部剪贴板只在本组件内有效、能带目录；系统剪贴板
// （CF_HDROP）仍只在全是文件时写，供编辑器 Ctrl+V 收成附件。
const fmClip = ref<string[]>([])

// Ctrl+C：① 存进内部剪贴板（文件、目录都行）；② 全是文件时另写系统剪贴板（CF_HDROP），
// 编辑器 Ctrl+V 可直接收成附件。带目录时跳过系统剪贴板——附件流程只认文件。
async function copySelectedFiles() {
  const pane = panes[active.value]
  const paths = selectedPaths(pane)
  if (!paths.length) { status.value = '当前没有可复制的文件'; return }
  const rows = pane.rows.filter((r) => !r.special && paths.includes(r.path))
  if (rows.some((r) => r.path.includes('::'))) { status.value = '压缩包内的文件请先解压再复制'; return }
  fmClip.value = paths
  if (rows.some((r) => r.isDir)) {
    status.value = `已复制 ${paths.length} 项到文件管理器剪贴板，切到目标栏 Ctrl+V 粘贴`
    return
  }
  try {
    await api.CopyFilesToClipboard(paths)
    status.value = `已复制 ${paths.length} 个文件；可在文件管理器 Ctrl+V 粘贴，或在编辑器 Ctrl+V 粘贴为附件`
  } catch (e: any) {
    status.value = `已存入文件管理器剪贴板，但写系统剪贴板失败：${e?.message || e}`
  }
}

// Ctrl+V：把内部剪贴板里的项复制到活动栏当前目录。与 F5 同一条任务通道（同样预检冲突、
// 同样弹确认框），区别只在于源是剪贴板、目标是活动栏自己而不是另一栏。
async function pasteClipboard() {
  if (!fmClip.value.length) { status.value = '剪贴板为空：先选中要复制的项按 Ctrl+C'; return }
  const dst = panes[active.value].path
  if (dst.includes('::')) { status.value = '不能粘贴进压缩包内，请先切到实体目录'; return }
  // 目录拷进它自己或子目录会无限递归：后端会拦，这里先给明确提示，免得多弹一次确认。
  const norm = (s: string) => s.toLowerCase().replace(/[\\/]+$/, '')
  const ld = norm(dst)
  for (const s of fmClip.value) {
    const ls = norm(s)
    if (ld === ls || ld.startsWith(ls + '\\') || ld.startsWith(ls + '/')) {
      status.value = '不能把目录复制到它自己或它的子目录里'
      return
    }
  }
  await askOp('copy', fmClip.value, dst)
}

async function doCopy() {
  await askOp('copy')
}

async function doMove() {
  await askOp('move')
}

// 操作确认：先预检目标同名冲突（后端 Conflicts），再弹确认框；
// 有冲突时列出名单、确认键变「覆盖并复制/移动」，无冲突才是普通确认。
// 不传参时就是 F5/F6 的老语义（活动栏选区 → 另一栏）；Ctrl+V 粘贴传自己的源与目标。
async function askOp(kind: 'copy' | 'move', srcOverride?: string[], dstOverride?: string) {
  const src = srcOverride ?? selectedPaths(panes[active.value])
  const dst = dstOverride ?? panes[other.value].path
  if (!src.length) return
  let conflicts: string[] = []
  try { conflicts = (await api.FileConflicts(src, dst)) || [] } catch { /* 预检失败不拦操作，StartTask 还会再校验 */ }
  confirmOp.kind = kind
  confirmOp.src = src
  confirmOp.dst = dst
  confirmOp.conflicts = conflicts
  confirmOp.show = true
  nextTick(() => opCancelBtn.value?.focus())
}

async function commitOp() {
  const { kind, src, dst } = confirmOp
  closeOp()
  if (kind) await startFileTask(kind, src, dst)
}

function closeOp() {
  confirmOp.show = false
  confirmOp.kind = ''
  confirmOp.src = []
  confirmOp.dst = ''
  confirmOp.conflicts = []
  root.value?.focus()
}

/* ---------- 异步文件任务：模态进度对话框 / 栏内浮动进度条 ---------- */
// 发起即弹模态对话框独占主窗口；点「后台运行」（或 Esc）最小化成发起栏
// 左下角的浮动条，主窗口照常操作。多个后台任务自底向上堆叠，完成显示
// 成功 2 秒后自动消失，上方条下移补位（bottom 定位 + CSS 过渡）。
interface TaskView extends api.FileTask { paneIdx: number }
const tasks = reactive<TaskView[]>([])
const modalTaskId = ref('')
const modalTask = computed(() => tasks.find((t) => t.id === modalTaskId.value) || null)
let offTask: (() => void) | null = null
const taskTimers = new Map<string, number>()

// 后端 StartTask 是「先起 goroutine 再返回任务号」，小文件（乃至源不存在直接报错）会在前端
// await 回来、把任务 push 进 tasks 之前就把终态帧发完；onTaskEvent 那时还找不到任务号，事件
// 一丢界面就永远停在「准备中… / 0 B」。这里给尚未登记的任务号留个暂存池，push 时补放最新一帧。
// 别的文件管理器标签发起的任务也会落进来，靠 TTL 顺手清掉，不攒成垃圾。
const pendingTaskEvents = new Map<string, { snap: api.FileTask; at: number }>()
const PENDING_TASK_TTL = 30000

function stashTaskEvent(d: api.FileTask) {
  const now = Date.now()
  pendingTaskEvents.set(d.id, { snap: d, at: now })
  for (const [id, e] of pendingTaskEvents) {
    if (now - e.at > PENDING_TASK_TTL) pendingTaskEvents.delete(id)
  }
}

const TASK_KIND_LABEL: Record<string, string> = { copy: '复制', move: '移动', delete: '永久删除', recycle: '删除' }

function taskLabel(t: TaskView): string {
  const k = TASK_KIND_LABEL[t.kind] || t.kind
  return t.dst ? `${k} ${t.items} 项 → ${t.dst}` : `${k} ${t.items} 项`
}

function taskPct(t: TaskView): number {
  if (t.totalBytes > 0) return Math.min(100, (t.doneBytes / t.totalBytes) * 100)
  return t.state === 'running' ? 0 : 100
}

function taskStateText(t: TaskView): string {
  if (t.state === 'done') return '已完成'
  if (t.state === 'cancelled') return '已取消'
  if (t.state === 'error') return '失败'
  return t.curName || '准备中…'
}

function fmtBytes(n: number): string {
  if (n < 1024) return `${n} B`
  if (n < 1048576) return `${(n / 1024).toFixed(1)} K`
  if (n < 1073741824) return `${(n / 1048576).toFixed(1)} M`
  return `${(n / 1073741824).toFixed(2)} G`
}

// 某栏的后台浮动条（模态中的那条不重复显示）；数组序即发起序，底条在前。
function bgTasksFor(idx: number): TaskView[] {
  return tasks.filter((t) => t.paneIdx === idx && t.id !== modalTaskId.value)
}

async function startFileTask(kind: string, src: string[], dst: string) {
  try {
    const id = await api.FileStartTask(kind, src, dst)
    tasks.push({ id, kind, state: 'running', items: src.length, dst, totalBytes: 0, doneBytes: 0, curName: '', error: '', paneIdx: active.value })
    modalTaskId.value = id
    // 任务号回来之前后端可能已经把进度/终态帧发完了，补放暂存的那一帧（见 pendingTaskEvents）。
    const stashed = pendingTaskEvents.get(id)
    if (stashed) {
      pendingTaskEvents.delete(id)
      onTaskEvent(stashed.snap)
    }
  } catch (e: any) { status.value = String(e?.message || e) }
}

function removeTask(id: string) {
  const timer = taskTimers.get(id)
  if (timer) { clearTimeout(timer); taskTimers.delete(id) }
  const i = tasks.findIndex((t) => t.id === id)
  if (i >= 0) tasks.splice(i, 1)
}

// 终态后的延时消失：浮动条显示成功 2 秒再收；期间被点开成模态则不收了。
function scheduleTaskFade(id: string) {
  if (taskTimers.has(id)) return
  taskTimers.set(id, window.setTimeout(() => {
    taskTimers.delete(id)
    if (modalTaskId.value !== id) removeTask(id)
  }, 2000))
}

function onTaskEvent(d: api.FileTask) {
  const t = tasks.find((x) => x.id === d.id)
  if (!t) { stashTaskEvent(d); return } // 多半是本实例刚发起、任务号还没登记回来；先存着，别丢终态帧
  Object.assign(t, d)
  if (d.state === 'running') return
  // 终态：两栏都刷（拷贝/移动改两边，删除也可能两栏同目录）。
  void Promise.all([reloadPaneKeep(0), reloadPaneKeep(1)])
  status.value = `${taskLabel(t)}：${taskStateText(t)}`
  if (d.state === 'error') return // 错误留在条/模态里，点开看详情，不自动收
  if (modalTaskId.value === d.id) {
    // 模态中的成功/取消：同样显示 2 秒后自动关。
    const timer = window.setTimeout(() => {
      taskTimers.delete(d.id)
      if (modalTaskId.value === d.id) { modalTaskId.value = ''; removeTask(d.id); root.value?.focus() }
    }, 2000)
    taskTimers.set(d.id, timer)
  } else {
    scheduleTaskFade(d.id)
  }
}

// 模态「后台运行」/ Esc：不碰任务本身，只是把显示换成浮动条。
function minimizeModalTask() {
  modalTaskId.value = ''
  root.value?.focus()
}

// 模态「关闭」（终态才出现）：运行中的任务只能取消或转后台，不能一关了之。
function closeModalTask() {
  const id = modalTaskId.value
  modalTaskId.value = ''
  const t = tasks.find((x) => x.id === id)
  if (t && t.state !== 'running') removeTask(id)
  root.value?.focus()
}

function cancelModalTask() {
  if (modalTask.value) void api.FileCancelTask(modalTask.value.id).catch(() => {})
}

async function reloadPaneKeep(idx: number) {
  const p = panes[idx]
  await loadPane(idx, p.path, p.rows[p.cursor]?.name || '')
}

function askMkdir() {
  input.show = true
  input.kind = 'mkdir'
  input.title = '新建目录（在当前活动栏）'
  input.value = '新建文件夹'
  input.target = panes[active.value].path
  nextTick(() => root.value?.querySelector<HTMLElement>('.dlg-input')?.focus())
}

function askRename() {
  const r = curRow(panes[active.value])
  if (!r || r.special) return
  input.show = true
  input.kind = 'rename'
  input.title = `重命名：${r.name}`
  input.value = r.name
  input.target = r.path
  nextTick(() => root.value?.querySelector<HTMLElement>('.dlg-input')?.focus())
}

// 地址栏原地编辑（M-x d 与双击 pathbar 都走这里）：把该栏 pathbar 换成一个内联
// 输入框，聚焦并全选。带自动完成下拉（见下）。Enter 提交跳转、Esc 取消、失焦也提交。
function startPathEdit(idx: number) {
  active.value = idx
  panes[idx].editingPath = true
  pathDraft.value = panes[idx].path
  acBase = ''
  acItems.value = []
  acIndex.value = -1
  acOpen.value = false
  nextTick(() => {
    const el = root.value?.querySelector<HTMLInputElement>(`#fm-path-${idx}`)
    el?.focus()
    el?.select()
    void refreshAc()
  })
}

// 用户在地址栏敲的裸盘符（"F:"）在 Windows 上指的是「该盘上次记住的当前目录」而非盘根，
// 换盘符时会被解析到意料之外的目录、地址栏显示也与真实内容对不上（甚至报错使路径停在旧盘）。
// 提交前统一补成 "F:\\"，落到真正的盘根。（只处理纯盘符；带路径的 "F:\\x" 不动。）
function normalizeTypedPath(p: string): string {
  const q = p.trim()
  return /^[A-Za-z]:$/.test(q) ? q + '\\' : q
}

function commitPathEdit(idx: number) {
  const pane = panes[idx]
  if (!pane.editingPath) return // Enter 后紧接的 blur 不重复提交
  const val = normalizeTypedPath(pathDraft.value)
  pane.editingPath = false
  acOpen.value = false
  if (val && val !== pane.path) void loadPane(idx, val, '')
  root.value?.focus()
}

function cancelPathEdit(idx: number) {
  panes[idx].editingPath = false
  acOpen.value = false
  root.value?.focus()
}

/* ---------- 地址栏自动完成 ---------- */

// 把草稿拆成 base（最后一个分隔符前、含分隔符）+ frag（正在敲的末段）。
// 无分隔符时 base 为空串，FileListDir('') 回主目录，故光敲名字也能补全主目录内容。
function splitBase(draft: string): { base: string; frag: string; sep: string } {
  let idx = -1
  for (let i = draft.length - 1; i >= 0; i--) {
    const c = draft[i]
    if (c === '\\' || c === '/') { idx = i; break }
  }
  // 虚拟路径："::" 后还没有分隔符时，base 收到 "::" 为止（含），
  // 不跨界落进压缩包所在的真实目录。
  const vi = draft.indexOf('::')
  if (vi >= 0 && idx < vi + 2) idx = vi + 1
  const sep = idx >= 0 && draft[idx] === '/' ? '/' : '\\'
  const base = idx >= 0 ? draft.slice(0, idx + 1) : ''
  const frag = idx >= 0 ? draft.slice(idx + 1) : draft
  return { base, frag, sep }
}

// 根据当前草稿刷新候选：base 变了才回盘取目录（否则只重过滤缓存），frag 用字面/拼音首字母前缀筛。
async function refreshAc() {
  const { base, frag } = splitBase(pathDraft.value)
  if (base !== acBase) {
    acBase = base
    let entries: api.FileEntry[] = []
    try { entries = await api.FileListDir(base) } catch { entries = [] }
    // 取盘期间草稿又改了（base 已不是本次）→ 丢弃过期结果。
    if (splitBase(pathDraft.value).base !== base) return
    acCache = entries.filter((e) => !e.hidden).map((e) => ({ name: e.name, isDir: e.isDir }))
  }
  const lf = frag.toLowerCase()
  acItems.value = lf
    ? acCache.filter((e) => e.name.toLowerCase().startsWith(lf) || initials(e.name).toLowerCase().startsWith(lf)).slice(0, 40)
    : acCache.slice(0, 40)
  acIndex.value = acItems.value.length ? 0 : -1
  acOpen.value = acItems.value.length > 0
}

function onPathInput(e: Event) {
  pathDraft.value = (e.target as HTMLInputElement).value
  void refreshAc()
}

function moveAc(d: number) {
  if (!acOpen.value || !acItems.value.length) return
  const n = acItems.value.length
  acIndex.value = (acIndex.value + d + n) % n
}

// 采纳高亮候选：目录则补全并追加分隔符、停在编辑态继续往里选；文件补全后由用户再按 Enter 跳转。
function acceptAc(idx: number) {
  if (!acOpen.value || acIndex.value < 0) return
  const item = acItems.value[acIndex.value]
  if (!item) return
  const { base, sep } = splitBase(pathDraft.value)
  pathDraft.value = base + item.name + (item.isDir ? sep : '')
  acBase = ''
  void refreshAc()
  const el = root.value?.querySelector<HTMLInputElement>(`#fm-path-${idx}`)
  el?.focus()
}

function onPathEnter(idx: number) {
  // Enter 永远跳转到地址栏当前路径（哪怕下拉开着、首项已高亮）；补全只用 Tab / 点候选。
  // 否则像 f:\down\ 这种“已是完整目录”的输入会被误当成去采纳第一条候选。
  commitPathEdit(idx)
}

function onPathEsc(idx: number) {
  if (acOpen.value) { acOpen.value = false; return }
  cancelPathEdit(idx)
}

async function commitInput() {
  const val = input.value.trim()
  if (!val) { closeInput(); return }
  try {
    if (input.kind === 'mkdir') {
      await api.FileMkdir(joinPath(input.target, val))
      status.value = `已新建目录：${val}`
      await reloadPaneKeep(active.value)
    } else if (input.kind === 'rename') {
      const dir = parentOf(input.target)
      const newPath = joinPath(dir, val)
      await api.FileRename(input.target, newPath)
      status.value = `已重命名 → ${val}`
      await reloadPaneKeep(active.value)
    }
  } catch (e: any) { status.value = String(e?.message || e) }
  closeInput()
}

function closeInput() {
  input.show = false
  input.kind = ''
  input.value = ''
  input.target = ''
  root.value?.focus()
}

function askDelete(permanent = false) {
  const paths = selectedPaths(panes[active.value])
  if (!paths.length) return
  confirmDel.paths = paths
  confirmDel.label = paths.length === 1 ? paths[0] : `${paths.length} 项`
  confirmDel.permanent = permanent
  confirmDel.show = true
}

async function commitDelete() {
  const paths = confirmDel.paths
  const permanent = confirmDel.permanent
  confirmDel.show = false
  confirmDel.paths = []
  root.value?.focus()
  // Del → 回收站（recycle）；Shift+Del / F8 → 永久删除（delete），都走带进度的异步任务。
  await startFileTask(permanent ? 'delete' : 'recycle', paths, '')
}

const IMG_EXT = new Set(['png', 'jpg', 'jpeg', 'gif', 'bmp', 'webp', 'ico', 'tif', 'tiff'])

async function view(quick = false) {
  const r = curRow(panes[active.value])
  if (!r || r.isDir) return
  if (IMG_EXT.has(extOf(r.name)) || r.size > (4 << 20)) {
    // 图片或超大文件：交给系统默认程序，别把字节灌进文本框。
    void api.FileOpenPath(r.path).catch((e) => { status.value = String(e?.message || e) })
    return
  }
  try {
    const text = await api.FilePeek(r.path, quick ? 16384 : 65536)
    viewer.path = r.path
    viewer.title = r.name
    viewer.text = text || '（空文件）'
    viewer.show = true
  } catch (e: any) { status.value = String(e?.message || e) }
}

/* ---------- 扩展（Python 插件，本轮恒空） ---------- */

async function loadPlugins() {
  try { plugins.value = await api.FilePlugins() } catch { plugins.value = [] }
  if (!pluginsDir.value) { try { pluginsDir.value = await api.FilePluginsDir() } catch { /* 保留空 */ } }
}

async function runAction(tool: api.PluginTool, act: api.PluginAction) {
  const pane = panes[active.value]
  const cur = curRow(pane)
  // 解压面向当前光标项（归档文件）；压缩面向 ctx.selected。目录/特殊项不传 path。
  const path = cur && !cur.special && !cur.isDir ? cur.path : ''
  const ctx: api.PluginContext = { activeDir: pane.path, selected: selectedPaths(pane), targetDir: panes[other.value].path }
  menuOpen.value = false
  status.value = `${act.title} 进行中…`
  try {
    const r = await api.FileRunPluginAction(tool.id, act.id, path, ctx)
    status.value = r.message || `${act.title} 完成`
    // 解压/压缩会改目录内容：重载活动栏，让新文件立刻出现（光标尽量停在原项）。
    await loadPane(active.value, pane.path, cur?.name || '')
  } catch (e: any) { status.value = String(e?.message || e) }
}

// 右键文件行：弹系统 Explorer 原生菜单（后端在顶部拼了 FTRW 插件动作）。
// 坐标不传，后端在菜单线程 GetCursorPos；这里只按 Explorer 语义先调整选区/光标。
async function onRowContext(idx: number, ri: number, e: MouseEvent) {
  const pane = panes[idx]
  const row = pane.rows[ri]
  if (!row) return
  if (row.special && row.name === '..') {
    pane.cursor = ri
  } else if (idx === active.value && !row.special && pane.sel.has(row.path)) {
    // 右键已在多选内的项：保持选区，仅把光标落到该行。
    pane.cursor = ri
  } else {
    // 否则清选区，光标/锚点落到该行（Ctrl/⌘ 右键切换该项选区）。
    if ((e.ctrlKey || e.metaKey) && !row.special) {
      if (pane.sel.has(row.path)) pane.sel.delete(row.path); else pane.sel.add(row.path)
    } else {
      pane.sel.clear()
    }
    pane.cursor = ri
    pane.anchor = ri
  }
  if (idx !== active.value) switchPaneTo(idx)

  // 目标路径：导航/特殊项用当前目录本身；否则用选区（空则回落到右键行）。
  const sel = selectedPaths(pane)
  const paths = row.special ? [pane.path] : (sel.length ? sel : [row.path])
  const ctx: api.PluginContext = { activeDir: pane.path, selected: sel, targetDir: panes[other.value].path }
  try {
    const r = await api.FileShellContextMenu({ paths, ctx })
    if (r.isPlugin) {
      const tool = plugins.value.find((t) => t.id === r.pluginId)
      const act = tool?.actions?.find((a) => a.id === r.actionId)
      if (tool && act) { await runAction(tool, act); return }
    }
    if (r.error) status.value = r.error
  } catch (e2: any) { status.value = String(e2?.message || e2) }
}

/* ---------- 键盘分发 ---------- */

function onKeydown(e: KeyboardEvent) {
  if (e.isComposing) return
  // 焦点在任何输入控件（地址栏原地编辑 / 浮层输入框）里 → 按键属于打字，
  // 不能落到下面的过滤/导航分发（否则编路径时敲字母会被当成过滤串）。
  const tag = (e.target as HTMLElement | null)?.tagName
  if (tag === 'INPUT' || tag === 'TEXTAREA') return
  // 模态进度对话框在场：主窗口独占，除 Esc（运行中=转后台，终态=关闭）外全部吞掉。
  if (modalTask.value) {
    if (e.key === 'Escape') {
      e.preventDefault()
      if (modalTask.value.state === 'running') minimizeModalTask()
      else closeModalTask()
    }
    return
  }
  // Esc 逐级关浮层/菜单（输入框自己聚焦时已先一步消费，这里兜到 root 兼顾未聚焦的角落）。
  if (e.key === 'Escape') {
    if (input.show) { e.preventDefault(); closeInput(); return }
    if (favDlg.show) { e.preventDefault(); closeFavDlg(); return }
    if (favMenu.show) { e.preventDefault(); favMenu.show = false; return }
    if (viewer.show) { e.preventDefault(); viewer.show = false; root.value?.focus(); return }
    if (confirmOp.show) { e.preventDefault(); closeOp(); return }
    if (confirmDel.show) { e.preventDefault(); confirmDel.show = false; root.value?.focus(); return }
    if (menuOpen.value) { menuOpen.value = false; return }
    if (previewOn.value) { e.preventDefault(); closePreview(); return }
    if (panes[active.value].filter) { e.preventDefault(); clearFilter(panes[active.value]); return }
  }
  // 操作确认框在场：焦点只在两按钮间穿梭（Tab 循环不出框，方向键左=确认/右=取消），
  // Enter/Space 不拦，留给聚焦按钮的原生 click。
  if (confirmOp.show) {
    const btns = [opOkBtn.value, opCancelBtn.value].filter(Boolean) as HTMLButtonElement[]
    if (e.key === 'Tab') {
      e.preventDefault()
      const i = btns.indexOf(document.activeElement as HTMLButtonElement)
      const n = i < 0 ? 1 : (i + (e.shiftKey ? btns.length - 1 : 1)) % btns.length
      btns[n]?.focus()
      return
    }
    if (e.key === 'ArrowLeft' || e.key === 'ArrowRight' || e.key === 'ArrowUp' || e.key === 'ArrowDown') {
      e.preventDefault()
      btns[e.key === 'ArrowLeft' || e.key === 'ArrowUp' ? 0 : 1]?.focus()
      return
    }
    return
  }
  // 其余浮层 / 菜单在场时整体让路。
  if (input.show || confirmDel.show || viewer.show || menuOpen.value || favDlg.show) return
  const pane = panes[active.value]
  // Ctrl/⌘+C：复制活动栏选中的文件/目录进文件管理器剪贴板；未多选时就是当前高亮项。
  if ((e.ctrlKey || e.metaKey) && (e.key === 'c' || e.key === 'C')) { e.preventDefault(); void copySelectedFiles(); return }
  // Ctrl/⌘+V：把剪贴板里的项复制到活动栏当前目录（跨栏也行，切栏即可）。
  if ((e.ctrlKey || e.metaKey) && (e.key === 'v' || e.key === 'V')) { e.preventDefault(); void pasteClipboard(); return }
  // Ctrl/⌘+Q：就地预览开关（出厂键表未绑、也非 WebView2 保留键，能落到这里）。
  if ((e.ctrlKey || e.metaKey) && (e.key === 'q' || e.key === 'Q')) { e.preventDefault(); togglePreview(); return }
  switch (e.key) {
    case 'ArrowDown': e.preventDefault(); if (e.shiftKey) moveCursorExt(1); else moveCursor(1); break
    case 'ArrowUp': e.preventDefault(); if (e.shiftKey) moveCursorExt(-1); else moveCursor(-1); break
    case 'PageDown': e.preventDefault(); if (e.shiftKey) moveCursorExt(15); else moveCursor(15); break
    case 'PageUp': e.preventDefault(); if (e.shiftKey) moveCursorExt(-15); else moveCursor(-15); break
    case 'Tab': e.preventDefault(); switchPane(); break
    case 'Enter': e.preventDefault(); activate(curRow(pane)); break
    case 'Backspace':
      if (pane.filter) { e.preventDefault(); setFilter(pane, pane.filter.slice(0, -1)) }
      else { e.preventDefault(); goUp() }
      break
    case 'Home':
      if (e.ctrlKey) { e.preventDefault(); void goHome() }
      else { e.preventDefault(); pane.cursor = 0; scrollCursor() }
      break
    case 'End': e.preventDefault(); pane.cursor = Math.max(0, pane.rows.length - 1); scrollCursor(); break
    case 'Insert': e.preventDefault(); toggleSelect(); break
    case ' ': e.preventDefault(); view(true); break
    case '~': e.preventDefault(); void goHome(); break
    case 'Delete': e.preventDefault(); askDelete(e.shiftKey); break
    case 'F2': e.preventDefault(); askRename(); break
    case 'F3': e.preventDefault(); view(false); break
    case 'F5': e.preventDefault(); void doCopy(); break
    case 'F6': e.preventDefault(); void doMove(); break
    case 'F7': e.preventDefault(); askMkdir(); break
    case 'F8': e.preventDefault(); askDelete(true); break
    default:
      if ((e.ctrlKey || e.metaKey) && (e.key === 'a' || e.key === 'A')) { e.preventDefault(); selectAll(); break }
      // 敲字母/数字追进过滤串（大小写不敏感，支持拼音首字母）；带修饰键的组合不吞。
      if (!e.ctrlKey && !e.altKey && !e.metaKey && /^[a-zA-Z0-9]$/.test(e.key)) {
        e.preventDefault()
        setFilter(pane, pane.filter + e.key)
      }
  }
}

async function onDrive(d: api.DriveInfo) {
  void loadPane(active.value, d.root, '')
}

function refreshDrives() {
  api.FileDrives().then((v) => { drives.value = v }).catch(() => {})
}

/* ---------- 收藏区操作 ---------- */

function pathKey(p: string): string {
  return p.replace(/[\\/]+$/, '').toLowerCase()
}

function baseNameOf(p: string): string {
  const q = p.replace(/[\\/]+$/, '')
  const i = Math.max(q.lastIndexOf('\\'), q.lastIndexOf('/'))
  return i >= 0 ? q.slice(i + 1) : q
}

function loadFavs() {
  api.GetFMFavs().then((v) => { favs.value = v || [] }).catch(() => {})
}

// 收藏是全局的一份：落盘后广播一发，让其它（不可见的）文件管理器标签跟着刷新。
async function saveFavs(next: api.FMFav[]) {
  favs.value = next
  try {
    await api.SetFMFavs(next)
    window.dispatchEvent(new CustomEvent('ftrw:fm-favs-changed'))
  } catch (e: any) {
    status.value = `保存收藏失败：${e?.message || e}`
  }
}

function onFavsChangedEvent() {
  loadFavs()
}

// 拖进收藏区：已收藏的路径跳过；压缩包内条目不收（包内路径不是实体目录）。
async function addFavsByDrop(items: DragItem[]) {
  const next = favs.value.map((f) => ({ ...f }))
  const have = new Set(next.map((f) => pathKey(f.path)))
  let added = 0
  let dup = 0
  let virtual = 0
  for (const it of items) {
    if (it.path.includes('::')) { virtual++; continue }
    const k = pathKey(it.path)
    if (have.has(k)) { dup++; continue }
    have.add(k)
    next.push({ name: it.name || baseNameOf(it.path), path: it.path, isDir: it.isDir })
    added++
  }
  if (added) await saveFavs(next)
  const parts: string[] = []
  if (added) parts.push(`已收藏 ${added} 项`)
  if (dup) parts.push(`${dup} 项已在收藏里`)
  if (virtual) parts.push(`${virtual} 项在压缩包内、不能收藏`)
  if (parts.length) status.value = parts.join('；')
}

// 点收藏项：在焦点栏打开。目录直接切过去；文件则打开它所在的目录并把光标/选区停在它上面。
async function gotoFav(f: api.FMFav) {
  favMenu.show = false
  if (f.isDir) {
    await loadPane(active.value, f.path, '')
    root.value?.focus()
    return
  }
  const q = f.path.replace(/[\\/]+$/, '')
  const name = baseNameOf(q)
  await loadPane(active.value, parentOf(q), name)
  const pane = panes[active.value]
  const ri = pane.rows.findIndex((r) => !r.special && r.name === name)
  if (ri >= 0) {
    pane.cursor = ri
    pane.anchor = ri
    pane.sel = new Set([pane.rows[ri].path])
    scrollCursor()
  }
  root.value?.focus()
}

function askAddFav() {
  favMenu.show = false
  favDlg.index = -1
  favDlg.name = ''
  favDlg.path = panes[active.value].path || ''
  favDlg.show = true
  nextTick(() => favNameInput.value?.focus())
}

function askRenameFav(i: number) {
  const f = favs.value[i]
  favMenu.show = false
  if (!f) return
  favDlg.index = i
  favDlg.name = f.name
  favDlg.path = f.path
  favDlg.show = true
  nextTick(() => favNameInput.value?.select())
}

function closeFavDlg() {
  favDlg.show = false
  root.value?.focus()
}

async function commitFavDlg() {
  const path = favDlg.path.trim()
  const name = favDlg.name.trim()
  if (!path) { status.value = '收藏路径不能为空'; return }
  let isDir = false
  try {
    isDir = (await api.FileStat(path)).isDir
  } catch (e: any) {
    status.value = `路径不存在或不可访问：${path}`
    return
  }
  const next = favs.value.map((f) => ({ ...f }))
  if (favDlg.index >= 0) {
    const old = next[favDlg.index]
    if (old) { old.name = name || baseNameOf(path); old.path = path; old.isDir = isDir }
  } else {
    if (next.some((f) => pathKey(f.path) === pathKey(path))) {
      status.value = '这个路径已经收藏过了'
      closeFavDlg()
      return
    }
    next.push({ name: name || baseNameOf(path), path, isDir })
  }
  await saveFavs(next)
  closeFavDlg()
}

function onFavContext(i: number, e: MouseEvent) {
  favMenu.index = i
  favMenu.x = e.clientX
  favMenu.y = e.clientY
  favMenu.show = true
}

function onFavZoneContext(_e: MouseEvent) {
  askAddFav()
}

function removeFav(i: number) {
  favMenu.show = false
  const f = favs.value[i]
  if (!f) return
  void saveFavs(favs.value.filter((_, k) => k !== i)).then(() => { status.value = `已删除收藏：${f.name}` })
  root.value?.focus()
}

// M-z h 从 App.vue 广播过来：手动新增收藏项。与 onEditPathEvent 同一套可见性闸。
function onFavAddEvent() {
  if (!root.value || root.value.offsetParent === null) return
  askAddFav()
}

/* ---------- 展示辅助 ---------- */

function fmtSize(r: Row): string {
  if (r.special) return ''
  if (r.isDir) return '<Dir>'
  const n = r.size
  if (n < 1024) return `${n} B`
  if (n < 1048576) return `${(n / 1024).toFixed(1)} K`
  if (n < 1073741824) return `${(n / 1048576).toFixed(1)} M`
  return `${(n / 1073741824).toFixed(2)} G`
}

function fmtDate(r: Row): string {
  if (r.special || !r.mtime) return ''
  return new Date(Math.round(r.mtime / 1e6)).toLocaleString('zh-CN', { hour12: false })
}

function rowType(r: Row): string {
  if (r.special) return ''
  if (r.isDir) return 'DIR'
  const e = extOf(r.name)
  return e ? e.toUpperCase() : 'FILE'
}

/* ---------- Ctrl+Q 预览 ---------- */

// 插件认领表：后端已给每个插件带 extensions（小写含点）；同一扩展名取第一个。
function pluginForExt(extNoDot: string): api.PluginTool | null {
  if (!extNoDot) return null
  const e = '.' + extNoDot.toLowerCase()
  return plugins.value.find((t) => (t.extensions || []).includes(e)) || null
}

function togglePreview() {
  if (previewOn.value) { closePreview(); return }
  previewOn.value = true
  void resolvePreview(curRow(panes[active.value]))
}

function closePreview() {
  previewOn.value = false
  previewSeq++
  preview.kind = ''; preview.url = ''; preview.text = ''; preview.html = ''
  preview.title = ''; preview.busy = false; preview.err = ''
}

// 解析当前光标项：先问后端分类，kind=other 再交给认领该扩展名的插件转产物。
async function resolvePreview(row: Row | null) {
  if (!row || row.special) return
  if (row.isDir) {
    previewSeq++
    preview.kind = ''; preview.url = ''; preview.text = ''; preview.html = ''
    preview.title = row.name; preview.busy = false; preview.err = '（目录不可预览）'
    return
  }
  const seq = ++previewSeq
  preview.busy = true
  preview.err = ''
  preview.title = row.name
  try {
    const ref = await api.FilePreview(row.path)
    if (seq !== previewSeq) return
    if (ref.kind === 'other' && ref.needPlugin) {
      const tool = pluginForExt(extOf(row.name))
      if (!tool) { preview.busy = false; preview.kind = ''; preview.err = '无可用预览（未装 Python 或无插件认领）'; return }
      const pane = panes[active.value]
      const ctx: api.PluginContext = { activeDir: pane.path, selected: selectedPaths(pane), targetDir: panes[other.value].path }
      const art = await api.FilePluginPreview(tool.id, row.path, ctx)
      if (seq !== previewSeq) return
      applyArtifact(art)
    } else {
      applyRef(ref)
    }
  } catch (e: any) {
    if (seq !== previewSeq) return
    preview.busy = false
    preview.err = String(e?.message || e)
  }
}

function applyRef(ref: api.PreviewRef) {
  preview.kind = ref.kind
  preview.url = ref.url
  preview.text = ''
  preview.html = ''
  preview.busy = false
  if (ref.kind === 'text') void loadText(ref.url)
}

function applyArtifact(art: api.PluginArtifact) {
  preview.kind = art.kind || 'text'
  preview.url = art.url || ''
  preview.text = art.text || ''
  preview.html = art.html || ''
  if (art.title) preview.title = art.title
  preview.busy = false
}

// 文本：先按 UTF-8 严格解，失败退回 GBK（中文 Windows 常见），与终端那侧的编码习惯对齐。
async function loadText(url: string) {
  try {
    const resp = await fetch(url)
    const buf = await resp.arrayBuffer()
    let s: string
    try { s = new TextDecoder('utf-8', { fatal: true }).decode(buf) }
    catch { s = new TextDecoder('gbk').decode(buf) }
    preview.text = s
  } catch (e: any) {
    preview.err = String(e?.message || e)
  }
}

// 预览开着时光标移动就跟着切项（复用 resolvePreview 的 seq 防抖）。
watch([() => active.value, () => panes[active.value].cursor], () => {
  if (previewOn.value) void resolvePreview(curRow(panes[active.value]))
})

/* ---------- 生命周期 ---------- */

// M-x d 从 App.vue 以 CustomEvent 广播过来：只有当前可见（活动）的文件管理器
// 标签响应（后台标签容器 display:none → offsetParent 为 null），避免多标签一起弹。
function onEditPathEvent() {
  if (!root.value || root.value.offsetParent === null) return
  startPathEdit(active.value)
}

// M-x c 从 App.vue 广播过来：复制当前栏高亮行的全路径。与 onEditPathEvent 同一套
// 可见性闸。特殊行 . / .. 也照复制：它们的路径就是当前目录/上级目录，同样是实用目标。
function onCopyPathEvent() {
  if (!root.value || root.value.offsetParent === null) return
  const r = curRow(panes[active.value])
  if (!r || !r.path) { status.value = '当前行没有可复制的路径'; return }
  Clipboard.SetText(r.path)
    .then(() => { status.value = `已复制路径：${r.path}` })
    .catch((e: any) => { status.value = `复制路径失败：${e?.message || e}` })
}

// 启动器 Shift+Enter / Alt+Enter 经后端事件→App.vue 广播过来：把 fullPath 定位到左栏
// （固定 index 0）并选中；preview 为真时额外在右栏（活动栏对侧，active=0 时 other=1）就地
// 预览。与 onEditPathEvent 同一套可见性闸：只有当前显示出来的那个文件管理器标签响应。
async function revealPath(fullPath: string, preview: boolean) {
  revealTaken = true // 进门先挂号：onMounted 那份默认初始加载要为此让位
  const q = fullPath.replace(/[\\/]+$/, '')
  const i = Math.max(q.lastIndexOf('\\'), q.lastIndexOf('/'))
  const name = i >= 0 ? q.slice(i + 1) : q
  const dir = parentOf(q)
  active.value = 0
  await loadPane(0, dir, name)
  const pane = panes[0]
  const ri = pane.rows.findIndex((r) => !r.special && r.name === name)
  if (ri >= 0) {
    pane.cursor = ri
    pane.anchor = ri
    pane.sel = new Set([pane.rows[ri].path])
    scrollCursor()
  }
  if (preview) {
    previewOn.value = true
    void resolvePreview(curRow(pane))
  }
  root.value?.focus()
}

function onRevealEvent(ev: Event) {
  if (!root.value || root.value.offsetParent === null) return
  const d = (ev as CustomEvent).detail
  if (!d || !d.path) return
  void revealPath(String(d.path), !!d.preview)
}

onMounted(async () => {
  window.addEventListener('ftrw:fm-edit-path', onEditPathEvent)
  window.addEventListener('ftrw:fm-copy-path', onCopyPathEvent)
  window.addEventListener('ftrw:fm-reveal', onRevealEvent)
  window.addEventListener('ftrw:fm-fav-add', onFavAddEvent)
  window.addEventListener('ftrw:fm-favs-changed', onFavsChangedEvent)
  offDirChanged = api.onFileManagerDirChanged(onDirChanged)
  offTask = api.onFileTask(onTaskEvent)
  window.addEventListener('mousemove', onWinMouseMove)
  window.addEventListener('mouseup', onWinMouseUp)
  refreshDrives()
  loadFavs()
  void loadPlugins()
  let start = props.initialPath || ''
  // 会话还原：initialPanes 带上次两栏路径；缺哪栏用主目录补。
  const rp = props.initialPanes || []
  const restored = !!(rp[0] || rp[1])
  let start1 = ''
  if (restored) {
    if (props.initialActive === 1) active.value = 1
    start = rp[0] || ''
    start1 = rp[1] || ''
  }
  if (!start || (restored && !start1)) {
    const home = await api.FileHome().catch(() => '')
    if (!start) start = home
    if (restored && !start1) start1 = home
  }
  if (!restored) start1 = start
  // 取盘期间外部 reveal 已接管本栏：左栏由 reveal 打开目标目录，默认加载不能再拿主目录
  // 盖回去（它落地更晚，单靠 loadGen 代次会被它「迟到但赢」）；右栏补一份主目录，
  // 保持双栏默认观感，与 reveal 不同栏、不冲突。
  if (revealTaken) { void loadPane(1, start1, ''); root.value?.focus(); return }
  await Promise.all([loadPane(0, start, ''), loadPane(1, start1, '')])
  root.value?.focus()
})

onBeforeUnmount(() => {
  window.removeEventListener('ftrw:fm-edit-path', onEditPathEvent)
  window.removeEventListener('ftrw:fm-copy-path', onCopyPathEvent)
  window.removeEventListener('ftrw:fm-reveal', onRevealEvent)
  window.removeEventListener('ftrw:fm-fav-add', onFavAddEvent)
  window.removeEventListener('ftrw:fm-favs-changed', onFavsChangedEvent)
  offDirChanged?.()
  offTask?.()
  for (const timer of taskTimers.values()) clearTimeout(timer)
  taskTimers.clear()
  pendingTaskEvents.clear()
  for (const w of watched) if (w) void api.FileUnwatchDir(w)
  window.removeEventListener('mousemove', onWinMouseMove)
  window.removeEventListener('mouseup', onWinMouseUp)
})
</script>

<template>
  <div
    ref="root"
    class="fm"
    tabindex="0"
    @keydown="onKeydown"
    @click="root?.focus(); favMenu.show = false"
  >
    <div class="panes">
      <!-- 两栏内容用同一模板片段渲染两次，中间夹竖排按钮列（原顶部驱动器条） -->
      <template v-for="(pane, idx) in panes" :key="idx">
      <div
        class="pane"
        :class="{ on: idx === active }"
        @click="paneClick(idx)"
      >
        <div v-if="!pane.editingPath" class="pathbar" :title="pane.path" @dblclick="startPathEdit(idx)">{{ pane.path }}</div>
        <input
          v-else
          :id="`fm-path-${idx}`"
          class="pathbar path-edit"
          type="text"
          :value="pathDraft"
          spellcheck="false"
          placeholder="输入路径 · Tab 补全 · ↑↓ 选 · Enter 跳转 · Esc 取消"
          @input="onPathInput($event)"
          @keydown.tab.prevent="acceptAc(idx)"
          @keydown.down.prevent="moveAc(1)"
          @keydown.up.prevent="moveAc(-1)"
          @keydown.enter.prevent="onPathEnter(idx)"
          @keydown.esc.prevent="onPathEsc(idx)"
          @blur="commitPathEdit(idx)"
          @click.stop
          @dblclick.stop
        />
        <div v-if="pane.editingPath && acOpen" class="acbox">
          <div
            v-for="(it, ai) in acItems"
            :key="it.name"
            class="acitem"
            :class="{ sel: ai === acIndex, dir: it.isDir }"
            @mousedown.prevent="acIndex = ai; acceptAc(idx)"
          >{{ it.name }}<span v-if="it.isDir" class="acdir">/</span></div>
        </div>
        <div v-if="pane.filter" class="filterbar">过滤：{{ pane.filter }}<span class="fhint">（Esc 清除 · Backspace 删字）</span></div>
        <div class="thead">
          <span class="c-icon"></span>
          <span class="c-name" :class="{ sorted: pane.sortKey === 'name' }" @click="sortKeyBy(idx, 'name')">名称</span>
          <span class="c-type" :class="{ sorted: pane.sortKey === 'ext' }" @click="sortKeyBy(idx, 'ext')">类型</span>
          <span class="c-size" :class="{ sorted: pane.sortKey === 'size' }" @click="sortKeyBy(idx, 'size')">大小</span>
          <span class="c-date" :class="{ sorted: pane.sortKey === 'mtime' }" @click="sortKeyBy(idx, 'mtime')">修改日期</span>
        </div>
        <div class="rows">
          <div v-if="pane.loading" class="row-loading">载入中…</div>
          <div
            v-for="(row, ri) in pane.rows"
            :id="`fm-row-${idx}-${ri}`"
            :key="row.path + ri"
            class="row"
            :class="{ cur: ri === pane.cursor && idx === active, mark: !row.special && pane.sel.has(row.path), dir: row.isDir, special: row.special }"
            @mousedown="rowMouseDown(idx, ri, $event)"
            @click="rowClick(idx, ri, $event)"
            @dblclick="activate(row)"
            @contextmenu.prevent="onRowContext(idx, ri, $event)"
          >
            <span class="c-icon"><img v-if="iconCache[iconKey(row)]" :src="iconCache[iconKey(row)]" alt="" draggable="false" /></span>
            <span class="c-name">{{ row.name }}</span>
            <span class="c-type">{{ rowType(row) }}</span>
            <span class="c-size">{{ fmtSize(row) }}</span>
            <span class="c-date">{{ fmtDate(row) }}</span>
          </div>
          <div v-if="!pane.loading && pane.filter && !pane.rows.length" class="row-empty">（无匹配项）</div>
          <div v-else-if="!pane.loading && !pane.filter && pane.rows.length <= 1" class="row-empty">（空目录）</div>
        </div>
        <!-- Ctrl+Q 预览层：只盖在非活动栏（另一侧） -->
        <div v-if="previewOn && idx === other" class="preview-layer" @click="root?.focus()">
          <div class="pv-head">
            <span class="pv-title" :title="preview.title">{{ preview.title }}</span>
            <span class="pv-hint">再按 Ctrl+Q / Esc 关闭</span>
          </div>
          <div class="pv-body">
            <div v-if="preview.busy" class="pv-info">载入中…</div>
            <div v-else-if="preview.err" class="pv-info err">{{ preview.err }}</div>
            <img v-else-if="preview.kind === 'image'" :src="preview.url" class="pv-img" alt="" />
            <audio v-else-if="preview.kind === 'audio'" :src="preview.url" controls class="pv-audio"></audio>
            <video v-else-if="preview.kind === 'video'" :src="preview.url" controls class="pv-video"></video>
            <iframe v-else-if="preview.kind === 'pdf'" :src="preview.url" class="pv-frame"></iframe>
            <iframe v-else-if="preview.kind === 'html' && preview.html" :srcdoc="preview.html" sandbox="" class="pv-frame"></iframe>
            <iframe v-else-if="preview.kind === 'html' && preview.url" :src="preview.url" sandbox="" class="pv-frame"></iframe>
            <div v-else-if="preview.kind === 'html'" class="pv-info">（插件未回内容）</div>
            <pre v-else-if="preview.kind === 'text'" class="pv-text">{{ preview.text }}</pre>
            <div v-else class="pv-info">（无可预览内容）</div>
          </div>
        </div>
        <!-- 后台任务浮动条：发起栏左下角，自底向上堆叠；填充从左走到右正好 100%。
             点条重新弹模态看详情；完成显示成功 2 秒后自动收，上方条下移补位。 -->
        <div
          v-for="(t, ti) in bgTasksFor(idx)"
          :key="t.id"
          class="taskbar"
          :class="{ done: t.state === 'done', err: t.state === 'error', cancel: t.state === 'cancelled' }"
          :style="{ bottom: ti * 30 + 4 + 'px' }"
          :title="taskLabel(t) + (t.error ? '：' + t.error : '')"
          @click="modalTaskId = t.id"
        >
          <div class="taskfill" :style="{ width: taskPct(t) + '%' }"></div>
          <span class="tasktext">{{ taskLabel(t) }} · {{ t.state === 'running' ? Math.floor(taskPct(t)) + '%' : taskStateText(t) }}</span>
        </div>
      </div>
      <!-- 竖排按钮列（原顶部驱动器条）：只插在两栏之间；盘符卷标收进 tooltip，
           上半截是主目录/盘符，下半截是刷新/隐藏档/扩展，扩展菜单向左侧弹出。 -->
      <div v-if="idx === 0" class="midbar">
        <button class="dbtn home" title="主目录" @click="goHome()">🏠 主目录</button>
        <button
          v-for="d in drives"
          :key="d.root"
          class="dbtn"
          :class="{ off: !d.ready }"
          :title="`${d.root}${d.label ? ' (' + d.label + ')' : ''}`"
          @click="onDrive(d)"
        >{{ driveLetter(d) }}<span v-if="d.label" class="dlabel"> {{ d.label }}</span></button>
        <!-- 收藏区：拖行进来即收藏；点一下在焦点栏打开；右键项改名/删除，空白右键手动添加 -->
        <div
          ref="favZone"
          class="favzone"
          :class="{ hot: favHover }"
          title="收藏区：把文件/目录拖进来收藏 · 点一下在当前栏打开 · 右键收藏项改名/删除 · 空白处右键或 Alt+Z H 手动添加"
          @contextmenu.prevent="onFavZoneContext($event)"
        >
          <div class="favtitle">收藏</div>
          <button
            v-for="(f, fi) in favs"
            :key="f.path"
            class="dbtn fav"
            :class="{ dir: f.isDir }"
            :title="`${f.name}\n${f.path}\n左键：在当前栏打开 · 右键：改名 / 删除`"
            @click="gotoFav(f)"
            @contextmenu.prevent.stop="onFavContext(fi, $event)"
          >{{ f.name }}</button>
          <div v-if="!favs.length" class="favempty">拖进来<br />或右键添加</div>
        </div>
        <span class="spacer"></span>
        <button class="dbtn" title="刷新盘符" @click="refreshDrives()">⟳ 盘符</button>
        <button class="dbtn" :class="{ on: panes[active].showHidden }" title="显示/隐藏隐藏文件" @click="toggleHidden()">隐藏档</button>
        <div class="menu-wrap">
          <button class="dbtn" :class="{ on: menuOpen }" @click="menuOpen = !menuOpen; menuOpen && loadPlugins()">扩展 ▾</button>
          <div v-if="menuOpen" class="menu">
            <div v-if="!plugins.length" class="menu-empty">（未装 Python 或未放插件；插件目录 {{ pluginsDir || '程序目录\\plugins' }}）</div>
            <template v-for="t in plugins" :key="t.id">
              <div class="menu-group">{{ t.title }}</div>
              <button
                v-for="a in (t.actions || [])"
                :key="t.id + ':' + a.id"
                class="menu-item"
                @click="runAction(t, a)"
              >{{ a.title }}</button>
              <div v-if="!(t.actions && t.actions.length)" class="menu-hint">（Ctrl+Q 预览其认领的格式）</div>
            </template>
          </div>
        </div>
      </div>
      </template>
    </div>

    <div class="foot">
      <span class="hint">Tab 切栏 · Enter 打开 · F5 复制 / F6 移动 / F7 目录 · Del 回收站 / Shift+Del 永删 · F2 重命名 · F3 预览 · Insert 多选 · Shift+↑↓ / Shift+点击 连续多选 · Ctrl+点击 跳选 · Ctrl+C / Ctrl+V 复制文件或目录到当前栏 · Ctrl+Q 预览/退出 · 敲字母过滤（支持拼音）· 双击地址栏 / Alt+X d 改路径 · 行拖到收藏区收藏、拖出窗口给外部应用 · 收藏区空白右键 / Alt+Z H 手动加收藏 · 右键收藏项改名或删除</span>
      <span v-if="status" class="status">{{ status }}</span>
    </div>

    <!-- 收藏项右键菜单：改名 / 删除 -->
    <div
      v-if="favMenu.show"
      class="favmenu"
      :style="{ left: favMenu.x + 'px', top: favMenu.y + 'px' }"
      @click.stop
      @contextmenu.prevent
    >
      <button class="menu-item" @click="askRenameFav(favMenu.index)">改名…</button>
      <button class="menu-item" @click="removeFav(favMenu.index)">删除收藏</button>
    </div>

    <!-- 内部拖拽的跟随标签：鼠标出界交给 OLE 之后就不再显示 -->
    <div
      v-if="dragGhost.show"
      class="drag-ghost"
      :style="{ left: dragGhost.x + 12 + 'px', top: dragGhost.y + 10 + 'px' }"
    >{{ dragGhost.label }}</div>

    <!-- 新增 / 改名收藏项 -->
    <div v-if="favDlg.show" class="mask" @click.self="closeFavDlg()">
      <div class="dlg">
        <div class="dlg-head">{{ favDlg.index >= 0 ? '改名收藏项' : '新增收藏项' }}</div>
        <div class="dlg-note">名字</div>
        <input
          ref="favNameInput"
          class="dlg-input"
          type="text"
          v-model="favDlg.name"
          spellcheck="false"
          placeholder="留空则用路径末段"
          @keydown.enter.prevent="commitFavDlg()"
          @keydown.esc.prevent="closeFavDlg()"
        />
        <div class="dlg-note">路径</div>
        <input
          class="dlg-input"
          type="text"
          v-model="favDlg.path"
          spellcheck="false"
          placeholder="目录或文件的完整路径"
          @keydown.enter.prevent="commitFavDlg()"
          @keydown.esc.prevent="closeFavDlg()"
        />
        <div class="dlg-btns">
          <button @click="commitFavDlg()">确定</button>
          <button @click="closeFavDlg()">取消</button>
        </div>
      </div>
    </div>

    <!-- 输入浮层（新建目录 / 重命名） -->
    <div v-if="input.show" class="mask" @click.self="closeInput()">
      <div class="dlg">
        <div class="dlg-head">{{ input.title }}</div>
        <input
          class="dlg-input"
          type="text"
          v-model="input.value"
          @keydown.enter="commitInput()"
          @keydown.esc="closeInput()"
        />
        <div class="dlg-btns">
          <button @click="commitInput()">确定</button>
          <button @click="closeInput()">取消</button>
        </div>
      </div>
    </div>

    <!-- 删除确认 -->
    <div v-if="confirmDel.show" class="mask" @click.self="confirmDel.show = false">
      <div class="dlg">
        <div class="dlg-head">{{ confirmDel.permanent ? '确认永久删除' : '确认删除到回收站' }}</div>
        <div class="dlg-msg">{{ confirmDel.label }}</div>
        <div class="dlg-note">{{ confirmDel.permanent ? '此操作不走回收站，删除后无法恢复。' : '文件将移入回收站，可从回收站还原。' }}</div>
        <div class="dlg-btns">
          <button class="danger" @click="commitDelete()">{{ confirmDel.permanent ? '永久删除' : '删除' }}</button>
          <button @click="confirmDel.show = false; root?.focus()">取消</button>
        </div>
      </div>
    </div>

    <!-- 复制/移动操作确认；目标已有同名项时升级为覆盖确认 -->
    <div v-if="confirmOp.show" class="mask" @click.self="closeOp()">
      <div class="dlg">
        <div class="dlg-head">{{ confirmOp.kind === 'copy' ? '确认复制' : '确认移动' }}</div>
        <div class="dlg-msg">{{ confirmOp.src.length }} 项 → {{ confirmOp.dst }}</div>
        <template v-if="confirmOp.conflicts.length">
          <div class="dlg-note warn">目标已存在以下 {{ confirmOp.conflicts.length }} 项，继续将覆盖同名文件（目录则逐文件覆盖合并）：</div>
          <div class="conflict-list">
            <div v-for="name in confirmOp.conflicts" :key="name" class="conflict-item">{{ name }}</div>
          </div>
        </template>
        <div class="dlg-btns">
          <button ref="opOkBtn" :class="{ danger: confirmOp.conflicts.length > 0 }" @click="commitOp()">{{ confirmOp.conflicts.length ? (confirmOp.kind === 'copy' ? '覆盖并复制' : '覆盖并移动') : (confirmOp.kind === 'copy' ? '复制' : '移动') }}</button>
          <button ref="opCancelBtn" @click="closeOp()">取消</button>
        </div>
      </div>
    </div>

    <!-- 异步文件任务模态进度对话框：独占主窗口，可转后台（浮动条）或取消 -->
    <div v-if="modalTask" class="mask" @click.self="modalTask.state !== 'running' && closeModalTask()">
      <div class="dlg task-dlg">
        <div class="dlg-head">{{ taskLabel(modalTask) }}</div>
        <div class="task-cur" :title="modalTask.curName">{{ taskStateText(modalTask) }}</div>
        <div class="task-track"><div class="task-track-fill" :class="{ done: modalTask.state === 'done', err: modalTask.state === 'error', cancel: modalTask.state === 'cancelled' }" :style="{ width: taskPct(modalTask) + '%' }"></div></div>
        <div class="task-meta">{{ fmtBytes(modalTask.doneBytes) }} / {{ fmtBytes(modalTask.totalBytes) }} · {{ Math.floor(taskPct(modalTask)) }}%</div>
        <div v-if="modalTask.error" class="dlg-note err">{{ modalTask.error }}</div>
        <div class="dlg-btns">
          <template v-if="modalTask.state === 'running'">
            <button @click="minimizeModalTask()">后台运行 (Esc)</button>
            <button class="danger" @click="cancelModalTask()">取消</button>
          </template>
          <button v-else @click="closeModalTask()">关闭</button>
        </div>
      </div>
    </div>

    <!-- F3 查看器 -->
    <div v-if="viewer.show" class="mask" @click.self="viewer.show = false; root?.focus()">
      <div class="dlg wide">
        <div class="dlg-head">{{ viewer.title }} <span class="viewer-path">{{ viewer.path }}</span></div>
        <pre class="view-body">{{ viewer.text }}</pre>
        <div class="dlg-btns"><button @click="viewer.show = false; root?.focus()">关闭 (Esc)</button></div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.fm { display: flex; flex-direction: column; height: 100%; color: #d5d9e0; font: 13px/1.4 "Segoe UI", "Microsoft YaHei", monospace; outline: none; background: #181a1e; }
/* 中缝竖排按钮列（原顶部驱动器条）：上段主目录/盘符， spacer 把工具钮推到底部 */
.midbar { flex: 0 0 auto; display: flex; flex-direction: column; align-items: stretch; gap: 4px; width: 58px; padding: 2px 0; }
.midbar .dbtn { padding: 4px 2px; font-size: 11px; text-align: center; white-space: nowrap; overflow: hidden; }
.midbar .dlabel { display: none; } /* 卷标太长，收进 title tooltip */
.midbar .menu { right: calc(100% + 6px); left: auto; top: auto; bottom: 0; } /* 向左侧栏上方弹出，不越窗底 */
.dbtn { background: #2b2f37; color: #c6ccd6; border: 1px solid #3d424b; border-radius: 4px; padding: 3px 8px; font-size: 12px; cursor: pointer; }
.dbtn:hover { background: #3a3f49; }
.dbtn.on { border-color: #6ea8fe; color: #fff; }
.dbtn.off { color: #5d6470; }
.dbtn.home { background: #24344d; }
.dlabel { color: #8a919e; }
.spacer { flex: 1; }
.menu-wrap { position: relative; }
.menu { position: absolute; right: 0; top: 26px; z-index: 20; background: #24272e; border: 1px solid #3d424b; border-radius: 6px; padding: 6px; min-width: 180px; box-shadow: 0 6px 20px rgba(0,0,0,.5); }
.menu-empty { color: #6b7280; font-size: 12px; padding: 4px 6px; }
.menu-item { display: block; width: 100%; text-align: left; background: none; border: none; color: #c6ccd6; padding: 5px 6px; cursor: pointer; border-radius: 4px; }
.menu-item:hover { background: #343943; }
.menu-group { color: #8b93a1; font-size: 11px; font-weight: 600; letter-spacing: .04em; padding: 6px 6px 2px; text-transform: uppercase; }
.menu-hint { color: #6b7280; font-size: 11px; padding: 2px 6px 4px; }
.panes { flex: 1; display: flex; min-height: 0; gap: 6px; padding: 6px; }
/* 圆角卡片：两栏各带淡底 + 6px 圆角，活动栏顶部 1px 细指示线 + 底色略亮一档；
   透明顶边占位保证两栏内容垂直对齐不跳；overflow 裁掉子层直角。 */
.pane { flex: 1; display: flex; flex-direction: column; min-width: 0; border-top: 1px solid transparent; border-radius: 6px; overflow: hidden; background: #1b1e23; position: relative; }
.pane.on { border-top-color: #6ea8fe; background: #1e2228; }
.pathbar { padding: 3px 8px; background: #1b1d22; color: #9aa1ad; font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; border-bottom: 1px solid #2c3038; }
.path-edit { width: 100%; box-sizing: border-box; color: #e6e9ef; background: #10233b; border-bottom: 1px solid #6ea8fe; outline: none; font: 12px/1.4 "Segoe UI", "Microsoft YaHei", monospace; cursor: text; }
.path-edit::placeholder { color: #5f6b80; }
.acbox { position: absolute; top: 24px; left: 2px; right: 2px; z-index: 30; max-height: 240px; overflow-y: auto; background: #171d29; border: 1px solid #3d424b; border-radius: 0 0 6px 6px; box-shadow: 0 8px 22px rgba(0,0,0,.55); }
.acitem { padding: 3px 10px; font-size: 12px; color: #c6ccd6; cursor: pointer; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.acitem:hover { background: #232a38; }
.acitem.sel { background: #2f5aa0; color: #fff; }
.acitem.dir { color: #7fb0ff; }
.acitem.dir.sel { color: #fff; }
.acdir { color: #6b7f9e; margin-left: 2px; }
.filterbar { padding: 2px 8px; background: #24344d; color: #9fc3ff; font-size: 12px; border-bottom: 1px solid #2c3038; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.filterbar .fhint { color: #6b7f9e; margin-left: 6px; }
.thead { display: flex; background: #262a31; color: #8a919e; font-size: 12px; border-bottom: 1px solid #333844; user-select: none; }
.thead span { padding: 3px 6px; cursor: pointer; }
.thead span.sorted { color: #6ea8fe; }
.rows { flex: 1; overflow-y: auto; }
.row { display: flex; padding: 1px 0; cursor: default; white-space: nowrap; user-select: none; }
.row .c-icon, .thead .c-icon { flex: 0 0 24px; width: 24px; display: flex; align-items: center; justify-content: center; padding: 0; }
.thead .c-icon { cursor: default; }
.c-icon img { width: 16px; height: 16px; display: block; pointer-events: none; }
.row .c-name, .thead .c-name { flex: 1 1 45%; min-width: 0; overflow: hidden; text-overflow: ellipsis; padding: 1px 6px; }
.row .c-type, .thead .c-type { flex: 0 0 12%; padding: 1px 6px; color: #8a919e; }
.row .c-size, .thead .c-size { flex: 0 0 16%; text-align: right; padding: 1px 6px; color: #b5bac4; }
.row .c-date, .thead .c-date { flex: 0 0 27%; padding: 1px 6px; color: #8a919e; }
.row.dir .c-name { color: #7fb0ff; }
.row.mark { background: #21324a; }
.row.cur { background: #2c313a; outline: 1px solid #4a6b96; }
.row.special .c-name { color: #8a919e; }
.row-loading, .row-empty { padding: 8px 12px; color: #6b7280; }
.foot { display: flex; justify-content: space-between; align-items: center; padding: 4px 10px; color: #5d6470; font-size: 12px; border-top: 1px solid #262a31; background: #1b1d22; }
.status { color: #b5bac4; max-width: 50%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mask { position: fixed; inset: 0; background: rgba(0,0,0,.45); display: flex; align-items: center; justify-content: center; z-index: 50; }
.dlg { background: #24272e; border: 1px solid #3d424b; border-radius: 8px; padding: 14px 16px; min-width: 360px; max-width: 90%; box-shadow: 0 10px 40px rgba(0,0,0,.6); }
.dlg.wide { width: 80%; max-width: 960px; height: 80%; display: flex; flex-direction: column; }
.dlg-head { font-size: 14px; color: #e6e9ef; margin-bottom: 10px; }
.viewer-path { color: #6b7280; font-size: 11px; margin-left: 8px; }
.view-body { flex: 1; overflow: auto; background: #16181c; color: #cfd4dd; border: 1px solid #2c3038; border-radius: 6px; padding: 10px; margin: 0; white-space: pre-wrap; word-break: break-all; font-family: Consolas, "Courier New", monospace; font-size: 12px; }
.dlg-msg { color: #d5d9e0; padding: 4px 0; word-break: break-all; }
.dlg-note { color: #8a919e; font-size: 12px; margin: 6px 0; }
.dlg-note.warn { color: #e0c080; }
.conflict-list { max-height: 160px; overflow-y: auto; background: #16181c; border: 1px solid #2c3038; border-radius: 6px; padding: 4px 0; margin: 6px 0; }
.conflict-item { padding: 2px 10px; font-size: 12px; color: #d5d9e0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.dlg-input { width: 100%; box-sizing: border-box; background: #1b1d22; color: #e6e9ef; border: 1px solid #3d424b; border-radius: 6px; padding: 7px 10px; font-size: 14px; outline: none; }
.dlg-input:focus { border-color: #6ea8fe; }
.dlg-btns { display: flex; justify-content: flex-end; gap: 8px; margin-top: 12px; }
.dlg-btns button { background: #2b2f37; color: #c6ccd6; border: 1px solid #3d424b; border-radius: 6px; padding: 5px 14px; cursor: pointer; }
.dlg-btns button:hover { background: #3a3f49; }
.dlg-btns button:focus-visible { outline: none; border-color: #6ea8fe; box-shadow: 0 0 0 1px #6ea8fe; }
.dlg-btns button.danger { background: #5a2b2b; border-color: #7a3a3a; color: #f0d0d0; }
.preview-layer { position: absolute; inset: 0; z-index: 25; display: flex; flex-direction: column; background: #12161f; }
.pv-head { display: flex; justify-content: space-between; align-items: center; padding: 4px 8px; background: #1b2130; border-bottom: 1px solid #2c3038; font-size: 12px; }
.pv-title { color: #d5d9e0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pv-hint { color: #6b7280; flex: none; margin-left: 8px; }
.pv-body { flex: 1; overflow: auto; display: flex; align-items: center; justify-content: center; background: #12161f; }
.pv-img { max-width: 100%; max-height: 100%; object-fit: contain; }
.pv-video { max-width: 100%; max-height: 100%; }
.pv-audio { width: 90%; }
.pv-frame { width: 100%; height: 100%; border: 0; background: #fff; }
/* 收藏区：夹在盘符与底部工具钮之间，可纵向滚动；拖拽悬停时高亮。 */
.favzone { display: flex; flex-direction: column; gap: 3px; margin-top: 6px; padding: 4px 2px; min-height: 46px; max-height: 40%; overflow-y: auto; border-top: 1px dashed #3d424b; border-radius: 4px; }
.favzone.hot { background: #1d2a3f; outline: 1px dashed #6ea8fe; }
.favtitle { font-size: 10px; color: #6b7280; text-align: center; letter-spacing: .1em; }
.midbar .dbtn.fav { text-align: left; padding: 3px 4px; text-overflow: ellipsis; }
.midbar .dbtn.fav.dir { color: #7fb0ff; }
.favempty { font-size: 10px; color: #5d6470; text-align: center; line-height: 1.3; padding: 2px 0; }
.favmenu { position: fixed; z-index: 60; background: #24272e; border: 1px solid #3d424b; border-radius: 6px; padding: 4px; min-width: 120px; box-shadow: 0 6px 20px rgba(0,0,0,.5); }
.drag-ghost { position: fixed; z-index: 70; pointer-events: none; background: #24344d; color: #cfe0ff; border: 1px solid #6ea8fe; border-radius: 4px; padding: 2px 8px; font-size: 12px; white-space: nowrap; }
.pv-text { box-sizing: border-box; width: 100%; height: 100%; margin: 0; padding: 10px 12px; overflow: auto; color: #cfd4dd; background: #12161f; white-space: pre-wrap; word-break: break-all; font-family: Consolas, "Courier New", monospace; font-size: 12px; text-align: left; align-self: stretch; }
.pv-info { color: #8a919e; padding: 12px; }
.pv-info.err { color: #e0a0a0; }
/* 后台任务浮动条：横跨整栏，填充宽度即进度；bottom 定位 + 过渡，收条时上方条平滑下移补位。 */
.taskbar { position: absolute; left: 2px; right: 2px; height: 24px; z-index: 26; background: #10141c; border: 1px solid #3d424b; border-radius: 4px; overflow: hidden; cursor: pointer; transition: bottom .25s ease; box-shadow: 0 2px 10px rgba(0,0,0,.45); }
.taskfill { position: absolute; top: 0; bottom: 0; left: 0; width: 0; background: #2f5aa0; transition: width .15s linear; }
.taskbar.done .taskfill { background: #2e7d4f; }
.taskbar.err .taskfill { background: #7a3a3a; }
.taskbar.cancel .taskfill { background: #5d6470; }
.tasktext { position: relative; z-index: 1; display: block; padding: 3px 8px; font-size: 12px; color: #e6e9ef; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
/* 模态进度对话框 */
.task-dlg { min-width: 480px; }
.task-cur { color: #9aa1ad; font-size: 12px; margin-bottom: 8px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.task-track { height: 14px; background: #16181c; border: 1px solid #2c3038; border-radius: 7px; overflow: hidden; }
.task-track-fill { height: 100%; background: #2f5aa0; transition: width .15s linear; }
.task-track-fill.done { background: #2e7d4f; }
.task-track-fill.err { background: #7a3a3a; }
.task-track-fill.cancel { background: #5d6470; }
.task-meta { color: #8a919e; font-size: 12px; margin-top: 6px; }
.dlg-note.err { color: #e0a0a0; word-break: break-all; }
</style>
