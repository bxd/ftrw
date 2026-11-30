//go:build windows

// 文件管理器图标列的 Windows 实现：用 SHGetFileInfoW 拿到条目对应的系统 HICON，
// 再把 HICON 的 32bpp 颜色位图读回来编成 PNG，最终交给前端当 <img src> 用。
// 缓存与「按扩展名还是按全路径取图」的决策都在跨平台的 fileservice.go 里，这里
// 只负责把一张图标真正抠出来。

package main

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	iconShell32       = syscall.NewLazyDLL("shell32.dll")
	procSHGetFileInfo = iconShell32.NewProc("SHGetFileInfoW")
	iconUser32        = syscall.NewLazyDLL("user32.dll")
	procIconGetInfo   = iconUser32.NewProc("GetIconInfo")
	procIconDestroy   = iconUser32.NewProc("DestroyIcon")
	iconGdi32         = syscall.NewLazyDLL("gdi32.dll")
	procIconCompatDC  = iconGdi32.NewProc("CreateCompatibleDC")
	procIconSelect    = iconGdi32.NewProc("SelectObject")
	procIconGetDIBits = iconGdi32.NewProc("GetDIBits")
	procIconGetObjW   = iconGdi32.NewProc("GetObjectW")
	procIconDeleteObj = iconGdi32.NewProc("DeleteObject")
	procIconDeleteDC  = iconGdi32.NewProc("DeleteDC")
)

// SHGetFileInfoW 的标志与文件属性常量（只列本文件用到的那几个）。
const (
	shgfiIcon             = 0x000000100 // 取回 hIcon
	shgfiLargeIcon        = 0x000000000 // 32×32（列表按 16px 显示，2× 密度更清晰）
	shgfiUseFileAttrs     = 0x000000010 // 只按名字/属性取，不碰磁盘
	fileAttrDirectory     = 0x10
	fileAttrNormal        = 0x80
	dibRGBColors          = 0
	bitmapInfoHeaderBytes = uint32(40)
)

// shFileInfoW 对应 SHFILEINFOW。字段顺序与对齐照 Win64 ABI 排，hIcon 是指针宽，
// iIcon/dwAttributes 各 4 字节正好凑满一个 8 字节槽，其后是两个定长宽字符数组。
type shFileInfoW struct {
	HIcon         syscall.Handle
	IIcon         int32
	DWAttributes  uint32
	SZDisplayName [260]uint16
	SZTypeName    [80]uint16
}

type gdiIconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  syscall.Handle
	HbmColor syscall.Handle
}

type gdiBitmap struct {
	BmType       int32
	BmWidth      int32
	BmHeight     int32
	BmWidthBytes int32
	BmPlanes     uint16
	BmBitsPixel  uint16
	BmBits       uintptr
}

type gdiBitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

// 1bpp 掩码位图的 BITMAPINFO：头 + 两项调色板（黑白）。
type gdiBitmapInfo1 struct {
	Hdr    gdiBitmapInfoHeader
	Colors [2]uint32
}

// fileIconDataURL 是 fileservice.go 里 FileIcon 的平台后端。key 已经决定了取图方式：
// "__dir__" 取文件夹图标，"path:..." 按真实路径取（exe/lnk 各自的图标），
// "ext:..." 按扩展名用属性模式取（不碰磁盘，压缩包内条目也走这条）。失败返 ""。
func fileIconDataURL(path string, isDir bool, key string) string {
	var hicon syscall.Handle
	switch {
	case key == "__dir__":
		hicon = attrsIcon("folder", fileAttrDirectory)
	case strings.HasPrefix(key, "path:"):
		if namePtr, err := syscall.UTF16PtrFromString(path); err == nil {
			var sfi shFileInfoW
			r, _, _ := procSHGetFileInfo.Call(
				uintptr(unsafe.Pointer(namePtr)), 0,
				uintptr(unsafe.Pointer(&sfi)), uintptr(unsafe.Sizeof(sfi)),
				uintptr(shgfiIcon|shgfiLargeIcon),
			)
			if r != 0 {
				hicon = sfi.HIcon
			}
		}
		if hicon == 0 {
			hicon = extIcon(path) // 实体取不到（无权限/已删）退回扩展名图标
		}
	default:
		hicon = extIcon(path)
	}
	if hicon == 0 {
		return ""
	}
	defer procIconDestroy.Call(uintptr(hicon))

	pngBytes, err := hiconToPNG(hicon)
	if err != nil || len(pngBytes) == 0 {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
}

// attrsIcon 用 SHGFI_USEFILEATTRIBUTES 按一个合成名字取图标，不需要文件真实存在。
func attrsIcon(name string, attrs uint32) syscall.Handle {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0
	}
	var sfi shFileInfoW
	r, _, _ := procSHGetFileInfo.Call(
		uintptr(unsafe.Pointer(namePtr)), uintptr(attrs),
		uintptr(unsafe.Pointer(&sfi)), uintptr(unsafe.Sizeof(sfi)),
		uintptr(shgfiIcon|shgfiLargeIcon|shgfiUseFileAttrs),
	)
	if r == 0 {
		return 0
	}
	return sfi.HIcon
}

// extIcon 按扩展名取「文件类型」图标：给 SHGetFileInfo 一个 "file<ext>" 的合成名字
// 即可，无扩展名用裸 "file"（拿回通用文件图标）。
func extIcon(path string) syscall.Handle {
	ext := strings.ToLower(filepath.Ext(path))
	return attrsIcon("file"+ext, fileAttrNormal)
}

// hiconToPNG 把 HICON 的颜色位图读成 image.RGBA 再编码 PNG。优先用 32bpp 位图自带的
// alpha；若整幅 alpha 全 0（老式带独立掩码的图标），退回去读 1bpp AND 掩码定透明度。
func hiconToPNG(hicon syscall.Handle) ([]byte, error) {
	var ii gdiIconInfo
	if r, _, _ := procIconGetInfo.Call(uintptr(hicon), uintptr(unsafe.Pointer(&ii))); r == 0 {
		return nil, syscall.EINVAL
	}
	// GetIconInfo 交回的两个位图归调用方销毁。
	defer procIconDeleteObj.Call(uintptr(ii.HbmMask))
	defer procIconDeleteObj.Call(uintptr(ii.HbmColor))
	if ii.HbmColor == 0 {
		return nil, syscall.EINVAL
	}

	var bmp gdiBitmap
	if r, _, _ := procIconGetObjW.Call(uintptr(ii.HbmColor), uintptr(unsafe.Sizeof(bmp)), uintptr(unsafe.Pointer(&bmp))); r == 0 {
		return nil, syscall.EINVAL
	}
	w, h := int(bmp.BmWidth), int(bmp.BmHeight)
	if w <= 0 || h <= 0 || w > 256 || h > 256 {
		return nil, syscall.EINVAL
	}

	hdc, _, _ := procIconCompatDC.Call(0)
	if hdc == 0 {
		return nil, syscall.EINVAL
	}
	defer procIconDeleteDC.Call(hdc)
	old, _, _ := procIconSelect.Call(hdc, uintptr(ii.HbmColor))
	defer procIconSelect.Call(hdc, old)

	var bi gdiBitmapInfoHeader
	bi.BiSize = bitmapInfoHeaderBytes
	bi.BiWidth = int32(w)
	bi.BiHeight = int32(h) // 正值 = 自底向上
	bi.BiPlanes = 1
	bi.BiBitCount = 32
	bi.BiCompression = 0 // BI_RGB
	buf := make([]byte, w*h*4)
	if r, _, _ := procIconGetDIBits.Call(hdc, uintptr(ii.HbmColor), 0, uintptr(h),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bi)), uintptr(dibRGBColors)); r == 0 {
		return nil, syscall.EINVAL
	}

	hasAlpha := false
	for i := 3; i < len(buf); i += 4 {
		if buf[i] != 0 {
			hasAlpha = true
			break
		}
	}
	var mask []byte
	if !hasAlpha && ii.HbmMask != 0 {
		mask = readMaskBits(hdc, ii.HbmMask, w, h)
	}
	maskLine := ((w + 31) / 32) * 4

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			di := ((h-1-y)*w + x) * 4 // DIB 自底向上，翻 Y
			b, g, r, a := buf[di], buf[di+1], buf[di+2], buf[di+3]
			if !hasAlpha {
				a = 255
				if mask != nil {
					mi := (h-1-y)*maskLine + x/8
					bit := uint8(0x80) >> uint(x%8)
					if mi < len(mask) && mask[mi]&bit != 0 {
						a = 0 // AND 掩码置位 = 透明
					}
				}
			}
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: a})
		}
	}

	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// readMaskBits 把 1bpp 的 AND 掩码位图读成字节（每行按 4 字节对齐，自底向上）。
func readMaskBits(hdc uintptr, hbm syscall.Handle, w, h int) []byte {
	var bi gdiBitmapInfo1
	bi.Hdr.BiSize = bitmapInfoHeaderBytes
	bi.Hdr.BiWidth = int32(w)
	bi.Hdr.BiHeight = int32(h)
	bi.Hdr.BiPlanes = 1
	bi.Hdr.BiBitCount = 1
	bi.Hdr.BiCompression = 0
	line := ((w + 31) / 32) * 4
	buf := make([]byte, line*h)
	old, _, _ := procIconSelect.Call(hdc, uintptr(hbm))
	r, _, _ := procIconGetDIBits.Call(hdc, uintptr(hbm), 0, uintptr(h),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bi)), uintptr(dibRGBColors))
	procIconSelect.Call(hdc, old)
	if r == 0 {
		return nil
	}
	return buf
}
