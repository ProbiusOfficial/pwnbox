# pwnbox

> 便携、开箱即用的跨平台 PWN 练习与教学沙箱。

[![Release](https://img.shields.io/github/v/release/ProbiusOfficial/pwnbox?label=Release)](https://github.com/ProbiusOfficial/pwnbox/releases/latest)
[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
![Platform: Windows, macOS, Linux](https://img.shields.io/badge/Platform-Windows%20%7C%20macOS%20%7C%20Linux-0078D6.svg)

**无需安装 Docker、WSL2 或 Hyper-V。** 下载完整安装包，解压或运行即可获得一套带真实 Linux 内核与完整 PWN 工具链的 Ubuntu 24.04 环境，适合 CTF/PWN 入门练习与课堂统一分发。

- 快速跳转：[界面与功能](#界面与功能) · [内置工具链](#内置工具链) · [为什么选择 pwnbox](#为什么选择-pwnbox) · [快速开始](#快速开始) · [离线与便携](#离线与便携) · [相关文档](#相关文档)

<details open>
<summary><b>赞助支持</b>（如果 pwnbox 对你的学习或教学有帮助，欢迎请作者喝杯咖啡）</summary>
<p align="center">
  <img src="app/frontend/src/assets/images/sponsor.png" width="160" alt="支付宝赞助" /><br/>
  <sub>支付宝 · 赞助</sub>
</p>
</details>

---

## 界面与功能

![主界面](docs/screenshot-main.png)

左侧为容器文件树，右侧支持多页签、左右/上下分屏与独立拆窗的终端和代码编辑器。容器内为标准 **Ubuntu 24.04**，操作习惯与常规 Linux / Docker PWN 环境一致。

### 1. 保护检查

![checksec](docs/screenshot-checksec.png)

```bash
$ pwn checksec ./pwn2
[*] '/root/workspace/pwn2'
    Arch:       amd64-64-little
    RELRO:      Partial RELRO
    Stack:      No canary found
    NX:         NX enabled
    PIE:        No PIE (0x400000)
```

`checksec` 与 `pwn checksec` 均已加入默认 `PATH`，打开终端直接可用。

### 2. 查找 Gadget

![ROPgadget](docs/screenshot-ropgadget.png)

```bash
$ ROPgadget --binary ./pwn2 | grep "pop rdi"
0x0000000000401656 : pop rdi ; ret
```

### 3. pwndbg 同屏联动调试

![pwndbg](docs/screenshot-pwndbg.png)

内置 `pwnbox_dbg` 模块（预装在 Python 虚拟环境中，不污染工作目录），一行调用即可在右侧分屏拉起 `pwndbg`，实现**利用脚本与调试器同屏联动**：

```python
from pwn import *
import pwnbox_dbg

p = process('./pwn2')
# 在右侧分屏启动 pwndbg，等待进程被调试器接管后再继续发送 payload
pwnbox_dbg.attach_proc(p, gdbscript='b *0x401699\nc')
```

### 4. 内置编辑器与一键运行

![编辑器](docs/screenshot-editor.png)

内置代码编辑器支持语法高亮，按 `Ctrl+Enter` 直接在当前容器中运行脚本；默认 `python3` 已预装 `pwntools`，打开就能写 EXP。

### 5. AI 辅助接管

内置本地控制接口（RAW），可在设置页选择「界面可见」或「静默执行」模式并一键复制提示词，让外部 AI 协助操作终端与调试，详见 [AI 接管说明](docs/AI-RAW-PROMPT.md)。

---

## 内置工具链

| 工具 / 组件 | 说明 |
|---|---|
| `pwntools` | 预装于 `/opt/pwn-venv`，默认 `python3` 直接可用 |
| `pwndbg` | 预装于 `/opt/pwndbg`，启动 `gdb` 自动加载 |
| `gdb` | 16.3，已配置 `.gdbinit` |
| `gcc` / `g++` | 已装 `gcc-multilib`，支持 `-m32` 编译 32 位程序 |
| `ROPgadget` / `ropper` | 全局可用 |
| `checksec` | 全局可用 |
| `one_gadget` | 全局可用，查找 libc 中的 one-gadget |
| `seccomp-tools` | 全局可用，`seccomp-tools dump ./pwn` 查看沙箱规则 |
| `pwninit` | 全局可用，自动配置题目 libc/ld 并生成脚本模板 |
| `patchelf` | 修改 ELF（切换 libc/ld、`--replace-needed` 等） |
| `file` | 识别文件类型与 ELF 架构 |
| `strace` / `ltrace` | 跟踪系统调用与库函数 |
| `socat` / `nasm` / `upx` | 本地起服务、汇编 shellcode、UPX 脱壳 |
| `python3` | Python 3.12 + `pwntools`、`pycryptodome`、`LibcSearcher` |
| 常规工具 | `vim`、`tmux`、`git`、`objdump`、`readelf`、`strings`、`hexdump` 等 |

---

## 为什么选择 pwnbox

| 对比项 | Docker Desktop | pwnbox |
|---|---|---|
| 系统依赖 | Windows 依赖 WSL2 / Hyper-V | 内置便携 QEMU（自动启用硬件加速或回退软模拟） |
| Linux 内核 | WSL2 使用微软定制内核 | 标准 Linux 内核，三端行为一致 |
| 便携性 | 需要系统安装与管理员权限 | 解压即用，支持拷入 U 盘带走 |
| 教学分发 | 学员环境差异大，排障耗时 | 单个完整包分发，打开即可跟着实操 |

---

## 快速开始

### 方式一：下载完整安装包（推荐）

前往 [Releases](https://github.com/ProbiusOfficial/pwnbox/releases/latest) 下载对应平台的 `full` 安装包，内置桌面端、运行时、便携 QEMU、Linux 内核与 PWN 工具链镜像，**首次安装无需联网**：

| 平台 | 文件名 |
|---|---|
| Windows (x64) | `pwnbox-full-setup-<版本>-win64.exe` |
| macOS (Intel) | `pwnbox-full-setup-<版本>-darwin-amd64.zip` |
| macOS (Apple Silicon) | `pwnbox-full-setup-<版本>-darwin-arm64.zip` |
| Linux (x64) | `pwnbox-full-setup-<版本>-linux-amd64.tar.gz` |

**各平台安装说明：**

- **Windows**：直接运行 `.exe`，选择安装目录后按向导完成即可。
- **macOS**：解压后打开 `pwnbox.app`（建议拖入「应用程序」）。由于暂未做 Apple 公证，首次打开若被拦截，请前往「系统设置 → 隐私与安全性 → 仍要打开」，或执行：
  ```bash
  xattr -dr com.apple.quarantine /Applications/pwnbox.app
  ```
- **Linux**：解压后运行 `pwnbox/pwnbox`。需要系统已安装 WebKitGTK 4.1 运行库（Ubuntu/Debian 可安装 `libwebkit2gtk-4.1-0`）。

> **使用提示**
> - 安装与数据目录请避开 OneDrive、坚果云等网盘同步目录，避免频繁同步大文件。
> - 沙箱内固定运行 x86-64 Linux 环境：Intel Mac 可启用 HVF 硬件加速；Apple Silicon 会自动回退为软件模拟（TCG），可正常做题但速度偏慢。
> - 联网下载组件或检查更新遇到网络问题时，可在设置页配置代理（支持跟随系统代理、手动代理与账号密码认证）。

### 方式二：精简包 / 按需下载

如果机器上已有 QEMU，或希望按需下载组件以减小初始下载体积，也可在 Releases 中下载精简包：

- **Windows**：下载 `pwnbox.exe`，首次启动在向导中按需下载或导入所需组件。
- **macOS**：下载 `pwnbox-<版本>-darwin-amd64.zip` 或 `pwnbox-<版本>-darwin-arm64.zip`（需自行通过 `brew install qemu` 安装 QEMU）。
- **Linux**：下载 `pwnbox-<版本>-linux-amd64.tar.gz`（需系统提供 WebKitGTK 4.1 与 QEMU）。

### 方式三：从源码构建

参见 [构建说明](docs/build.md)。

---

## 工具链镜像

完整安装包已经内置工具链镜像，安装时会自动导入。若使用精简包，可通过以下方式获取镜像：

- 在应用内点击「设置 → 更新 → 工具链镜像 → 下载」
- 在「镜像」页导入已有的 `.oci.tar` 文件或离线包
- 国内网盘分流：[夸克网盘](https://pan.quark.cn/s/aa30d0a30ee5)

当前镜像校验值（`pwnbox-pwn-ubuntu24-r4.oci.tar`）：

```text
SHA256  c6fa3ceb2c27c16c42be06360ae30ed4a49988b7a319102b6acc124b306b115a
```

---

## 离线与便携

- **U 盘随身带**：Windows 安装完成后，将整个安装目录（含 `data/`）拷贝到 U 盘即可在其他机器上直接运行。
- **批量教学分发**：在「设置 → 更新」中点击 **导出离线包**，可把运行所需组件与镜像打包成一个 zip；其他机器在向导中点击「导入离线包」即可完成部署。
- **纯离线模式**：设置环境变量 `PWNBOX_OFFLINE=1`，程序不会发起任何网络请求。

---

## 文件校验

每次发布都会附带 `SHA256SUMS.txt`，下载后可核对校验值：

```powershell
# Windows (PowerShell)
Get-FileHash .\pwnbox-full-setup-<版本>-win64.exe -Algorithm SHA256
```

```bash
# macOS / Linux
shasum -a 256 pwnbox-full-setup-<版本>-darwin-arm64.zip
sha256sum pwnbox-full-setup-<版本>-linux-amd64.tar.gz
```

---

## 仓库结构

```text
app/        桌面客户端（Wails v2，Go + 纯静态前端，无 Node 构建步骤）
runtime/    跨平台容器运行时（Go + QEMU，管理 VM 与容器）
scripts/    构建、镜像制作、打包与发布脚本（Python 标准库）
docs/       使用与构建文档
```

## 相关文档

- [做题最佳实践](docs/best-practices.md) — 从 `checksec`、`ROPgadget` 到 `pwndbg` 同屏联动的完整流程与常见问题
- [源码构建与打包](docs/build.md) — Windows / macOS / Linux 编译、镜像定制与发版指南
- [AI 接管说明](docs/AI-RAW-PROMPT.md) — 通过本地 RAW 接口让外部 AI 操作终端的提示词模板
- 模块说明：[app](app/README.md) · [runtime](runtime/README.md) · [scripts](scripts/README.md)

---

## 许可与致谢

本项目基于 **GNU Affero General Public License v3.0** 开源，完整条款见 [LICENSE](LICENSE)。

- **商业授权**：如需闭源分发或免除 AGPL 开源义务，请联系作者获取商业许可。
- **致谢**：容器运行时的实现参考了 [pvm](https://github.com/huangzheng2016/pvm)（MIT），详见 [NOTICE](NOTICE)。
