//go:build !windows

package main

// 目录监听只有 Windows 实现（ReadDirectoryChangesW 的 watchSubTree）。
// 其它平台要做的是 inotify/FSEvents 那一套，形状在这里先钉死，不让调用方分支。

type launcherWatcher struct {
	onChange func([]string)
}

func newLauncherWatcher(roots []string, onChange func([]string)) *launcherWatcher {
	return &launcherWatcher{onChange: onChange}
}

func (w *launcherWatcher) setRoots(roots []string) {}
func (w *launcherWatcher) start()                  {}
func (w *launcherWatcher) stop()                   {}
func (w *launcherWatcher) close()                  {}

// cleanWatchRoot / lowerPathKey 是跨平台的路径归一化工具，Windows 那份在
// launcherwatch_windows.go 里，这里补一份以免非 Windows 构建缺符号。
func cleanWatchRoot(p string) string { return p }

func lowerPathKey(p string) string { return toLowerASCII(p) }

func toLowerASCII(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func pathUnderAny(p string, roots []string) bool { return false }
