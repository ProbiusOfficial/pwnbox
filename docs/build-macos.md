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
| macOS | 13 Ventura 或更高；Go 1.27 的 Darwin 最低运行版本为 macOS 13 |
| Go | 精确使用 1.27.5；app、runtime、guest-agent 三个模块的语言基线均为 1.26，发布构建会校验 `toolchain go1.27.5` |
| Wails CLI v2.17.2 | `go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.2`；脚本会检查 CLI 版本 |
| Xcode Command Line Tools | `xcode-select --install`，提供 `codesign`、`lipo`、`plutil`、`PlistBuddy` |
| QEMU | `brew install qemu`（`qemu-system-x86_64` / `qemu-system-aarch64`） |
| Python 3.9+ | 仅 `scripts/build-pwn-image.py` 需要 |

不需要 Node / npm——前端是纯静态 HTML + JS，用 `//go:embed` 打包。脚本使用 Wails 的
`-clean=false -m -s -skipbindings -trimpath`，不清空 bin、不执行 mod tidy，也不重写已提交的前端 bindings；如应用 API 变化需要更新
bindings，应先按项目开发流程单独生成。需要指定 CLI 路径时可设 `WAILS_BIN`，但其版本仍必须是
v2.17.2。

## 构建契约

脚本只在 macOS 主机上运行，目标平台固定为 `darwin/arm64` 或 `darwin/amd64`：

```bash
scripts/build-macos.sh 0.1.2          # 默认使用宿主机架构
GOARCH=arm64 scripts/build-macos.sh 0.1.2
GOARCH=amd64 scripts/build-macos.sh 0.1.2   # Apple Silicon 上构建 Intel 版
```

Wails v2.17.2 已在 Apple Silicon 主机上实测这两种目标；脚本显式传入
`-platform darwin/<arch>`，不会把交叉编译能力外推到非 macOS 主机，也不把 thin binary 当作
universal binary。构建完成后会用 `lipo -archs` 验证主程序和 runtime 都是且仅是对应的
`arm64` 或 `x86_64` Mach-O。构建目标默认为 macOS 13.0，`Info.plist` 的
`LSMinimumSystemVersion` 会同步写入并在签名前回读校验。

默认产物按架构区分：

```
app/build/bin/pwnbox-arm64.app
app/build/bin/pwnbox-amd64.app
```

每个 bundle 内含 `Contents/MacOS/runtime_darwin_<arch>`，runtime 以
`CGO_ENABLED=0 GOOS=darwin GOARCH=<arch>` 编译，因而与桌面主程序严格同架构。默认目录中的
`app/build/bin/pwnbox.app` 是指向最近一次构建的架构化 bundle 的兼容入口，供现有 CI 和本地
`open` 命令使用；分发、归档和后续组装应使用带架构后缀的 bundle。

需要把产物放到发布流水线的暂存区时，指定输出目录：

```bash
PWNBOX_MACOS_OUTPUT_DIR="$PWD/out/stage/macos" \
  GOARCH=amd64 scripts/build-macos.sh 0.1.2
```

如果仓库统一设置了 `PWNBOX_OUT`，未指定专用目录时脚本会使用其中的 `stage/` 子目录。

输出目录可被后续发布步骤复用；不同架构使用不同文件名。本次仍会重新构建目标架构，脚本先把 Wails
和 runtime 放在临时位置，完成全部校验后再替换目标架构的旧产物。任一步失败都会删除本次不完整输出并恢复之前的有效 bundle，
不会因为 Wails 的清理逻辑误删另一架构的产物。

## 版本号

版本号同时注入 Go 变量和 `Contents/Info.plist`：

- 接受 1～3 段数字，可选 `v`/`V` 前缀，以及 SemVer 风格的 `-预发布` 和 `+构建` 后缀，例如
  `0.1.2`、`v0.1.2-dev`、`0.1.2-dev+local`。
- 拒绝空段、四段数字、路径字符和空白；非法版本会在启动 Wails 前报错，不会静默变成 `0.0.0`。
- `main.appVersion` 保留传入的完整字符串；`CFBundleShortVersionString` 和 `CFBundleVersion`
  只写规范化后的 `MAJOR.MINOR.PATCH`。缺少的 minor/patch 段补 `0`，前导零去掉，后缀不写入 plist，
  因为 bundle 版本字段只接受数字段。脚本写入后会回读两个字段确认一致。

例如：

| 输入 | Go 中的版本 | plist 中的版本 |
|---|---|---|
| `0.1.2` | `0.1.2` | `0.1.2` |
| `v0.1.2-dev` | `v0.1.2-dev` | `0.1.2` |
| `1.2` | `1.2` | `1.2.0` |

## 签名

默认身份是 `-`，即 ad-hoc 签名，不需要开发者证书：

```bash
scripts/build-macos.sh 0.1.2-dev
```

有证书时使用完整身份字符串：

```bash
CODESIGN_IDENTITY="Developer ID Application: Name (TEAMID)" \
  scripts/build-macos.sh 0.1.2
```

签名顺序固定为：

1. 签嵌套的 `runtime_darwin_<arch>`；
2. 签 Wails 主程序；
3. 最后签外层 `.app`。

Wails 打包阶段可能先对中间 bundle 自签；脚本在写入 runtime 和 plist 后会对最终内容重新签名。
外层签名不使用 `--deep` 传递选项（`--deep` 用于递归签署在 macOS 13 起已标记为 deprecated），
完成后分别严格校验 runtime、主程序，并以 `codesign --verify --deep --strict` 递归校验整个 bundle。
正式身份自动带 `--options runtime --timestamp`；ad-hoc 保留简单的 `--sign -` 体验。

如需 hardened runtime 的 entitlements，可提供已经存在的 plist：

```bash
CODESIGN_ENTITLEMENTS="$PWD/entitlements/app.plist" \
CODESIGN_RUNTIME_ENTITLEMENTS="$PWD/entitlements/runtime.plist" \
CODESIGN_IDENTITY="Developer ID Application: Name (TEAMID)" \
  scripts/build-macos.sh 0.1.2
```

`CODESIGN_ENTITLEMENTS` 只作用于主程序和外层 app，`CODESIGN_RUNTIME_ENTITLEMENTS` 只作用于
runtime；脚本会先用 `plutil -lint` 检查文件。未指定时不凭空假设应用需要某组权限。

默认 ad-hoc bundle 未做公证（notarization）。跨机器分发首次打开需要在「系统设置 → 隐私与安全性 →
仍要打开」，或执行：

```bash
xattr -dr com.apple.quarantine /path/to/pwnbox-arm64.app
```

## 沙箱架构

桌面端固定请求 `arch: amd64` 的虚拟机（PWN 镜像与 pwntools/pwndbg 工具链都是 x86-64）：

- Intel Mac：QEMU 用 `-accel hvf`，全速。
- Apple Silicon：x86-64 客户机无法使用 HVF，runtime 探测失败后自动回退
  `-accel tcg,thread=multi`。可正常做题，但首次启动与编译明显更慢；
  教学场景建议在 Intel 机器或 Linux 服务器上跑。

`arch: amd64` 的请求与镜像平台写在 `app/app.go`（`ensureSandbox`）里；如果要跑 arm64 镜像，
需要同时替换内核/initramfs（`runtime vm build --arch arm64`）与镜像，属于另一条产品线。
这与 `.app` 主程序的 arm64/amd64 架构是两个独立契约。

## 组件与镜像

- 内核/initramfs：`runtime vm build --arch amd64` 会从 Alpine 镜像站下载并构建，
  产物落在数据目录的 `kernels/` 与 `initramfs/`。
- 工具链镜像：`python scripts/build-pwn-image.py --load`，或从 Release 下载
  `pwnbox-pwn-ubuntu24.oci.tar` 后在「组件」页导入。
- Release 里的 `pwnbox-qemu-*-win64.zip` 与 `pwnbox-runtime-*-win64.zip` 是 Windows 专用，
  macOS 用系统 QEMU 与本地编译的 runtime。

## 已知限制

- 默认 ad-hoc 签名、未做公证（notarization）：跨机器分发首次打开需在「系统设置 → 隐私与安全性 →
  仍要打开」，或执行 `xattr -dr com.apple.quarantine /Applications/pwnbox-arm64.app`（路径按实际位置调整）。
- 单文件自解压安装包（`.exe` + payload）是 Windows 形态；macOS 直接分发 `.app`。
- 自带 RAW 控制接口（`PWNBOX_RAW=1`，`127.0.0.1:9222`）与 Windows 版一致。
