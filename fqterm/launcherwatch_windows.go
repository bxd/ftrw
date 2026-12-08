//go:build windows

package main

import (
	"log"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// 启动器搜索目录的变更监听（Windows）。
//
// 为什么是 ReadDirectoryChangesW 而不是 fsnotify：fsnotify 的 Windows 后端把
// 「递归监视」门控在包内私有变量 enableRecurse 上，public API 只能逐目录 Add，
// 而每个 Add 都分配 64K 缓冲 + 目录句柄 + 常驻未完成 IRP —— 本机六个搜索目录
// 加起来 28,065 个子目录，照那个走法要 1.8GB 内存和两万八千个句柄。
// ReadDirectoryChangesW 的 watchSubTree 参数本身就是递归的：一个根目录一个句柄，
// 已实测 E:\sc（11,906 个子目录）单个句柄即可覆盖四层深的增删事件。
//
// 也不走 NTFS USN 日志（Fluent Search 那条路）：读 USN 需要卷句柄的读权限，
// 非提权进程拿不到（实测 err=5 / err=1），必须装 LocalSystem 服务才行 ——
// 本项目是便携 exe，不为此破坏便携性。
//
// 事件不值得逐条处理：一次解压/编译会喷出成百上千条，逐条重扫等于自锁。
// 这里只把「哪个根脏了」记下来，由上层按 500ms 合并成一次重扫。

const (
	// launcherWatchDebounce 脏根合并窗口：连续变更只触发一轮重扫。
	launcherWatchDebounce = 500 * time.Millisecond

	// launcherWatchBufSize 单次 ReadDirectoryChanges 的输出缓冲。太小会拿到
	// ERROR_NOTIFY_ENUM_DIR（内核告诉你「增量装不下了，自己全扫吧」），
	// 64K 够多数突发；真装不下时我们本来就要重扫，不算坏事。
	launcherWatchBufSize = 64 * 1024
)

// launcherWatcher 监一组根目录，把变更按根去重后交给 onChange。
// 零值不可用，用 newLauncherWatcher 构造。
type launcherWatcher struct {
	roots    []string
	rootsKey []string // 小写规范化的根，用于把事件里的相对路径归到根

	mu      sync.Mutex
	handles []windows.Handle
	dirty   map[string]bool // 脏根（小写键）
	timer   *time.Timer
	closed  bool

	onChange func([]string) // 一轮合并之后回调，参数是脏根的原始写法
	wg       sync.WaitGroup
}

// newPlatformWatcher 是调用方看到的构造入口，平台差异全在各自文件里。
func newPlatformWatcher(roots []string, onChange func([]string)) *launcherWatcher {
	return newLauncherWatcher(roots, onChange)
}

// newLauncherWatcher 只建对象，不碰文件系统；start 才真正开句柄。
func newLauncherWatcher(roots []string, onChange func([]string)) *launcherWatcher {
	w := &launcherWatcher{
		dirty:    make(map[string]bool),
		onChange: onChange,
	}
	w.setRoots(roots)
	return w
}

// setRoots 换一批根目录。已经在跑的监听会先停掉再按新根重开 —— 改动只发生在
// 偏好保存这种低频路径上，不值得做增量 diff。
func (w *launcherWatcher) setRoots(roots []string) {
	seen := make(map[string]bool, len(roots))
	norm := make([]string, 0, len(roots))
	key := make([]string, 0, len(roots))
	for _, r := range roots {
		r = cleanWatchRoot(r)
		if r == "" {
			continue
		}
		k := lowerPathKey(r)
		if seen[k] {
			continue
		}
		seen[k] = true
		norm = append(norm, r)
		key = append(key, k)
	}
	w.mu.Lock()
	w.roots, w.rootsKey = norm, key
	w.mu.Unlock()
}

// cleanWatchRoot 归一化一个监听根：去空白、统一反斜杠、去尾分隔符。
// 盘符根的尾斜杠必须留着（"C:\"），否则 CreateFile 打开的是该盘的当前目录
// 而不是卷根。
func cleanWatchRoot(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "/", "\\"))
	if p == "" {
		return ""
	}
	if len(p) == 3 && p[1] == ':' && p[2] == '\\' {
		return strings.ToUpper(p[:1]) + ":\\"
	}
	return strings.TrimRight(p, "\\")
}

// lowerPathKey 把路径转成小写比较键（NTFS 不区分大小写）。
func lowerPathKey(p string) string { return strings.ToLower(p) }

// start 为每个根开一个句柄并各起一条读循环。重复调用是安全的（先 stop）。
func (w *launcherWatcher) start() {
	w.stop()

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	roots := append([]string(nil), w.roots...)
	w.handles = w.handles[:0]
	w.mu.Unlock()

	for _, root := range roots {
		h, err := openWatchHandle(root)
		if err != nil {
			// 单个根打不开（不存在/无权限/已卸载）不该拖垮其余根：
			// 这条根上的变更就只能靠下次全扫补上了。
			log.Printf("启动器监听跳过 %s：%v", root, err)
			continue
		}
		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			_ = windows.CloseHandle(h)
			return
		}
		w.handles = append(w.handles, h)
		// wg.Add 必须与句柄登记在同一把锁里：stop 是先快照句柄再 Wait，
		// 若 Add 落在锁外，stop 可能拿着不含该句柄的快照就 Wait 返回，
		// 随后 Add 把计数拉起来的那个读循环永远没人等——WaitGroup 误用。
		w.wg.Add(1)
		w.mu.Unlock()

		go w.readLoop(root, h)
	}
	if len(w.handles) > 0 {
		log.Printf("启动器监听已挂起 %d/%d 个根目录", len(w.handles), len(roots))
	}
}

// stop 收掉全部句柄并等读循环退出。可重复调用。
func (w *launcherWatcher) stop() {
	w.mu.Lock()
	handles := append([]windows.Handle(nil), w.handles...)
	w.handles = nil
	timer := w.timer
	w.timer = nil
	w.mu.Unlock()

	if timer != nil {
		timer.Stop()
	}
	if len(handles) == 0 {
		w.wg.Wait()
		return
	}

	// CancelIoEx 只能取消「已经发起」的那一次请求。读循环收到一批事件后会
	// 立刻重新发起下一次 ReadDirectoryChangesW，若取消恰好落在两次请求之间，
	// 新那一次请求就无人打断，wg.Wait 永久挂住（实测 -count=5 必现）。
	// 所以取消要反复做，直到读循环真的退出为止。
	cancelDone := make(chan struct{})
	var cancelWG sync.WaitGroup
	for _, h := range handles {
		cancelWG.Add(1)
		go func(h windows.Handle) {
			defer cancelWG.Done()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				_ = windows.CancelIoEx(h, nil)
				select {
				case <-cancelDone:
					return
				case <-tick.C:
				}
			}
		}(h)
	}

	w.wg.Wait()
	close(cancelDone)
	cancelWG.Wait()
	// 句柄必须等读循环退出之后再关：关早了会让句柄号被下一次 openWatchHandle
	// 复用，而旧读循环还拿着那个号在发请求，取消就作用到了别人身上。
	for _, h := range handles {
		_ = windows.CloseHandle(h)
	}
}

// close 永久停掉（服务销毁时用），之后 start 不再生效。
func (w *launcherWatcher) close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.mu.Unlock()
	w.stop()
}

// readLoop 是一个根目录的读循环：阻塞等事件 → 标记脏根 → 循环。
func (w *launcherWatcher) readLoop(root string, h windows.Handle) {
	defer w.wg.Done()

	buf := make([]byte, launcherWatchBufSize)
	mask := uint32(windows.FILE_NOTIFY_CHANGE_FILE_NAME |
		windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_SIZE |
		windows.FILE_NOTIFY_CHANGE_LAST_WRITE)

	for {
		var ret uint32
		err := windows.ReadDirectoryChanges(h, &buf[0], uint32(len(buf)), true, mask, &ret, nil, 0)
		if err != nil {
			if err == windows.ERROR_OPERATION_ABORTED || err == windows.ERROR_INVALID_HANDLE {
				return // stop() 打断的，正常收尾
			}
			if err == windows.ERROR_NOTIFY_ENUM_DIR {
				// 内核的增量缓冲溢出了：这个根的变化量装不下，只能整体重扫。
				w.markDirty(root)
				continue
			}
			log.Printf("启动器监听 %s 中断：%v", root, err)
			return
		}
		if ret == 0 {
			continue
		}
		// 具体变的是哪个子路径不重要：重扫粒度是整根，只要知道这个根脏了。
		// （要精确到子目录时从这里接 FILE_NOTIFY_INFORMATION 链表。）
		w.markDirty(root)
	}
}

// markDirty 记下脏根，并把重扫推迟到 debounce 窗口之后。
func (w *launcherWatcher) markDirty(root string) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.dirty[lowerPathKey(root)] = true
	if w.timer != nil {
		w.mu.Unlock()
		return
	}
	// 第一滴脏水落下时起表；后续变更只续命不重置，
	// 这样持续不断的写入也一定能每 500ms 落到一轮重扫。
	w.timer = time.AfterFunc(launcherWatchDebounce, w.flush)
	w.mu.Unlock()
}

// flush 把攒下的脏根交给回调，并清空。
func (w *launcherWatcher) flush() {
	w.mu.Lock()
	if w.closed || len(w.dirty) == 0 {
		w.timer = nil
		w.mu.Unlock()
		return
	}
	keys := make([]string, 0, len(w.dirty))
	for k := range w.dirty {
		keys = append(keys, k)
	}
	w.dirty = make(map[string]bool)
	w.timer = nil
	// 小写键换回原始写法：重扫要用真实路径。
	roots := make([]string, 0, len(keys))
	for _, k := range keys {
		for i, rk := range w.rootsKey {
			if rk == k {
				roots = append(roots, w.roots[i])
				break
			}
		}
	}
	cb := w.onChange
	w.mu.Unlock()

	if cb != nil && len(roots) > 0 {
		cb(roots)
	}
}

// openWatchHandle 打开目录句柄。FILE_FLAG_BACKUP_SEMANTICS 是打开「目录」而不是
// 文件所必需的 —— 少了它 CreateFile 对目录直接失败。
func openWatchHandle(root string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(
		p,
		windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
}
