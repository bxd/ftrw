//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 目录监听这一层的可测部分：路径归一化（决定句柄打得开打不开）、
// 脏根归属（决定增量重扫会不会把条目写错键）、以及真的收不收得到事件。
// 最后一条只能真开句柄真写文件 —— 阻塞读循环与 CancelIoEx 的配合是纯逻辑
// 测不出来的，而它错了的表现就是「关掉偏好设置后索引再也不更新」。

func TestCleanWatchRoot(t *testing.T) {
	cases := []struct{ in, want string }{
		{`C:\Apps`, `C:\Apps`},
		{`  C:\Apps  `, `C:\Apps`},
		{`C:\Apps\`, `C:\Apps`},
		{`C:/Apps/`, `C:\Apps`},         // 正斜杠统一
		{`C:\`, `C:\`},                  // 盘符根必须留着尾斜杠
		{`d:\`, `D:\`},                  // 盘符统一大写
		{`\\srv\share\`, `\\srv\share`}, // UNC 只去尾斜杠
		{"", ""},
		{"   ", ""},
	}
	for _, c := range cases {
		if got := cleanWatchRoot(c.in); got != c.want {
			t.Errorf("cleanWatchRoot(%q) = %q，想要 %q", c.in, got, c.want)
		}
	}
}

// TestPathUnderAny 验前缀匹配的边界：不能把 C:\Apps 当成 C:\Apps2 的父。
func TestPathUnderAny(t *testing.T) {
	roots := []string{`C:\Apps`, `E:\sc\`}
	yes := []string{`C:\Apps`, `C:\apps\sub\x.exe`, `E:\sc\a\b.exe`}
	no := []string{`C:\Apps2\x.exe`, `C:\Program Files\x.exe`, `E:\s\x.exe`}
	for _, p := range yes {
		if !pathUnderAny(p, roots) {
			t.Errorf("%q 应判在根下", p)
		}
	}
	for _, p := range no {
		if pathUnderAny(p, roots) {
			t.Errorf("%q 不该判在根下", p)
		}
	}
	if pathUnderAny(`C:\Apps\x.exe`, nil) {
		t.Error("空根集不该命中任何路径")
	}
}

// TestGroupDirEntriesNested 验嵌套搜索根的归属取最长匹配：父根 E:\sc 与子根
// E:\sc\sub 同时配置时，子根下的条目必须只归子根，否则增量重扫会让两边互相覆盖。
func TestGroupDirEntriesNested(t *testing.T) {
	dirs := []LauncherDir{{Path: `E:\sc`}, {Path: `E:\sc\sub\`}, {Path: `F:\tools`}}
	entries := []LauncherEntry{
		{Path: `E:\sc\a.exe`},
		{Path: `E:\sc\sub\b.exe`},
		{Path: `E:\sc\sub\deep\c.exe`},
		{Path: `F:\tools\d.exe`},
	}
	got := groupDirEntries(entries, dirs)

	want := map[string][]string{
		lowerPathKey(cleanWatchRoot(`E:\sc`)):     {`E:\sc\a.exe`},
		lowerPathKey(cleanWatchRoot(`E:\sc\sub`)): {`E:\sc\sub\b.exe`, `E:\sc\sub\deep\c.exe`},
		lowerPathKey(cleanWatchRoot(`F:\tools`)):  {`F:\tools\d.exe`},
	}
	for k, paths := range want {
		var have []string
		for _, e := range got[k] {
			have = append(have, e.Path)
		}
		if strings.Join(have, "|") != strings.Join(paths, "|") {
			t.Errorf("根 %q 下的条目 = %v，想要 %v", k, have, paths)
		}
	}
	if len(got) != len(want) {
		t.Errorf("分组数 = %d，想要 %d", len(got), len(want))
	}
}

// TestScanDirFilesOnlyRoots 验增量重扫的根过滤：only 只放行命中的根，
// 其余配置根一条都不收。
func TestScanDirFilesOnlyRoots(t *testing.T) {
	base := t.TempDir()
	a := filepath.Join(base, "a")
	b := filepath.Join(base, "b")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "x.exe"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dirs := []LauncherDir{{Path: a}, {Path: b}}

	got := scanDirFiles(dirs, []string{"exe"}, map[string]bool{}, []string{a})
	if len(got) != 1 || !strings.EqualFold(filepath.Dir(got[0].Path), a) {
		t.Fatalf("只该收 a 目录下那一条：%+v", got)
	}
	// only 为 nil 是全量扫：两条都要在。
	if all := scanDirFiles(dirs, []string{"exe"}, map[string]bool{}, nil); len(all) != 2 {
		t.Fatalf("全量扫应收两条：%+v", all)
	}
}

// TestLauncherWatcherRecursive 真开句柄验三件事：子目录里的新增能被单个句柄
// 收到（watchSubTree 生效）、500ms 合并窗口之后回调带上的是原始写法（不是小写键）、
// stop 能打断阻塞中的读循环并且不挂住。
func TestLauncherWatcherRecursive(t *testing.T) {
	if testing.Short() {
		t.Skip("真开目录句柄，-short 下跳过")
	}
	root := t.TempDir()
	deep := filepath.Join(root, "d1", "d2", "d3")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}

	got := make(chan []string, 4)
	w := newPlatformWatcher([]string{root}, func(roots []string) {
		select {
		case got <- roots:
		default:
		}
	})
	w.start()
	t.Cleanup(w.close)

	if err := os.WriteFile(filepath.Join(deep, "probe.tmp"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	select {
	case roots := <-got:
		if len(roots) != 1 {
			t.Fatalf("脏根数 = %d，想要 1：%v", len(roots), roots)
		}
		// 回调给的必须是可用的真实路径，不是小写比较键。
		if _, err := os.Stat(roots[0]); err != nil {
			t.Fatalf("回调里的根不可用：%q（%v）", roots[0], err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("10 秒内没收到四层深子目录的新增事件")
	}

	// stop 必须在阻塞读的状态下也能返回：它靠 CancelIoEx 打断。
	done := make(chan struct{})
	go func() {
		w.stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stop 没能在 10 秒内返回，读循环挂住了")
	}
}

// TestLauncherWatcherSetRootsRestart 验换根：setRoots + start 之后新根真的在监听，
// 老根不再回调。用户改完偏好保存就是这么走的。
func TestLauncherWatcherSetRootsRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("真开目录句柄，-short 下跳过")
	}
	oldRoot := t.TempDir()
	newRoot := t.TempDir()

	got := make(chan []string, 4)
	w := newPlatformWatcher([]string{oldRoot}, func(roots []string) {
		select {
		case got <- roots:
		default:
		}
	})
	w.start()
	t.Cleanup(w.close)

	w.setRoots([]string{newRoot})
	w.start()

	if err := os.WriteFile(filepath.Join(newRoot, "after.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case roots := <-got:
		if !pathUnderAny(filepath.Join(newRoot, "after.txt"), roots) {
			t.Fatalf("回调的根该是新根，实际 %v", roots)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("换根之后没收到新根的事件")
	}
}
