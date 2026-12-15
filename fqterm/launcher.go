package main

import (
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mozillazg/go-pinyin"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// Alfred 式启动器：一个隐藏常驻的搜索窗，全局热键（默认双击 Ctrl+Alt）呼出，
// 输入即模糊搜索「应用程序快捷方式」，回车启动，ESC / 失焦收起。
//
// 为什么预建窗口而不是用的时候再建：webview 冷启动要几百毫秒，而启动器的全部
// 手感就在「按下即现」。窗口建在 Hidden 状态，页面脚本早早挂好，呼出只是
// Show + 抢前台（forceForeground 那套前台锁处理与 quake/预览窗完全同源）。
//
// 首版只做应用搜索：索引扫开始菜单（用户+全体）与桌面（用户+公用）的 .lnk，
// 命令、书签留待后续。启动一律 ShellExecuteW 打 .lnk 本体，系统
// 负责参数与工作目录，所以 TargetPath 解析只服务于匹配，解析失败不影响启动。
//
// 额外目录里的文件搜索现在优先走 Everything（见 loadFileEntries）：拉一次快照就拿到
// 目录下的候选文件，不再自己递归扫盘、也不再给用户目录挂 ReadDirectoryChangesW
// 监听（Everything 的 USN 索引自己保持实时）。本机没跑 Everything 客户端时自动
// 退回原来的递归扫描 + 目录监听，两条路严格互斥，不会同时跑。

const (
	// launcherPageURL 走 main.ts 的 ?view= 分流，与预览窗同一套机制：共用前端
	// 产物，不给启动器单开构建入口。
	launcherPageURL = "/?view=launcher"

	launcherWindowName = "launcher"

	// launcherEventShow 通知页面「又被呼出了」：清空上次的输入并重新聚焦。
	launcherEventShow = "launcher:show"

	// launcherEventIndexChanged 索引在后台被增量刷新了（目录里有文件新增/删除）。
	// 页面收到后静默重查一次当前输入 —— 不必再按热键，列表自己就变了。
	launcherEventIndexChanged = "launcher:index-changed"

	// launcherEventReveal 通知主窗口「把这条路径在文件管理器里显示出来」：
	// Shift+Enter 只在左栏定位选中，Alt+Enter 额外在右栏预览。接收方见
	// App.vue（复用/新建文件管理器标签）与 FileManagerView.vue（实际定位）。
	launcherEventReveal = "fm:reveal"

	// launcherMaxResults 一屏给键盘够选的宽度，再多也没人滚。
	launcherMaxResults = 20

	// launcherWidth/Height 是窗口 DIP 尺寸。三栏式（搜索条 / 结果列表 / 详情与操作）：
	// 左栏要给「应用名 + 完整路径」两行并排留够宽度，右栏要放下操作名与快捷键。
	launcherWidth  = 920
	launcherHeight = 600

	// launcherFileMaxEntries 是文件块（Everything 快照）的总量闸门：上限只为兜住
	// 内存与拼音生成耗时，命中截断时记日志。回退扫描另有自己的闸门
	// （dirScanMaxDepth / dirScanMaxEntries / dirScanMaxTotal）。
	launcherFileMaxEntries = 20000

	// everythingRefreshMinInterval：Everything 模式下两次快照拉取的最小间隔。
	// 呼出启动器就拉一次，让 Everything 的 USN 实时索引直接生效，不必自己盯目录。
	everythingRefreshMinInterval = 1 * time.Second

	// everythingProbeCooldown：已经退回内置扫描后，隔这么久才再探一次 Everything
	// 是否回来。探测是一次 IPC，别拿它去追每一次呼出。
	everythingProbeCooldown = 5 * time.Second
)

// everythingProbeQuery 是一条注定落空的查询，只用来问「Everything 客户端在不在」。
// 后缀取得足够怪，避免真撞到用户文件，白跑一遍大结果集。
const everythingProbeQuery = `file: ext:zzftrwprobe`

// pinyinCacheMax 是拼音面缓存的条目闸门：快照换得再勤，名字基本是稳定的一批，
// 缓存只为省掉重复的 go-pinyin 调用；真超了（用户把整个盘配成搜索根）就整张重来，
// 不做逐出。
const pinyinCacheMax = 100000

// LauncherEntry 是一条索引项。Path 是 .lnk 全路径或 shell:AppsFolder 动词（invoke 用它），
// Target 是解析出的 exe 路径（可能为空），Alias 是额外的可搜英文名（UWP 从包名
// 拆词而来：显示名叫「计算器」时，calc 也能命中）。
// PinyinFull/PinyinShort 只在名称含汉字时生成：「记事本」同时能被 jishiben（全拼）
// 和 jsb（首字母）搜到。
type LauncherEntry struct {
	Name        string
	Path        string
	Target      string
	Alias       string
	PinyinFull  string
	PinyinShort string
}

// LauncherResult 交给前端的一条命中。Kind 与 launcherEntryKind 同源（uwp / app / file）：
// 前端靠它选图标与副标题，不必自己拆路径猜类型。
type LauncherResult struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Target string `json:"target"`
	Kind   string `json:"kind"`
	Score  int    `json:"score"`
}

// LauncherInfo 是索引状态快照，页面用它显示占位提示。
// FileBackend 是文件块当前由谁供给："everything"（Everything 索引）或
// "builtin"（内置递归扫描 + 目录监听）；FileCount 是文件条数（不含应用）。
type LauncherInfo struct {
	Ready       bool   `json:"ready"`
	Count       int    `json:"count"`
	Indexing    bool   `json:"indexing"`
	FileBackend string `json:"fileBackend"`
	FileCount   int    `json:"fileCount"`
}

// launcherFileMode 是文件块的后端。两条路严格互斥：Everything 在工作时，
// 内置递归扫描与用户目录监听一概不运行（见 loadFileEntries / refreshWatcher）。
type launcherFileMode int

const (
	// fileModeBuiltin 是零值：还没探过 Everything 之前按内置扫描算，
	// 这样即使 Everything 从头到尾不可用，行为也与改动前完全一致。
	fileModeBuiltin launcherFileMode = iota
	fileModeEverything
)

// launcherFileBackendName 把后端换成给前端用的字符串。
func launcherFileBackendName(mode launcherFileMode) string {
	if mode == fileModeEverything {
		return "everything"
	}
	return "builtin"
}

// LauncherRevealPayload 是 fm:reveal 事件的载荷。Path 是要在文件管理器里定位的
// 文件全路径（一定来自索引项）；Preview 为真时额外在右栏就地预览。
type LauncherRevealPayload struct {
	Path    string `json:"path"`
	Preview bool   `json:"preview"`
}

// LauncherService 管启动器窗口与索引。零值不可用，须经 NewLauncherService + Bind。
type LauncherService struct {
	app  *application.App
	main *application.WebviewWindow
	ctl  dialogGuarder

	mu       sync.Mutex
	win      *application.WebviewWindow
	hwnd     uintptr
	visible  bool
	entries  []LauncherEntry
	ready    bool
	indexing bool
	prefs    Preferences

	// rebuildPending 记下「重扫进行中又来了一次全量重建请求」。
	// 两者共用 indexing 互斥，直接丢弃会让用户刚保存的搜索范围永远不生效
	// （目录变更随时会触发增量重扫，碰上的概率不低），所以排队补跑一轮。
	rebuildPending bool

	// 索引按来源分块缓存，让「某个根目录下的文件变了」只重扫那一个根：
	// sysEntries 是开始菜单+桌面的 .lnk（整块替换，变动频率低），
	// uwp 是 Get-StartApps 的产物（8 秒冷启动，绝不能每次重扫都跑），
	// byRoot 是按搜索根分组的目录文件项（键为小写归一化路径）。
	// fileMode 是 fileModeEverything 时，文件块走 files（Everything 快照），
	// byRoot 恒为空 —— 递归扫描与用户目录监听都不参与。
	sysEntries []LauncherEntry
	uwp        []LauncherEntry
	byRoot     map[string][]LauncherEntry
	files      []LauncherEntry

	// 文件块后端与刷新节奏（都在 mu 下读写；Everything 调用本身在锁外）。
	fileMode        launcherFileMode
	fileFp          uint64    // 上一轮文件块的指纹，用来判断要不要推 index-changed
	fileRefreshing  bool      // 单飞：一轮快照没跑完不再起第二轮
	lastFileRefresh time.Time // 上次拉 Everything 快照
	lastProbe       time.Time // 上次探测 Everything 是否回来

	// pinyinCache 让快照反复刷新时不必对同一批中文名字重算拼音面
	// （go-pinyin 是 CPU 活，两万次调用不是白给的）。它自己一把锁：
	// 建条目时不持 mu，免得拼音计算把搜索/呼出的关键路径挡在后面。
	pinyinMu    sync.Mutex
	pinyinCache map[string][2]string

	watcher *launcherWatcher
}

// errEverythingUnavailable 是「这次没法用 Everything」的统一哨兵：SDK 没绑上、
// Everything 客户端没在后台运行、索引还没读完都算。调用方一律回退内置扫描。
var errEverythingUnavailable = errors.New("Everything 不可用")

// 几个真实实现的入口做成变量，单测里换假实现（本机不一定装着 Everything，
// 递归扫描也不想让它在单测里真去扫盘）。
var (
	everythingQueryPathsFn = everythingQueryPaths
	everythingAvailableFn  = everythingAvailable
	// scanDirFilesFn 是内置递归扫描的唯一调用门：用它取证「Everything 模式下
	// 一次都没扫过盘」。
	scanDirFilesFn = scanDirFiles
)

func NewLauncherService() *LauncherService {
	s := &LauncherService{
		prefs:       defaultPreferences(),
		byRoot:      make(map[string][]LauncherEntry),
		pinyinCache: make(map[string][2]string),
	}
	// 目录监听的真正启动在 Init（窗口就绪之后）；这里只把回调接好。
	s.watcher = newPlatformWatcher(nil, func(roots []string) {
		go s.rescanRoots(roots)
	})
	return s
}

// Bind 在 main 建好主窗口之后注入依赖。ctl 允许传 nil（测试形态）。
//
//wails:ignore
func (s *LauncherService) Bind(app *application.App, main *application.WebviewWindow, ctl dialogGuarder) {
	s.app = app
	s.main = main
	s.ctl = ctl
}

// ApplyPrefs 收下搜索范围那份偏好（由 main.go 在启动与每次偏好保存后调用）。
// 调用方要不要重建由自己定：启动路径上 Init 紧跟着就建，不必重复一轮。
func (s *LauncherService) ApplyPrefs(p Preferences) {
	s.mu.Lock()
	s.prefs = p
	s.mu.Unlock()
}

/* --------------------------------------------------------------------------- */
/* 生命周期                                                                     */
/* --------------------------------------------------------------------------- */

// Init 预建隐藏窗口并后台建索引。由 ApplicationStarted 触发：窗口要能安全地
// 往主线程 Invoke，得等应用跑起来。
func (s *LauncherService) Init() {
	if err := s.ensureWindow(); err != nil {
		log.Printf("启动器窗口创建失败（热键将无窗口可用）：%v", err)
		return
	}
	log.Printf("启动器窗口已就绪（隐藏常驻，%dx%d）", launcherWidth, launcherHeight)
	go func() {
		if err := s.rebuildIndex(); err != nil {
			log.Printf("启动器索引构建失败：%v", err)
		}
	}()
}

// ensureWindow 建窗（幂等）。形状抄 preview.go 的 newWindow，区别是不模态：
// 启动器是一个随叫随到的浮层，靠自己的置顶与失焦收起，不碰 AttachModal。
func (s *LauncherService) ensureWindow() error {
	if s.app == nil || s.main == nil {
		return errors.New("启动器服务还没接上主窗口（应用尚未启动）")
	}
	s.mu.Lock()
	if s.win != nil {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	win := s.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             launcherWindowName,
		Title:            "启动器",
		Width:            launcherWidth,
		Height:           launcherHeight,
		DisableResize:    true,
		Frameless:        true,
		Hidden:           true,
		URL:              launcherPageURL,
		BackgroundColour: application.NewRGB(24, 26, 30),
		Windows: application.WindowsWindow{
			HiddenOnTaskbar: true,
			// 与主窗/预览窗同一套：关掉逐激活的 DWM 装饰，避免呼出时闪一下。
			DisableFramelessWindowDecorations: true,
		},
	})
	if win == nil {
		return errors.New("创建启动器窗口失败")
	}

	var hwnd uintptr
	application.InvokeSync(func() {
		if p := win.NativeWindow(); p != nil {
			hwnd = uintptr(p)
		}
		setWindowRoundCorners(hwnd)
	})

	// 失焦即收起：与 quake 的 blur hook 同形状。护栏置位期间（本窗可见期间）主窗
	// 的 quake 收起被 ctl 按住，反过来本窗不需要护栏 —— 它就是被抢焦点才该收。
	win.OnWindowEvent(events.Common.WindowLostFocus, func(*application.WindowEvent) {
		s.hide()
	})
	// 页面内 ESC 是主路（见 LauncherApp.vue），这条窗口级绑定是 webview 按键
	// 分发能命中时的保险。
	win.RegisterKeyBinding("escape", func(application.Window) { s.hide() })

	x, y, w, h := s.geometry()
	win.SetBounds(application.Rect{X: x, Y: y, Width: w, Height: h})

	s.mu.Lock()
	s.win = win
	s.hwnd = hwnd
	s.mu.Unlock()
	return nil
}

// geometry 取当前主窗所在屏的工作区，水平居中、悬在上方约 18% 处。
// 用工作区而不是整屏：任务栏顶部的屏不该被启动器盖出边界。
func (s *LauncherService) geometry() (x, y, w, h int) {
	w, h = launcherWidth, launcherHeight
	screen, err := s.main.GetScreen()
	if err != nil || screen == nil {
		return 100, 100, w, h // 兜底：宁可贴角也不要建不出窗
	}
	wa := screen.WorkArea
	x = wa.X + (wa.Width-w)/2
	y = wa.Y + wa.Height*18/100
	if y+h > wa.Y+wa.Height {
		y = wa.Y + wa.Height - h
	}
	return x, y, w, h
}

/* --------------------------------------------------------------------------- */
/* 呼出 / 收起                                                                  */
/* --------------------------------------------------------------------------- */

// Toggle 是全局热键与托盘菜单的公共入口（跑在热键动作 goroutine 上）：
// 已显示则收起，否则呼出并聚焦。
func (s *LauncherService) Toggle() {
	s.mu.Lock()
	visible := s.visible
	win := s.win
	s.mu.Unlock()
	if win == nil {
		log.Printf("启动器窗口不可用（创建失败过），呼出被忽略")
		return
	}
	if visible {
		s.hide()
		return
	}
	s.show(win)
}

func (s *LauncherService) show(win *application.WebviewWindow) {
	// 护栏赶在抢焦点之前：本窗 Show 必然让主窗失焦，quake 的收起钩子不该因此
	// 把终端下拉吞掉（与 preview 的时序教训同一条）。
	if s.ctl != nil {
		s.ctl.SetDialogGuard(true)
	}
	// 主窗若是 quake，它是 WS_EX_TOPMOST；启动器不跟着置顶会被自家终端压住。
	win.SetAlwaysOnTop(true)
	win.Show()
	s.forceFront()
	win.Focus()
	// 通知页面重置输入并聚焦搜索框（webview 早就算好了 DOM，事件一来即清）。
	win.EmitEvent(launcherEventShow, nil)
	// 后台拉一次文件快照：Everything 的索引是实时的，每次呼出补齐一次，
	// 就不必自己监用户目录（回退态下这个调用只会轻探一下 Everything 回来没有）。
	// 它在 goroutine 里跑，IPC 慢决不拖累呼出手感。
	go s.refreshFiles()

	s.mu.Lock()
	s.visible = true
	s.mu.Unlock()
}

// hide 收起窗口。可重复调用；失焦钩子与 ESC 两条路都汇到这儿。
func (s *LauncherService) hide() {
	s.mu.Lock()
	win, visible := s.win, s.visible
	s.visible = false
	s.mu.Unlock()
	if win == nil || !visible {
		return
	}
	win.Hide()
	if s.ctl != nil {
		s.ctl.SetDialogGuard(false)
	}
}

// forceFront 把启动器窗提到 OS 前台（热键触发时本进程是后台应用，裸 Focus()
// 会被前台锁拦下 —— 机制与 AppService.forceShowFront 完全相同，这里操作的是
// 自己的 hwnd，就不把 AppService 的那扇门再开一个口子了）。
func (s *LauncherService) forceFront() {
	s.mu.Lock()
	hwnd := s.hwnd
	s.mu.Unlock()
	forceForeground(hwnd)
}

// LauncherHide 给页面内 ESC 用（webview 里按键的直连路径）。
func (s *LauncherService) LauncherHide() { s.hide() }

/* --------------------------------------------------------------------------- */
/* 索引                                                                         */
/* --------------------------------------------------------------------------- */

// rebuildIndex 全量重扫快捷方式与用户指定目录。平台实现在 launcherindex_windows.go
// （非 Windows 是空桩）。
func (s *LauncherService) rebuildIndex() error {
	s.mu.Lock()
	if s.indexing {
		// 增量重扫正在跑：它的结果不含新范围，标记一下让它跑完再来一轮，
		// 否则用户刚保存的搜索根会被这一次吞掉。
		s.rebuildPending = true
		s.mu.Unlock()
		return nil
	}
	s.indexing = true
	prefs := s.prefs
	s.mu.Unlock()

	// 全量扫：开始菜单/桌面一块、UWP 跑一次，文件块按当前后端取
	// （Everything 快照与内置扫描互斥，只会走其中一条）。
	sysEntries, _ := scanShortcutEntries()
	uwp := loadUWPEntries()
	mode, files, grouped := s.loadFileEntries(prefs, sysEntries)

	entries := assembleEntries(sysEntries, uwp, grouped, files)
	removed := 0
	if deduped := dedupByTarget(entries); len(deduped) != len(entries) {
		removed = len(entries) - len(deduped)
		entries = deduped
	}

	s.mu.Lock()
	s.indexing = false
	s.sysEntries, s.uwp, s.byRoot = sysEntries, uwp, grouped
	s.fileMode, s.files = mode, files
	s.fileFp = fileFingerprint(files, grouped)
	s.lastFileRefresh = time.Now()
	s.lastProbe = s.lastFileRefresh
	s.entries = entries
	s.ready = true
	n := len(entries)
	// 扫的这段时间里用户可能又改了一轮范围（再次保存偏好）：
	// 本轮用的是旧 prefs，补一轮才能让新范围生效。
	pending := s.rebuildPending
	s.rebuildPending = false
	s.mu.Unlock()

	// 依照最终生效的搜索根重建监听（首次调用时顺带把监听拉起来）。
	s.refreshWatcher()
	log.Printf("启动器索引完成：%d 条（文件后端=%s，同目标合并 %d 条）", n, launcherFileBackendName(mode), removed)

	if pending {
		if err := s.rebuildIndex(); err != nil {
			log.Printf("启动器补跑全量重建失败：%v", err)
		}
	}
	return nil
}

// rescanRoots 是被目录监听回调的那条增量路径：只重扫传入的这几个根。
// 看门狗与 rebuildIndex 共用 s.indexing 互斥：两者同时跑只会白耗 CPU，
// 且后完成的那一次会用陈旧数据盖掉新数据。
//
// 开始菜单/桌面四个根也要监：那里新增/.删除 .lnk 同样是「应用变了」。
// 这些根不属于用户目录扫描范围，所以它们脏了就重扫整块系统条目（很快，
// 不跑 Get-StartApps）。
func (s *LauncherService) rescanRoots(roots []string) {
	if len(roots) == 0 {
		return
	}
	s.mu.Lock()
	if s.indexing {
		s.mu.Unlock()
		return // 全量重扫正在进行，它一会儿就是最新的
	}
	s.indexing = true
	prefs := s.prefs
	sysEntries := s.sysEntries
	mode := s.fileMode
	s.mu.Unlock()

	// 脏根分两拨：系统块（开始菜单/桌面）与用户目录根。两拨不互斥 ——
	// 用户完全可能把搜索根配在桌面之下（C:\Users\X\Desktop\工具），那一个
	// 脏根既该重扫 .lnk 块，也该重扫它自己的目录文件。
	var sysDirty bool
	sysRoots := appShortcutWatchRoots()
	dirPaths := make([]string, 0, len(prefs.LauncherDirs))
	for _, d := range prefs.LauncherDirs {
		dirPaths = append(dirPaths, d.Path)
	}
	dirRoots := make([]string, 0, len(roots))
	for _, r := range roots {
		if pathUnderAny(r, sysRoots) {
			sysDirty = true
		}
		// Everything 在后端工作时用户目录根本没被监听，这里也绝不回落去扫它们。
		if mode == fileModeBuiltin && pathUnderAny(r, dirPaths) {
			dirRoots = append(dirRoots, r)
		}
	}

	if sysDirty {
		// 重扫系统块，但 UWP 不重跑（重组时直接复用 s.uwp，不付 PowerShell 冷启动）。
		// scanShortcutEntries 永远返回非 nil 切片，这里就是整块替换：
		// 开始菜单被清空时索引里的旧条目也该跟着消失。
		sysEntries, _ = scanShortcutEntries()
	}

	var fresh map[string][]LauncherEntry
	if len(dirRoots) > 0 {
		scan := scanDirFilesFn(prefs.LauncherDirs, prefs.LauncherExts, shortcutSeenSet(sysEntries), dirRoots)
		fresh = groupDirEntries(scan, prefs.LauncherDirs)
	}

	s.mu.Lock()
	// 把本次重扫的根换掉，其余根原样保留。用 dirRoots 而不是 fresh 的键集合：
	// 如果某个根被删空了，fresh 里根本没有它，但旧数据必须被清掉。
	for _, r := range dirRoots {
		k := lowerPathKey(cleanWatchRoot(r))
		if v, ok := fresh[k]; ok {
			s.byRoot[k] = v
		} else {
			delete(s.byRoot, k)
		}
	}
	s.sysEntries = sysEntries
	// 与全量建索引走同一道手：刚出现的 exe 可能已经被某条 .lnk 指到，
	// 不去重就会在列表里多出一条重复项（用户会看到两个一模一样的名字）。
	entries := s.reassembleLocked()
	s.indexing = false
	n := len(entries)
	win := s.win
	pending := s.rebuildPending
	s.rebuildPending = false
	s.mu.Unlock()

	log.Printf("启动器增量重扫（%d 个根，系统块=%v）：%d 条", len(roots), sysDirty, n)
	// 推送变更：页面收到后静默重查当前输入，不必再按一次热键。
	if win != nil {
		win.EmitEvent(launcherEventIndexChanged, nil)
	}

	// 扫的这段时间里有人要求全量重建（用户保存了搜索范围）：现在笔交出去，补那一轮。
	if pending {
		if err := s.rebuildIndex(); err != nil {
			log.Printf("启动器补跑全量重建失败：%v", err)
		}
	}
}

// assembleEntries 把四块数据拼成搜索用的扁平列表：系统快捷方式、UWP、
// 内置扫描的按根分组项、Everything 快照项（后两块只会有一块非空，
// 见 launcherFileMode）。文件块排在最后，同目标去重时 .lnk 那份胜出。
// 拼音面在各条创建时已经生成（见 launcherindex_windows.go），这里不再重算 ——
// 全量重建时那是几千次 go-pinyin 调用，白花 10ms 以上。
func assembleEntries(sys, uwp []LauncherEntry, byRoot map[string][]LauncherEntry, files []LauncherEntry) []LauncherEntry {
	out := make([]LauncherEntry, 0, len(sys)+len(uwp)+len(files))
	out = append(out, sys...)
	out = append(out, uwp...)
	for _, v := range byRoot {
		out = append(out, v...)
	}
	return append(out, files...)
}

// reassembleLocked 用当前四块重建扁平索引（含同目标去重）。调用方必须持有 s.mu。
func (s *LauncherService) reassembleLocked() []LauncherEntry {
	s.entries = dedupByTarget(assembleEntries(s.sysEntries, s.uwp, s.byRoot, s.files))
	return s.entries
}

// groupDirEntries 把目录扫描结果按所属根分组（小写归一化路径为键）。
// 匹配取「最长的那条配置根」：搜索根允许嵌套（E:\sc 只搜 exe、
// E:\sc\sub 额外搜 txt 是合法用法），子根下的条目必须归子根 ——
// 按声明顺序首先命中会让归属随配置顺序漂移，增量重扫就会把条目
// 写到错误的键上，父根和子根互相覆盖。
func groupDirEntries(entries []LauncherEntry, dirs []LauncherDir) map[string][]LauncherEntry {
	out := make(map[string][]LauncherEntry, len(dirs))
	for _, e := range entries {
		key, best := "", -1
		for _, d := range dirs {
			if !pathUnderAny(e.Path, []string{d.Path}) {
				continue
			}
			if n := len(cleanWatchRoot(d.Path)); n > best {
				key, best = lowerPathKey(cleanWatchRoot(d.Path)), n
			}
		}
		if key == "" {
			continue // 理论上不会发生：目录扫描只会产出配置根下的条目
		}
		out[key] = append(out[key], e)
	}
	return out
}

// shortcutSeenSet 重建「已收录快捷方式路径」集，增量重扫时依旧按全路径去重。
func shortcutSeenSet(sys []LauncherEntry) map[string]bool {
	seen := make(map[string]bool, len(sys))
	for _, e := range sys {
		seen[strings.ToLower(e.Path)] = true
	}
	return seen
}

// refreshWatcher 按当前生效的搜索根重建监听。开始菜单/桌面那四个永远要监
// （那里新增 .lnk 也算应用变化）；用户额外目录只在回退到内置扫描时才监 ——
// Everything 模式下文件变化由它的 USN 索引负责，一个句柄都不该开。
func (s *LauncherService) refreshWatcher() {
	if s.watcher == nil {
		return
	}
	s.mu.Lock()
	dirs, mode := s.prefs.LauncherDirs, s.fileMode
	s.mu.Unlock()

	roots := make([]string, 0, len(dirs)+len(appShortcutWatchRoots()))
	if mode == fileModeBuiltin {
		for _, d := range dirs {
			roots = append(roots, d.Path)
		}
	}
	roots = append(roots, appShortcutWatchRoots()...)
	// setRoots 会先停掉旧句柄再按新根重开，所以后端切换时上一轮的目录监听自然被摘掉。
	s.watcher.setRoots(roots)
	s.watcher.start()
}

// dedupByTarget 把指向同一目标的条目收敛成一条（大小写不敏感）：同一应用常在
// 开始菜单与桌面各躺一份 .lnk，指定目录扫描也可能撞上同一个 exe。只留先扫到的
// 那条（扫描顺序：用户开始菜单 → 全体开始菜单 → 桌面 → 公用桌面 → 指定目录）。
// Target 为空的（.lnk 解析失败 / UWP）不参与判重：没有可比的目标，宁可多列不误并。
// 注意与「同名不同目标」是两回事：那种故意保留两条让用户自己选（见索引处注释）。
func dedupByTarget(entries []LauncherEntry) []LauncherEntry {
	seen := make(map[string]bool, len(entries))
	out := make([]LauncherEntry, 0, len(entries))
	for _, e := range entries {
		t := strings.ToLower(strings.TrimSpace(e.Target))
		if t != "" {
			if seen[t] {
				continue
			}
			seen[t] = true
		}
		out = append(out, e)
	}
	return out
}

// LauncherRebuild 供前端或调试手动重建。
func (s *LauncherService) LauncherRebuild() error { return s.rebuildIndex() }

/* --------------------------------------------------------------------------- */
/* 文件块：Everything 快照 / 内置扫描（两者互斥）                              */
/* --------------------------------------------------------------------------- */

// extSet 把后缀列表规整成小写集合：剪前导/尾随点、剪空白、丢空项。
func extSet(exts []string) map[string]bool {
	out := make(map[string]bool, len(exts))
	for _, ex := range exts {
		if ex = strings.ToLower(strings.Trim(ex, ".")); ex != "" {
			out[ex] = true
		}
	}
	return out
}

// mergeExtSets 返回 a ∪ b 的新集合，不改动入参（globalWant 会被多个目录共用）。
func mergeExtSets(a, b map[string]bool) map[string]bool {
	out := make(map[string]bool, len(a)+len(b))
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// effectiveExts 算一个搜索根的有效后缀：全局 ∪ 该目录专属，按「全局先、专属后」
// 稳定排序（集合迭代顺序不定，拼进查询串会让同一份配置产出不同查询）。
func effectiveExts(d LauncherDir, globalExts []string) []string {
	seen := make(map[string]bool, len(globalExts)+len(d.Exts))
	out := make([]string, 0, len(globalExts)+len(d.Exts))
	for _, ex := range append(append([]string(nil), globalExts...), d.Exts...) {
		if ex = strings.ToLower(strings.Trim(ex, ". ")); ex != "" && !seen[ex] {
			seen[ex] = true
			out = append(out, ex)
		}
	}
	return out
}

// buildEverythingQuery 给一个搜索根拼 Everything 查询串：只要文件、限定在该根之下、
// 后缀在有效集里。没有根或没有有效后缀返回空串（那个根没东西可搜）。
//
// 引号里的根刻意不带尾分隔符：反斜杠紧跟闭引号的转义语义在不同 Everything 版本上
// 不一定一致，宁可放宽候选集（E:\sc 会连 E:\sc2 一起捞进来）再由 pathWithinRoot
// 本地收口。`file:` 与 `ext:` 也只负责缩小候选集：查询写法哪天不认了，本地校验
// 仍会把结果守住，最坏是少收而不是错收。
func buildEverythingQuery(d LauncherDir, globalExts []string) string {
	root := cleanWatchRoot(strings.TrimSpace(d.Path))
	if root == "" {
		return ""
	}
	exts := effectiveExts(d, globalExts)
	if len(exts) == 0 {
		return ""
	}
	return `file: path:"` + root + `" ext:` + strings.Join(exts, ";")
}

// pathWithinRoot 判断 p 是否落在 root 之下（含 root 自身是盘符根的情形）。
// 现成的 pathUnderAny 拿 root+"\" 做前缀比较，而 cleanWatchRoot 给盘符根留下的正是
// 尾斜杠（"C:\"），拼出来就成了 "C:\\" 永远匹不上；这里按目录边界自己判。
func pathWithinRoot(p, root string) bool {
	pp := lowerPathKey(cleanWatchRoot(p))
	rr := lowerPathKey(cleanWatchRoot(root))
	if pp == "" || rr == "" {
		return false
	}
	if pp == rr {
		return true // 根自身（Everything 会把根目录本身也列出来）
	}
	if !strings.HasSuffix(rr, "\\") {
		rr += "\\"
	}
	return strings.HasPrefix(pp, rr)
}

// hasDollarSegment 看路径里是否有以 `$` 开头的段（$RECYCLE.BIN、$MFT 一类）。
// 内置扫描的 walk 从来不进这种目录，快照这边对齐同一条规则。
func hasDollarSegment(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '\\' || r == '/' }) {
		if strings.HasPrefix(seg, "$") {
			return true
		}
	}
	return false
}

// pinyinFacesCached 取一个名字的拼音两面包，命中缓存就不重算 go-pinyin。
// 计算本身在锁外做（pinyinFaces 是纯函数），锁只护那张表。
func (s *LauncherService) pinyinFacesCached(name string) (string, string) {
	s.pinyinMu.Lock()
	cached, ok := s.pinyinCache[name]
	s.pinyinMu.Unlock()
	if ok {
		return cached[0], cached[1]
	}
	full, short := pinyinFaces(name)
	s.pinyinMu.Lock()
	if s.pinyinCache == nil {
		s.pinyinCache = make(map[string][2]string)
	}
	if len(s.pinyinCache) >= pinyinCacheMax {
		s.pinyinCache = make(map[string][2]string)
	}
	s.pinyinCache[name] = [2]string{full, short}
	s.pinyinMu.Unlock()
	return full, short
}

// fileEntryFromPath 把一条 Everything 全路径变成索引项。收录口径在这里钉死：
// 后缀要在该根的有效集里、路径不能穿 $ 开头的目录、不能与已收录的快捷方式同路径、
// 也不能落在别的根的快照里（重叠根配一次只留一条）。
func (s *LauncherService) fileEntryFromPath(path, root string, want map[string]bool, seen map[string]bool) (LauncherEntry, bool) {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	if ext == "" || !want[ext] {
		return LauncherEntry{}, false
	}
	if !pathWithinRoot(path, root) || hasDollarSegment(path) {
		return LauncherEntry{}, false
	}
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if name == "" {
		return LauncherEntry{}, false
	}
	key := strings.ToLower(path)
	if seen[key] {
		return LauncherEntry{}, false
	}
	seen[key] = true
	full, short := s.pinyinFacesCached(name)
	// Target 填自身：与内置扫描的目录文件项同形状，打分时的 exe 名那一面不靠解析。
	return LauncherEntry{Name: name, Path: path, Target: path, PinyinFull: full, PinyinShort: short}, true
}

// loadFileEntries 取一次文件块快照，返回该用哪个后端、Everything 快照项、内置扫描
// 的按根分组项。两条路互斥：Everything 查得动就绝不碰递归扫描（byRoot 返 nil），
// 任一根查询失败（客户端没跑、DLL 没绑上）才整块退回内置扫描。
func (s *LauncherService) loadFileEntries(prefs Preferences, sysEntries []LauncherEntry) (launcherFileMode, []LauncherEntry, map[string][]LauncherEntry) {
	seen := shortcutSeenSet(sysEntries)
	out := make([]LauncherEntry, 0, 256)
	queried := 0
	for _, d := range prefs.LauncherDirs {
		q := buildEverythingQuery(d, prefs.LauncherExts)
		if q == "" {
			continue // 没配根或没有效后缀：这个根没东西可搜
		}
		remaining := launcherFileMaxEntries - len(out)
		if remaining <= 0 {
			log.Printf("启动器文件快照达到上限 %d 条，后面的目录不再收录：%s", launcherFileMaxEntries, d.Path)
			break
		}
		paths, total, err := everythingQueryPathsFn(q, remaining)
		if err != nil {
			log.Printf("启动器文件搜索回退内置扫描：%v", err)
			scan := scanDirFilesFn(prefs.LauncherDirs, prefs.LauncherExts, seen, nil)
			return fileModeBuiltin, nil, groupDirEntries(scan, prefs.LauncherDirs)
		}
		queried++
		want := extSet(effectiveExts(d, prefs.LauncherExts))
		for _, p := range paths {
			e, ok := s.fileEntryFromPath(p, d.Path, want, seen)
			if !ok {
				continue
			}
			out = append(out, e)
			if len(out) >= launcherFileMaxEntries {
				break
			}
		}
		if total > len(paths) {
			log.Printf("启动器 Everything 查询 %s 命中 %d 条，本轮只取 %d 条", d.Path, total, len(paths))
		}
	}
	if queried == 0 {
		// 一个根都没查（没配目录，或后缀整列被清空）：后端记成什么得靠探测，
		// 否则设置页会一直显示「用 Everything」，而其实一次都没问过它。
		if !everythingAvailableFn() {
			scan := scanDirFilesFn(prefs.LauncherDirs, prefs.LauncherExts, seen, nil)
			return fileModeBuiltin, nil, groupDirEntries(scan, prefs.LauncherDirs)
		}
		return fileModeEverything, nil, nil
	}
	return fileModeEverything, out, nil
}

// refreshFiles 后台刷新文件块。触发点是每次呼出启动器（show）与手动重建：
// Everything 的索引是实时的，拉一次快照就把新增/删除的文件带进来，不需要自己监盘。
//
// 锁纪律：SDK 调用一律在 s.mu 之外（Everything 客户端卡住时不能把搜索、呼出
// 一起堵死），取完结果再进锁换块、重组扁平索引。回退态下这里只做一次轻探测，
// 绝不每次呼出重跑递归扫描（那是几秒的活，目录变化自有监听负责）。
func (s *LauncherService) refreshFiles() {
	s.mu.Lock()
	if s.fileRefreshing || s.indexing {
		s.mu.Unlock()
		return // 一轮重建/重扫正在进行，它一会儿就是最新的
	}
	now := time.Now()
	probing := false
	if s.fileMode == fileModeEverything {
		if !s.lastFileRefresh.IsZero() && now.Sub(s.lastFileRefresh) < everythingRefreshMinInterval {
			s.mu.Unlock()
			return
		}
	} else {
		if !s.lastProbe.IsZero() && now.Sub(s.lastProbe) < everythingProbeCooldown {
			s.mu.Unlock()
			return
		}
		s.lastProbe = now
		probing = true
	}
	s.fileRefreshing = true
	prefs, sysEntries := s.prefs, s.sysEntries
	s.mu.Unlock()

	if probing && !everythingAvailableFn() {
		s.mu.Lock()
		s.fileRefreshing = false
		s.mu.Unlock()
		return
	}

	mode, files, grouped := s.loadFileEntries(prefs, sysEntries)

	s.mu.Lock()
	s.fileRefreshing = false
	s.lastFileRefresh = time.Now()
	fp := fileFingerprint(files, grouped)
	changed := s.fileMode != mode || fp != s.fileFp
	s.fileMode, s.files, s.byRoot, s.fileFp = mode, files, grouped, fp
	entries := s.reassembleLocked()
	n, fc, win := len(entries), len(files), s.win
	s.mu.Unlock()

	if !changed {
		return
	}
	log.Printf("启动器文件块刷新（后端=%s）：%d 条，索引合计 %d 条", launcherFileBackendName(mode), fc, n)
	// 后端换了要同步收/放用户目录的监听句柄。
	s.refreshWatcher()
	if win != nil {
		win.EmitEvent(launcherEventIndexChanged, nil)
	}
}

// fileFingerprint 给文件块算一个廉价指纹（路径集合的 FNV-64）：快照刷新后内容
// 没变就不必推 index-changed，前端也不必白重查一次。
func fileFingerprint(files []LauncherEntry, byRoot map[string][]LauncherEntry) uint64 {
	paths := make([]string, 0, len(files))
	for _, e := range files {
		paths = append(paths, lowerPathKey(e.Path))
	}
	for _, v := range byRoot {
		for _, e := range v {
			paths = append(paths, lowerPathKey(e.Path))
		}
	}
	sort.Strings(paths)
	h := fnv.New64a()
	for _, p := range paths {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return h.Sum64()
}

// PickLauncherDir 弹原生选目录框，供设置页「添加目录」用。取消返空串而不是
// 错误（与 PickKeyFile 同一套约定）；起始目录落在用户主目录。
func (s *LauncherService) PickLauncherDir() (string, error) {
	if s.app == nil {
		return "", errors.New("应用尚未就绪")
	}
	if s.ctl != nil {
		s.ctl.SetDialogGuard(true)
		defer s.ctl.SetDialogGuard(false)
	}
	opts := &application.OpenFileDialogOptions{
		Title:                "选择启动器搜索目录",
		Message:              "选一个目录，启动器会搜它下面的可执行文件与配置的后缀类型文件（优先用 Everything 索引）",
		CanChooseFiles:       false,
		CanChooseDirectories: true,
	}
	if home, err := os.UserHomeDir(); err == nil {
		opts.Directory = home
	}
	if s.main != nil {
		opts.Window = s.main
	}
	path, err := s.app.Dialog.OpenFileWithOptions(opts).PromptForSingleSelection()
	if err != nil {
		// Windows 取消对话框把 ERROR_CANCELLED 当错误丢回来：那不是故障，就是用户没选。
		if strings.Contains(strings.ToLower(err.Error()), "cancel") {
			return "", nil
		}
		return "", err
	}
	return path, nil
}

// LauncherInfo 返回索引状态，页面用来决定占位文案。
func (s *LauncherService) LauncherInfo() LauncherInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	fileCount := len(s.files)
	if s.fileMode == fileModeBuiltin {
		for _, v := range s.byRoot {
			fileCount += len(v)
		}
	}
	return LauncherInfo{
		Ready:       s.ready,
		Count:       len(s.entries),
		Indexing:    s.indexing,
		FileBackend: launcherFileBackendName(s.fileMode),
		FileCount:   fileCount,
	}
}

// LauncherSearch 按查询模糊搜索引，返回按分排序的前 20 条。
func (s *LauncherService) LauncherSearch(query string) []LauncherResult {
	s.mu.Lock()
	entries := append([]LauncherEntry(nil), s.entries...)
	s.mu.Unlock()
	return searchEntries(entries, query, launcherMaxResults)
}

/* --------------------------------------------------------------------------- */
/* 启动                                                                         */
/* --------------------------------------------------------------------------- */

// LauncherInvoke 启动一条命中；elevate 为 true 时用 runas 动词（UAC 提权，
// Ctrl+Enter 的路）。path 必须来自索引 —— 这是能从全局热键触发的
// 代码路径，不接受前端随手递来的任意路径，否则搜索框就成了 Run 对话框的旁路。
func (s *LauncherService) LauncherInvoke(path string, elevate bool) error {
	s.mu.Lock()
	ok, isUWP := false, false
	for _, e := range s.entries {
		if strings.EqualFold(e.Path, path) {
			ok, isUWP = true, strings.HasPrefix(e.Path, uwpLauncherPath)
			break
		}
	}
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("启动器不认识这条路径：%s", path)
	}
	if elevate && isUWP {
		// UWP 没法以管理员身份启动（商店应用的权限模型不允许）；shell:AppsFolder
		// 动词也不认 runas，送过去只会拿到一个费解的 shell 错误码，不如直说。
		return fmt.Errorf("UWP 应用无法以管理员身份启动：%s", path)
	}
	// 先收起再启动：目标窗口出现的同一瞬间搜索条已经不在屏幕上，手感才对。
	// 启动本身不等退出（GUI 程序本来就不该等），错误照样回传。
	s.hide()
	// 提权走 launcherShellExecuteElevated：它先直接 runas，对只注册了 open、没注册
	// runas 的文档会 NOASSOC，再由它解析处理程序 exe 回退提权。非提权一律默认动词。
	var err error
	if elevate {
		err = launcherShellExecuteElevated(path)
	} else {
		err = launcherShellExecute(path, "")
	}
	if err != nil {
		if elevate {
			// UAC 弹窗被取消、或目标本就拒绝提权，都走到这儿。
			return fmt.Errorf("提权启动失败（UAC 被取消，或该文件的打开方式不支持提权）：%v", err)
		}
		return err
	}
	log.Printf("启动器拉起：%s%s", verbNote(elevate), path)
	return nil
}

func verbNote(elevate bool) string {
	if elevate {
		return "（管理员）"
	}
	return ""
}

/* --------------------------------------------------------------------------- */
/* 在文件管理器中显示                                                           */
/* --------------------------------------------------------------------------- */

// LauncherReveal 把一条索引项的路径送进主窗口的文件管理器标签：
// preview=false（Shift+Enter）只在左栏定位并选中该文件；preview=true（Alt+Enter）
// 额外在右栏就地预览。主窗口里已有文件管理器标签则复用（App.vue 取最后一个），
// 没有则新建；两种情况都要先收起启动器、把主窗口提到前台。
//
// path 必须来自索引 —— 与 LauncherInvoke 同一道闸：这是能从全局热键触达的窗口，
// 不接受前端随手递来的任意路径。
func (s *LauncherService) LauncherReveal(path string, preview bool) error {
	s.mu.Lock()
	ok := false
	for _, e := range s.entries {
		if strings.EqualFold(e.Path, path) {
			ok = true
			break
		}
	}
	main := s.main
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("启动器不认识这条路径：%s", path)
	}
	if main == nil {
		return errors.New("主窗口不可用，无法显示文件路径")
	}
	// 先收启动器（顺带撤掉它压着的 quake 护栏），再把主窗提到前台并投递定位事件。
	s.hide()
	s.revealToFront(main, path, preview)
	return nil
}

// revealToFront 把主窗口 Show + 抢前台 + 聚焦，然后通知前端去定位。提窗动作与
// AppService.forceShowFront 同源：先取原生 hwnd，Show 后用 forceForeground 绕开
// 前台锁，裸 Focus() 才能真正把键盘焦点送进 webview。事件必须在窗口可见之后再发，
// 因为 FileManagerView 靠 offsetParent 判定「自己是可见的活动栏」才响应。
func (s *LauncherService) revealToFront(main *application.WebviewWindow, path string, preview bool) {
	var hwnd uintptr
	application.InvokeSync(func() {
		if p := main.NativeWindow(); p != nil {
			hwnd = uintptr(p)
		}
	})
	main.Show()
	forceForeground(hwnd)
	main.Focus()
	main.EmitEvent(launcherEventReveal, &LauncherRevealPayload{Path: path, Preview: preview})
}

/* --------------------------------------------------------------------------- */
/* 匹配打分（纯函数，可脱离窗口单测）                                            */
/* --------------------------------------------------------------------------- */

// searchEntries 是 LauncherSearch 的无锁内核。空查询按名称排序给前 N 条
// （首版没有使用频率数据，「全部列出」比「什么都不显示」友好）。
func searchEntries(entries []LauncherEntry, query string, limit int) []LauncherResult {
	q := strings.TrimSpace(query)
	out := make([]LauncherResult, 0, len(entries))
	if q == "" {
		for _, e := range entries {
			out = append(out, LauncherResult{Name: e.Name, Path: e.Path, Target: e.Target, Kind: launcherEntryKind(e), Score: 0})
		}
		sort.SliceStable(out, func(i, j int) bool {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		})
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
		return out
	}
	for _, e := range entries {
		score := fuzzyScore(q, e.Name)
		if base := filepath.Base(e.Target); base != "" {
			// exe 名再算一次：中文系统里「记事本.lnk」也能被 notepad 搜到。
			if s2 := fuzzyScore(q, strings.TrimSuffix(base, ".exe")); s2 > score {
				score = s2
			}
		}
		if e.Alias != "" {
			// UWP 的英文包名：显示名是中文时唯一能命中拉丁查询的面。
			if s3 := fuzzyScore(q, e.Alias); s3 > score {
				score = s3
			}
		}
		// .lnk 文件名本身：TargetPath 解析失败时（脚本报错、目标被移走），
		// 英文名往往还写在这条路径里，不该跟着一起丢。
		if base := strings.TrimSuffix(filepath.Base(e.Path), filepath.Ext(e.Path)); base != "" && !strings.EqualFold(base, e.Name) {
			if s4 := fuzzyScore(q, base); s4 > score {
				score = s4
			}
		}
		// 拼音两面包中文名的拉丁查询：jsb / jishiben 都能命中「记事本」。
		if e.PinyinFull != "" {
			if s5 := fuzzyScore(q, e.PinyinFull); s5 > score {
				score = s5
			}
		}
		if e.PinyinShort != "" {
			if s6 := fuzzyScore(q, e.PinyinShort); s6 > score {
				score = s6
			}
		}
		if score <= 0 {
			continue
		}
		out = append(out, LauncherResult{Name: e.Name, Path: e.Path, Target: e.Target, Kind: launcherEntryKind(e), Score: score})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return len(out[i].Name) < len(out[j].Name)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// fuzzyScore 给单个名字打分：0 = 不匹配。规则刻意做小 ——
// 全等 > 前缀 > 顺序子序列（连续段、词首、首字母各有加分，跨度惩罚）。
// ASCII 大小写不敏感；中文按 rune 直接比（GBK 时代过来的用户会输汉字，
// 但快捷方式名也是汉字，不存在转写问题）。
func fuzzyScore(query, name string) int {
	if query == "" || name == "" {
		return 0
	}
	q := []rune(strings.ToLower(query))
	n := []rune(strings.ToLower(name))
	if string(q) == string(n) {
		return 1000
	}
	if len(n) >= len(q) && string(n[:len(q)]) == string(q) {
		return 700 - (len(n) - len(q)) // 越短越优先
	}
	// 子序列匹配：贪心左到右，全程 rune 下标（中文名不能拿字节偏移算跨度）。
	var qi, first, last, runs, boundaries int
	first, last = -1, -1
	for i := 0; i < len(n) && qi < len(q); i++ {
		if n[i] != q[qi] {
			continue
		}
		if first < 0 {
			first = i
		}
		if last == i-1 {
			runs++
		}
		if i == 0 || isLauncherSep(n[i-1]) {
			boundaries++
		}
		last = i
		qi++
	}
	if qi < len(q) {
		return 0 // 没吃完 query，不算匹配
	}
	score := 300 + runs*20 + boundaries*15
	if first == 0 {
		score += 30
	}
	score -= (last - first + 1 - len(q)) * 3 // 命中越分散越靠后
	if score < 1 {
		score = 1
	}
	return score
}

func isLauncherSep(r rune) bool {
	switch r {
	case ' ', '-', '_', '(', '[', '.', '&':
		return true
	}
	return false
}

// pinyinFaces 为名称生成两个拉丁可搜面：全拼（音节连写）与首字母（各音节首字符）。
//
//	"记事本"        → ("jishiben", "jsb")
//	"微信 WeChat"   → ("weixinwechat", "wx")
//	"Google Chrome" → ("", "") —— 不含汉字就不生成：纯拉丁名在 Name 面上已全覆盖
//
// 汉字取 go-pinyin 最常见读音（多音字不穷举：「行」只给 xing 不给 hang ——
// 全量同音字带来的假命中比漏一个生僻读法更伤手感，首版认一条最常见路）。
// 字母/数字只进全拼面：首字母面是「音节首字符」的缩写，混进整段英文会让它
// 长得跟全拼一样，既抢分数又造出英文名缩写式的假命中（如 wxwechat 被 wdwp
// 一类查询乱搜）；字母留在全拼面已足够覆盖「百度网盘 plus」这种混合名。
// 空格、括号等装饰字符两面都跳过：只稀释子序列打分的跨度。
func pinyinFaces(name string) (full, short string) {
	if !strings.ContainsFunc(name, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
		return "", ""
	}
	// 零值 Args：无声调、不穷举多音字；非汉字走默认 Fallback（忽略），
	// SinglePinyin 返空切片 —— 正好是这里要的形状。
	pyArgs := pinyin.NewArgs()
	var fb, sb strings.Builder
	for _, r := range name {
		if py := pinyin.SinglePinyin(r, pyArgs); len(py) > 0 && py[0] != "" {
			fb.WriteString(py[0])
			sb.WriteByte(py[0][0])
			continue
		}
		if c := unicode.ToLower(r); unicode.Is(unicode.Latin, c) || unicode.IsDigit(c) {
			fb.WriteRune(c)
		}
	}
	return fb.String(), sb.String()
}

/* --------------------------------------------------------------------------- */
/* UWP 补种（「所有应用」里没有物理 .lnk 的那一批）                        */
/* --------------------------------------------------------------------------- */

// uwpLauncherPath 前缀：ShellExecuteW 认这个动词，由 shell 解析到 appx 注册项，
// 等价于开始菜单里点一下那个磁贴。
const uwpLauncherPath = `shell:AppsFolder\`

// startApp 是 Get-StartApps 输出的一行。AppID 含「!」是 UWP（包名!应用 id），
// 否则是桌面应用的 .lnk 路径 —— 扫描已经收过，这里用不上。
type startApp struct {
	Name  string
	AppID string
}

// parseStartAppsCSV 解析 ConvertTo-Csv 的两列输出（含表头行）。
// 引号状态机 + "" 转义：应用名里带逗号真实存在，拿 split 切会被切碎。
// 字节循环对 UTF-8 安全：多字节序列原样透进列缓冲。
func parseStartAppsCSV(out string) []startApp {
	var apps []startApp
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		cols := splitCSVRow(line)
		if len(cols) != 2 || cols[0] == "Name" || cols[0] == "" {
			continue // 表头、坏行、没有引号包住的散输出
		}
		apps = append(apps, startApp{Name: cols[0], AppID: cols[1]})
	}
	return apps
}

// splitCSVRow 拆一行两列：支持双引号包裹与 "" 转义，引号外的空白丢弃。
func splitCSVRow(line string) []string {
	var cols []string
	var cur strings.Builder
	inQ := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inQ:
			if c == '"' {
				if i+1 < len(line) && line[i+1] == '"' {
					cur.WriteByte('"')
					i++
				} else {
					inQ = false
				}
			} else {
				cur.WriteByte(c)
			}
		case c == '"':
			inQ = true
		case c == ',':
			cols = append(cols, cur.String())
			cur.Reset()
		default:
			if c != ' ' && c != '\r' && c != '\t' {
				cur.WriteByte(c)
			}
		}
	}
	cols = append(cols, cur.String())
	return cols
}

// mergeUWPApps 把 .lnk 索引里没有的 UWP 应用补进 entries。名称已被快捷方式
// 占用的跳过：同名时 .lnk 那份信息更全（target/工作目录），而且两种入口启的
// 是同一个应用，列两条只会让人怀疑搜索出了 bug。
func mergeUWPApps(entries []LauncherEntry, apps []startApp) []LauncherEntry {
	taken := make(map[string]bool, len(entries))
	for _, e := range entries {
		taken[strings.ToLower(e.Name)] = true
	}
	for _, a := range apps {
		// 「 单击以执行」那种前导空白是 Get-StartApps 的真输出，不剪会在
		// 排序与展示里露出一个缝。
		name := strings.TrimSpace(a.Name)
		if name == "" || !strings.Contains(a.AppID, "!") {
			continue // 桌面应用在 AppID 里给的还是 lnk 路径，扫描已收
		}
		if taken[strings.ToLower(name)] {
			continue
		}
		taken[strings.ToLower(name)] = true
		entries = append(entries, LauncherEntry{Name: name, Path: uwpLauncherPath + a.AppID, Alias: uwpAlias(a.AppID)})
	}
	return entries
}

// uwpAlias 从 UWP AppID 拆出可搜的英文名片段：
//
//	Microsoft.WindowsCalculator_8wekyb3d8bbwe!App → "Windows Calculator"
//	3AD8A913.49937325EFC59_j4r74wbqry4cc!App     → ""（包名是哈希，没有可搜面）
//
// 取最后一段点分名再按驼峰拆词；不含小写的段（发行商哈希、纯大写编号）直接丢。
func uwpAlias(appID string) string {
	pkg := appID
	if i := strings.IndexByte(pkg, '!'); i >= 0 {
		pkg = pkg[:i]
	}
	if i := strings.LastIndexByte(pkg, '_'); i >= 0 {
		pkg = pkg[:i] // 发行商后缀（_8wekyb3d8bbwe 一类）
	}
	if i := strings.LastIndexByte(pkg, '.'); i >= 0 {
		pkg = pkg[i+1:]
	}
	hasLower := strings.IndexFunc(pkg, unicode.IsLower) >= 0
	if !hasLower {
		return ""
	}
	return splitCamelCase(pkg)
}

// splitCamelCase 在大小写边界插空格："MicrosoftPCManager" → "Microsoft PC Manager"。
func splitCamelCase(s string) string {
	r := []rune(s)
	var b strings.Builder
	for i, c := range r {
		if i > 0 && unicode.IsUpper(c) {
			prev := r[i-1]
			if unicode.IsLower(prev) {
				b.WriteByte(' ')
			} else if unicode.IsUpper(prev) && i+1 < len(r) && unicode.IsLower(r[i+1]) {
				b.WriteByte(' ')
			}
		}
		b.WriteRune(c)
	}
	return b.String()
}
