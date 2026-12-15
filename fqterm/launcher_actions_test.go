package main

import (
	"strconv"
	"testing"
)

// 操作菜单是纯函数算出来的（launcherActionsFor），所以可以脱离窗口单测。
// 前端把 id 原样回传，任何一条 id 打错都会变成「点了没反应」，这里把清单钉死。

func actionIDs(actions []LauncherAction) []string {
	out := make([]string, len(actions))
	for i, a := range actions {
		out[i] = a.ID
	}
	return out
}

func hasAction(actions []LauncherAction, id string) bool {
	for _, a := range actions {
		if a.ID == id {
			return true
		}
	}
	return false
}

// 文件条目：能定位、能预览、能复制文件，四项「打开类」齐全。
func TestLauncherActionsForFile(t *testing.T) {
	e := LauncherEntry{Name: "a.exe", Path: `E:\sc\a.exe`, Target: `E:\sc\a.exe`}
	got := launcherActionsFor(e)

	want := []string{
		launcherActionOpen, launcherActionOpenAdmin, launcherActionParent,
		launcherActionReveal, launcherActionPreview,
		launcherActionCopyPath, launcherActionCopyName, launcherActionCopyFile,
		launcherActionProperties, launcherActionTerminal,
	}
	ids := actionIDs(got)
	if len(ids) != len(want) {
		t.Fatalf("动作数 = %d，期望 %d：%v", len(ids), len(want), ids)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("第 %d 项 = %q，期望 %q（顺序即 Ctrl+数字，不能乱）", i+1, ids[i], want[i])
		}
	}
}

// 应用条目：不该出现「复制文件」——用户要的是那个程序，不是开始菜单里的 .lnk。
func TestLauncherActionsForAppSkipsCopyFile(t *testing.T) {
	e := LauncherEntry{
		Name:   "记事本",
		Path:   `C:\ProgramData\Microsoft\Windows\Start Menu\Programs\记事本.lnk`,
		Target: `C:\WINDOWS\system32\notepad.exe`,
	}
	got := launcherActionsFor(e)
	if hasAction(got, launcherActionCopyFile) {
		t.Error("应用条目不该有「复制文件」：那复制的是 .lnk 本体")
	}
	if hasAction(got, launcherActionReveal) || hasAction(got, launcherActionPreview) {
		t.Error("应用条目不该有定位/预览：它们指向开始菜单目录，对用户无意义")
	}
	if !hasAction(got, launcherActionTerminal) {
		t.Error("Target 解析成功的应用应能在 exe 所在目录开终端")
	}
}

// Target 没解析出来的应用：终端项也不给（否则在开始菜单深处开一个终端）。
func TestLauncherActionsForAppWithoutTarget(t *testing.T) {
	e := LauncherEntry{Name: "坏快捷方式", Path: `C:\Users\x\Desktop\坏快捷方式.lnk`}
	got := launcherActionsFor(e)
	if hasAction(got, launcherActionTerminal) {
		t.Errorf("Target 为空时不该给终端项：%v", actionIDs(got))
	}
	if !hasAction(got, launcherActionOpen) {
		t.Error("至少要能打开")
	}
}

// UWP 背后没有文件实体：只剩「打开」一条。
func TestLauncherActionsForUWP(t *testing.T) {
	e := LauncherEntry{Name: "计算器", Path: uwpLauncherPath + `Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`}
	got := launcherActionsFor(e)
	if len(got) != 1 || got[0].ID != launcherActionOpen {
		t.Fatalf("UWP 动作清单 = %v，期望只有 open", actionIDs(got))
	}
}

// 快捷键提示由后端按顺序发：Ctrl+1…Ctrl+9，第十项是 Ctrl+0。
func TestAssignActionHints(t *testing.T) {
	actions := make([]LauncherAction, 11)
	for i := range actions {
		actions[i] = LauncherAction{ID: "a", Label: "x"}
	}
	assignActionHints(actions)
	for i := 0; i < 9; i++ {
		if want := "Ctrl+" + strconv.Itoa(i+1); actions[i].Hint != want {
			t.Errorf("第 %d 项提示 = %q，期望 %q", i+1, actions[i].Hint, want)
		}
	}
	if actions[9].Hint != "Ctrl+0" {
		t.Errorf("第十项提示 = %q，期望 Ctrl+0", actions[9].Hint)
	}
	if actions[10].Hint != "" {
		t.Errorf("第十一项之后不该有提示（没有那个键），得到 %q", actions[10].Hint)
	}
}

// 条目分类是前端图标/副标题与操作清单的共同依据，三条分支都得对。
func TestLauncherEntryKind(t *testing.T) {
	cases := []struct {
		e    LauncherEntry
		want string
	}{
		{LauncherEntry{Path: `E:\sc\a.exe`}, "file"},
		{LauncherEntry{Path: `C:\Users\x\Desktop\A.LNK`}, "app"},
		{LauncherEntry{Path: uwpLauncherPath + `X!App`}, "uwp"},
	}
	for _, c := range cases {
		if got := launcherEntryKind(c.e); got != c.want {
			t.Errorf("launcherEntryKind(%s) = %q，期望 %q", c.e.Path, got, c.want)
		}
	}
}

// 白名单：索引里没有的路径既不能拿清单也不能执行，避免这个窗口变成 Run 对话框。
func TestLauncherActionsRejectsUnknownPath(t *testing.T) {
	s := newSnapshotService(defaultPreferences())
	s.entries = []LauncherEntry{{Name: "a", Path: `E:\sc\a.exe`}}

	if _, err := s.LauncherActions(`E:\evil.exe`); err == nil {
		t.Error("索引外的路径不该拿到操作清单")
	}
	if err := s.LauncherRunAction(`E:\evil.exe`, launcherActionOpen); err == nil {
		t.Error("索引外的路径不该能执行操作")
	}
	if err := s.LauncherRunAction(`E:\sc\a.exe`, "no-such-action"); err == nil {
		t.Error("未知操作 id 应当报错，而不是静默成功")
	}
}

// 搜索结果要带上类型：前端靠它选图标，不能自己拆路径猜。
func TestSearchEntriesCarriesKind(t *testing.T) {
	entries := []LauncherEntry{
		{Name: "notepad", Path: `C:\x\notepad.lnk`, Target: `C:\x\notepad.exe`},
		{Name: "calc", Path: uwpLauncherPath + `X!App`},
		{Name: "a", Path: `E:\sc\a.exe`},
	}
	got := searchEntries(entries, "", 10)
	if len(got) != 3 {
		t.Fatalf("空查询应列出全部 %d 条，得到 %d", len(entries), len(got))
	}
	byName := map[string]string{}
	for _, r := range got {
		byName[r.Name] = r.Kind
	}
	if byName["notepad"] != "app" || byName["calc"] != "uwp" || byName["a"] != "file" {
		t.Errorf("kind 未正确附带：%v", byName)
	}
}
