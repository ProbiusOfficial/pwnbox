# 从源码构建与打包

本文说明如何在 Windows、macOS、Linux 上从源码编译 `pwnbox`，以及如何定制镜像和触发发版。

## 环境依赖

| 依赖 | 版本要求 | 说明 |
|---|---|---|
| Go | `1.27.5` | `app`、`runtime`、`guest-agent` 均声明 `go 1.26.0` / `toolchain go1.27.5` |
| Wails CLI | `v2.17.2` | `go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.2` |
| Python | 3.9+ | 仅使用标准库，用于构建与打包脚本 |
| 平台原生依赖 | — | Windows 需 WebView2（Win10/11 自带）；macOS 需 Xcode Command Line Tools；Linux 需 `libgtk-3-dev` 与 `libwebkit2gtk-4.1-dev` |
| QEMU | 运行时按需 | 本地运行沙箱需要 `qemu-system-x86_64` 与 `qemu-img` |

前端是纯静态 HTML + JS，通过 `//go:embed` 直接打进可执行文件，**不需要 Node.js 或 npm**。

---

## 1. 编译 Runtime

`runtime` 是纯 Go 项目（构建时禁用 CGO），支持跨平台交叉编译：

```bash
# 编译当前平台
python3 scripts/build.py runtime

# 交叉编译指定平台，支持 windows / linux / darwin × amd64 / arm64
python3 scripts/build.py runtime --target linux/arm64
python3 scripts/build.py runtime --target windows/amd64
```

产物输出到 `out/stage/runtime_<os>_<arch>`（Windows 带 `.exe` 后缀）。

虚拟机内代理 `guest-agent` 已预编译并提交在 `runtime/embed/guest_agent_linux_{amd64,arm64}.zst`，日常开发无需重编。只有修改了 `runtime/guest-agent/` 时才需要重新生成：

```bash
cd runtime
make -j2 agent
```

---

## 2. 编译桌面端

桌面端使用 Wails v2，需要通过 `-ldflags` 注入版本号（默认版本带 `-dev` 后缀，仅用于本地开发）。由于各平台依赖原生 WebView，桌面端需要在对应操作系统上原生编译。

### Windows (amd64)

```powershell
python scripts/build.py runtime
python scripts/build.py app --version 0.1.9
```

产物位于 `out/stage/pwnbox.exe` 和 `out/stage/runtime_windows_amd64.exe`。

### macOS (arm64 / amd64)

在仓库根目录执行：

```bash
# 默认按本机架构构建（同时编译内置同架构 runtime）
scripts/build-macos.sh 0.1.9

# 指定目标架构（Apple Silicon 机器上也可以构建 Intel 版）
GOARCH=arm64 scripts/build-macos.sh 0.1.9
GOARCH=amd64 scripts/build-macos.sh 0.1.9
```

默认输出到 `app/build/bin/pwnbox-arm64.app` 或 `app/build/bin/pwnbox-amd64.app`（同时更新 `app/build/bin/pwnbox.app` 作为快捷入口）。

- **本地签名**：默认使用 ad-hoc 签名（`CODESIGN_IDENTITY=-`），无需 Apple 开发者证书。跨机器分发时首次打开需去系统设置放行，或执行 `xattr -dr com.apple.quarantine /path/to/pwnbox.app`。
- **正式签名**：如有开发者证书，可通过环境变量传入：
  ```bash
  CODESIGN_IDENTITY="Developer ID Application: Name (TEAMID)" \
    scripts/build-macos.sh 0.1.9
  ```
- **数据目录**：macOS `.app` 内部不可写，数据统一存放在 `~/Library/Application Support/pwnbox/data`。

### Linux (amd64 / arm64)

先安装系统依赖（Ubuntu / Debian）：

```bash
sudo apt-get update
sudo apt-get install -y libgtk-3-dev libwebkit2gtk-4.1-dev
```

在仓库根目录执行（脚本会自动启用 `-tags webkit2_41`）：

```bash
# 编译当前架构的 app + runtime
scripts/build-linux.sh 0.1.9 --arch amd64

# 仅交叉编译 runtime
scripts/build-linux.sh 0.1.9 --arch arm64 --runtime-only
```

产物位于 `out/stage/pwnbox_linux_<arch>` 与 `out/stage/runtime_linux_<arch>`。

> `scripts/build.py` 与 `scripts/build-linux.sh` 均支持 `--dry-run`，只打印实际命令而不执行构建。

---

## 3. 准备内核与工具链镜像

### 预构建内核与 initramfs

首次启动 VM 时 runtime 会自动下载并构建 initramfs，但离线或教学分发建议提前预构建好：

```bash
cd runtime
go run ./cmd/runtime vm build --arch amd64
```

生成的 `vmlinuz-*` 与 `initramfs-*.img` 会落在数据目录下的 `kernels/` 与 `initramfs/`。分发时注意 runtime 二进制与 `initramfs` 配套使用，避免因内置 `guest-agent` 校验不一致触发重建。

### 构建或修改工具链镜像

在已运行容器并装好工具链的前提下，可导出为 OCI 镜像归档（`pwnbox-pwn-ubuntu24.oci.tar`）：

```bash
python3 scripts/build-pwn-image.py --export
python3 scripts/build-pwn-image.py --build-archive
python3 scripts/build-pwn-image.py --load
```

如果只是向已有镜像追加少量文件（例如更新 `pwnbox_dbg.py`），无需重导整个镜像，直接增量加层即可：

```bash
mkdir -p .tmp-overlay/opt/pwn-venv/lib/python3.12/site-packages
cp scripts/pwnbox_dbg.py .tmp-overlay/opt/pwn-venv/lib/python3.12/site-packages/
PWNBOX_HOME=/path/to/data python3 scripts/build-pwn-image.py --add-layer
```

---

## 4. 本地打包与 CI 发版

所有本地构建和打包输出统一放在 `out/` 目录（详见 [scripts/README.md](../scripts/README.md)）：

```text
out/
├── stage/        编译好的各平台 app、runtime 与静态资产
├── components/   Windows 组件 zip、manifest.json 与增量补丁
├── bundle/       本地离线分发包（不上传 Release）
├── release/      待上传到 GitHub Release 的正式产物与 SHA256SUMS.txt
└── state/        临时中间件与上传索引
```

### Windows 本地打包

```powershell
# 一键编译并生成 Windows 组件、manifest、单文件 full 安装器与 SHA256SUMS.txt
python scripts/build.py release 0.1.9 --build

# 如需同时生成相对上一版本的增量补丁
python scripts/build.py release 0.1.9 --build --from 0.1.8 --from-exe out/state/old-0.1.8-pwnbox.exe

# 生成本地离线分发 zip（留在 out/bundle/）
python scripts/build.py bundle 0.1.9 --offline
```

### 通过 GitHub Actions 发版（推荐）

推送 `v*` 标签（例如 `git tag v0.1.10 && git push origin v0.1.10`）会自动触发 `.github/workflows/release.yml`：

1. 在 Windows、macOS（Intel / Apple Silicon）、Linux（Ubuntu 22.04）原生 runner 上分别编译并打包精简包与完整包。
2. macOS / Linux 的便携 QEMU 由独立工作流 `.github/workflows/qemu-components.yml` 按版本构建并锁定在 `scripts/qemu-components.lock.json`，日常发版直接复用，不重复编译或打包 QEMU。
3. 汇总生成全平台 `manifest.json` 与 `SHA256SUMS.txt`，校验通过后发布到 GitHub Release。

> 如果改动了 `runtime`、`qemu`、`kernel` 或 `image` 的内容，发版前需要同步更新 `scripts/components.json` 中对应组件的版本号与 `app/manifest_snapshot.json`。

---

## 5. 本地联调常用环境变量

| 环境变量 | 说明 |
|---|---|
| `PWNBOX_HOME` | 指定数据目录 |
| `PWNBOX_OFFLINE=1` | 强制离线，禁止所有网络请求 |
| `PWNBOX_UPDATE_URL` | 指向本地或自建的 `manifest.json` 地址，便于测试更新流程 |
| `PWNBOX_RUNTIME` | 指定 runtime 可执行文件路径 |
| `PWNBOX_QEMU_DIR` | 指定 QEMU 所在目录 |
| `PWNBOX_QEMU_ACCEL` | 强制指定加速器（`kvm` / `hvf` / `whpx` / `hax` / `tcg`） |
| `PWNBOX_RAW=1` | 启用本地 RAW 控制接口（默认监听 `127.0.0.1:9222`） |

例如本地测试更新逻辑：

```bash
python3 -m http.server 8080 --directory out/components
PWNBOX_UPDATE_URL=http://127.0.0.1:8080/manifest.json ./pwnbox
```
