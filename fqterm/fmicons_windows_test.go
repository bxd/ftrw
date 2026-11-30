//go:build windows

package main

import (
	"bytes"
	"encoding/base64"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// opaquePixels 解一个 PNG data URL，数非全透明的像素。alpha 全 0（掩码回退没生效）
// 或整幅抠错时这里会是 0，正是这个功能最容易悄悄出错的地方。
func opaquePixels(t *testing.T, dataURL string) int {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dataURL, "data:image/png;base64,"))
	if err != nil {
		t.Fatalf("data URL 不是合法 base64：%v", err)
	}
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("PNG 解码失败：%v", err)
	}
	bnd := img.Bounds()
	n := 0
	for y := bnd.Min.Y; y < bnd.Max.Y; y++ {
		for x := bnd.Min.X; x < bnd.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a > 0 {
				n++
			}
		}
	}
	return n
}

// TestFileIconDataURL 真调 SHGetFileInfoW 把三种模式的图标抠出来，确认都得到
// 非空的 PNG data URL —— alpha/掩码那套只要有一处写错，这里就会拿到空图。
func TestFileIconDataURL(t *testing.T) {
	const pngPrefix = "data:image/png;base64,"

	// 目录：属性模式取文件夹图标，不碰磁盘。
	if u := fileIconDataURL(`C:\`, true, "__dir__"); !strings.HasPrefix(u, pngPrefix) || len(u) <= len(pngPrefix) {
		t.Errorf("目录图标应返回非空 PNG data URL，得到长度 %d", len(u))
	} else if opaquePixels(t, u) == 0 {
		t.Error("目录图标全透明：alpha/掩码没抠对")
	}
	// 扩展名：属性模式取 .txt 文件类型图标（路径不存在也应能取）。
	if u := fileIconDataURL(`C:\nope\notes.txt`, false, "ext:.txt"); !strings.HasPrefix(u, pngPrefix) || len(u) <= len(pngPrefix) {
		t.Errorf(".txt 图标应返回非空 PNG data URL，得到长度 %d", len(u))
	}
	// 真实路径：临时造一个实体文件，按 path 模式取。
	dir := t.TempDir()
	p := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if u := fileIconDataURL(p, false, "path:"+strings.ToLower(p)); !strings.HasPrefix(u, pngPrefix) || len(u) <= len(pngPrefix) {
		t.Errorf("实体文件图标应返回非空 PNG data URL，得到长度 %d", len(u))
	}
}

// TestFileIconKey 验缓存键决策：目录共用一张、自带图标的按全路径、其余按扩展名，
// 压缩包内虚拟路径（含 "::"）即使扩展名是 exe 也退回按扩展名（磁盘上不存在）。
func TestFileIconKey(t *testing.T) {
	cases := []struct {
		path  string
		isDir bool
		want  string
	}{
		{`C:\x`, true, "__dir__"},
		{`C:\a\b.txt`, false, "ext:.txt"},
		{`C:\a\b.exe`, false, `path:c:\a\b.exe`},
		{`C:\a\b.zip::inner.exe`, false, "ext:.exe"},
		{`C:\a\noext`, false, "ext:"},
	}
	for _, c := range cases {
		if got := fileIconKey(c.path, c.isDir); got != c.want {
			t.Errorf("fileIconKey(%q,%v)=%q，应为 %q", c.path, c.isDir, got, c.want)
		}
	}
}
