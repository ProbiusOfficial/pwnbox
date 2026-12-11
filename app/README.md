# app —— pwnbox 桌面端

Wails v2 桌面壳，负责界面、终端、文件树、编辑器，以及与本地 runtime daemon 的 HTTP 通信。

前端是**纯静态 HTML + JS**（`frontend/src`），用 `//go:embed` 直接打进二进制，
没有 Node 依赖、没有打包步骤。

## 开发

```bash
wails dev                        # 热重载；也能在浏览器开 http://localhost:34115
wails build -s -o pwnbox.exe     # Windows（-s 跳过前端构建）
wails build -s -tags webkit2_41 -o pwnbox  # Linux（需 gtk3 + webkit2gtk-4.1）
go build -mod=readonly -buildvcs=false -tags "desktop,production,webkit2_41" -o build/bin/pwnbox .  # Linux 免 Wails CLI 构建
# macOS：在仓库根目录执行 scripts/build-macos.sh [版本号]（.app + 内置 runtime + ad-hoc 签名）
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

- **Windows / Linux**：优先使用 `<exe 所在目录>/data`（目录内已有 `initramfs/` 或 `run/admin.token`
  时视为已就绪）；否则使用 `<默认安装位置>/data`（Windows 默认 `%USERPROFILE%\.helloctf\pwnbox\data`，
  Linux 默认 `~/.helloctf/pwnbox/data`）。
- **macOS `.app`**：固定使用 `~/Library/Application Support/pwnbox/data`（`.app` 包内不可写，
  写入会破坏签名，也不随整包更新保留）。

可在设置页更改数据目录。配置文件读取顺序为：exe 同目录的 `pwnbox-settings.json`（便携模式，
`.app` 不启用）→ 用户配置目录 `os.UserConfigDir()/pwnbox/settings.json`（Windows 为
`%AppData%\pwnbox\settings.json`，Linux 为 `~/.config/pwnbox/settings.json`，macOS 为
`~/Library/Application Support/pwnbox/settings.json`）。
镜像、内核、initramfs、虚拟机磁盘都在数据目录下。

## 与 runtime 的关系

app 不链接 runtime 的代码，只通过本地 HTTP 接口通信（默认 `127.0.0.1:19735`，实际监听地址记录在
`<数据目录>/run/daemon.addr`）。

runtime 二进制统一命名为 `runtime_<goos>_<arch>`（Windows 带 `.exe` 后缀，如
`runtime_windows_amd64.exe`、`runtime_linux_amd64`、`runtime_darwin_arm64`），查找顺序：
`PWNBOX_RUNTIME` 环境变量 → 设置项 `runtimePath` → exe 同目录（macOS `.app` 内即
`Contents/MacOS/runtime_darwin_<arch>`）→ 从 exe 目录向上最多 4 层的
`runtime/runtime_<goos>_<arch>` 或 `runtime_<goos>_<arch>`。
