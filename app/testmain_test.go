package main

import (
	"os"
	"testing"
)

// TestMain 把组件根目录指到临时目录。
//
// 不这么做的话，跑一次 go test 就会把测试用的假清单（version 9.9.9、components: null）
// 写进真实的 <数据目录>\run\manifest.json —— 之后启动应用读缓存当成“清单有效但空”，
// 界面上就是「没有可用清单」。这不是推测：2026-12-11 22:02 的缓存里就是这份 fixture。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "pwnbox-test-*")
	if err != nil {
		os.Exit(m.Run())
	}
	restore := componentRoots
	componentRoots = func() (string, string) { return dir, dir }
	code := m.Run()
	componentRoots = restore
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
