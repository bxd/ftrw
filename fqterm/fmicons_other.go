//go:build !windows

package main

// 系统图标提取只有 Windows 实现（SHGetFileInfoW）。其它平台的文件管理器图标列
// 暂时留空：返回空串让前端显示占位，不去伪造一套 .desktop/LaunchServices 图标。
func fileIconDataURL(path string, isDir bool, key string) string { return "" }
