package main

// Everything 文件快照这一层的单测：查询串构建、结果本地收口、后端状态机与
// 「Everything 在工作时内置扫描/目录监听完全不跑」的互斥关系。
// 真实 SDK 调用一律换成假实现 —— 跑单测的机器上不一定装着 Everything 客户端。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubEverything 装一对假的 SDK 入口，测完自动还原。query 为 nil 表示「查不动」。
func stubEverything(t *testing.T, query func(q string, max int) ([]string, int, error), available bool) {
	t.Helper()
	q0, a0 := everythingQueryPathsFn, everythingAvailableFn
	t.Cleanup(func() {
		everythingQueryPathsFn, everythingAvailableFn = q0, a0
	})
	if query == nil {
		query = func(string, int) ([]string, int, error) { return nil, 0, errEverythingUnavailable }
	}
	everythingQueryPathsFn = query
	everythingAvailableFn = func() bool { return available }
}

// countScanDirFiles 把内置递归扫描包一层计数器：Everything 模式下它必须一直是 0。
func countScanDirFiles(t *testing.T) *int {
	t.Helper()
	orig := scanDirFilesFn
	n := new(int)
	scanDirFilesFn = func(dirs []LauncherDir, globalExts []string, seen map[string]bool, only []string) []LauncherEntry {
		*n++
		return orig(dirs, globalExts, seen, only)
	}
	t.Cleanup(func() { scanDirFilesFn = orig })
	return n
}

// newSnapshotService 造一个够用的 LauncherService：监听对象已 close（start 空转，
// 不碰真实目录句柄），但 setRoots 照常记账，测试能读出监听了哪些根。
func newSnapshotService(prefs Preferences) *LauncherService {
	w := newLauncherWatcher(nil, nil)
	w.close()
	return &LauncherService{
		prefs:       prefs,
		byRoot:      make(map[string][]LauncherEntry),
		pinyinCache: make(map[string][2]string),
		watcher:     w,
	}
}

// watcherRoots 读出监听当前记着的根目录。
func watcherRoots(w *launcherWatcher) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.roots...)
}

func TestEffectiveExts(t *testing.T) {
	got := effectiveExts(LauncherDir{Exts: []string{".TXT", "exe", " ", ""}}, []string{" EXE ", "bat"})
	// 全局在前、专属在后，稳定排序（集合迭代顺序会拼出不同查询串）；小写、去点、去重。
	if strings.Join(got, ",") != "exe,bat,txt" {
		t.Errorf("有效后缀应为 exe,bat,txt：%q", got)
	}
	if e := effectiveExts(LauncherDir{}, nil); len(e) != 0 {
		t.Errorf("两边都没后缀该空手：%q", e)
	}
}

func TestBuildEverythingQuery(t *testing.T) {
	cases := []struct {
		name   string
		dir    LauncherDir
		global []string
		want   string
	}{
		{
			name:   "全局∪专属",
			dir:    LauncherDir{Path: `E:\sc`, Exts: []string{"zip"}},
			global: []string{"exe", "bat"},
			want:   `file: path:"E:\sc" ext:exe;bat;zip`,
		},
		{
			name:   "大小写与点号归一",
			dir:    LauncherDir{Path: `E:\sc`, Exts: []string{".TXT"}},
			global: []string{"EXE"},
			want:   `file: path:"E:\sc" ext:exe;txt`,
		},
		{
			// 空格与中文原样留在引号里：Everything 的引号段就是字面量。
			name:   "含空格中文路径",
			dir:    LauncherDir{Path: `E:\我的 搜索`},
			global: []string{"exe"},
			want:   `file: path:"E:\我的 搜索" ext:exe`,
		},
		{name: "没配根", dir: LauncherDir{Path: "   "}, global: []string{"exe"}, want: ""},
		{name: "后缀整列被清空", dir: LauncherDir{Path: `E:\sc`}, global: nil, want: ""},
		{name: "只有无效后缀", dir: LauncherDir{Path: `E:\sc`, Exts: []string{".", " "}}, global: []string{""}, want: ""},
	}
	for _, c := range cases {
		if got := buildEverythingQuery(c.dir, c.global); got != c.want {
			t.Errorf("%s：buildEverythingQuery()=%q，应为 %q", c.name, got, c.want)
		}
	}
}

func TestPathWithinRoot(t *testing.T) {
	cases := []struct {
		p, root string
		want    bool
	}{
		{`E:\sc\a.exe`, `E:\sc`, true},
		{`E:\sc\sub\a.exe`, `E:\sc`, true},
		{`E:\sc`, `E:\sc`, true},         // 根自身也算在内
		{`E:\SC\A.EXE`, `e:\sc`, true},   // NTFS 不分大小写
		{`E:\sc2\a.exe`, `E:\sc`, false}, // 兄弟目录不能顺手捞走
		{`D:\sc\a.exe`, `E:\sc`, false},  // 盘符不同
		{`C:\Windows\a.exe`, `E:\sc`, false},
		{`C:\a.exe`, `C:\`, true}, // 盘符根：pathUnderAny 在这里会误判为 false
		{`C:\a.exe`, `C:`, true},  // 无尾斜杠的盘符根也认
		{`C:\a.exe`, `C`, false},  // 写成「C」不是盘符根，匹不上（配目录时也不会这么写）
		{`C:\Windows\a.exe`, `C:\`, true},
		{``, `E:\sc`, false},
		{`E:\sc\a.exe`, ``, false},
	}
	for _, c := range cases {
		if got := pathWithinRoot(c.p, c.root); got != c.want {
			t.Errorf("pathWithinRoot(%q,%q)=%v，应为 %v", c.p, c.root, got, c.want)
		}
	}
}

func TestHasDollarSegment(t *testing.T) {
	cases := []struct {
		p    string
		want bool
	}{
		{`E:\sc\$RECYCLE.BIN\a.exe`, true},
		{`E:/vol/$MFT/a.exe`, true},
		{`E:\sc\tool$\a.exe`, false}, // $ 不在段首就不是系统目录
		{`E:\sc\a.exe`, false},
	}
	for _, c := range cases {
		if got := hasDollarSegment(c.p); got != c.want {
			t.Errorf("hasDollarSegment(%q)=%v，应为 %v", c.p, got, c.want)
		}
	}
}

func TestFileFingerprint(t *testing.T) {
	a := []LauncherEntry{{Path: `E:\sc\a.exe`}, {Path: `E:\sc\b.exe`}}
	b := []LauncherEntry{{Path: `E:\sc\B.EXE`}, {Path: `E:\sc\A.exe`}} // 顺序与大小写都换
	if fileFingerprint(a, nil) != fileFingerprint(b, nil) {
		t.Error("同一批文件换个顺序不该被当成变化")
	}
	if fileFingerprint(a, nil) == fileFingerprint([]LauncherEntry{{Path: `E:\sc\c.exe`}}, nil) {
		t.Error("内容变了指纹该变")
	}
	// 内置扫描那块（byRoot）也算进指纹：它从有到无必须算一次变化，
	// 否则切后端时前端列表不会重查。
	if fileFingerprint(nil, nil) == fileFingerprint(nil, map[string][]LauncherEntry{"k": a}) {
		t.Error("分组块的内容也得反映到指纹上")
	}
}

// TestFileEntryFromPath 收录口径：后缀有效、落在根内、不穿 $ 目录、不与快捷方式同路径。
func TestFileEntryFromPath(t *testing.T) {
	s := newSnapshotService(defaultPreferences())
	want := map[string]bool{"exe": true}
	seen := map[string]bool{strings.ToLower(`E:\sc\dup.exe`): true}
	cases := []struct {
		path string
		ok   bool
		name string
	}{
		{`E:\sc\app.exe`, true, "app"},
		{`E:\sc\SUB\Tool.exe`, true, "Tool"}, // 子目录照收，名字取 base 去后缀
		{`E:\sc\A.EXE`, true, "A"},           // 后缀大小写不影响判定
		{`E:\sc\readme.txt`, false, ""},      // 后缀不在有效集
		{`E:\sc\noext`, false, ""},           // 没后缀
		{`E:\sc2\b.exe`, false, ""},          // 越界的兄弟目录
		{`E:\sc\$RECYCLE.BIN\c.exe`, false, ""},
		{`E:\sc\dup.exe`, false, ""}, // 已有同名快捷方式路径
	}
	for _, c := range cases {
		e, ok := s.fileEntryFromPath(c.path, `E:\sc`, want, seen)
		if ok != c.ok {
			t.Errorf("fileEntryFromPath(%q) ok=%v，应为 %v", c.path, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if e.Name != c.name || e.Target != c.path {
			t.Errorf("条目形状不对：%+v", e)
		}
	}
	// 中文名同时带上拼音两面（jishiben / jsb 都要能命中）。
	e, ok := s.fileEntryFromPath(`E:\sc\记事本.exe`, `E:\sc`, want, map[string]bool{})
	if !ok || e.Name != "记事本" || e.PinyinFull != "jishiben" || e.PinyinShort != "jsb" {
		t.Errorf("拼音面没带上：%+v ok=%v", e, ok)
	}
}

// TestPinyinFacesCachedUsesCache 验缓存命中：表里已有的名字不再重算 go-pinyin。
func TestPinyinFacesCachedUsesCache(t *testing.T) {
	s := newSnapshotService(defaultPreferences())
	s.pinyinCache["记事本"] = [2]string{"from-cache", "fc"}
	if full, short := s.pinyinFacesCached("记事本"); full != "from-cache" || short != "fc" {
		t.Errorf("应命中缓存：%q/%q", full, short)
	}
	// 没缓存的名字算完要落表，下次直接拿。
	if full, _ := s.pinyinFacesCached("计算器"); full != "jisuanqi" {
		t.Errorf("未命中时应现算：%q", full)
	}
	if _, ok := s.pinyinCache["计算器"]; !ok {
		t.Error("现算结果该写回缓存")
	}
}

// TestLoadFileEntriesEverythingMode 验 Everything 分支的互斥承诺：查得动就只用快照，
// 递归扫描一次都不跑、byRoot 为空；同时验本地收口把不该收的滤掉。
func TestLoadFileEntriesEverythingMode(t *testing.T) {
	scanCalls := countScanDirFiles(t)
	const root = `E:\sc`
	var gotQuery string
	var gotMax int
	stubEverything(t, func(q string, max int) ([]string, int, error) {
		gotQuery, gotMax = q, max
		return []string{
			root + `\a.exe`,              // 命中
			root + `\f.EXE`,              // 大写后缀也认
			root + `\记事本.exe`,            // 中文名带拼音面
			root + `\b.txt`,              // 后缀没配 → 丢
			root + `2\c.exe`,             // E:\sc2 是兄弟目录 → 丢
			root + `\$RECYCLE.BIN\d.exe`, // $ 目录 → 丢
			`C:\other\e.exe`,             // 根本不在配置里 → 丢
			root + `\dup.exe`,            // 与快捷方式同路径 → 丢
		}, 8, nil
	}, true)

	prefs := Preferences{
		LauncherDirs: []LauncherDir{{Path: root}},
		LauncherExts: []string{"exe"},
	}
	sys := []LauncherEntry{{Name: "dup", Path: root + `\dup.exe`, Target: `C:\Target\dup.exe`}}
	s := newSnapshotService(prefs)
	mode, files, grouped := s.loadFileEntries(prefs, sys)

	if mode != fileModeEverything {
		t.Errorf("Everything 查得动就该是 everything 后端，实际 %v", mode)
	}
	if grouped != nil {
		t.Errorf("Everything 模式下 byRoot 必须为空：%+v", grouped)
	}
	if *scanCalls != 0 {
		t.Errorf("Everything 模式下不该调用递归扫描，实际 %d 次", *scanCalls)
	}
	if want := `file: path:"E:\sc" ext:exe`; gotQuery != want {
		t.Errorf("查询串不对：%q，应为 %q", gotQuery, want)
	}
	if gotMax != launcherFileMaxEntries {
		t.Errorf("首轮该带上限 %d，实际 %d", launcherFileMaxEntries, gotMax)
	}
	if len(files) != 3 {
		t.Fatalf("应只留 a/f/记事本 三条：%+v", files)
	}
	if files[0].Path != root+`\a.exe` || files[0].Target != files[0].Path {
		t.Errorf("条目形状不对：%+v", files[0])
	}
	if files[2].Name != "记事本" || files[2].PinyinShort != "jsb" {
		t.Errorf("快照项该带拼音面：%+v", files[2])
	}
}

// TestLoadFileEntriesFallsBackToBuiltinScan 验回退分支：查询失败时整块交给递归扫描，
// 快照项为空、byRoot 有货（这条是 fileModeBuiltin 唯一会扫盘的路径）。
func TestLoadFileEntriesFallsBackToBuiltinScan(t *testing.T) {
	scanCalls := countScanDirFiles(t)
	stubEverything(t, nil, false)

	root := t.TempDir()
	for _, name := range []string{"app.exe", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	prefs := Preferences{
		LauncherDirs: []LauncherDir{{Path: root}},
		LauncherExts: []string{"exe", "txt"},
	}
	mode, files, grouped := newSnapshotService(prefs).loadFileEntries(prefs, nil)

	if mode != fileModeBuiltin {
		t.Errorf("Everything 不可用应回退内置扫描，实际 %v", mode)
	}
	if files != nil {
		t.Errorf("回退时快照块必须为空：%+v", files)
	}
	if *scanCalls != 1 {
		t.Errorf("回退该扫一次盘，实际 %d 次", *scanCalls)
	}
	key := lowerPathKey(cleanWatchRoot(root))
	if len(grouped[key]) != 2 {
		t.Errorf("byRoot 该有 2 条目录项：%+v", grouped)
	}
}

// TestLoadFileEntriesNoQueryUsesProbe 一个根都没查（没配目录）时，后端记成什么
// 得靠探测 —— 否则设置页会一直显示「用 Everything」，而其实没问过它。
func TestLoadFileEntriesNoQueryUsesProbe(t *testing.T) {
	s := newSnapshotService(Preferences{LauncherExts: []string{"exe"}})

	stubEverything(t, func(string, int) ([]string, int, error) {
		t.Error("没配搜索根不该发起查询")
		return nil, 0, nil
	}, true)
	if mode, files, grouped := s.loadFileEntries(s.prefs, nil); mode != fileModeEverything || files != nil || grouped != nil {
		t.Errorf("Everything 可用时应空手返回 everything：%v %+v %+v", mode, files, grouped)
	}

	stubEverything(t, nil, false)
	if mode, _, grouped := s.loadFileEntries(s.prefs, nil); mode != fileModeBuiltin || grouped == nil {
		t.Errorf("Everything 不可用时应回退内置扫描：%v %+v", mode, grouped)
	}
}

// TestLoadFileEntriesCapsTotal 验总量闸门：第一个根就吃满上限时，后面的根不再查询。
func TestLoadFileEntriesCapsTotal(t *testing.T) {
	calls := 0
	stubEverything(t, func(q string, max int) ([]string, int, error) {
		calls++
		out := make([]string, 0, max)
		for i := 0; i < max; i++ {
			out = append(out, fmt.Sprintf(`E:\one\f%d.exe`, i))
		}
		return out, len(out) + 100, nil // total 报大：只该取到 max 条
	}, true)
	s := newSnapshotService(defaultPreferences())
	prefs := Preferences{
		LauncherDirs: []LauncherDir{{Path: `E:\one`}, {Path: `E:\two`}},
		LauncherExts: []string{"exe"},
	}
	mode, files, _ := s.loadFileEntries(prefs, nil)
	if mode != fileModeEverything {
		t.Fatalf("后端判定错了：%v", mode)
	}
	if len(files) != launcherFileMaxEntries {
		t.Errorf("应截到上限 %d，实际 %d", launcherFileMaxEntries, len(files))
	}
	if calls != 1 {
		t.Errorf("吃满上限后第二个根不该再查，实际 %d 次", calls)
	}
}

// TestRefreshFilesSwitchBack 验整条状态机：回退态探测到 Everything 回来了，
// 快照换上新后端的同时，byRoot 与用户目录的监听句柄都得立刻摘掉。
func TestRefreshFilesSwitchBack(t *testing.T) {
	scanCalls := countScanDirFiles(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "app.exe"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	prefs := Preferences{
		LauncherDirs: []LauncherDir{{Path: root}},
		LauncherExts: []string{"exe"},
	}
	s := newSnapshotService(prefs)
	s.sysEntries = []LauncherEntry{{Name: "计算器", Path: `C:\Start\计算器.lnk`, Target: `C:\win\calc.exe`}}
	s.entries = s.sysEntries

	// 第一轮：Everything 查不动 → 内置扫描，用户目录该被监起来。
	stubEverything(t, nil, true)
	s.refreshFiles()
	if s.fileMode != fileModeBuiltin || len(s.byRoot[lowerPathKey(cleanWatchRoot(root))]) != 1 {
		t.Fatalf("第一轮该回退并有目录项：%v %+v", s.fileMode, s.byRoot)
	}
	if !containsRoot(watcherRoots(s.watcher), root) {
		t.Errorf("回退态该监听用户目录：%v", watcherRoots(s.watcher))
	}
	builtinEntries := len(s.entries)

	// 第二轮：Everything 回来了（冷却期直接跳过，测试里手动清掉时间戳）。
	stubEverything(t, func(string, int) ([]string, int, error) {
		return []string{filepath.Join(root, "new.exe")}, 1, nil
	}, true)
	s.mu.Lock()
	s.lastProbe = time.Time{}
	s.mu.Unlock()
	scanBefore := *scanCalls
	s.refreshFiles()

	if s.fileMode != fileModeEverything {
		t.Errorf("该切回 Everything，实际 %v", s.fileMode)
	}
	if s.byRoot != nil {
		t.Errorf("切回后 byRoot 该清空：%+v", s.byRoot)
	}
	if len(s.files) != 1 || *scanCalls != scanBefore {
		t.Errorf("切回后不该再扫盘：files=%+v 扫描次数+%d", s.files, *scanCalls-scanBefore)
	}
	if containsRoot(watcherRoots(s.watcher), root) {
		t.Errorf("切回后用户目录的监听该摘掉：%v", watcherRoots(s.watcher))
	}
	if appShortcut := len(appShortcutWatchRoots()); len(watcherRoots(s.watcher)) != appShortcut {
		t.Errorf("应用块（开始菜单/桌面）的监听要一直在：%v / 期望 %d 个根", watcherRoots(s.watcher), appShortcut)
	}
	// 扁平索引里快照项进来了，快捷方式项一条不少。
	if len(s.entries) < builtinEntries {
		t.Errorf("索引不该越换越少：%d < %d", len(s.entries), builtinEntries)
	}
	if !containsEntryPath(s.entries, filepath.Join(root, "new.exe")) {
		t.Errorf("快照项该进扁平索引：%+v", s.entries)
	}
	if !containsEntryPath(s.entries, `C:\Start\计算器.lnk`) {
		t.Errorf("应用块不能被文件块挤掉：%+v", s.entries)
	}
}

// TestRefreshWatcherRootsByMode 单独盯住监听范围：Everything 模式只监应用块。
func TestRefreshWatcherRootsByMode(t *testing.T) {
	prefs := Preferences{LauncherDirs: []LauncherDir{{Path: `E:\sc`}}, LauncherExts: []string{"exe"}}
	s := newSnapshotService(prefs)
	appRoots := appShortcutWatchRoots()

	s.refreshWatcher() // 零值 = fileModeBuiltin
	if !containsRoot(watcherRoots(s.watcher), `E:\sc`) {
		t.Errorf("内置扫描态该监用户目录：%v", watcherRoots(s.watcher))
	}

	s.mu.Lock()
	s.fileMode = fileModeEverything
	s.mu.Unlock()
	s.refreshWatcher()
	got := watcherRoots(s.watcher)
	if containsRoot(got, `E:\sc`) {
		t.Errorf("Everything 模式下用户目录一个句柄都不该开：%v", got)
	}
	if len(got) != len(appRoots) {
		t.Errorf("该只剩应用块 %d 个根，实际 %v", len(appRoots), got)
	}
}

// TestRescanRootsIgnoresDirRootsInEverythingMode 双保险：Eventhing 模式下用户目录
// 的变更事件（真有人手动往根里塞文件）绝不该回落去递归扫描。
func TestRescanRootsIgnoresDirRootsInEverythingMode(t *testing.T) {
	scanCalls := countScanDirFiles(t)
	stubEverything(t, nil, false)
	prefs := Preferences{LauncherDirs: []LauncherDir{{Path: `E:\sc`}}, LauncherExts: []string{"exe"}}
	s := newSnapshotService(prefs)
	s.fileMode = fileModeEverything
	s.files = []LauncherEntry{{Name: "keep", Path: `E:\sc\keep.exe`, Target: `E:\sc\keep.exe`}}
	s.byRoot[lowerPathKey(cleanWatchRoot(`E:\sc`))] = []LauncherEntry{{Name: "stale", Path: `E:\sc\stale.exe`}}
	s.reassembleLocked()

	s.rescanRoots([]string{`E:\sc`})

	if *scanCalls != 0 {
		t.Errorf("Everything 模式的增量重扫不该扫盘，实际 %d 次", *scanCalls)
	}
	if n := len(s.byRoot[lowerPathKey(cleanWatchRoot(`E:\sc`))]); n != 1 {
		t.Errorf("没重扫就不该动 byRoot：%v", s.byRoot)
	}
	if !containsEntryPath(s.entries, `E:\sc\keep.exe`) {
		t.Errorf("重组索引要把快照块带上：%+v", s.entries)
	}
}

func TestLauncherFileBackendName(t *testing.T) {
	if launcherFileBackendName(fileModeEverything) != "everything" || launcherFileBackendName(fileModeBuiltin) != "builtin" {
		t.Error("后端名要和前端约定一致")
	}
	// 零值必须是内置扫描：还没探过 Everything 之前行为要与改动前完全一致。
	if fileModeBuiltin != 0 || launcherFileBackendName(launcherFileMode(0)) != "builtin" {
		t.Error("fileModeBuiltin 应为零值")
	}
}

func containsRoot(roots []string, want string) bool {
	k := lowerPathKey(cleanWatchRoot(want))
	for _, r := range roots {
		if lowerPathKey(r) == k {
			return true
		}
	}
	return false
}

func containsEntryPath(entries []LauncherEntry, want string) bool {
	for _, e := range entries {
		if strings.EqualFold(e.Path, want) {
			return true
		}
	}
	return false
}
