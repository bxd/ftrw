package main

import (
	"reflect"
	"testing"
)

// fmfavs 往返与归一化：收藏是全局的一份，SetFMFavs 落盘后新 Store 原样读回；
// 归一化负责 trim、丢空路径、路径去重（大小写不敏感）、名字留空回退路径末段。
// 契约与 Conflicts / GetFMState 一致：读取永远回数组不回 null。

func TestFMFavsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := &Store{dir: dir}
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	if got := NewConfigService(s).GetFMFavs(); got == nil || len(got) != 0 {
		t.Fatalf("空目录应回空数组（不是 nil）：%#v", got)
	}

	want := []FMFav{
		{Name: "临时", Path: `F:\temp`, IsDir: true},
		{Name: "END", Path: `E:\END`, IsDir: false},
	}
	cs := NewConfigService(s)
	if err := cs.SetFMFavs(want); err != nil {
		t.Fatal(err)
	}

	s2 := &Store{dir: dir}
	if err := s2.load(); err != nil {
		t.Fatal(err)
	}
	if got := NewConfigService(s2).GetFMFavs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("往返不一致：\n got %+v\nwant %+v", got, want)
	}
}

func TestSetFMFavsNormalizes(t *testing.T) {
	dir := t.TempDir()
	s := &Store{dir: dir}
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	cs := NewConfigService(s)
	err := cs.SetFMFavs([]FMFav{
		{Name: "  临时  ", Path: `  F:\temp  `, IsDir: true},
		{Name: "", Path: `E:\END`, IsDir: false},   // 名字留空 → 回退路径末段
		{Name: "重复", Path: `f:\TEMP`, IsDir: true}, // 大小写不敏感去重
		{Name: "空路径", Path: "   "},                 // 丢弃
	})
	if err != nil {
		t.Fatal(err)
	}
	got := cs.GetFMFavs()
	want := []FMFav{
		{Name: "临时", Path: `F:\temp`, IsDir: true},
		{Name: "END", Path: `E:\END`, IsDir: false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("归一化结果不对：\n got %+v\nwant %+v", got, want)
	}
}

// 全删也要落成空数组：nil slice 会序列化成 null，前端拿 null 渲染 .length 直接抛错。
func TestSetFMFavsEmptyStaysArray(t *testing.T) {
	dir := t.TempDir()
	s := &Store{dir: dir}
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	cs := NewConfigService(s)
	if err := cs.SetFMFavs([]FMFav{{Name: "x", Path: `C:\x`, IsDir: true}}); err != nil {
		t.Fatal(err)
	}
	if err := cs.SetFMFavs(nil); err != nil {
		t.Fatal(err)
	}
	got := cs.GetFMFavs()
	if got == nil {
		t.Fatal("清空后 GetFMFavs 回了 nil（会序列化成 null）")
	}
	if len(got) != 0 {
		t.Fatalf("清空后应为空数组：%+v", got)
	}
}
