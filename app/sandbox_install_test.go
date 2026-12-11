package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 只有会覆盖 runtime 主程序或 qemu 目录的组件才需要先停沙箱；
// 换镜像、换内核这类不该把用户正在用的虚拟机一起停掉。
func TestComponentTouchesSandboxBinaries(t *testing.T) {
	cases := []struct {
		name string
		comp ManifestComponent
		want bool
	}{
		{
			name: "runtime 落安装目录",
			comp: ManifestComponent{ID: "runtime", Target: "install", Kind: "zip",
				Files: []ManifestFile{{Path: "runtime_windows_amd64.exe"}}},
			want: true,
		},
		{
			name: "qemu 落数据目录",
			comp: ManifestComponent{ID: "qemu", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: "qemu/bin/SDL2.dll"}}},
			want: true,
		},
		{
			name: "qemu 反斜杠路径",
			comp: ManifestComponent{ID: "qemu", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: `qemu\bin\SDL2.dll`}}},
			want: true,
		},
		{
			name: "qemu 大写路径",
			comp: ManifestComponent{ID: "qemu", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: "QEMU/Bin/SDL2.dll"}}},
			want: true,
		},
		{
			name: "kernel 不该触发停机",
			comp: ManifestComponent{ID: "kernel", Target: "data", Kind: "zip",
				Files: []ManifestFile{
					{Path: "kernels/vmlinuz-6.12-lts-amd64"},
					{Path: "initramfs/initramfs-6.12-lts-amd64.img"},
				}},
			want: false,
		},
		{
			name: "image 不该触发停机",
			comp: ManifestComponent{ID: "image", Target: "data/incoming", Kind: "file",
				Files: []ManifestFile{{Path: "pwnbox-pwn-ubuntu24.oci.tar"}}},
			want: false,
		},
		{
			name: "qemu 前缀出现在文件名里不算",
			comp: ManifestComponent{ID: "kernel", Target: "data", Kind: "zip",
				Files: []ManifestFile{{Path: "kernels/qemu-tools.txt"}}},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := componentTouchesSandboxBinaries(&tc.comp); got != tc.want {
				t.Fatalf("componentTouchesSandboxBinaries(%s) = %v, want %v", tc.comp.ID, got, tc.want)
			}
		})
	}
	if componentTouchesSandboxBinaries(nil) {
		t.Fatal("nil component must not trigger sandbox stop")
	}
}

// 离线整包只在暂存区里确实带了 runtime / qemu 时才需要停沙箱。
func TestBundleTouchesSandboxBinaries(t *testing.T) {
	if bundleTouchesSandboxBinaries("") {
		t.Fatal("空路径不该触发停机")
	}

	empty := t.TempDir()
	if bundleTouchesSandboxBinaries(empty) {
		t.Fatal("空暂存区不该触发停机")
	}

	withQEMU := t.TempDir()
	if err := os.MkdirAll(filepath.Join(withQEMU, "qemu", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !bundleTouchesSandboxBinaries(withQEMU) {
		t.Fatal("包含 qemu 的整包必须先停沙箱")
	}

	withRuntime := t.TempDir()
	if err := os.WriteFile(filepath.Join(withRuntime, runtimeFileName()), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !bundleTouchesSandboxBinaries(withRuntime) {
		t.Fatal("包含 runtime 的整包必须先停沙箱")
	}

	withKernel := t.TempDir()
	if err := os.MkdirAll(filepath.Join(withKernel, "kernels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bundleTouchesSandboxBinaries(withKernel) {
		t.Fatal("只有内核的整包不该触发停机")
	}
}
