//go:build windows

package main

import (
	"testing"

	"golang.org/x/sys/windows"
)

// TestEverythingProcsBind 验内嵌 DLL 这条路能走通：释放到配置目录、LoadLibrary、
// 十个导出全部绑上。它不依赖 Everything 客户端在不在跑（客户端不在时查询会失败，
// 但绑定照样成功），所以没装 Everything 的机器上也能跑 —— 这条测试守的是
// third_party 里那颗 DLL 被换掉、少了导出之类的构建期错误。
func TestEverythingProcsBind(t *testing.T) {
	everythingMu.Lock()
	defer everythingMu.Unlock()
	procs, err := loadEverythingProcs()
	if err != nil {
		t.Fatalf("绑定 Everything64.dll 失败：%v", err)
	}
	for name, p := range map[string]*windows.LazyProc{
		"Everything_SetSearchW":             procs.setSearchW,
		"Everything_SetRequestFlags":        procs.setRequestFlags,
		"Everything_SetMax":                 procs.setMax,
		"Everything_QueryW":                 procs.queryW,
		"Everything_GetLastError":           procs.getLastError,
		"Everything_GetNumResults":          procs.getNumResults,
		"Everything_GetTotResults":          procs.getTotResults,
		"Everything_GetResultFullPathNameW": procs.getResultFullPathNameW,
		"Everything_IsDBLoaded":             procs.isDBLoaded,
		"Everything_Reset":                  procs.reset,
	} {
		if p == nil {
			t.Errorf("%s 没绑上", name)
			continue
		}
		if err := p.Find(); err != nil {
			t.Errorf("%s 查找失败：%v", name, err)
		}
	}
}
