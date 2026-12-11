# app —— pwnbox 桌面端

Wails v2 桌面壳，负责界面、终端、文件树、编辑器，以及与本地 runtime daemon 的 HTTP 通信。

前端是**纯静态 HTML + JS**（`frontend/src`），用 `//go:embed` 直接打进二进制，
没有 Node 依赖、没有打包步骤。

## 开发

```bash
wails dev                        # 热重载；也能在浏览器开 http://localhost:34115
wails build -s -o pwnbox.exe     # Windows（-s 跳过前端构建）
wails build -s -tags webkit2_41 -o pwnbox  # Linux（需 gtk3 + webkit2gtk-4.1）
go build -tags "desktop,production,webkit2_41" -o build/bin/pwnbox .  # Linux 免 Wails CLI 构建
```

Windows 下推荐用 `wails build`（或显式传 `-tags "desktop,production"`），直接无 tag `go build` 出来的二进制启动会弹
`Wails applications will not build without the correct build tags`。

## 主要文件

| 文件 | 作用 |
|---|---|
| `main.go` | 窗口配置（无边框、最小尺寸） |
| `app.go` | 全部 Wails 绑定：沙箱生命周期、容器 exec、文件读写、终端会话、RAW 接口 |
| `disk_windows.go` / `disk_unix.go` | 磁盘容量查询（`GetDiskFreeSpaceEx` / `Statfs`） |
| `platform_windows.go` / `platform_unix.go` | 进程隐藏/分离、打开文件目录与二进制命名 |
| `frontend/src/main.js` | 界面逻辑：页签 / 分屏 / 拆窗、文件树、编辑器、终端 |
| `frontend/wailsjs/` | Wails 生成的 JS 绑定，随源码提交 |

## 数据目录

默认 `<exe 所在目录>\data`，可在设置页更改（记录在 exe 同目录的 `pwnbox-settings.json`）。
镜像、内核、initramfs、虚拟机磁盘都在这个目录下。

## 与 runtime 的关系

app 不链接 runtime 的代码，只通过 `127.0.0.1:19735` 的本地 HTTP 接口通信。
runtime 二进制的查找顺序：`PWNBOX_RUNTIME` 环境变量 → exe 同目录 →
`../runtime/runtime_<os>_<arch>`（Windows 带 `.exe` 后缀）。
