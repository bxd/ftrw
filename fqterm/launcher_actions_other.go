//go:build !windows

package main

import "errors"

// 非 Windows 没有 ShellExecute 动词表，属性表与终端动作都不可用；操作清单本身
// 由 launcher_actions.go 统一给出，这里只让「点了会报错」而不是编译不过。
func launcherShowProperties(path string) error {
	return errors.New("当前系统不支持打开文件属性")
}

func launcherOpenTerminal(dir string) error {
	return errors.New("当前系统不支持在目录中打开终端")
}
