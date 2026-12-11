# macOS 构建与运行

macOS 版与 Windows 版共用同一套 `runtime` 和 `app`，差异只在桌面壳的平台实现：

- 平台文件：`app/disk_darwin.go`、`app/procwait_darwin.go`、`app/proxy_darwin.go`、
  `app/uninstall_darwin.go`、`app/update_darwin.go`、`app/procattr_unix.go`
- 系统代理：`scutil --proxy`
- 数据目录：`~/Library/Application Support/pwnbox/data`（`.app` 内不可写，写入会破坏签名）
- 卸载：设置页完成（macOS 没有注册表卸载项）
- 自动更新：当前 Release 主清单仅提供 Windows 主程序（`pwnbox.exe`），macOS 端「检查更新」会提示
  从源码更新 / 手动替换整个 `.app`（单独替换 bundle 内二进制会破坏签名）；只读位置（例如受管控的
  `/Applications`）会提示手动替换，不弹管理员口令

## 依赖

| 依赖 | 说明 |
|---|---|
| Go | 推荐 1.27.5+；app、runtime、guest-agent 三个模块的语言基线均为 1.26，`toolchain go1.27.5` 会自动选择修复版工具链 |
| Wails CLI v2.17.2 | `go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.2` |
| Xcode Command Line Tools | `xcode-select --install` |
| QEMU | `brew install qemu`（`qemu-system-x86_64` / `qemu-system-aarch64`） |
| Python 3.9+ | 仅 `scripts/build-pwn-image.py` 需要 |

不需要 Node / npm——前端是纯静态 HTML + JS，用 `//go:embed` 打包。

## 构建

```bash
scripts/build-macos.sh 0.1.2          # 不传版本号时默认 0.1.2-dev
open app/build/bin/pwnbox.app

# Apple Silicon 上交叉编 Intel 版（.app 与内置 runtime 同为 amd64）：
GOARCH=amd64 scripts/build-macos.sh 0.1.2
```

产物：`app/build/bin/pwnbox.app`（内含 `Contents/MacOS/runtime_darwin_<arch>`，`CGO_ENABLED=0` 静态编译）。

- **版本注入**：版本号通过 `-ldflags "-X main.appVersion=<ver>"` 注入 Go 代码，同时写入
  `Contents/Info.plist` 的 `CFBundleShortVersionString` 与 `CFBundleVersion`（去掉 `v` 前缀与
  `-dev` 等预发布后缀，取 `X.Y.Z` 三段数字，因为 macOS 不接受带后缀的 bundle 版本号）。
- **签名**：默认 ad-hoc 签名（`codesign --sign -`），先签内层 `runtime_darwin_<arch>` 再签整个
  `.app`，最后执行 `codesign --verify --deep --strict` 校验，失败会直接报错退出。
  有开发者证书时设 `CODESIGN_IDENTITY="Developer ID Application: Name (TEAMID)"` 即可改用正式签名
  （自动附带 `--options runtime --timestamp`）。

## 沙箱架构

桌面端固定请求 `arch: amd64` 的虚拟机（PWN 镜像与 pwntools/pwndbg 工具链都是 x86-64）：

- Intel Mac：QEMU 用 `-accel hvf`，全速。
- Apple Silicon：x86-64 客户机无法使用 HVF，runtime 探测失败后自动回退
  `-accel tcg,thread=multi`。可正常做题，但首次启动与编译明显更慢；
  教学场景建议在 Intel 机器或 Linux 服务器上跑。

`arch: amd64` 的请求与镜像平台写在 `app/app.go`（`ensureSandbox`）里；如果要跑 arm64 镜像，
需要同时替换内核/initramfs（`runtime vm build --arch arm64`）与镜像，属于另一条产品线。

## 组件与镜像

- 内核/initramfs：`runtime vm build --arch amd64` 会从 Alpine 镜像站下载并构建，
  产物落在数据目录的 `kernels/` 与 `initramfs/`。
- 工具链镜像：`python scripts/build-pwn-image.py --load`，或从 Release 下载
  `pwnbox-pwn-ubuntu24.oci.tar` 后在「组件」页导入。
- Release 里的 `pwnbox-qemu-*-win64.zip` 与 `pwnbox-runtime-*-win64.zip` 是 Windows 专用，
  macOS 用系统 QEMU 与本地编译的 runtime。

## 已知限制

- 默认 ad-hoc 签名、未做公证（notarization）：跨机器分发首次打开需在「系统设置 → 隐私与安全性 →
  仍要打开」，或执行 `xattr -dr com.apple.quarantine /Applications/pwnbox.app`（路径按实际位置调整）。
- 单文件自解压安装包（`.exe` + payload）是 Windows 形态；macOS 直接分发 `.app`。
- 自带 RAW 控制接口（`PWNBOX_RAW=1`，`127.0.0.1:9222`）与 Windows 版一致。
