package main

import (
	"fmt"
	"log"
	"path/filepath"
	"strings"
)

// 右栏操作菜单。布局参考 PowerToys Run：左边结果列表，右边「当前项信息 + 操作菜单」。
//
// 操作清单由后端按条目类型现算，前端只回传 id：
//   - UWP 条目（shell:AppsFolder 动词）背后没有文件实体，只剩「打开」一条；
//   - 应用条目的 .lnk 躺在开始菜单深处，动作一律作用在解析出的 Target 上；
//   - 文件条目才谈得上「定位 / 预览 / 复制文件」。
//
// 白名单纪律与 LauncherInvoke 一致：path 必须出现在索引里。这个窗口能从全局热键
// 呼出，不能变成任意路径的 Run 对话框。

const (
	launcherActionOpen       = "open"
	launcherActionOpenAdmin  = "open-admin"
	launcherActionParent     = "open-parent"
	launcherActionReveal     = "reveal"
	launcherActionPreview    = "preview"
	launcherActionCopyPath   = "copy-path"
	launcherActionCopyName   = "copy-name"
	launcherActionCopyFile   = "copy-file"
	launcherActionProperties = "properties"
	launcherActionTerminal   = "open-terminal"
)

// LauncherAction 是操作菜单的一项。Hint 是 Ctrl+数字 的直达键提示，由后端按
// 顺序分配 —— 前端不自己算，免得两边一改就错位。
type LauncherAction struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Hint  string `json:"hint"`
}

// launcherEntryKind 给条目分类。前端据此决定图标与副标题，操作清单据此决定可做的
// 动作，两处必须是同一套判断 —— 所以只有这一个函数。
//   - "uwp"：shell:AppsFolder 动词，背后没有文件实体；
//   - "app"：开始菜单/桌面的 .lnk 快捷方式；
//   - "file"：文件块里的实体文件。
func launcherEntryKind(e LauncherEntry) string {
	if strings.HasPrefix(e.Path, uwpLauncherPath) {
		return "uwp"
	}
	if strings.EqualFold(filepath.Ext(e.Path), ".lnk") {
		return "app"
	}
	return "file"
}

// lookupEntry 在索引里按路径找条目。调用方拿到的是一份拷贝，不必再持锁。
func (s *LauncherService) lookupEntry(path string) (LauncherEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if strings.EqualFold(e.Path, path) {
			return e, true
		}
	}
	return LauncherEntry{}, false
}

// actionPath 返回动作作用的实体路径。应用条目用解析出的 exe：.lnk 本体在开始菜单
// 深处，「打开所在文件夹」把人送到那儿对谁都没用。解析失败就退回 .lnk 本身。
func actionPath(e LauncherEntry) string {
	if t := strings.TrimSpace(e.Target); t != "" {
		return t
	}
	return e.Path
}

// assignActionHints 按顺序发 Ctrl+1…Ctrl+9、Ctrl+0（第十项）的提示。
// 超过十项就没有弹出菜单了，留空即可 —— 现在的清单最长正好十项。
func assignActionHints(actions []LauncherAction) []LauncherAction {
	for i := range actions {
		switch {
		case i < 9:
			actions[i].Hint = fmt.Sprintf("Ctrl+%d", i+1)
		case i == 9:
			actions[i].Hint = "Ctrl+0"
		}
	}
	return actions
}

// launcherActionsFor 按条目类型给出可执行的动作清单（顺序即 Ctrl+数字 的顺序）。
func launcherActionsFor(e LauncherEntry) []LauncherAction {
	kind := launcherEntryKind(e)
	if kind == "uwp" {
		// UWP 只能起，不能定位、不能看属性、也没有路径可复制。
		return assignActionHints([]LauncherAction{{ID: launcherActionOpen, Label: "打开"}})
	}
	out := []LauncherAction{
		{ID: launcherActionOpen, Label: "打开"},
		{ID: launcherActionOpenAdmin, Label: "以管理员身份运行"},
		{ID: launcherActionParent, Label: "打开所在文件夹"},
	}
	if kind == "file" {
		out = append(out,
			LauncherAction{ID: launcherActionReveal, Label: "在文件管理器中定位"},
			LauncherAction{ID: launcherActionPreview, Label: "预览"},
		)
	}
	out = append(out,
		LauncherAction{ID: launcherActionCopyPath, Label: "复制完整路径"},
		LauncherAction{ID: launcherActionCopyName, Label: "复制文件名"},
	)
	if kind == "file" {
		// 应用的 .lnk 也能复制，但没人想要那个快捷方式文件本身。
		out = append(out, LauncherAction{ID: launcherActionCopyFile, Label: "复制文件"})
	}
	out = append(out, LauncherAction{ID: launcherActionProperties, Label: "属性"})
	if kind == "file" || strings.TrimSpace(e.Target) != "" {
		// Target 没解析出来时「所在文件夹」就是开始菜单目录，在那儿开终端没意义。
		out = append(out, LauncherAction{ID: launcherActionTerminal, Label: "在终端中打开目录"})
	}
	return assignActionHints(out)
}

// LauncherActions 返回某条命中的操作清单，右栏照着渲染。
func (s *LauncherService) LauncherActions(path string) ([]LauncherAction, error) {
	entry, ok := s.lookupEntry(path)
	if !ok {
		return nil, fmt.Errorf("启动器不认识这条路径：%s", path)
	}
	return launcherActionsFor(entry), nil
}

// LauncherRunAction 执行右栏里的某项操作。四个「打开类」动作直接复用既有入口
// （它们自己会先收起窗口）；其余动作在这里收起窗口后交给平台实现。
func (s *LauncherService) LauncherRunAction(path string, action string) error {
	entry, ok := s.lookupEntry(path)
	if !ok {
		return fmt.Errorf("启动器不认识这条路径：%s", path)
	}
	switch action {
	case launcherActionOpen:
		return s.LauncherInvoke(path, false)
	case launcherActionOpenAdmin:
		return s.LauncherInvoke(path, true)
	case launcherActionReveal:
		return s.LauncherReveal(path, false)
	case launcherActionPreview:
		return s.LauncherReveal(path, true)
	case launcherActionParent, launcherActionCopyPath, launcherActionCopyName,
		launcherActionCopyFile, launcherActionProperties, launcherActionTerminal:
		// 下面这些要平台实现，先过一遍未知判定
	default:
		// 先校验再收窗：未知 id 报错时窗口不应该已经消失。
		return fmt.Errorf("未知的启动器操作：%s", action)
	}

	target := actionPath(entry)
	// 与启动一样：动作触发的那一瞬间搜索条就该消失。
	s.hide()
	var err error
	switch action {
	case launcherActionParent:
		err = launcherShellExecute(filepath.Dir(target), "")
	case launcherActionCopyPath:
		err = writeClipboardText(target)
	case launcherActionCopyName:
		err = writeClipboardText(filepath.Base(target))
	case launcherActionCopyFile:
		err = copyFilesToClipboard([]string{target})
	case launcherActionProperties:
		err = launcherShowProperties(target)
	case launcherActionTerminal:
		err = launcherOpenTerminal(filepath.Dir(target))
	}
	if err != nil {
		return err
	}
	log.Printf("启动器操作 %s：%s", action, target)
	return nil
}
