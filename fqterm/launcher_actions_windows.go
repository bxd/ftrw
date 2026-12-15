//go:build windows

package main

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// 启动器右栏的操作里需要几个 shell 动词与文件实体操作。它们都放在这里而不是
// launcherindex_windows.go：那一份管的是「扫描」，这一份管的是「动作」。

var procShellExecExW = modShell32.NewProc("ShellExecuteExW")

// seeMaskInvokeIdList 让 ShellExecuteEx 走 shell 扩展的 IDList 路径 —— 「properties」
// 动词只有在这条路上才会真的弹属性表；不加这个掩码会得到一个空操作。
const seeMaskInvokeIdList = 0x0000000C

// shellExecuteInfoW 对应 SHELLEXECUTEINFOW。字段顺序与 SDK 头文件一致，Go 会按
// 8 字节对齐自动补 nShow 之后那 4 字节；cbSize 必须由调用方填真实大小。
type shellExecuteInfoW struct {
	cbSize       uint32
	fMask        uint32
	hwnd         syscall.Handle
	lpVerb       *uint16
	lpFile       *uint16
	lpParameters *uint16
	lpDirectory  *uint16
	nShow        int32
	hInstApp     syscall.Handle
	lpIDList     unsafe.Pointer
	lpClass      *uint16
	hkeyClass    syscall.Handle
	dwHotKey     uint32
	hIcon        syscall.Handle
	hProcess     syscall.Handle
}

// launcherShowProperties 弹出文件的 Windows 属性表。ShellExecuteExW 在 shell 侧
// 异步托管这个对话框，函数本身立刻返回。
func launcherShowProperties(path string) error {
	filePtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("路径无法转宽字符：%s", path)
	}
	verbPtr, err := syscall.UTF16PtrFromString("properties")
	if err != nil {
		return err
	}
	info := shellExecuteInfoW{
		fMask:  seeMaskInvokeIdList,
		lpVerb: verbPtr,
		lpFile: filePtr,
		nShow:  int32(swShowNormal), // SDK 里 nShow 是 int，项目里的常量是 uintptr
	}
	info.cbSize = uint32(unsafe.Sizeof(info))
	r, _, callErr := procShellExecExW.Call(uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		return fmt.Errorf("打开属性失败（%v）：%s", callErr, path)
	}
	return nil
}

// launcherOpenTerminal 在指定目录里开一个终端窗口。优先 Windows Terminal（有分页
// 与现代渲染），没装就退回 cmd —— 两者都是 shell 起新进程，本程序没有控制台，
// ShellExecute 会替它们新建一个。
func launcherOpenTerminal(dir string) error {
	if dir == "" {
		return errors.New("没有可打开的目录")
	}
	if err := launcherShellExecute("wt.exe", "-d \""+dir+"\""); err == nil {
		return nil
	}
	// cmd /k 保留窗口：用户要的是「在这个目录能接着敲」，不是闪一下就关。
	return launcherShellExecute("cmd.exe", "/k cd /d \""+dir+"\"")
}
