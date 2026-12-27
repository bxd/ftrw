<script setup lang="ts">
import { ref, reactive, computed, onMounted, onBeforeUnmount, nextTick } from 'vue'
import * as api from './api'
import { TermTab, type ComposeContext } from './terminal'
import { EDITOR_ENTER_TRIGGER, EDITOR_UPLOAD_TRIGGER, markEditorDraftSentAndDelete, uploadEditorAttachmentsSequentially } from './editorupload'
import { FmTab, type FmSnapshot } from './fmtab'
import { Clipboard, Dialogs, Window } from '@wailsio/runtime'
import SiteDialog from './components/SiteDialog.vue'
import PrefsDialog from './components/PrefsDialog.vue'
import SchemeDialog from './components/SchemeDialog.vue'
import ZmodemDialog from './components/ZmodemDialog.vue'
import DownloadManagerDialog from './components/DownloadManagerDialog.vue'
import BbsEditorDialog from './components/BbsEditorDialog.vue'
import DraftManagerDialog from './components/DraftManagerDialog.vue'
import KeymapDialog from './components/KeymapDialog.vue'
import EditToolbar from './components/EditToolbar.vue'
import { keyseq, registerCommand, type EchoInfo } from './keyseq'
import { registerBuiltinCommands } from './keymapcmds'
import {
  configurePost, openSepPicker, runRaw, runSep, runVertical, sepPickerOpen,
  toolbarPinned, toggleToolbarPin,
} from './postactions'
import { applyProbe, asKind, classifyURL, hostSpanAt, ipSpanAt, linkName, looksGenericName, mediaOnly, probeTargets, type PreviewItem } from './linkscan'

interface TabMeta { id: string; title: string; status: string; kind?: 'term' | 'files' }

const viewport = ref<HTMLDivElement | null>(null)
const tabs = ref<TabMeta[]>([])        // reactive UI metadata only
const insts: TermTab[] = []            // raw xterm-backed instances (NOT reactive)
const byId = new Map<string, TermTab>()
const active = ref(-1)
const sites = ref<api.Site[]>([])
const schemes = ref<api.ColorScheme[]>([])
const prefs = ref<api.Preferences | null>(null)
const zmodemMsg = ref('')

/* ---------------- 浮动站点栏 ---------------- */
// 侧栏脱离文档布局浮在终端之上：展开时不再挤压视口（宽度恒定，不触发 re-fit），
// 终端尺寸与滚动内容都不会跳动。
// 可见性只由两个事实决定：鼠标停在左缘/面板上，或者焦点在面板内 —— 所以“失焦
// 自动隐藏”与热键切换共用一套机制，不会出现“卡住收不起来”的互斥开关。
const SIDEBAR_W = 260
const EDGE_PX = 8            // 收起状态下“贴边”的判定宽度（只算坐标，不拿透明层挡住终端）
const EDGE_DWELL_MS = 1000   // 左缘/顶缘停满 1 秒才唤出：扫过不弹，与全屏底缘同一套手感
const sidebarEl = ref<HTMLElement | null>(null)
const sidebarHover = ref(false)
const sidebarFocused = ref(false)
let sideHideTimer: number | undefined
let sideDwellTimer: number | undefined

const sidebarShown = computed(() => !dialogOpen.value && (sidebarHover.value || sidebarFocused.value))
const sidebarTransform = computed(() => (sidebarShown.value ? 'none' : `translateX(-${SIDEBAR_W}px)`))

function clearSideHide() {
  if (sideHideTimer) { clearTimeout(sideHideTimer); sideHideTimer = undefined }
}

function clearSideDwell() {
  if (sideDwellTimer) { clearTimeout(sideDwellTimer); sideDwellTimer = undefined }
}

/** 鼠标离开后延时收起：留出从边缘斜移进面板的时间，也避免扫过时闪烁。 */
function scheduleSideHide(ms = 350) {
  clearSideHide()
  sideHideTimer = window.setTimeout(() => {
    // 定时器只负责“此刻鼠标已不在面板上”，焦点状态由 computed 自行判断
    sidebarHover.value = false
    sideHideTimer = undefined
  }, ms)
}

/**
 * 跟鼠标位置。判定带采用迟滞：收起时只认左缘 EDGE_PX，展开后整块面板宽度都算
 * “还在面板上”。靠坐标而不是 mouseenter/mouseleave：面板刚刚滑到光标底下时，
 * 浏览器不一定会及时重放 mouseenter，靠几何判断不会漏。
 */
function onBodyMove(ev: MouseEvent) {
  if (dialogOpen.value) return
  const host = ev.currentTarget as HTMLElement | null
  if (!host) return
  const rect = host.getBoundingClientRect()
  feedSidebar(ev.clientX - rect.left)
  feedToolbar(ev.clientY - rect.top)
}

/**
 * 站点栏那一半：判定依旧带迟滞，收起时只认左缘 EDGE_PX，展开后整块面板宽度都算。
 * 收起状态下光标贴到左缘要停满 1 秒才展开（与全屏底缘同一套 dwell）：横向扫过、
 * 往左拖选文本都会路过这条边，一碰就弹会把终端左边几列反复盖住。
 * 停留计时一旦开始就不被后续 mousemove 重置，离带才取消。
 */
function feedSidebar(x: number) {
  if (sidebarShown.value) {
    // 已展开（hover/焦点/热键）：整块面板都算“还在上面”，保持原迟滞
    clearSideDwell()
    const over = x <= SIDEBAR_W
    if (over === sidebarHover.value) return
    if (over) {
      clearSideHide()
      sidebarHover.value = true
    } else {
      sidebarHover.value = false
      if (!sidebarFocused.value) scheduleSideHide()
    }
    return
  }
  if (x <= EDGE_PX) {
    if (sideDwellTimer) return
    sideDwellTimer = window.setTimeout(() => {
      sideDwellTimer = undefined
      // 这一秒里可能开了对话框或被热键唤出，届时不该再叠一层 hover
      if (!dialogOpen.value && !sidebarShown.value) sidebarHover.value = true
    }, EDGE_DWELL_MS)
    return
  }
  clearSideDwell()
}

/* ---------------- 编辑工具栏（终端顶部的浮条） ---------------- */
// 与左侧站点栏同一套坐标判定：浮条自身是透明的，再铺一层会吃掉点击的 mouseenter
// 热区不划算；而它贴着 .body 顶边，y 坐标一算就知道进没进。
// 迟滞与侧栏同理：收起时只认顶缘 TB_EDGE_PX，展开后整条高度都算“还在上面”。
const TB_EDGE_PX = 6
const TB_H = 30            // 与 EditToolbar 里 .ebt-bar 的实际高度对齐（运行量得 29px，留 1px 免得贴底那一排抽抖）
const tbHover = ref(false)
let tbHideTimer: number | undefined
let tbEdgeDwellTimer: number | undefined

function clearTbHide() {
  if (tbHideTimer) { clearTimeout(tbHideTimer); tbHideTimer = undefined }
}

function clearTbDwell() {
  if (tbEdgeDwellTimer) { clearTimeout(tbEdgeDwellTimer); tbEdgeDwellTimer = undefined }
}

function scheduleTbHide(ms = 350) {
  clearTbHide()
  tbHideTimer = window.setTimeout(() => { tbHover.value = false; tbHideTimer = undefined }, ms)
}

/**
 * 展开条件里为什么单独留着 sepPickerOpen：符号面板比工具栏高得多，鼠标往下够到
 * 「随机一种」时早就出了这条热区，只看 hover 会在半路把面板收掉，看起来像它自己关了。
 */
const tbShown = computed(() => !dialogOpen.value && active.value >= 0
  && (toolbarPinned.value || tbHover.value || sepPickerOpen.value))

/** 顶缘那一半与侧栏同构：收起时贴顶停满 1 秒才浮出，展开后整条高度都算“还在上面”。 */
function feedToolbar(y: number) {
  if (tbShown.value) {
    clearTbDwell()
    if (y <= TB_H) {
      clearTbHide()
      tbHover.value = true
      return
    }
    if (tbHover.value && !toolbarPinned.value && !sepPickerOpen.value) scheduleTbHide()
    return
  }
  if (y <= TB_EDGE_PX) {
    if (tbEdgeDwellTimer) return
    tbEdgeDwellTimer = window.setTimeout(() => {
      tbEdgeDwellTimer = undefined
      if (!dialogOpen.value && !tbShown.value) tbHover.value = true
    }, EDGE_DWELL_MS)
    return
  }
  clearTbDwell()
}

function onBodyLeave() {
  clearSideDwell()
  clearTbDwell()
  if (sidebarHover.value && !sidebarFocused.value) {
    sidebarHover.value = false
    scheduleSideHide()
  }
  if (tbHover.value && !toolbarPinned.value && !sepPickerOpen.value) scheduleTbHide()
}

function onWindowBlur() {
  // 离开应用（Alt+Tab）也算失焦，收起悬浮面板；没停满的 dwell 一并作废
  clearSideDwell()
  clearTbDwell()
  sidebarFocused.value = false
  scheduleSideHide(120)
  if (!toolbarPinned.value && !sepPickerOpen.value) {
    tbHover.value = false
    clearTbHide()
  }
  hideTbFloat()
}

/* ---------------- 全屏（工具条改浮在底缘） ---------------- */
// 全屏要的是「终端吃满整屏」：顶部工具条不再占布局（改成 fixed 浮层）、底部状态条
// 收起。工具条平时整条沉到屏幕下沿外，鼠标在最底几像素停满 1 秒才滑出，往上抬开就收回。
// 1 秒的停留而不是一碰就弹：拖滚动条、选到行尾、右键菜单这类动作都会频繁扫过底缘，
// 路过就弹会把终端最下面几行反复盖住。
const TB_FULL_EDGE = 8        // 收起时「够到底缘」的判定高度
const TB_FULL_H = 40          // 与 .topbar 实际高度对齐（含上下 padding）
const TB_FULL_DWELL_MS = 1000 // 停满 1 秒才浮出
const isFull = ref(false)
const tbFloat = ref(false)
let tbDwellTimer: number | undefined
let tbFloatHideTimer: number | undefined

function clearTbFloatTimers() {
  if (tbDwellTimer) { clearTimeout(tbDwellTimer); tbDwellTimer = undefined }
  if (tbFloatHideTimer) { clearTimeout(tbFloatHideTimer); tbFloatHideTimer = undefined }
}

/** 收起浮动工具条：退出全屏、失焦、指针离开窗口、对话框打开都走它，两个定时器一起清。 */
function hideTbFloat() {
  clearTbFloatTimers()
  tbFloat.value = false
}

/**
 * fromBottom 是光标到窗口底缘的距离。判定带迟滞（与侧栏、编辑工具栏同一套）：
 * 收起时只认最底 TB_FULL_EDGE，浮出后整条高度都算「还在上面」。
 *
 * 停留计时一旦开始就不被后续 mousemove 重置：只要光标还在判定带里，微抖不该把已累计的时间清零。
 */
function feedTbFloat(fromBottom: number) {
  if (!isFull.value) return
  if (dialogOpen.value) { hideTbFloat(); return } // 滑到遮罩后面就是鬼影
  if (tbFloat.value) {
    if (fromBottom <= TB_FULL_H) { clearTbFloatTimers(); return }
    if (!tbFloatHideTimer) tbFloatHideTimer = window.setTimeout(() => { tbFloat.value = false; tbFloatHideTimer = undefined }, 350)
    return
  }
  if (fromBottom <= TB_FULL_EDGE) {
    if (tbDwellTimer) return
    tbDwellTimer = window.setTimeout(() => { tbDwellTimer = undefined; tbFloat.value = true }, TB_FULL_DWELL_MS)
    return
  }
  if (tbDwellTimer) { clearTimeout(tbDwellTimer); tbDwellTimer = undefined }
}

/**
 * 全屏下工具条浮层的判定挂在根节点（而不是 .body）的 capture 上：
 * 浮条本身是 .app 的直接子节点、盖在 .body 上方，光标落到它身上时事件根本不经过
 * .body 那一路；只在 .body 上听会在浮条弹出的瞬间把它判成「已离开」而当场收回。
 */
function onAppMove(ev: MouseEvent) {
  if (!isFull.value) return
  feedTbFloat(window.innerHeight - ev.clientY)
}

function onAppLeave() {
  if (isFull.value) hideTbFloat()
}

async function toggleFullscreen() {
  try {
    if (isFull.value) await Window.UnFullscreen()
    else await Window.Fullscreen()
    isFull.value = await Window.IsFullscreen()
  } catch (e) {
    showEcho(`全屏切换失败：${e}`, 'error')
    return
  }
  if (!isFull.value) hideTbFloat()
  // 布局里少了工具条与状态条、窗口又换了尺寸，主动重 fit 一次（不等 resize 事件）。
  nextTick(() => { const t = insts[active.value]; if (t) t.fitNow() })
  window.setTimeout(() => { const t = insts[active.value]; if (t) t.fitNow() }, 260)
  showEcho(isFull.value ? '全屏：工具条已收进底缘，鼠标停 1 秒浮出（M-x f 退出）' : '已退出全屏', 'info')
}

/** 焦点真正离开侧栏内部才置假（在侧栏子元素之间移动不算）。 */
function onSidebarFocusOut(ev: FocusEvent) {
  const self = ev.currentTarget as HTMLElement | null
  if (self && ev.relatedTarget instanceof Node && self.contains(ev.relatedTarget)) return
  sidebarFocused.value = false
}

/** 点面板空白处也要能进入“已聚焦”态：容器带 tabindex="-1"，直接把焦点收到根节点。 */
function focusSidebar() {
  clearSideHide()
  clearSideDwell()
  sidebarEl.value?.focus({ preventScroll: true })
}

/* 站点列表的方向键导航：焦点逐个落在行元素上，而不另外维护一个“选中序号”，
   避开“高亮跟焦点两套状态打架”的常见坑；屏幕阅读器也能跟上。 */
function siteRowEls(): HTMLElement[] {
  const list = sidebarEl.value?.querySelectorAll<HTMLElement>('.site')
  return list ? Array.from(list) : []
}

/** 当前获焦的行（在行内的 ✎/🗑 按钮上也算），没有则返回 -1。 */
function focusedRowIndex(rows: HTMLElement[]): number {
  const el = document.activeElement
  if (!(el instanceof HTMLElement)) return -1
  const row = el.closest<HTMLElement>('.site')
  return row ? rows.indexOf(row) : -1
}

/**
 * ↑/↓ 在站点间移动（到头不循环，跟列表控件惯例一致）。
 * 焦点还在侧栏容器本身（刚用热键唤出）时，↓ 从第一项、↑ 从最后一项进入。
 */
function moveSiteFocus(delta: number) {
  const rows = siteRowEls()
  if (!rows.length) return
  const cur = focusedRowIndex(rows)
  const i = cur < 0
    ? (delta > 0 ? 0 : rows.length - 1)
    : Math.min(rows.length - 1, Math.max(0, cur + delta))
  rows[i]?.focus()
}

/** Home/End：跳到第/最后一个站点（idx 为 -1 表示末尾）。 */
function jumpSiteFocus(idx: number) {
  const rows = siteRowEls()
  if (!rows.length) return
  rows[idx < 0 ? rows.length - 1 : Math.min(idx, rows.length - 1)]?.focus()
}

/**
 * 侧栏内的键盘导航入口。自己判 ev.key 而不是用 Vue 的 @keydown.up 修饰符：
 * 这样能与“哪些键归列表、哪些键归控件”的分工放在同一处看清楚。
 * 焦点在按钮/输入框上时直接不管（也不 preventDefault），否则＋ 的回车会被吞掉。
 */
function onSidebarKey(ev: KeyboardEvent) {
  const t = ev.target as HTMLElement | null
  if (t?.closest('button, input, select, textarea')) return
  switch (ev.key) {
    case 'ArrowUp': moveSiteFocus(-1); break
    case 'ArrowDown': moveSiteFocus(1); break
    case 'Home': jumpSiteFocus(0); break
    case 'End': jumpSiteFocus(-1); break
    case 'Enter': runFocusedSite(); break
    default: return
  }
  ev.preventDefault()
}

/**
 * Enter：运行当前获焦的站点配置（等效于双击）。
 * 焦点还在容器上时先把第一项纳入选中，需再按一次 Enter 才连接。
 */
function runFocusedSite() {
  const el = document.activeElement as HTMLElement | null
  const row = el?.closest<HTMLElement>('.site') ?? null
  if (!row) {
    siteRowEls()[0]?.focus()
    return
  }
  const site = sites.value[Number(row.dataset.idx ?? -1)]
  if (site) void newTab(site)
  else showEcho('站点已不存在（列表刚被修改），请重新选择', 'warn')
}

/**
 * 命令 / 工具栏按钮入口：切换浮动站点栏。
 * 展开依靠 focus()（而不是一个永久开关）：一旦用户点回终端，失焦隐藏自然生效；
 * 收起则把焦点交还终端，避免焦点留在看不见的面板里。
 */
function toggleSidebar() {
  if (dialogOpen.value) return
  clearSideHide()
  clearSideDwell()
  if (sidebarShown.value) {
    sidebarHover.value = false
    sidebarFocused.value = false
    const t = insts[active.value]
    if (t) t.focus()
    else (document.activeElement as HTMLElement | null)?.blur()
    return
  }
  // focus 会触发侧栏的 focusin，因此不用手动改 sidebarFocused
  focusSidebar()
}

/* ---------------- Emacs 式键序列 ---------------- */

const km = ref<api.KeymapConfig>({ enabled: true, timeoutMs: 1000, echo: true, bindings: [] })
// 跨应用热键表：后端低级键盘钩子那份，界面只负责读出来交给编辑器
const gk = ref<api.GlobalKeymap>({ enabled: true, doubleTapMs: 400, bindings: [] })
const kmDlg = reactive({ show: false })
const downloadDlg = reactive({ show: false })
const echoMsg = ref('')
const echoKind = ref<EchoInfo['kind']>('info')
let echoTimer: number | undefined

/** echo area：对应 Emacs 底部临时消息区，pending 不自动消失（由下一个事件接管）。 */
function showEcho(text: string, kind: EchoInfo['kind'] = 'info', sticky = false) {
  echoMsg.value = text
  echoKind.value = kind
  if (echoTimer) { clearTimeout(echoTimer); echoTimer = undefined }
  // sticky：文案长到 4 秒读不完（带路径的手动下载提示）时不自动抹，等下一个事件接管
  if (!sticky && kind !== 'pending') echoTimer = window.setTimeout(() => { echoMsg.value = '' }, 4000)
}

function applyKeymap(c: api.KeymapConfig) {
  km.value = c
  keyseq.configure({ enabled: c.enabled, timeoutMs: c.timeoutMs, echo: c.echo })
  keyseq.load(c.bindings || [])
}

/**
 * 焦点不在终端时的键序列入口（window 捕获阶段）。
 *
 * 绑定表整体是应用内生效的，所以这里不能只查「全局」那一半：否则用户点过任意一个
 * 工具栏按钮后焦点就停在按钮上（不在 viewport 里），M-x p 这类绑定会全部失效。
 */
function onGlobalKey(ev: KeyboardEvent) {
  // 本地编辑器里的 Ctrl+Z/Y/F、Esc 都属于编辑操作；草稿管理也有自己的列表快捷键。
  if (downloadDlg.show || editorDlg.show || draftDlg.show) return
  const el = document.activeElement
  // 焦点在终端里 → 交给 xterm 回调，不查两遍。但活动标签若是文件管理器（也挂在
  // viewport 里、没有 xterm）就不能早退：得让 M-x / S-<方向> 这些出厂序列在这也能用
  // （否则关了个终端就再也 M-x k 不掉文件标签）。普通方向键/Enter/Fn 不在出厂序列里，
  // keyseq 判 pass 放行，仍会落到 FileManagerView 自己的 @keydown。
  if (el && viewport.value && viewport.value.contains(el) && tabs.value[active.value]?.kind !== 'files') return
  if (isTextEditing(el)) return // 正在往输入框打字，按键一律属于输入内容
  // 全屏下的退出出口：只认「焦点不在终端」这条路径。终端里 ESC 是 vim/BBS 的命根子，
  // 在 xterm 那一路抢走会把输终端打残，所以故意不做「按 ESC 处处退出」。
  if (isFull.value && ev.key === 'Escape') {
    ev.preventDefault()
    void toggleFullscreen()
    return
  }
  if (keyseq.feed(ev) === 'swallow') {
    ev.preventDefault()
    ev.stopPropagation()
  }
}

// 可写文本控件：这些控件里的按键属于打字，不得被序列框架抢走。xterm 的辅助
// textarea 也是 textarea，但它被上面 viewport 那行提前拦下，走不到这里。
const NON_TEXT_INPUT_TYPES = ['checkbox', 'radio', 'button', 'submit', 'range', 'color', 'file']
function isTextEditing(el: Element | null): boolean {
  if (!el) return false
  const e = el as HTMLElement
  if (e.isContentEditable) return true
  switch (e.tagName) {
    case 'TEXTAREA':
      return true
    case 'INPUT':
      return !NON_TEXT_INPUT_TYPES.includes((e as HTMLInputElement).type)
    default:
      return false
  }
}

keyseq.onEcho = (info: EchoInfo) => showEcho(info.message, info.kind)

registerBuiltinCommands({
  openEditor: () => { kmDlg.show = true },
  echo: (m, k) => showEcho(m, k || 'info'),
  activeSessionId: () => insts[active.value]?.id || '',
  // 手查与悬停查共用一套：同一个缓存、同一个提示位置（没会话时只进底部状态区）
  ipLookup: (addr) => void onIPHover(activeTerm(), addr),
  ipUpdate: () => void api.StartIPUpdate()
    .then(() => showEcho('正在更新 IP 库…', 'pending'))
    .catch((e: any) => showEcho(`IP 库更新启不起来：${e?.message || e}`, 'error')),
  getConfig: () => km.value,
  applyConfig: applyKeymap,
})

// 业务命令只要注册即可出现在绑定表下拉里，无需改动引擎。
registerCommand({
  id: 'app.toggle-sidebar',
  title: '界面：显示 / 隐藏站点栏（浮动）',
  description: '默认序列 M-x p；也可把鼠标在窗口左缘停 1 秒唤出，失焦自动收起',
  handler: () => toggleSidebar(),
})

registerCommand({
  id: 'app.toggle-quake-mode',
  title: '窗口：普通 / quake 下拉模式互切',
  description: '默认序列 M-x M-q；跨应用呼出走系统全局热键 Alt+`（两种键位都认）',
  handler: () => { toggleWindowMode() },
})

registerCommand({
  id: 'app.toggle-fullscreen',
  title: '窗口：全屏 / 退出全屏（工具条浮在底缘）',
  description: '默认序列 M-x f；全屏时顶部工具条不再占布局，鼠标在底缘停 1 秒浮出；焦点不在终端时 ESC 也可退出',
  handler: () => { void toggleFullscreen() },
})

registerCommand({
  id: 'tab.prev',
  title: '标签：切到上一个（循环）',
  description: '默认 S-<LEFT>；已在头部时绕到尾部，只剩一个标签时不做动作',
  handler: () => cycleTab(-1),
})

registerCommand({
  id: 'tab.next',
  title: '标签：切到下一个（循环）',
  description: '默认 S-<RIGHT>；已在尾端时绕回头部，只剩一个标签时不做动作',
  handler: () => cycleTab(1),
})

registerCommand({
  id: 'tab.close',
  title: '标签：关闭当前标签',
  description: '默认 M-x k；连着线时按偏好可能弹确认，断开态直接关',
  handler: () => { if (active.value >= 0) void closeTab(active.value) },
})

registerCommand({
  id: 'files.open-manager',
  title: '文件管理器：新建一个双栏文件管理器标签（Total Commander 式）',
  description: '默认序列 M-x e；Tab 切栏，F5/F6 复制移动、F7/F8/F2 建目录/删除/重命名，Enter 打开、F3/Space 预览',
  handler: () => { void newFileManagerTab() },
})

registerCommand({
  id: 'downloads.open-manager',
  title: '下载管理器：预览或删除已下载文章',
  description: '默认序列 M-z d（Alt+Z 后再按 D）；只按自动建立的下载目录操作，不进入目录内部',
  handler: () => { downloadDlg.show = true },
})

registerCommand({
  id: 'editor.open',
  title: '本地文章编辑器：打开当前文章或新建草稿',
  description: '顶栏「编辑器」；在 BBS 发文页打开时可回传正文，其它情况只保存本地草稿',
  handler: () => openManualEditor(),
})

registerCommand({
  id: 'editor.drafts',
  title: '本地文章编辑器：草稿箱',
  description: '编辑器内「草稿箱」；可载入、删除草稿，确定后返回编辑器',
  handler: () => {
    if (!editorDlg.show) openManualEditor()
    openDrafts()
  },
})

// 编辑路径：命令住在 App 侧，但路径栏状态住在独立的 FileManagerView 里，
// 故用 CustomEvent 广播；组件自己判“可不见”（只活动标签响应）。活动标签不是文件管理器时回一句提示。
registerCommand({
  id: 'files.edit-path',
  title: '文件管理器：编辑当前栏的路径（地址栏）',
  description: '默认序列 M-x d；仅当活动标签是文件管理器时生效，回车跳转、Esc 取消',
  handler: () => {
    if (tabs.value[active.value]?.kind !== 'files') { showEcho('当前标签不是文件管理器（先 M-x e 开一个）', 'info'); return }
    window.dispatchEvent(new CustomEvent('ftrw:fm-edit-path'))
  },
})

// 复制高亮行全路径：与 files.edit-path 同一套广播模式，组件自己判可见性。
registerCommand({
  id: 'files.copy-path',
  title: '文件管理器：复制当前栏高亮文件的全路径',
  description: '默认序列 M-x c；仅当活动标签是文件管理器时生效，把光标高亮行的全路径写进剪贴板',
  handler: () => {
    if (tabs.value[active.value]?.kind !== 'files') { showEcho('当前标签不是文件管理器（先 M-x e 开一个）', 'info'); return }
    window.dispatchEvent(new CustomEvent('ftrw:fm-copy-path'))
  },
})

// 手动新增收藏项：同样是广播模式（收藏区与对话框状态都在 FileManagerView 里）。
registerCommand({
  id: 'files.fav-add',
  title: '文件管理器：手动新增收藏项',
  description: '默认序列 M-z h（Alt+Z 后再按 H）；弹框填名字与路径，也可以把行拖到收藏区、或在收藏区空白处右键',
  handler: () => {
    if (tabs.value[active.value]?.kind !== 'files') { showEcho('当前标签不是文件管理器（先 M-x e 开一个）', 'info'); return }
    window.dispatchEvent(new CustomEvent('ftrw:fm-fav-add'))
  },
})

// 终端复制/粘贴：所有终端标签（本机 shell / SSH / Telnet）都生效，activeTerm() 把
// 文件管理器标签与未连线的标签挡在外面。键位不用 Ctrl+Shift+C/V：序列引擎对字母
// 做大小写折叠，C-S-c 与 C-c 归一后是同一个键，而 Ctrl+C 是 shell 的中断键不能占；
// 取经典控制台键 Ctrl+Insert / Shift+Insert（特殊键名不受折叠影响）。
registerCommand({
  id: 'term.copy',
  title: '终端：复制选区到剪贴板',
  description: '默认 C-<INS>（Ctrl+Insert）；shell / SSH / Telnet 通用，先用鼠标框选文字；断线后也能复制回滚缓冲里的旧文字',
  handler: () => {
    const t = activeTerm()
    if (!t) { showEcho('当前标签不是终端（shell / SSH / Telnet）；文件管理器复制路径用 M-x c', 'info'); return }
    const sel = t.selectionText()
    if (!sel) { showEcho('没有选中文字：先用鼠标框选，再按复制', 'info'); return }
    Clipboard.SetText(sel)
      .then(() => showEcho(`已复制选区（${Array.from(sel).length} 字符）到剪贴板`, 'info'))
      .catch((e: any) => showEcho(`写剪贴板失败：${e?.message || e}`, 'error'))
  },
})

registerCommand({
  id: 'term.paste',
  title: '终端：粘贴剪贴板内容',
  description: '默认 S-<INS>（Shift+Insert）；shell / SSH / Telnet 通用，逐行限速送入，末尾不自动回车',
  handler: () => {
    const t = activeTerm()
    if (!t || !t.id) { showEcho('当前标签不是连着线的终端，贴不进去', 'info'); return }
    void Clipboard.Text()
      .then((text) => {
        if (!text) { showEcho('剪贴板里没有文字', 'info'); return }
        return t.pasteText(text).then((r) => showEcho(`已粘贴 ${r.chars} 字符（${r.lines} 行）`, 'info'))
      })
      .catch((e: any) => showEcho(`粘贴失败：${e?.message || e}`, 'error'))
  },
})

// 按序号启动站点：序号是侧栏视觉顺序（grouped() 展开，含本机 shell），小输入框
// 浮在视口左上角；焦点在输入框里时 isTextEditing 豁免，按键不会被序列框架抢走。
registerCommand({
  id: 'site.launch-by-number',
  title: '站点：按侧栏序号启动（小输入框）',
  description: '默认序列 M-x b；输数字回车启动侧栏从上往下第 N 个站点（含本机 shell），Esc 取消',
  handler: () => openSiteNumPrompt(),
})

/* ---------------- 发帖动作（编辑工具栏背后那套） ---------------- */
// 动作本体住在 postactions.ts（读鼠标选区 → 变换 → 原地替换），这里只把界面接上：
// 目标会话、状态区、以及“上次用过哪个分隔符”那份偏好。
configurePost({
  target: () => {
    const t = active.value >= 0 ? insts[active.value] : null
    return t && t.id ? t : null // 还没连上的标签不算目标（送不进去）
  },
  echo: (m, k) => showEcho(m, k || 'info'),
  getSep: () => prefs.value?.postSepChar || '',
  setSep: (ch) => {
    if (!prefs.value || prefs.value.postSepChar === ch) return
    prefs.value.postSepChar = ch
    // 为一个字符走整圈“保存设置”的重活不值，直接整份回写（后端会自己归一代理那些字段）；
    // 写失败也只是下次记不住，不该打断这一次的插入
    api.SetPreferences(prefs.value).catch(() => { /* noop */ })
  },
})

// 七条命令里除 post.insert 外都是“鼠标选区 → 原地替换”这一个动作的不同做法，默认键位收在
// M-x 前缀的同一族里（s 用上次符号 / r 随机一种 / m 逐字随机 / l 打开面板 / v 竖排 / i 灌剪贴板 / t 钉住）。
// post.sep 允许带参（写成 post.sep:·），用户想给常用符号单独配一键就能配。
registerCommand({
  id: 'post.sep',
  title: '发帖：选中文字字间插入分隔符（可写成 post.sep:符号）',
  description: '默认 M-x s；先鼠标框住编辑区那段字，不带参就用上次选定的那个，参数字符会顺手记成新的默认',
  handler: (arg) => { void runSep('fixed', arg || undefined) },
})

registerCommand({
  id: 'post.sep-random',
  title: '发帖：选中文字随机挑一种分隔符插入',
  description: '默认 M-x r；从预置集合里选一个，选中那段全文用同一个',
  handler: () => { void runSep('randomOne') },
})

registerCommand({
  id: 'post.sep-mixed',
  title: '发帖：选中文字逐字随机分隔符',
  description: '默认 M-x m；每两个字之间抽一个不同的',
  handler: () => { void runSep('randomMixed') },
})

registerCommand({
  id: 'post.sep-pick',
  title: '发帖：打开分隔符选择面板',
  description: '默认 M-x l；预置符号、自定义一个、随机一种、逐字随机都从这里进',
  handler: () => { openSepPicker() },
})

registerCommand({
  id: 'post.vertical',
  title: '发帖：选中文字转竖排',
  description: '默认 M-x v；栅格按当前终端列数算，ASCII 全角化，原地替换掉框住的那段',
  handler: () => { void runVertical() },
})

registerCommand({
  id: 'post.insert',
  title: '发帖：原样送入（优先灌回内存备份，没有才读剪贴板；逐行限速，不删任何东西）',
  description: '默认 M-x i；优先把上一次原地替换存进内存的原文备份灌回（不碰系统剪贴板），内存里没有才逐行限速读并送入剪贴板（只读不写）',
  handler: () => { void runRaw() },
})

registerCommand({
  id: 'post.toolbar-toggle',
  title: '发帖：钉住 / 收起编辑工具栏',
  description: '默认 M-x t；钉住后鼠标移开也不收起，反复点按钮时方便',
  handler: () => { toggleToolbarPin() },
})

// 窗口形态（普通 / quake）。与后端共用同一个原生窗口，这里只镜像状态供界面使用。
const winMode = ref<api.WindowModeState>({ mode: 'window', visible: true })
const isQuake = computed(() => winMode.value.mode === 'quake')

async function toggleWindowMode() {
  try {
    winMode.value = await api.ToggleWindowMode()
  } catch (e) {
    showEcho(`切换窗口模式失败：${e}`, 'error')
  }
}

// 原生对话框是独立 HWND，弹出时必然让主窗口失焦。quake 的「失焦即收起」
// 不看这道护栏就会在选完文件、点完“确认断开”后把窗口直接吞掉。
async function withDialogGuard<T>(run: () => Promise<T>): Promise<T> {
  await api.SetDialogGuard(true).catch(() => {})
  try {
    return await run()
  } finally {
    // 对话框已经关闭、焦点正在回到主窗口，稍等一下再拆护栏，免得中间那次
    // 失焦事件被当成「用户切走了」。
    setTimeout(() => { api.SetDialogGuard(false).catch(() => {}) }, 250)
  }
}

async function onKeymapSave(c: api.KeymapConfig, g: api.GlobalKeymap) {
  // 两张表一起提交，但只有应用内那份需要在前端重放：全局热键由后端自己重编译匹配器，
  // 前端只是镜像一份供下次打开编辑器时回填。
  try {
    await api.SaveKeymap(c)
    await api.SaveGlobalKeys(g)
  } catch (e) {
    showEcho(`保存热键表失败：${e}`, 'error')
    return
  }
  gk.value = g
  // 必须先等编辑器卸载：它在挂载期间把引擎强制置为静默，卸载时才恢复，
  // 若先 applyKeymap 再卸载，刚保存的开关会被旧值覆盖回去。
  kmDlg.show = false
  await nextTick()
  applyKeymap(c)
  const gs = g.enabled && g.bindings.length ? `，全局 ${g.bindings.length} 条` : ''
  showEcho(`键序列已保存：${c.bindings.length} 条绑定${gs}${c.enabled ? '' : '（引擎当前停用）'}`, c.enabled ? 'info' : 'warn')
}

// 无边框窗口控制（最小化/最大化切换/关闭）
const isMax = ref(false)
async function winMin() { try { await Window.Minimise() } catch { /* noop */ } }
async function winToggleMax() {
  try { await Window.ToggleMaximise(); isMax.value = await Window.IsMaximised() } catch { /* noop */ }
}
async function winClose() { try { await Window.Close() } catch { /* noop */ } }

// dialog state
const siteDlg = reactive({ show: false, site: null as api.Site | null, index: -1, save: true })
const prefsDlg = reactive({ show: false })
const schemeDlg = reactive({ show: false })
const editorDlg = reactive({
  show: false,
  rev: 0,
  context: null as ComposeContext | null,
  draft: null as api.EditorDraft | null,
  cols: 80,
  busy: false,
  error: '',
})
const draftDlg = reactive({ show: false })
const editorComp = ref<{ focusEditor: () => void; saveNow: () => Promise<void> } | null>(null)
let composingTab: TermTab | null = null
const uploadedPaths = new Set<string>()
let bodyInsertAttempted = false
let bodyInserted = false

function closeDownloadManager() {
  downloadDlg.show = false
  nextTick(() => insts[active.value]?.focus())
}

// 任何全屏对话框开着时，悬浮面板不得浮现（它会滑到遮罩后面，看起来像残留的鬼影）。
// sidebarShown 在上方已引用这里，但它的 getter 只在渲染时求值，不会碰到 TDZ。
const dialogOpen = computed(() => siteDlg.show || prefsDlg.show || schemeDlg.show || kmDlg.show
  || downloadDlg.show || editorDlg.show || draftDlg.show)

/* ---------------- 本地文章编辑器 ---------------- */

function errorText(e: unknown): string { return e instanceof Error ? e.message : String(e) }

function sameProfile(a?: { profileId?: string } | null, b?: { profileId?: string } | null): boolean {
  return !!a?.profileId && a.profileId === b?.profileId
}

function resetEditorFlow() {
  editorDlg.show = false
  editorDlg.context = null
  editorDlg.draft = null
  editorDlg.busy = false
  editorDlg.error = ''
  composingTab = null
  uploadedPaths.clear()
  bodyInsertAttempted = false
  bodyInserted = false
}

function openCompose(tab: TermTab | null, context: ComposeContext | null, draft: api.EditorDraft | null = null): boolean {
  if (editorDlg.show || editorDlg.busy || draftDlg.show || siteDlg.show || prefsDlg.show
    || schemeDlg.show || kmDlg.show || downloadDlg.show || zm.show) return false
  if (context && (!tab || context.sessionId !== tab.id || tab.status !== 'connected')) return false
  // 没有稳定身份时只编辑本地草稿；旧草稿也不能仅凭同名/同端点自动关联到当前账号。
  if (context && !context.profileId) context = null
  keyseq.cancel('')
  resetEditorFlow()
  editorDlg.rev++
  editorDlg.show = true
  editorDlg.context = context
  editorDlg.draft = draft
  editorDlg.cols = tab?.termCols || 80
  composingTab = context ? tab : null
  if (context) tab!.beginCompose()
  return true
}

function openManualEditor() {
  if (editorDlg.show || editorDlg.busy) return
  const tab = activeTerm()
  const context = tab?.site.hostType === 0 ? tab.composeContext() : null
  openCompose(tab, context)
}

/** 草稿箱现在只能从编辑器里面进（工具栏按钮 / 命令 editor.drafts）。 */
async function openDrafts() {
  if (!editorDlg.show || editorDlg.busy) return
  // 先落盘再读列表，避免刚编辑的内容在草稿箱里还是旧快照。
  await editorComp.value?.saveNow()
  if (!editorDlg.show || editorDlg.busy) return
  draftDlg.show = true
}

function closeDrafts() {
  draftDlg.show = false
  nextTick(() => editorComp.value?.focusEditor())
}

/** 当前终端是否停在 BBS 发文页；是则返回可绑定的会话与上下文。 */
function currentComposeTarget(): { tab: TermTab; context: ComposeContext } | null {
  const active = activeTerm()
  const activeCtx = active?.site.hostType === 0 ? active.composeContext() : null
  if (active && activeCtx) return { tab: active, context: activeCtx }
  if (composingTab && composingTab.status === 'connected') {
    const ctx = composingTab.composeContext()
    if (ctx) return { tab: composingTab, context: ctx }
  }
  return null
}

/**
 * 从草稿箱返回编辑器并载入所选草稿（null = 新建空白草稿）。
 *
 * BbsEditorDialog 的 draft 只在 setup 时初始化一次，编辑器还开着时换稿必须靠 rev
 * 重新挂载。回传上下文按“当前终端是否停在 BBS 发文页”实时绑定：只要在发文页，
 * 载入的草稿（不论它之前属于哪个站点）都可以直接回传；离开发文页则退回纯草稿编辑。
 */
function switchEditorDraft(draft: api.EditorDraft | null) {
  if (editorDlg.busy) return
  draftDlg.show = false
  const prevTab = composingTab
  const target = currentComposeTarget()
  if (prevTab && target?.tab !== prevTab) prevTab.dismissCompose()
  resetEditorFlow()
  if (target && openCompose(target.tab, target.context, draft)) return
  if (target) target.tab.dismissCompose()
  openCompose(null, null, draft)
}

function closeEditor() {
  if (editorDlg.busy) return
  draftDlg.show = false
  composingTab?.dismissCompose()
  resetEditorFlow()
  nextTick(() => insts[active.value]?.focus())
}

interface UploadWaiter {
  sessionId: string
  started: boolean
  timer: number
  promise: Promise<void>
  resolve: () => void
  reject: (error: Error) => void
}
const uploadWaiters = new Map<string, UploadWaiter>()

function settleUpload(waiter: UploadWaiter, error?: Error) {
  if (uploadWaiters.get(waiter.sessionId) !== waiter) return
  uploadWaiters.delete(waiter.sessionId)
  window.clearTimeout(waiter.timer)
  if (error) waiter.reject(error)
  else waiter.resolve()
}

function cancelEditorUpload(sessionId: string, message: string) {
  const waiter = uploadWaiters.get(sessionId)
  if (waiter) settleUpload(waiter, new Error(message))
}

function rejectSessionUploads(sessionId: string, message: string) {
  cancelEditorUpload(sessionId, message)
}

function waitForEditorUpload(tab: TermTab): UploadWaiter {
  cancelEditorUpload(tab.id!, '已被新的附件上传替换')
  let resolve!: () => void
  let reject!: (error: Error) => void
  const promise = new Promise<void>((ok, fail) => { resolve = ok; reject = fail })
  const waiter: UploadWaiter = {
    sessionId: tab.id!, started: false, timer: 0, promise, resolve, reject,
  }
  waiter.timer = window.setTimeout(() => {
    const message = waiter.started
      ? '附件上传超过 5 分钟未完成，已请求中止；草稿仍保留在本地'
      : '等待 BBS 启动附件接收超时；请确认当前仍在发文设置页且已启用 ZMODEM'
    if (!waiter.started) console.debug('editorUpload timeout', tab.id, '35s 内未收到任何 ZMODEM 进度事件（未收到服务器 ZRINIT）')
    if (waiter.started) void api.CancelTransfer(tab.id!).catch(() => { /* 会话可能已断开 */ })
    settleUpload(waiter, new Error(message))
  }, 35000)
  uploadWaiters.set(tab.id!, waiter)
  return waiter
}

function notifyEditorUpload(d: api.ZmodemProgress) {
  const waiter = uploadWaiters.get(d.id)
  if (!waiter || (d.direction && d.direction !== 'send')) return
  if ((d.state === 'start' || d.state === 'progress') && !waiter.started) {
    waiter.started = true
    window.clearTimeout(waiter.timer)
    waiter.timer = window.setTimeout(() => {
      void api.CancelTransfer(d.id).catch(() => { /* 会话可能已断开 */ })
      settleUpload(waiter, new Error('附件上传超过 5 分钟未完成，已请求中止；草稿仍保留在本地'))
    }, 300000)
  }
  if (d.state === 'batch-done') {
    // 单文件 error/skipped 不代表整批结束；只有批次终态才能继续灌正文。
    settleUpload(waiter, /跳过|失败/.test(d.message || '')
      ? new Error(`附件未全部上传成功：${d.message}`)
      : undefined)
  } else if (d.state === 'batch-error' || d.state === 'cancelled') {
    settleUpload(waiter, new Error(d.message || '附件上传未完成'))
  }
}

async function uploadEditorAttachments(
  tab: TermTab,
  paths: string[],
  onUploaded: (path: string) => void,
): Promise<void> {
  await uploadEditorAttachmentsSequentially(tab, paths, {
    clearStagedUpload: (id) => api.ClearStagedUpload(id),
    stageUpload: (id, files) => api.StageUpload(id, files),
    transferOne: async (target, path) => {
      // 先挂等待器再发命令，避免服务器很快回传 ZRINIT 时错过首批事件。
      // 大写 U 触发服务端 ZMODEM 接收；水木 getdata 还要回车才提交，小写 u 仅显示 HTTP 地址。
      const waiter = waitForEditorUpload(tab)
      try {
        console.debug('editorUpload trigger', target.id, 'file:', path, 'keys: U + Enter')
        await api.Write(target.id, EDITOR_UPLOAD_TRIGGER)
        await waiter.promise
      } catch (e) {
        settleUpload(waiter, new Error(errorText(e)))
        await waiter.promise.catch(() => { /* 已转成外层错误 */ })
        throw e
      }
    },
  }, onUploaded, (done, total) => {
    editorDlg.error = done === total
      ? '附件已处理，正在进入远端编辑器…'
      : `正在上传附件…（${done}/${total}）`
  })
}

async function submitEditor(draft: api.EditorDraft) {
  if (editorDlg.busy) return
  const tab = composingTab
  const context = editorDlg.context
  if (!tab || !context) {
    // 独立草稿已由对话框自身保存成功，这里只负责收尾。
    resetEditorFlow()
    showEcho('草稿已保存', 'info')
    return
  }
  if (draft.transferState === 'sending' || draft.transferState === 'sent') {
    editorDlg.error = '这篇草稿已开始回传，不能重复提交；请先回终端检查远端正文，或新建草稿。'
    return
  }
  if (bodyInsertAttempted || bodyInserted) {
    editorDlg.error = bodyInserted
      ? '正文已经完整回传，不要重复提交；请回到终端人工发表。'
      : '正文可能已经部分写入远端编辑器，不要直接重复回传。请先回终端检查，或关闭后新建草稿。'
    return
  }
  editorDlg.busy = true
  editorDlg.error = ''
  try {
    if (!tab.id || tab.status !== 'connected') throw new Error('终端会话已断开，草稿已保留')
    let current = tab.composeContext()
    if (!current || !sameProfile(current, context)) throw new Error('当前已离开对应的 BBS 发文页，未发送任何内容')

    if (current.state === 'post-options') {
      const pending = draft.attachments
        .map((a) => a.path)
        .filter((path) => !uploadedPaths.has(path.toLowerCase()))
      if (pending.length) {
        if (!current.canUploadAttachments) throw new Error(current.uploadBlockedReason || '附件只能在发文设置页上传，并且站点必须启用 ZMODEM')
        editorDlg.error = '正在上传附件…'
        await uploadEditorAttachments(tab, pending, (path) => uploadedPaths.add(path.toLowerCase()))
      }
      // 水木在整批附件上传完后还需一次回车接受发文参数，才会进入正文编辑器。
      // 该回车必须排在最后一份 ZFIN/OO 之后；不能再依赖附件间的屏幕重绘识别。
      editorDlg.error = '附件已处理，正在进入远端编辑器…'
      const revision = tab.stateRevision
      await api.Write(tab.id, EDITOR_ENTER_TRIGGER)
      if (!await tab.waitForBbsState('editing', 20000, revision)) {
        throw new Error('等待远端正文编辑器超时；请检查终端画面，草稿和已上传附件状态均已保留')
      }
    }

    const ready = tab.composeContext()
    if (!ready || ready.state !== 'editing' || !sameProfile(ready, context)) {
      throw new Error('当前不在对应 BBS 的远端正文编辑器，未灌入正文')
    }
    if (draft.attachments.some((a) => !uploadedPaths.has(a.path.toLowerCase()))) {
      throw new Error('还有附件未上传，不能从远端正文编辑器继续；请返回发文设置页后再试')
    }
    editorDlg.error = '正在保存回传状态…'
    // 首个字节写出前先落盘；此后关闭重开也会保留“已开始回传”的防重复保护。
    draft = await api.SaveEditorDraft({ ...draft, transferState: 'sending' })
    editorDlg.draft = draft
    editorDlg.error = '正在逐行回传正文…'
    bodyInsertAttempted = true
    await tab.insertText(draft.body)
    bodyInserted = true
    try {
      draft = await markEditorDraftSentAndDelete(
        draft,
        { save: api.SaveEditorDraft, delete: api.DeleteEditorDraft },
        (sent) => { draft = sent; editorDlg.draft = sent },
      )
    } catch (e) {
      if (draft.transferState === 'sent' && draft.synced) {
        throw new Error(`清理本地草稿失败：${errorText(e)}。可到草稿箱手动删除`)
      }
      throw new Error(`正文已回传，但草稿状态保存失败：${errorText(e)}`)
    }
    tab.finishCompose()
    resetEditorFlow()
    showEcho('正文已回传 BBS，尚未发表；请在终端检查后人工发表', 'info', true)
    nextTick(() => insts[active.value]?.focus())
  } catch (e) {
    const reason = errorText(e)
    editorDlg.error = bodyInserted
      ? `正文已完整回传，但回传收尾失败：${reason}。不要重复回传，请直接回终端人工发表。`
      : bodyInsertAttempted
        ? `正文可能已部分写入远端编辑器：${reason}。不要直接重复回传，请先回终端检查。`
        : `回传未完成，草稿已保留：${reason}`
  } finally {
    editorDlg.busy = false
  }
}

// ZMODEM 进度弹窗状态（由 zmodem:progress 事件驱动）
const zm = reactive({ show: false, id: '', direction: 'send', filename: '', size: 0, done: 0, state: '', message: '' })
let zmHideTimer: number | undefined

function onZmCancel() {
  if (zm.id) api.CancelTransfer(zm.id).catch(() => { /* session gone */ })
}

function zmodemFinished(direction: string, state: string): boolean {
  if (state === 'cancelled' || state === 'batch-error') return true
  if (direction === 'send') return state === 'batch-done'
  return state === 'done' || state === 'error' || state === 'skipped'
}

const statusText = (s: string) =>
  ({ connecting: '连接中', connected: '已连接', closed: '已断开', error: '错误', zmodem: '传输' }[s] || s)

function idxOf(tab: TermTab): number { return insts.indexOf(tab) }

/* ---------------- IP 归属地（B8） ---------------- */

// 提示统一前缀：离开地址时靠它判断 echo 区那一行还是不是自己的，
// 已经被菜单、zmodem 接管的提示区就不该由我们收走。
const IP_HINT_HEAD = 'IP 归属地：'
// 一屏里常有好几个相同地址，悬停会反复撞上同一个查询。5 分钟 TTL 是给后台换库
// 留的出口：新库写进来之后旧结论不该一直挂着（库本身也是一天一轮）。
const ipCache = new Map<string, { at: number; text: string }>()
const IP_CACHE_MS = 5 * 60 * 1000
// 只认最新一次悬停：查询是异步的，慢回来的旧结果不该盖住已经切走的地址。
let ipSeq = 0

/** 同一句话写两个地方：底部状态区（一眼扫过）与鼠标旁浮层（就地能看到）。 */
function ipSay(tab: TermTab | null, text: string, kind: 'info' | 'warn' | 'error') {
  showEcho(`${IP_HINT_HEAD}${text}`, kind)
  tab?.setIPOsd(text, kind)
}

/** 悬停命中 / 离开一个 IPv4。ip 为空串表示离开，只收自己发出去的那条提示。 */
async function onIPHover(tab: TermTab | null, ip: string) {
  if (!ip) {
    tab?.setIPOsd('')
    if (echoMsg.value.startsWith(IP_HINT_HEAD)) showEcho('', 'info')
    return
  }
  const hit = ipCache.get(ip)
  if (hit && Date.now() - hit.at < IP_CACHE_MS) {
    ipSay(tab, hit.text, 'info')
    return
  }
  const seq = ++ipSeq
  let res: api.IPLocationResult
  try {
    res = await api.IPLocation(ip)
  } catch (e: any) {
    // 失败也要写到浮层上：「没检测到」与「检测到了但查失败」在界面上必须分得开，
    // 不然用户只能看到一个“没反应”，而两者该修的地方完全不同。
    if (seq === ipSeq) ipSay(tab, `${ip} 查询失败：${e?.message || e}`, 'error')
    return
  }
  if (seq !== ipSeq) return
  if (res.found) {
    ipCache.set(ip, { at: Date.now(), text: res.detail })
    ipSay(tab, res.detail, 'info')
    return
  }
  // 查不到不进缓存：库可能正在后台下、或者用户刚把文件放进目录，下次悬停就该拿到结果
  ipSay(tab, res.error || `${ip} 库里没有这条记录`, 'warn')
}

/**
 * 后端更新事件。失败那条里带着「手动下载 qqwry.dat 放到哪儿」，4 秒抹掉就等于没说，
 * 所以用 sticky；成功与进度正常自动消失。
 */
function onIPProgress(d: api.IPUpdateProgress) {
  if (d.state === 'downloading') {
    showEcho(d.message || '正在更新 IP 库…', 'pending')
    return
  }
  ipCache.clear() // 库可能刚被换掉，旧结论一律作废
  if (d.state === 'error') {
    showEcho(`${d.error || d.message || 'IP 库更新失败'}（可在设置里点「立即更新」重试）`, 'warn', true)
    return
  }
  showEcho(d.message || 'IP 库已更新', 'info')
}

/**
 * 只读调试钩子。鼠标坐标、缓冲区文本、浮层元素这类事只能拿运行时数据判断（日志里
 * 一条查询都没发出去，而代码看上去完全正确，已经连着猜了两轮），所以把应用自己的
 * 对象交给 WebView2 的远程调试端口：
 *
 *	$env:WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS = '--remote-debugging-port=9444'
 *	Start-Process .\bin\ftrw.exe
 *
 * 不新增任何能力（这个窗口本来就能开 DevTools），也不绑进 Wails 接口。
 */
function installDebugHook() {
  const w = window as any
  w.__ftrw = {
    insts, TermTab, onIPHover, showEcho, api, ipSpanAt, hostSpanAt, prefs, sites,
    // 切标签 / 读当前标签：CDP 取证必须对指定的那个会话动手，
    // 否则鼠标事件会落到屏幕上正显示的那个标签（隐藏标签的容器是 display:none）
    setActive, active,
    // 开标签也递出去：工具栏只在有标签时挂载，调试时得先有一个标签才能看到它
    // （只走现成的 newTab，不绕过任何校验）
    newTab,
    // 发帖这一套一并交给调试口：灌入的时序（逐行 + 限速）只能拿真会话验，
    // 把这层递出去就能从 CDP 直接驱动，不必用鼠标去碰那条自动隐藏的浮条
    post: { runSep, runVertical, runRaw, openSepPicker, sepPickerOpen, toolbarPinned, tbShown },
  }
}

async function newTab(site: api.Site) {
  if (!viewport.value) await nextTick()
  const container = document.createElement('div')
  container.className = 'term-container'
  // 动态创建的元素没有 scoped 属性，CSS 里的 .term-container 不生效；用内联样式
  // 强制铺满视口（否则容器只等于 xterm 内容高度，fit 永远算不出足够行数）。
  container.style.position = 'absolute'
  container.style.top = '0'
  container.style.left = '0'
  container.style.right = '0'
  container.style.bottom = '0'
  container.style.padding = '2px'
  container.style.boxSizing = 'border-box'
  container.style.display = 'none'
  viewport.value!.appendChild(container)

  const tab = new TermTab(site, container, { scrollback: prefs.value?.scrollbackLines })
  tab.onLink = (uri) => void onLinkClick(tab, uri)
  tab.onLinkHover = (uri, isActive) => {
    if (activeTerm() !== tab || dialogOpen.value || !prefs.value?.imageViewerEnabled) {
      tab.cancelLinkHover() // 本次未接单，鼠标再移动时才允许重新计时
      return
    }
    void onLinkClick(tab, uri, true, isActive)
  }
  // 断线后的按键出口：空格关掉本标签（用 idxOf 现取现算，免得标签前后变动时关错），
  // 回车重连（复用 api.Connect 起新会话、api.Disconnect 清掉旧的死会话）。
  tab.onDisconnectedSpace = () => { const i = idxOf(tab); if (i >= 0) void closeTab(i) }
  tab.onDisconnectedEnter = () => { void reconnectTab(tab) }
  tab.onCompose = (context) => {
    if (activeTerm() !== tab) return false
    return openCompose(tab, context)
  }
  // 鼠标点菜单：开关取偏好（旧 prefs.json 没这个键时算开），悬停命中的提示进 echo 区
  tab.menuClick = prefs.value?.menuClickEnabled !== false
  tab.onMenuHint = (label) => showEcho(`点菜单：${label}`, 'info')
  // 悬停查 IP 归属地：旧 prefs.json 没这个键时算开（与点菜单同一套兼容写法）
  tab.ipHoverEnabled = prefs.value?.ipLocationEnabled !== false
  tab.onIPHint = (ip) => void onIPHover(tab, ip)
  // Alt+单击的诊断：界面已经就地弹了，这里再往文件日志写一份，这样就算
  // 浮层本身坏了（另一种坏法）也能从日志里看出前端到底跑到了哪一步。
  tab.onIPProbe = (msg) => {
    api.IPNote(msg).catch(() => { /* 日志通路掉了不该影响界面 */ })
  }
  // 配色按站点设置立即套用：以前只有去动下拉框才会 applyScheme，新标签一直顶着
  // 内置默认色跑；而「总是高亮 / ANSI 颜色」要靠调色板算默认前景，不套用就判错。
  const sc = schemes.value.find((x) => x.name === site.colorScheme) || schemes.value[0]
  if (sc) tab.applyScheme(sc)
  insts.push(tab)
  tabs.value.push({ id: '', title: tab.title, status: 'connecting' })
  const myIdx = insts.length - 1
  setActive(myIdx)

  try {
    const id = await api.Connect(site)
    tab.id = id
    byId.set(id, tab)
    tab.syncSize() // 首连前 fit 完的 onResize 被丢了，不补这一刀后端一直按 80x25 排版
    // 后端在 Connect() 返回前就已 emitStatus(connected)，但该事件早于上面的 byId.set，
    // 会被 handler 因查不到 tab 而丢弃，导致状态栏永远停在初始「连接中」。Connect 未抛异常
    // 即代表连接已建立，这里手动补一次 connected 状态。
    tab.setStatus('connected')
    if (tabs.value[myIdx]) { tabs.value[myIdx].id = id; tabs.value[myIdx].status = 'connected' }
  } catch (e: any) {
    tab.write(`\r\n\x1b[31m连接失败: ${e?.message || e}\x1b[0m\r\n`)
    tab.setStatus('error')
    if (tabs.value[myIdx]) tabs.value[myIdx].status = 'error'
  }
  // 自动登录（preLogin → 用户名 → 密码 → postLogin）已下沉到后端阶段机处理，
  // 会按登录提示推进且自动重连后会重新登录；这里旧式固定延时发 preLogin 的 hack
  // 必须移除，否则会与后端重复注入一次输入。
}

// activeTerm：活动标签不一定是终端（文件管理器标签混在 insts 里）。凡是要摸
// 终端专属成员（site / term / IP 缓存 / 配色）的地方都先过这道闸，FmTab 没有
// site，返回 null，让那些逻辑对文件标签自然空转，而不是拿到一个假 TermTab 崩属性。
function activeTerm(): TermTab | null {
  const t = active.value >= 0 ? insts[active.value] : null
  return t && t.site ? t : null
}

// newFileManagerTab：命令 / 工具栏入口。开一个 FmTab（独立 Vue 根挂在 viewport 里），
// 复用 newTab 那套铺满容器 + setActive 显隐/聚焦；FmTab 鸭子类型对齐通用标签逻辑，
// 故 cast 进 insts（见 fmtab.ts 注释）。
async function newFileManagerTab(state?: FmSnapshot) {
  if (!viewport.value) await nextTick()
  const container = document.createElement('div')
  container.className = 'fm-container'
  container.style.position = 'absolute'
  container.style.top = '0'
  container.style.left = '0'
  container.style.right = '0'
  container.style.bottom = '0'
  container.style.display = 'none'
  viewport.value!.appendChild(container)
  const fm = new FmTab(container, { state, onState: () => scheduleFmSave() })
  insts.push(fm as unknown as TermTab)
  tabs.value.push({ id: '', title: '文件管理器', status: 'ready', kind: 'files' })
  setActive(insts.length - 1)
  scheduleFmSave()
}

// collectFmState 按标签顺序收文件标签会话：每栏路径+活动栏，外加活动标签在
// 文件标签里的序号（-1 = 活动的不是文件标签）。启动只还原文件标签，序号直接可用。
function collectFmState(): api.FMState {
  const out: api.FMTabState[] = []
  let activeFile = -1
  for (let i = 0; i < insts.length; i++) {
    if (tabs.value[i]?.kind !== 'files') continue
    if (i === active.value) activeFile = out.length
    const snap = (insts[i] as unknown as FmTab).snapshot
    out.push(snap ? { panes: [...snap.panes], active: snap.active } : { panes: ['', ''], active: 0 })
  }
  return { tabs: out, active: activeFile }
}

// 导航/切栏/开关/重排标签后防抖落盘；beforeunload 再补一刀兜底。
let fmSaveTimer: number | undefined
function scheduleFmSave() {
  if (fmSaveTimer) clearTimeout(fmSaveTimer)
  fmSaveTimer = window.setTimeout(() => {
    fmSaveTimer = undefined
    void api.SetFMState(collectFmState()).catch(() => {})
  }, 500)
}
function onSaveFmBeforeUnload() {
  void api.SetFMState(collectFmState()).catch(() => {})
}

/**
 * revealInFileManager：启动器 Shift+Enter / Alt+Enter 的后端事件落点（后端已把主窗
 * 提到前台，这里只负责前端）。“已有文件管理器标签就复用（多个取最后一个）、没有
 * 就新建”，两种情况都先把它激活到前台，再以 CustomEvent 广播给 FileManagerView 定位。
 * 广播走 nextTick：新建标签时组件 onMounted 刚挂好监听、initial load 也已排入，下一个
 * 滴答再发才能既命中监听者、又不与首屏加载抢游标。可见性判定交给接收方（offsetParent）。
 */
function revealInFileManager(path: string, preview: boolean) {
  const dispatch = () => window.dispatchEvent(new CustomEvent('ftrw:fm-reveal', { detail: { path, preview } }))
  let idx = -1
  for (let i = tabs.value.length - 1; i >= 0; i--) {
    if (tabs.value[i].kind === 'files') { idx = i; break }
  }
  if (idx < 0) {
    // 没有文件管理器标签：新建（newFileManagerTab 内部会 setActive 到最后一个）再广播。
    void newFileManagerTab().then(() => nextTick(dispatch))
    return
  }
  setActive(idx)
  nextTick(dispatch)
}

let linkOpenSeq = 0

/**
 * 点击或悬停超链接：交给同一个预览窗口。
 *
 * 清单取自当前屏幕（tab.collectLinks()），所以点开一张图之后还能在这一帖的图里
 * 循环着翻；被点的那条万一不在清单里（跨行折断一类）就单独补一条，保证「点了必有
 * 反应」。扩展名判不准的先问一次服务器：BBS 的图大量走 att.php?... 或纯附件号，
 * 误判成网页就得把整个窗口交给对方文档，缩放/翻页/另存为全都画不出来；而且真文件名
 * 只在服务器的响应头里，不探测就只能拿地址末段当名字。
 * 点击在偏好里关掉预览时退回系统浏览器；悬停不打扰用户，直接跳过。
 */
async function onLinkClick(tab: TermTab, uri: string, hover = false, isHoverActive?: () => boolean) {
  if (!prefs.value?.imageViewerEnabled) {
    if (hover) return
    try {
      await api.OpenExternalURL(uri)
    } catch (e) {
      showEcho(`打开链接失败：${e}`, 'error')
    }
    return
  }
  // 探测是异步的：用户已经移开、切标签或改用点击时，迟到的结果不能再抢预览窗口。
  const seq = ++linkOpenSeq
  const obsolete = () => seq !== linkOpenSeq
    || (hover && (activeTerm() !== tab || dialogOpen.value || (!!isHoverActive && !isHoverActive())))
  if (obsolete()) return
  const scanned = tab.collectLinks()
  // 悬停只探测光标下这一条，不能因为鼠标扫过一个链接就把整屏未知链接都请求一遍。
  const hovered = scanned.find((it) => it.url === uri)
  const targets = hover
    ? probeTargets(hovered ? [hovered] : [{ url: uri, kind: classifyURL(uri), name: linkName(uri) }])
    : probeTargets(scanned)
  const list = applyProbe(scanned, targets, await probeInfos(targets))
  if (obsolete()) return
  let clicked = list.find((it) => it.url === uri)
  if (!clicked) {
    // 屏幕里没扫到：单独探这一条，别让它因为扩展名不明就退化成开网页
    const solo = (await probeInfos([uri]))[0]
    if (obsolete()) return
    const name = (solo?.name || '').trim()
    clicked = {
      url: uri,
      kind: asKind(solo?.kind) || classifyURL(uri),
      name: name && !looksGenericName(name) ? name : linkName(uri),
    }
  }
  let items: PreviewItem[]
  if (clicked.kind === 'page') {
    items = [clicked]
  } else {
    items = mediaOnly(list)
    if (!items.some((it) => it.url === uri)) items = [clicked, ...items]
  }
  const index = Math.max(0, items.findIndex((it) => it.url === uri))
  try {
    if (obsolete()) return
    await api.OpenPreview(items, index)
  } catch (e) {
    if (!obsolete()) showEcho(`预览打开失败：${e}`, 'error')
  }
}

/** 问后端一批链接的真实类型与文件名。探测不许拖垮点击：失败就当没探到，退回原判。 */
async function probeInfos(urls: string[]): Promise<api.ProbeResult[]> {
  if (!urls.length) return []
  try {
    return (await api.ProbePreviewMany(urls)) || []
  } catch {
    return []
  }
}

function localPreviewKind(kind: string): api.PreviewItem['kind'] {
  switch (kind) {
    case 'image': case 'audio': case 'video': return kind
    case 'text': case 'html': return 'text' // 本地 HTML 按源码显示，不在带后端绑定的窗口里执行
    case 'pdf': return 'pdf'
    default: return 'file'
  }
}

function localPathName(path: string): string {
  return path.replace(/\\/g, '/').split('/').filter(Boolean).pop() || path
}

let downloadPreviewSeq = 0

/** 下载完成后由后端给出正文/附件路径，前端签成本地 URL 后直接打开预览窗口。 */
async function openDownloadedPreview(d: api.ZmodemDownloaded) {
  if (!d || d.direction !== 'recv' || !Array.isArray(d.paths) || !d.paths.length) return
  const seq = ++downloadPreviewSeq
  const items: api.PreviewItem[] = []
  for (let i = 0; i < d.paths.length; i++) {
    const path = d.paths[i]
    try {
      const ref = await api.FilePreview(path)
      if (!ref?.url) continue
      items.push({
        url: ref.url,
        kind: localPreviewKind(ref.kind),
        name: d.split && i === 0 ? '正文' : localPathName(path),
        path,
      })
    } catch {
      // 单个附件失效不应挡住其余内容；后端已保证原始文件仍在下载目录。
    }
  }
  if (seq !== downloadPreviewSeq) return
  if (!items.length) {
    showEcho(`下载已完成，但没有可预览的文件：${d.directory}`, 'warn')
    return
  }
  try {
    await api.OpenPreview(items, 0)
  } catch (e) {
    showEcho(`下载预览打开失败：${e}`, 'error')
  }
}

function setActive(i: number) {
  active.value = i
  insts.forEach((t, idx) => { t.container.style.display = idx === i ? 'block' : 'none' })
  const t = insts[i]
  // 切回一个已经停在发文页的标签时补一次自动接管；文件管理器没有 site/terminal 方法。
  if (t?.site) {
    const context = t.autoComposeContext()
    if (context) openCompose(t, context)
  }
  nextTick(() => { if (t) { t.fitNow(); if (!editorDlg.show) t.focus() } })
}

/**
 * 在标签间循环切换：delta 为 +1（往后）或 -1（往前）。
 *
 * 取余而不是限幅，所以从尾部再往右会回到头部 —— “循环”就是这条绑定的全部语义。
 * 只有一个标签时直接返回：不做动作也不回显，避开在状态区刷没意义的提示。
 */
function cycleTab(delta: number) {
  const n = insts.length
  if (n < 2 || active.value < 0) return
  setActive((active.value + delta + n) % n)
}

// —— 标签拖动排序（HTML5 DnD）——
// from 是拖源索引；over/after 记录当前悬停的「插入缝」：标签左半=插它前面、
// 右半=插它后面，容器空白处=落尾。拖拽期间不动数组，drop 才一次性重排。
const tabDrag = reactive({ from: -1, over: -1, after: false })

function resetTabDrag() { tabDrag.from = -1; tabDrag.over = -1; tabDrag.after = false }

function onTabDragStart(i: number, e: DragEvent) {
  tabDrag.from = i
  tabDrag.over = -1
  if (e.dataTransfer) {
    e.dataTransfer.effectAllowed = 'move'
    e.dataTransfer.setData('text/plain', String(i)) // 部分引擎不 setData 就不起拖
  }
}

function onTabDragOver(i: number, e: DragEvent) {
  if (tabDrag.from < 0) return
  e.preventDefault() // 不放行 drop 就不会触发
  if (e.dataTransfer) e.dataTransfer.dropEffect = 'move'
  const r = (e.currentTarget as HTMLElement).getBoundingClientRect()
  tabDrag.over = i
  tabDrag.after = e.clientX > r.left + r.width / 2
}

// 只处理容器自身的空白区（子标签冒泡上来时 target 不是 currentTarget）：落尾。
function onTabsDragOver(e: DragEvent) {
  if (tabDrag.from < 0 || e.target !== e.currentTarget) return
  e.preventDefault()
  tabDrag.over = tabs.value.length - 1
  tabDrag.after = true
}

// drop 只挂容器一份：落在子标签上会冒泡到这里，统一处理。
function onTabDrop() {
  const { from, over, after } = tabDrag
  resetTabDrag()
  if (from < 0 || over < 0) return
  let to = over + (after ? 1 : 0)
  if (from < to) to-- // 先摘掉拖源，插入缝随之左移一格
  moveTab(from, to)
}

function tabDropClass(i: number) {
  if (tabDrag.from < 0 || tabDrag.over !== i) return ''
  return tabDrag.after ? 'drop-after' : 'drop-before'
}

/**
 * 把标签从 from 挪到 to（最终索引）：insts 与 tabs 同步 splice，active 按位置
 * 重映射，再 setActive 重刷容器显隐 —— 容器按索引叠放，重排后必须重刷一次。
 * byId 按会话 id 查、idxOf 即时求值，都与索引无关，重排不影响。
 */
function moveTab(from: number, to: number) {
  if (from === to || from < 0 || to < 0 || from >= insts.length || to >= insts.length) return
  const [inst] = insts.splice(from, 1)
  insts.splice(to, 0, inst)
  const [meta] = tabs.value.splice(from, 1)
  tabs.value.splice(to, 0, meta)
  const a = active.value
  if (a === from) active.value = to
  else if (from < a) active.value = to < a ? a : a - 1
  else if (from > a) active.value = to <= a ? a + 1 : a
  setActive(active.value)
  scheduleFmSave()
}

async function closeTab(i: number) {
  const t = insts[i]
  if (!t) return
  if (t.status === 'connected' && prefs.value?.confirmClose) {
    const r = await withDialogGuard(() => Dialogs.Question({
      Title: 'FTRW',
      Message: `断开 “${t.title}” ？`,
      Buttons: [{ Label: '断开', IsDefault: true }, { Label: '取消', IsCancel: true }],
    }))
    if (r !== '断开') return
  }
  if (t.id) { rejectSessionUploads(t.id, '终端标签已关闭'); api.Disconnect(t.id); byId.delete(t.id) }
  if (composingTab === t) resetEditorFlow()
  t.dispose()
  t.container.remove()
  insts.splice(i, 1)
  tabs.value.splice(i, 1)
  if (active.value >= insts.length) active.value = insts.length - 1
  if (insts.length) setActive(active.value)
  scheduleFmSave()
}

/**
 * 重连一个已断开的标签：先 Disconnect 清掉旧的死会话（顺带停掉它的自动重连协程），
 * 再用站点参数 api.Connect 起一个新会话换上 id；标签本身、滚动缓冲、窗口都不动。
 * 若从没连上过（tab.id 为空，首连就抛错、后端已自行移除），则直接 Connect 补上。
 */
async function reconnectTab(tab: TermTab) {
  const mi = idxOf(tab)
  if (mi < 0) return
  if (tab.status === 'connected' || tab.status === 'connecting') return
  tab.setStatus('connecting')
  if (tabs.value[mi]) tabs.value[mi].status = 'connecting'
  const old = tab.id
  if (old) { rejectSessionUploads(old, '终端正在重连'); api.Disconnect(old).catch(() => { /* 死会话断开失败无所谓 */ }); byId.delete(old) }
  tab.write('\r\n\x1b[90m[正在重连…]\x1b[0m\r\n')
  try {
    const id = await api.Connect(tab.site)
    tab.id = id
    byId.set(id, tab)
    // 新会话的尺寸是按站点默认（80x25）起步的；标签已经 fit 到位、重连时不会再生
    // onResize，不主动补一刀的话远端会按默认尺寸排版、菜单分栏错位。
    tab.syncSize()
    // 同 newTab：Connect 返回前的 connected 事件早于 byId.set 会被丢弃，这里补一次。
    tab.setStatus('connected')
    if (tabs.value[mi]) { tabs.value[mi].id = id; tabs.value[mi].status = 'connected' }
    showEcho('已重连', 'info')
  } catch (e: any) {
    tab.write(`\r\n\x1b[31m重连失败: ${e?.message || e}\x1b[0m\r\n`)
    tab.setStatus('error')
    if (tabs.value[mi]) tabs.value[mi].status = 'error'
    showEcho(`重连失败: ${e?.message || e}`, 'error')
  }
}

function openQuickConnect() {
  api.DefaultSite().then((s) => { s.name = ''; Object.assign(siteDlg, { show: true, site: s, index: -1, save: false }) })
}

async function openSiteEditor(index: number) {
  const s = index >= 0 ? { ...sites.value[index] } : await api.DefaultSite()
  Object.assign(siteDlg, { show: true, site: s, index, save: true })
}

async function onSiteSaved(site: api.Site, index: number, save: boolean, connect: boolean) {
  const previous = save && index >= 0 ? sites.value[index] : null
  let savedSite = site
  if (save) {
    await api.SaveSite(index, site)
    await refreshSites()
    if (index >= 0) savedSite = sites.value[index] || site
  }
  siteDlg.show = false
  // 已打开标签按不可变 profileId 即时套用新字体/排版和 autoEditor；
  // 改名、换主机都不会错认账号。
  if (previous) {
    for (const t of insts) {
      if (sameProfile(t.site, previous)) {
        t.applyFontOptions(savedSite)
      }
    }
  }
  if (connect) await newTab(savedSite)
  else showEcho('站点已保存', 'info')
}

async function removeSite(index: number) { await api.DeleteSite(index); await refreshSites() }
async function refreshSites() { sites.value = await api.ListSites() }

// 扫描本机 shell：后端探测 cmd/PowerShell/pwsh/Git Bash/WSL 等，落成 shell 组的站点条目。
// 启动时静默跑一次（auto 发现不弹窗），侧栏 ⟳ 手动跑一次则报计数。
const shellScanning = ref(false)
async function scanShells(report: boolean) {
  if (shellScanning.value) return
  shellScanning.value = true
  try {
    const r = await api.SyncShells()
    const changed = (r.added || 0) + (r.updated || 0) + (r.removed || 0)
    if (changed > 0) await refreshSites()
    if (report) {
      showEcho(changed === 0
        ? `本机 shell 无变化（共 ${r.shells?.length || 0} 个）`
        : `本机 shell：新增 ${r.added || 0}、更新 ${r.updated || 0}、移除 ${r.removed || 0}`,
        'info')
    }
  } catch (e: any) {
    if (report) showEcho('扫描本机 shell 失败：' + (e?.message || e), 'warn')
    else console.warn('scanShells', e)
  } finally {
    shellScanning.value = false
  }
}

function dotClass(site: api.Site) {
  if (site.protocolType === 3) return 'local'
  return site.protocolType === 0 ? 'tel' : 'ssh'
}

// shell 条目把协议列换成「shell」，比显示 “Local” 直观；名字空时退回路径末尾的程
// 序名，避免侧栏只剩一个反斜杠串。
function protoLabel(site: api.Site) { return site.protocolType === 3 ? 'shell' : api.PROTOCOLS[site.protocolType] }
function siteLabel(site: api.Site) {
  if (site.name) return site.name
  if (site.protocolType === 3) return String(site.host || '').split(/[\\/]/).pop() || site.host
  return site.host
}

function grouped(): { name: string; items: { site: api.Site; index: number }[] }[] {
  const map = new Map<string, { site: api.Site; index: number }[]>()
  sites.value.forEach((site, index) => {
    const g = site.group || '默认分组'
    if (!map.has(g)) map.set(g, [])
    map.get(g)!.push({ site, index })
  })
  return [...map.entries()].map(([name, items]) => ({ name, items }))
}

// —— M-x b：按侧栏序号启动站点 ——
// 序号按侧栏视觉顺序（grouped() 展开序）数，不是 sites 数组原始序：分组交错时
// 两者不同，用户数的是他看到的。本机 shell 也在列表里，自然计入。
const numPrompt = reactive({ show: false, value: '' })
const numPromptEl = ref<HTMLInputElement | null>(null)
const orderedSiteList = computed(() => grouped().flatMap((g) => g.items))

const numPromptTarget = computed(() => {
  const n = Number(numPrompt.value.trim())
  if (!Number.isInteger(n) || n < 1) return null
  return orderedSiteList.value[n - 1]?.site ?? null
})

const numPromptHint = computed(() => {
  if (!numPrompt.value.trim()) return '回车启动 · Esc 取消'
  const t = numPromptTarget.value
  return t ? `→ ${siteLabel(t)}` : '无此序号的站点'
})

function openSiteNumPrompt() {
  numPrompt.value = ''
  numPrompt.show = true
  nextTick(() => { numPromptEl.value?.focus(); numPromptEl.value?.select() })
}

function closeSiteNumPrompt() {
  numPrompt.show = false
  // 焦点还给原活动标签，免得 Esc 之后按键落在 body 上没了响应
  const t = active.value >= 0 ? insts[active.value] : null
  if (t) t.focus()
}

function submitSiteNum() {
  const site = numPromptTarget.value
  if (!site) {
    showEcho(`请输入 1-${orderedSiteList.value.length} 的整数（侧栏从上往下，含本机 shell）`, 'warn')
    numPromptEl.value?.select()
    return
  }
  numPrompt.show = false
  void newTab(site) // newTab 内部 setActive 会聚焦新标签，不用这里还焦点
}

// 工具栏不再放「上传」按钮：BBS 的上传由对端跑 sz 触发，收到 ZRQINIT 后
// zmodemEngine.promptUploadFiles 会自己弹原生选文件框，手动入口反而容易误操作。

let offData: () => void, offStatus: () => void, offZ: () => void, offDownloaded: () => void, offMode: (() => void) | undefined
let offIP: (() => void) | undefined
let offReveal: (() => void) | undefined

onMounted(async () => {
  prefs.value = await api.GetPreferences()
  await refreshSites()
  schemes.value = await api.ListSchemes()
  // 首次扫描放后台：WSL 探针最长要 3 秒，不能让它挡在第一帧之前。扫完自动刷新列表。
  void scanShells(false)
  installDebugHook()

  offData = api.onTermData((d) => { byId.get(d.id)?.write(d.data) })
  offStatus = api.onTermStatus((d) => {
    const t = byId.get(d.id)
    if (!t) return
    t.setStatus(d.status)
    if (d.status === 'closed' || d.status === 'error') rejectSessionUploads(d.id, '终端连接已断开')
    if (d.title) t.title = d.title
    const mi = idxOf(t)
    if (mi >= 0 && tabs.value[mi]) {
      tabs.value[mi].status = d.status
      if (d.title) tabs.value[mi].title = d.title
    }
  })
  offZ = api.onZmodem((d) => {
    const t = byId.get(d.id)
    if (!t) { rejectSessionUploads(d.id, '终端会话已断开'); return }
    notifyEditorUpload(d)
    if (zmHideTimer) { clearTimeout(zmHideTimer); zmHideTimer = undefined }
    const fin = zmodemFinished(d.direction || zm.direction, d.state)
    // 结束事件的 size/filename 可能为空，沿用进行中状态里的值让弹窗信息完整
    zm.show = true
    zm.id = d.id
    zm.direction = d.direction || zm.direction
    zm.filename = d.filename || (fin ? zm.filename : '')
    zm.size = d.size > 0 ? d.size : (fin ? zm.size : 0)
    zm.done = d.done > 0 ? d.done : (d.state === 'done' ? (d.size > 0 ? d.size : zm.done) : (fin ? zm.done : 0))
    zm.state = d.state
    zm.message = d.message
    if (fin) {
      // 终态自动收起：完成/取消 1 秒后消失；失败/跳过留 10 秒供看清原因（也可手动 ✕）
      const st = d.state
      const hideMs = (st === 'done' || st === 'batch-done' || st === 'cancelled') ? 1000 : 10000
      zmHideTimer = window.setTimeout(() => { if (zm.state === st) zm.show = false }, hideMs)
    }
    // 状态栏简短提示（保留旧行为）
    if (fin) {
      zmodemMsg.value = d.message
      setTimeout(() => { if (zmodemMsg.value === d.message) zmodemMsg.value = '' }, 5000)
    }
  })
  offDownloaded = api.onZmodemDownloaded((d) => { void openDownloadedPreview(d) })
  offIP = api.onIPUpdate(onIPProgress)
  // 启动器发来的“在文件管理器里显示这条路径”（Shift+Enter 定位、Alt+Enter 额外预览）。
  offReveal = api.onFileManagerReveal((d) => { if (d && d.path) revealInFileManager(d.path, !!d.preview) })
  window.addEventListener('resize', onWinResize)
  window.addEventListener('blur', onWindowBlur)
  try { applyKeymap(await api.GetKeymap()) } catch { /* 读不到就用出厂默认表 */ }
  try { gk.value = await api.GetGlobalKeys() } catch { /* 全局表读不到不影响应用内绑定 */ }
  window.addEventListener('keydown', onGlobalKey, true)
  Window.IsMaximised().then((v) => { isMax.value = v }).catch(() => {})
  Window.IsFullscreen().then((v) => { isFull.value = v }).catch(() => {})

  // 窗口形态：先拉一次快照，再订阅后端变更（全局热键与托盘都会广播）。
  // 从 quake 热键呼出时 webview 可能刚从隐藏中恢复，终端需要一次重新 fit + 聚焦，
  // 否则看上去是一片旧尺寸、且键盘输入没落到终端里。
  try { winMode.value = await api.GetWindowMode() } catch { /* 保持默认 */ }
  offMode = api.onWindowMode((d) => {
    const wasVisible = winMode.value.visible
    winMode.value = d
    if (d.visible && !wasVisible) {
      nextTick(() => { const t = insts[active.value]; if (t) { t.fitNow(); t.focus() } })
    }
  })

  // 还原文件管理器会话：上次开了几个标签、每标签每栏路径、活动标签。
  // 终端会话不持久化，启动时只有文件标签，保存的「文件标签里序号」即整体索引。
  try {
    const fm = await api.GetFMState()
    for (const t of (fm?.tabs || []).slice(0, 16)) {
      const panes = [t?.panes?.[0] || '', t?.panes?.[1] || '']
      if (!panes[0] && !panes[1]) continue
      await newFileManagerTab({ panes, active: t.active === 1 ? 1 : 0 })
    }
    if (fm && fm.active >= 0 && fm.active < insts.length && tabs.value[fm.active]?.kind === 'files') setActive(fm.active)
  } catch { /* 会话读不到不影响启动 */ }
  window.addEventListener('beforeunload', onSaveFmBeforeUnload)
})

onBeforeUnmount(() => {
  for (const id of [...uploadWaiters.keys()]) rejectSessionUploads(id, '应用正在关闭')
  offData?.(); offStatus?.(); offZ?.(); offDownloaded?.(); offMode?.(); offIP?.(); offReveal?.()
  if (zmHideTimer) clearTimeout(zmHideTimer)
  if (echoTimer) clearTimeout(echoTimer)
  if (fmSaveTimer) clearTimeout(fmSaveTimer)
  clearSideHide()
  window.removeEventListener('resize', onWinResize)
  window.removeEventListener('blur', onWindowBlur)
  window.removeEventListener('keydown', onGlobalKey, true)
  window.removeEventListener('beforeunload', onSaveFmBeforeUnload)
})

function onWinResize() {
  insts[active.value]?.fitNow()
  Window.IsMaximised().then((v) => { isMax.value = v }).catch(() => {})
  Window.IsFullscreen().then((v) => { isFull.value = v }).catch(() => {})
}

function applySchemeToActive() {
  const t = activeTerm()
  if (!t) return
  const sc = schemes.value.find((s) => s.name === t.site.colorScheme) || schemes.value[0]
  t.applyScheme(sc || null)
}

const activeScheme = computed({
  // 活动标签可能是文件管理器（FmTab 没有 site），统一经 activeTerm() 闸，
  // 非终端时读空串 / 写不生效，避免渲染期访问 undefined.site 抛错。
  get: () => activeTerm()?.site.colorScheme || '',
  set: (v: string) => {
    const t = activeTerm()
    if (!t) return
    t.site.colorScheme = v
    applySchemeToActive()
  },
})

async function savePrefs(p: api.Preferences) {
  await api.SetPreferences(p)
  prefs.value = p
  prefsDlg.show = false
  // 点菜单开关与回滚行数对手上已经开着的标签立即生效，不必重开
  for (const t of insts) {
    t.menuClick = p.menuClickEnabled !== false
    t.ipHoverEnabled = p.ipLocationEnabled !== false
    t.setScrollback(p.scrollbackLines)
  }
  ipCache.clear()
  // 库路径 / 下载地址可能刚改过：让后端重找一次，不然这一轮还是拿着旧文件
  await api.IPReload().catch(() => { /* 重读失败不影响偏好已保存 */ })
  // 托盘显隐等原生侧设置需要推给 AppService 重放
  await api.ApplyAppPreferences().catch(() => { /* 不影响偏好已保存 */ })
}

const cur = computed(() => (active.value >= 0 ? { meta: tabs.value[active.value], inst: insts[active.value] } : null))
</script>

<template>
  <div class="app" :class="{ quake: isQuake, full: isFull }"
       @mousemove.capture="onAppMove" @mouseleave="onAppLeave">
    <div class="topbar" :class="{ 'tb-float-on': isFull && tbFloat }">
      <span class="brand">FTRW</span>
      <button @click="toggleSidebar" :title="sidebarShown ? '隐藏站点栏（Alt+X P）' : '显示站点栏（Alt+X P，或鼠标移到窗口左缘）'">☰ 站点</button>
      <button @click="openQuickConnect" title="新建连接">＋ 连接</button>
      <button @click="closeTab(active)" :disabled="active < 0" title="关闭当前标签">✕ 断开</button>
      <!-- 标签页跟工具栏共用一行：多一个会话就少不了一行高，窄屏下标签区自己滚动 -->
      <div class="tabs" v-if="tabs.length" @dragover="onTabsDragOver" @drop.prevent="onTabDrop">
        <div v-for="(t, i) in tabs" :key="i" class="tab" draggable="true" :class="[{ on: i === active, dragging: tabDrag.from === i }, tabDropClass(i)]" @click="setActive(i)" @dragstart="onTabDragStart(i, $event)" @dragover="onTabDragOver(i, $event)" @dragend="resetTabDrag">
          <span class="tdot" :class="t.status"></span>
          <span class="ttitle" :title="t.title">{{ t.title }}</span>
          <span class="tclose" @click.stop="closeTab(i)">✕</span>
        </div>
      </div>
      <!-- 全屏时状态条收起了，热键/按钮的回显改住在工具条里，否则提示没了落点 -->
      <span class="echo fb-echo" :class="'echo-' + echoKind" v-if="isFull && echoMsg">{{ echoMsg }}</span>
      <div class="spacer" />
      <button @click="toggleWindowMode()" :class="{ 'mode-on': isQuake }"
              :title="isQuake ? '回到普通窗口（M-x M-q）' : '切到 quake 下拉窗口（M-x M-q / 全局 Alt+`）'">{{ isQuake ? '▾ quake' : '▢ 普通' }}</button>
      <button @click="toggleFullscreen" :class="{ 'mode-on': isFull }"
              :title="isFull ? '退出全屏（M-x f；焦点不在终端时 ESC 也退出）' : '全屏（M-x f；工具条收进底缘，鼠标停 1 秒浮出）'">{{ isFull ? '⛶ 退出全屏' : '⛶ 全屏' }}</button>
      <select v-model="activeScheme" :disabled="active < 0" title="配色方案">
        <option v-for="s in schemes" :key="s.name" :value="s.name">{{ s.name }}</option>
      </select>
      <button @click="downloadDlg.show = true" title="下载管理器（Alt+Z 后再按 D）">下载</button>
      <button @click="openManualEditor" :disabled="editorDlg.busy" title="打开本地文章编辑器（草稿箱在编辑器内）">编辑器</button>
      <button @click="schemeDlg.show = true" title="配色方案编辑">🎨</button>
      <button @click="kmDlg.show = true" title="键序列 / 热键编辑器（Emacs 风格）">⌨ 热键</button>
      <button @click="prefsDlg.show = true" title="偏好设置">⚙ 设置</button>
      <div class="wctl">
        <button class="wc" @click="winMin" title="最小化">&#8722;</button>
        <button class="wc" @click="winToggleMax" v-if="!isQuake && !isFull" :title="isMax ? '还原' : '最大化'">{{ isMax ? '❐' : '□' }}</button>
        <button class="wc wc-close" @click="winClose" :title="prefs?.closeToTray ? '收起至托盘' : '关闭'">&#10005;</button>
      </div>
    </div>

    <!-- 顶缘/左缘热区靠 mousemove 算坐标，必须用 capture：xterm 在 .xterm 根元素上
         对 mousemove 第一行就 stopImmediatePropagation，冒泡阶段的监听在鼠标落到
         屏幕正文上时根本收不到事件——面板能弹出来（首屏那几像素落在容器的 padding
         上）但再也收不回，看起来就像“工具栏卡在屏幕上了”。 -->
    <div class="body" @mousemove.capture="onBodyMove" @mouseleave="onBodyLeave">
      <!-- 浮动侧栏：收起时整块滑到左缘外，不占据布局 → 终端视口宽度不变 -->
      <div class="sidebar" ref="sidebarEl" tabindex="-1" :style="{ transform: sidebarTransform }"
           @click.self="focusSidebar" @focusin="sidebarFocused = true" @focusout="onSidebarFocusOut"
           @keydown="onSidebarKey">
        <div class="side-head">
          <span>站点管理<i class="tip">↑↓ 选择 · Enter 连接</i></span>
          <span class="head-acts">
            <button class="mini" :disabled="shellScanning" title="扫描本机 Shell（CMD / PowerShell / Git Bash / WSL）"
                    @click="scanShells(true)">{{ shellScanning ? '…' : '⟳' }}</button>
            <button class="mini" title="新建站点" @click="openSiteEditor(-1)">＋</button>
          </span>
        </div>
        <div class="tree">
          <div v-for="g in grouped()" :key="g.name" class="group">
            <div class="group-name" :class="{ shell: g.name === api.SHELL_GROUP }"
                 :title="g.name === api.SHELL_GROUP ? '启动时自动扫描本机生成，可自行编辑或删除' : ''">
              {{ g.name === api.SHELL_GROUP ? 'shell · 本机' : g.name }}
            </div>
            <div v-for="it in g.items" :key="it.index" class="site"
                 :data-idx="it.index" :tabindex="sidebarShown ? 0 : -1"
                 @dblclick="newTab(it.site)"
                 @contextmenu.prevent="openSiteEditor(it.index)">
              <span class="dot" :class="dotClass(it.site)"></span>
              <span class="sname">{{ siteLabel(it.site) }}</span>
              <span class="sproto">{{ protoLabel(it.site) }}</span>
              <span class="acts">
                <button class="mini" @click.stop="openSiteEditor(it.index)">✎</button>
                <button class="mini" @click.stop="removeSite(it.index)">🗑</button>
              </span>
            </div>
          </div>
          <div v-if="!sites.length" class="empty">暂无站点，点左上「＋」新建，或点「⟳」扫描本机 Shell</div>
        </div>
      </div>

      <div class="main">
        <div class="viewport" ref="viewport" />
        <EditToolbar v-if="tabs.length" :shown="tbShown" />
        <div v-if="!tabs.length" class="welcome">
          <h2>FTRW</h2>
          <p>Telnet / SSH / BBS 终端</p>
          <div class="hint">点击「＋ 连接」新建会话；把鼠标移到窗口左缘、或按 Alt+X P 唤出站点栏（失焦自动收起）</div>
          <div class="hint">连上之后把鼠标移到终端顶缘会滑出「编辑工具栏」：先用鼠标框住编辑区里要处理的文字，再一键插分隔符或转竖排（Alt+X 后按 S / V）</div>
        </div>
        <!-- M-x b：按序号启动站点的小输入框，浮在视口上不参与布局 -->
        <div v-if="numPrompt.show" class="numprompt">
          <label>站点序号（1-{{ orderedSiteList.length }}，从上往下）</label>
          <input ref="numPromptEl" v-model="numPrompt.value" type="text" inputmode="numeric" autocomplete="off"
                 @keydown.enter="submitSiteNum" @keydown.esc="closeSiteNumPrompt" @blur="closeSiteNumPrompt">
          <span class="hint">{{ numPromptHint }}</span>
        </div>
      </div>
    </div>

    <div class="statusbar">
      <span v-if="cur && cur.inst.site">
        {{ statusText(cur.meta.status) }}
        · {{ cur.inst.site.host || '本地' }}
        · {{ api.ENCODINGS[cur.inst.encoderID] }}
        · {{ cur.inst.term.cols }}×{{ cur.inst.term.rows }}
      </span>
      <span v-else>就绪</span>
      <div class="spacer" />
      <span class="echo" :class="'echo-' + echoKind" v-if="echoMsg">{{ echoMsg }}</span>
      <span class="zmodem" v-if="zmodemMsg">{{ zmodemMsg }}</span>
    </div>

    <SiteDialog v-if="siteDlg.show" :site="siteDlg.site!" :index="siteDlg.index" :save="siteDlg.save"
                :schemes="schemes" @save="onSiteSaved" @close="siteDlg.show = false" />
    <PrefsDialog v-if="prefsDlg.show" :prefs="prefs!" @save="savePrefs" @close="prefsDlg.show = false" />
    <SchemeDialog v-if="schemeDlg.show" :schemes="schemes" @close="schemeDlg.show = false"
                  @changed="async () => { schemes = await api.ListSchemes(); applySchemeToActive() }" />
    <DownloadManagerDialog v-if="downloadDlg.show" @close="closeDownloadManager" />
    <BbsEditorDialog v-if="editorDlg.show" :key="editorDlg.rev" ref="editorComp" :context="editorDlg.context" :draft="editorDlg.draft"
                    :cols="editorDlg.cols" :busy="editorDlg.busy" :error="editorDlg.error"
                    @submit="submitEditor" @close="closeEditor" @drafts="openDrafts" />
    <DraftManagerDialog v-if="draftDlg.show" @edit="switchEditorDraft" @new="switchEditorDraft(null)" @close="closeDrafts" />
    <ZmodemDialog v-if="zm.show" :info="zm" @cancel="onZmCancel" @close="zm.show = false" />
    <KeymapDialog v-if="kmDlg.show" :km="km" :gk="gk" @save="onKeymapSave" @close="kmDlg.show = false" />
  </div>
</template>

<style scoped>
.app { display: flex; flex-direction: column; height: 100%; width: 100%; overflow: hidden; background: #1b1d22; color: #c8ccd4; font-family: system-ui, "Segoe UI", sans-serif; box-shadow: inset 0 0 0 1px #33373f; /* 关掉 DWM 逐激活装饰后，边缘轮廓由这条描边承担 */ }
.topbar { display: flex; align-items: center; gap: 6px; padding: 5px 10px; background: #24272e; border-bottom: 1px solid #33373f; --wails-draggable: drag; }
.topbar button, .topbar select, .topbar .wctl, .topbar .tabs { --wails-draggable: no-drag; }
/* 右侧控件不参与收缩：标签再多也只能挤压标签区自己滚动，不能把关闭/最小化按钮顶出窗口 */
.topbar > button, .topbar > select, .topbar .wctl { flex: 0 0 auto; }
.brand { font-weight: 700; color: #6ab0f3; margin-right: 12px; letter-spacing: 1px; }
.topbar button, .topbar select { background: #2f333b; color: #c8ccd4; border: 1px solid #3d424b; border-radius: 5px; padding: 4px 10px; cursor: pointer; font-size: 13px; }
.topbar button:hover:not(:disabled) { background: #3a3f49; }
.topbar button:disabled { opacity: .4; cursor: default; }
/* quake 模式下的形态开关高亮：窗口已是置顶下拉，需要一眼看出当前形态 */
.topbar button.mode-on { background: #2f74c0; border-color: #2f74c0; color: #fff; }
.spacer { flex: 1; min-width: 6px; }
/* quake：合成一行后把这一行整条放到窗口最下面，终端从屏幕顶部垂下来；
   状态条夹在中间，两道上边框把三层分开。靠 flex order 实现，不搬 DOM。*/
.app.quake .body { order: 1; }
.app.quake .statusbar { order: 2; }
.app.quake .topbar { order: 3; border-bottom: none; border-top: 1px solid #33373f; }
/* 全屏：顶部工具条改为贴在底缘的浮层，状态条收起，终端吃满整屏。
   必须用 fixed 而不是像 quake 那样靠 flex order —— 工具条一旦还占布局，终端就少一行，
   「全屏」就白做了。收起态整条沉到屏幕下沿外（translateY 超出自身高度），
   只留最底几像素当唤出判定带；z-index 故意压在对话框遮罩（50/60）下面。*/
.app.full .topbar { position: fixed; left: 0; right: 0; top: auto; bottom: 0; order: 0; z-index: 30;
  border-bottom: none; border-top: 1px solid #33373f; background: #24272ef2; box-shadow: 0 -6px 18px rgba(0, 0, 0, .4);
  transform: translateY(110%); transition: transform .16s ease-out; }
.app.full .topbar.tb-float-on { transform: none; }
.app.full .statusbar { display: none; }
/* 工具条里的回显文本：只能占自己剩下来的宽度，长了就省略，不能把右边按钮顶出窗口 */
.fb-echo { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 12px; }
.topbar .echo-pending { color: #d9a441; font-family: Consolas, monospace; }
.topbar .echo-info { color: #8fb5e8; }
.topbar .echo-warn { color: #d9a441; }
.topbar .echo-error { color: #e06c5b; }
.wctl { display: flex; gap: 2px; margin-left: 8px; }
.wctl .wc { width: 32px; height: 26px; padding: 0; line-height: 1; font-size: 14px; border-radius: 4px; background: transparent; border: 1px solid transparent; color: #c8ccd4; }
.wctl .wc:hover { background: #3a3f49 !important; border-color: #3d424b; }
.wctl .wc-close:hover { background: #e05c5c !important; border-color: #e05c5c !important; color: #fff !important; }
.body { flex: 1; display: flex; min-height: 0; position: relative; }
/* 浮动态：脱离文档布局覆盖在终端上，收起时整块滑出左边缘（不挤压视口，终端尺寸不变） */
.sidebar { position: absolute; left: 0; top: 0; bottom: 0; width: 260px; z-index: 20; background: #202329f2; border-right: 1px solid #33373f; box-shadow: 6px 0 18px rgba(0, 0, 0, .45); display: flex; flex-direction: column; transform: translateX(-260px); transition: transform .16s ease-out; outline: none; }
.side-head { display: flex; justify-content: space-between; align-items: center; padding: 8px 10px; font-size: 12px; color: #8a919e; border-bottom: 1px solid #2c2f36; }
.side-head .tip { font-style: normal; margin-left: 8px; color: #5d6472; font-size: 11px; }
.head-acts { display: flex; gap: 2px; }
.tree { overflow-y: auto; flex: 1; }
.group-name { padding: 6px 10px 2px; font-size: 12px; color: #6a7180; font-weight: 600; }
.group-name.shell { color: #d7b45a; }
.site { display: flex; align-items: center; gap: 6px; padding: 5px 10px; cursor: pointer; font-size: 13px; border-radius: 4px; margin: 1px 4px; }
.site:focus { background: #2f3644; outline: 1px solid #4a6b96; outline-offset: -1px; }
.site:focus .sname { color: #fff; }
.site:hover { background: #2b2f37; }
.dot { width: 8px; height: 8px; border-radius: 50%; }
.dot.tel { background: #4ec9b0; } .dot.ssh { background: #6ab0f3; } .dot.local { background: #d7b45a; }
.sname { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sproto { font-size: 11px; color: #6a7180; }
.acts { display: none; gap: 2px; } .site:hover .acts { display: flex; }
.mini { padding: 0 5px !important; font-size: 11px !important; border: none !important; background: transparent !important; color: #8a919e !important; }
.mini:hover { color: #fff !important; }
.empty { padding: 20px; text-align: center; color: #555a64; font-size: 12px; }
.main { flex: 1; display: flex; flex-direction: column; min-width: 0; position: relative; }
/* M-x b 序号提示框：浮在视口左上角；z-index 压过侧栏(20)/全屏工具条(30)，低于对话框遮罩(50/60) */
.numprompt { position: absolute; top: 8px; left: 10px; z-index: 40; display: flex; flex-direction: column; gap: 5px; padding: 8px 10px; background: #24272e; border: 1px solid #4a6b96; border-radius: 6px; box-shadow: 0 4px 16px rgba(0, 0, 0, .5); }
.numprompt label { font-size: 12px; color: #8a919e; }
.numprompt input { width: 150px; background: #1b1d22; color: #fff; border: 1px solid #3d424b; border-radius: 4px; padding: 4px 8px; font-size: 14px; outline: none; }
.numprompt input:focus { border-color: #6ab0f3; }
.numprompt .hint { font-size: 12px; color: #6ab0f3; max-width: 220px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
/* 标签 chips 内联在工具栏行里：只占自己需要的宽度，不够就横向滚动 */
.tabs { display: flex; align-items: center; gap: 4px; min-width: 0; overflow-x: auto; overflow-y: hidden; scrollbar-width: thin; }
.tab { display: flex; align-items: center; gap: 6px; flex: 0 0 auto; max-width: 180px; padding: 3px 8px; font-size: 13px; cursor: pointer; user-select: none; background: #2f333b; color: #b5bac4; border: 1px solid #3d424b; border-radius: 5px; }
.tab:hover { background: #3a3f49; }
.tab.on { background: #1b1d22; border-color: #4a6b96; color: #fff; }
/* 拖动排序：拖源半透明，蓝线标插入缝（左半=插前、右半=插后） */
.tab.dragging { opacity: .4; }
.tab.drop-before { box-shadow: inset 2px 0 0 #6ab0f3; }
.tab.drop-after { box-shadow: inset -2px 0 0 #6ab0f3; }
.tab .ttitle { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.tdot { width: 8px; height: 8px; border-radius: 50%; background: #d0d0d0; }
.tdot.connected { background: #57d25a; } .tdot.connecting { background: #e0b341; } .tdot.error { background: #e05c5c; } .tdot.closed { background: #777; }
.tclose { color: #6a7180; } .tclose:hover { color: #fff; }
.viewport { flex: 1; min-height: 0; position: relative; }
.term-container { position: absolute; inset: 0; padding: 4px; }
.welcome { position: absolute; inset: 0; display: flex; flex-direction: column; align-items: center; justify-content: center; color: #55606f; pointer-events: none; }
.welcome h2 { color: #6ab0f3; margin-bottom: 4px; } .welcome .hint { margin-top: 16px; font-size: 12px; }
.statusbar { display: flex; align-items: center; gap: 10px; padding: 3px 12px; background: #24272e; border-top: 1px solid #33373f; font-size: 12px; color: #8a919e; height: 24px; }
.statusbar .zmodem { color: #e0b341; }
.statusbar .echo { font-size: 12px; }
.statusbar .echo-pending { color: #d9a441; font-family: Consolas, monospace; }
.statusbar .echo-info { color: #8fb5e8; }
.statusbar .echo-warn { color: #d9a441; }
.statusbar .echo-error { color: #e06c5b; }
</style>
