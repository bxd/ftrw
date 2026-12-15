//go:build windows

package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Everything SDK 的绑定层：官方 Everything-SDK 的 Everything64.dll 内嵌在 exe 里，
// 首次用时释放到配置目录再按绝对路径 LoadLibrary，不给 release 包添额外文件。
//
// 两条硬约束决定了这里的形状：
//   - SDK 只是一层 IPC 封装，要求 Everything 客户端（Everything.exe）在后台运行；
//     「Everything 服务」只负责 NTFS USN 索引，单独跑服务查不到东西。客户端不在时
//     Everything_QueryW 直接失败，这里把它一律判成「不可用」，由上层退回内置扫描。
//   - 搜索状态（SetSearch / SetMax / SetRequestFlags）是 DLL 里的进程级全局变量，
//     所以「设状态 → 查询 → 取结果」整段必须串在同一把互斥里，取完才放锁。
//
// 错误码不硬编码：SDK 各版本的 EVERYTHING_ERROR_* 取值不完全一致，而这里的处置策略
// 对任何失败都一样（回退内置扫描 + 下次呼出重探），所以只把码值写进日志备查。

const (
	// 请求标志：路径与文件名都想要，拼接交给 Everything_GetResultFullPathNameW。
	everythingRequestFileName            = 0x00000001
	everythingRequestPath                = 0x00000002
	everythingRequestFullPathAndFileName = 0x00000004

	// everythingResultBufFallback 是「SDK 不认 NULL 长度探测」时的兜底缓冲（字符数）。
	// 长路径（含 \\?\ 情形）少见，真撞上就读成空串丢掉这一条，不让整轮快照失败。
	everythingResultBufFallback = 4096
)

//go:embed third_party/everything/Everything64.dll
var everythingDLLData []byte

var (
	// everythingMu 串行化全部 SDK 调用（搜索状态是进程级全局的）。
	everythingMu     sync.Mutex
	everythingProcs  *everythingProcSet
	everythingBindOK bool
)

// everythingProcSet 是这里用到的那几个导出。用 LazyProc 而不是 Proc：NewLazyDLL
// 给的就是它，Find() 才真的去 GetProcAddress，绑失败在这儿就报出来。
type everythingProcSet struct {
	setSearchW             *windows.LazyProc
	setRequestFlags        *windows.LazyProc
	setMax                 *windows.LazyProc
	queryW                 *windows.LazyProc
	getLastError           *windows.LazyProc
	getNumResults          *windows.LazyProc
	getTotResults          *windows.LazyProc
	getResultFullPathNameW *windows.LazyProc
	isDBLoaded             *windows.LazyProc
	reset                  *windows.LazyProc
}

// everythingQueryPaths 跑一次 Everything 查询，返回可见结果的全路径与总命中数
// （total 可能大于 len(paths)，即被 max 截断）。任何失败都带 errEverythingUnavailable，
// 调用方据此回退内置扫描。
func everythingQueryPaths(query string, max int) ([]string, int, error) {
	everythingMu.Lock()
	defer everythingMu.Unlock()

	procs, err := loadEverythingProcs()
	if err != nil {
		return nil, 0, fmt.Errorf("%w：%v", errEverythingUnavailable, err)
	}
	wide, err := windows.UTF16PtrFromString(query)
	if err != nil {
		return nil, 0, fmt.Errorf("%w：查询串无法转宽字符：%s", errEverythingUnavailable, query)
	}
	procs.setSearchW.Call(uintptr(unsafe.Pointer(wide)))
	procs.setRequestFlags.Call(everythingRequestFileName | everythingRequestPath | everythingRequestFullPathAndFileName)
	if max > 0 {
		procs.setMax.Call(uintptr(max))
	}
	// 1 = TRUE：阻塞等 Everything 回包。调用方都在后台 goroutine 上（见 launcher.go
	// 的 refreshFiles），绝不从搜索热路径调它，输入时才不会因 IPC 卡住手感。
	if r, _, _ := procs.queryW.Call(1); r == 0 {
		code, _, _ := procs.getLastError.Call()
		return nil, 0, fmt.Errorf("%w（Everything 错误码 %d，通常是 Everything 客户端没在后台运行）", errEverythingUnavailable, code)
	}

	num, _, _ := procs.getNumResults.Call()
	total, _, _ := procs.getTotResults.Call()
	if loaded, _, _ := procs.isDBLoaded.Call(); loaded == 0 {
		// 索引还没读完：只记日志不设闸，下一轮刷新自然补齐。
		log.Printf("Everything 索引尚未载入完成（本轮取到 %d 条）", num)
	}
	out := make([]string, 0, num)
	for i := uintptr(0); i < num; i++ {
		if s, ok := readEverythingResultPath(procs, i); ok {
			out = append(out, s)
		}
	}
	// 放掉 DLL 里那份结果缓冲（搜索状态是全局的，不清会一直占着）。
	procs.reset.Call()
	return out, int(total), nil
}

// everythingAvailable 探测 Everything 是否可查：一次注定空的极小查询。
func everythingAvailable() bool {
	_, _, err := everythingQueryPaths(everythingProbeQuery, 1)
	return err == nil
}

// readEverythingResultPath 取第 index 条结果的全路径：先按文档用 NULL 缓冲问长度，
// 再按长度取串；个别 SDK 版本不认长度探测（返 0），退一步用固定缓冲直接读。
func readEverythingResultPath(procs *everythingProcSet, index uintptr) (string, bool) {
	if need, _, _ := procs.getResultFullPathNameW.Call(index, 0, 0); need > 0 {
		buf := make([]uint16, need+1)
		procs.getResultFullPathNameW.Call(index, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if s := windows.UTF16ToString(buf); s != "" {
			return s, true
		}
		return "", false
	}
	buf := make([]uint16, everythingResultBufFallback)
	procs.getResultFullPathNameW.Call(index, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if s := windows.UTF16ToString(buf); s != "" {
		return s, true
	}
	return "", false
}

// loadEverythingProcs 释放 DLL 并绑好导出（成功之后复用；失败允许下次再试，
// 比如配置目录暂时被占用）。必须在持有 everythingMu 时调用。
func loadEverythingProcs() (*everythingProcSet, error) {
	if everythingBindOK {
		return everythingProcs, nil
	}
	path := filepath.Join(configRoot(), "everything", "Everything64.dll")
	if err := writeIfChanged(path, everythingDLLData); err != nil {
		return nil, fmt.Errorf("释放 Everything64.dll 失败：%w", err)
	}
	dll := windows.NewLazyDLL(path)
	procs := &everythingProcSet{}
	// 反射式绑定：漏一个导出（拿的是旧版 SDK DLL）就在这儿报出来，而不是
	// 等到第一次查询时拿着 nil 指针去 Call。
	for _, b := range []struct {
		name string
		dst  **windows.LazyProc
	}{
		{"Everything_SetSearchW", &procs.setSearchW},
		{"Everything_SetRequestFlags", &procs.setRequestFlags},
		{"Everything_SetMax", &procs.setMax},
		{"Everything_QueryW", &procs.queryW},
		{"Everything_GetLastError", &procs.getLastError},
		{"Everything_GetNumResults", &procs.getNumResults},
		{"Everything_GetTotResults", &procs.getTotResults},
		{"Everything_GetResultFullPathNameW", &procs.getResultFullPathNameW},
		{"Everything_IsDBLoaded", &procs.isDBLoaded},
		{"Everything_Reset", &procs.reset},
	} {
		proc := dll.NewProc(b.name)
		if err := proc.Find(); err != nil {
			return nil, fmt.Errorf("绑定 Everything64.dll 失败：%w", err)
		}
		*b.dst = proc
	}
	everythingProcs = procs
	everythingBindOK = true
	log.Printf("Everything SDK 已就绪：%s（%d 字节）", path, len(everythingDLLData))
	return procs, nil
}

// writeIfChanged 内容一致就不动文件（每次进程启动都走到这儿，白写一遍没意义）。
// 临时文件 + 重命名保证别读到半截 DLL；目标正被占用而重命名失败时，只要旧文件
// 还在就沿用它——能加载就别为了落盘失败把 Everything 整个废掉。
func writeIfChanged(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "everything-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		if _, statErr := os.Stat(path); statErr == nil {
			log.Printf("Everything64.dll 覆盖失败（沿用已有文件）：%v", err)
			os.Remove(name)
			return nil
		}
		os.Remove(name)
		return err
	}
	return nil
}
