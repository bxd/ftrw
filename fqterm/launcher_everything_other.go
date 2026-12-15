//go:build !windows

package main

// Everything 只有 Windows 侧实现：SDK 是 Everything 客户端的 IPC 封装， NTFS USN
// 索引也是 Windows 专属形状。其它平台一律「不可用」，启动器文件搜索因此直接走
// 各自的扫描实现（目前 launcherindex_other.go 也是空桩），形状在这里钉死，
// 不让调用方分平台分支。

func everythingQueryPaths(query string, max int) ([]string, int, error) {
	return nil, 0, errEverythingUnavailable
}

func everythingAvailable() bool { return false }
