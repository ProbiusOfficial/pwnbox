# pwnbox

> 便携、开箱即用的 Windows PWN 练习与教学沙箱环境。

[![Release](https://img.shields.io/github/v/release/ProbiusOfficial/pwnbox?label=Release)](https://github.com/ProbiusOfficial/pwnbox/releases/latest)
[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
![Platform: Windows x64](https://img.shields.io/badge/Platform-Windows%20x64-0078D6.svg)

**无需安装 Docker，无需配置 WSL2 / Hyper-V。** 内置 QEMU 与真实 Linux 内核，将目录拷进 U 盘即可在任意 Windows 机器上双击做题，专为 PWN 入门教学与统一环境分发设计。

- 源码与问题反馈：<https://github.com/ProbiusOfficial/pwnbox>
- 快速跳转：[界面与功能](#界面与功能) · [内置工具链](#内置工具链) · [为什么选择 pwnbox](#为什么选择-pwnbox) · [快速开始](#快速开始) · [仓库结构](#仓库结构) · [相关文档](#相关文档)

---

## 界面与功能

![主界面](docs/screenshot-main.png)

左侧为容器文件树，右侧支持多页签、自由左右/上下分屏与独立拆窗的终端和内置代码编辑器。容器内为标准 **Ubuntu 24.04**，操作习惯与传统 Linux / Docker PWN 环境完全一致。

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

`checksec` 与 `pwn checksec` 均已加入默认 `PATH`，无需手动 `source` 虚拟环境。

### 2. 查找 Gadget

![ROPgadget](docs/screenshot-ropgadget.png)

```bash
$ ROPgadget --binary ./pwn2 | grep "pop rdi"
0x0000000000401656 : pop rdi ; ret
```

### 3. pwndbg 同屏联动调试

![pwndbg](docs/screenshot-pwndbg.png)

内置 `pwnbox_dbg` 模块（预装于 `/opt/pwn-venv/lib/python3.12/site-packages`，不污染工作目录），直接在右侧分屏拉起 `pwndbg`，实现**利用脚本与调试器同屏可见**：

```python
from pwn import *
import pwnbox_dbg

p = process('./pwn2')
# 自动在右侧分屏启动 pwndbg，并等待进程进入 ptrace 暂停状态后再继续发送 payload
pwnbox_dbg.attach_proc(p, gdbscript='b *0x401699\nc')
```

断点、寄存器、栈布局与内存数据一目了然，适合课堂演示与新手排查栈溢出问题。

### 4. 写脚本与一键运行

![编辑器](docs/screenshot-editor.png)

右侧编辑器内置语法高亮，按 `Ctrl+Enter` 可直接在当前容器中运行脚本；系统默认 `python3` 已指向预装 `pwntools` 的虚拟环境，打开即可编写和调试 EXP。

### 5. AI 接管支持

内置本地 RAW 控制接口，支持在设置页切换「界面可见」或「静默执行」模式并复制提示词，让外部 AI 辅助操作终端与做题流程（详见 [AI 接管说明](docs/AI-RAW-PROMPT.md)）。

---

## 内置工具链

| 工具 / 组件 | 说明 |
|---|---|
| `pwntools` | 预装于 `/opt/pwn-venv`，默认 `python3` 直接可用 |
| `pwndbg` | 预装于 `/opt/pwndbg`，启动 `gdb` 自动加载 |
| `gdb` | 16.3，已配置 `.gdbinit` |
| `gcc` / `g++` | 支持 `-m32`（已内置 `gcc-multilib`） |
| `ROPgadget` / `ropper` | 已安装，终端全局可用 |
| `checksec` | 已安装，终端全局可用 |
| `python3` | Python 3.12 + `pwntools` |
| 常规工具 | `vim`、`tmux`、`git`、`objdump`、`readelf`、`strings` 等 |

---

## 为什么选择 pwnbox

| 对比项 | Docker Desktop | pwnbox |
|---|---|---|
| Windows 依赖 | 依赖 WSL2 或 Hyper-V | 仅依赖内置便携版 QEMU（自动探测 WHPX / HAXM / TCG） |
| Linux 内核 | WSL2 为微软定制内核，与标准 Linux 存在差异 | 真实 Linux 内核，支持自选版本 |
| 便携性 | 需要系统安装与管理员权限 | 解压即用，支持 U 盘拷走 |
| 教学场景 | 学员环境差异大，排查环境耗费大量时间 | 统一打包分发，双击即可跟着实操 |

---

## 快速开始

### 方式一：下载便携压缩包（推荐）

适合直接解压运行或拷入 U 盘携带，基础镜像已内置在包内，无需额外下载。

1. 前往 [Releases 最新版本](https://github.com/ProbiusOfficial/pwnbox/releases/latest) 下载 `pwnbox-sandbox-win64.zip`（约 685 MB）。
2. 解压到本地磁盘（请勿放在网盘同步目录下，避免每次启动重复触发大文件同步）。
3. 双击运行 `pwnbox.exe`，在引导向导中依次点击 **「开始安装」→「使用内置镜像」**。
4. 首次启动需要解包镜像（约 1 分钟），之后即可秒开。

> **完整性校验（建议）**：网络中断可能导致压缩包损坏，解压前可用 PowerShell 校验 SHA256：
>
> ```powershell
> Get-FileHash .\pwnbox-sandbox-win64.zip -Algorithm SHA256
> ```
>
> 参考值（v0.1.0，最新请以 Release 页 `SHA256SUMS.txt` 为准）：
> `92dad39f3c3db344006e2d7ca600a3d98121deb049f6805c5809bc86b23c4b26`

### 方式二：单文件安装器（自定义安装与数据目录）

适合希望将程序安装到指定目录（如 `D:\tools\pwnbox`）并将镜像/磁盘数据放到另一块盘的场景。

1. 从 [Releases 最新版本](https://github.com/ProbiusOfficial/pwnbox/releases/latest) 下载安装器 `pwnbox-setup-0.1.0-win64.exe`（约 152 MB）。
2. 从 [夸克网盘](https://pan.quark.cn/s/aa30d0a30ee5) 下载基础镜像 `pwnbox-pwn-ubuntu24.oci.tar`（约 546 MB）。
3. 双击安装器 → 选择安装位置 → 点击 **「开始安装」**，在导入镜像步骤中选择下载好的 `.oci.tar` 文件。

> **镜像校验**：
> `d97c8b717a755aa50f51da9a1531f5b112f2e03d0154d8a52aaa7c84bee22502`
>
> 网盘仅存放基础镜像，后续更新程序本体只需下载 Releases 覆盖安装，无需重复下载 546 MB 镜像；更换镜像也可直接在应用内重新导入。

### 方式三：从源码构建

完整环境依赖与构建步骤请参考 [docs/build.md](docs/build.md)。

---

## 仓库结构

```text
app/                  桌面端（Wails v2，Go + 原生静态 HTML/JS，见 app/README.md）
runtime/              容器运行时（Go + QEMU，管理 VM 与容器，见 runtime/README.md）
scripts/              镜像构建、打包脚本与 pwnbox_dbg 源码（见 scripts/README.md）
docs/                 使用文档、构建指南与界面截图
dist/                 打包输出目录（构建后生成分发目录、安装器与 zip）
```

## 相关文档

- [最佳实践](docs/best-practices.md) —— 从 `checksec`、`ROPgadget` 到 `pwndbg` 联动的完整做题流程与常见排查
- [构建说明](docs/build.md) —— 从源码编译 `runtime` / `app` 到生成可分发包
- [AI 接管](docs/AI-RAW-PROMPT.md) —— 通过 RAW 接口让 AI 接管终端的提示词模板
- 模块说明：[app/README.md](app/README.md) · [runtime/README.md](runtime/README.md) · [scripts/README.md](scripts/README.md)

---

## 许可与致谢

本项目基于 **GNU Affero General Public License v3.0** 开源，完整条款见 [LICENSE](LICENSE)。

- **商业授权**：如果你的组织不允许 AGPL 代码进入产品线，或需要闭源分发、免于开源义务，可联系作者取得商业许可，条款另行商定。
- **第三方致谢**：容器底座的思路与实现参考了 [pvm](https://github.com/huangzheng2016/pvm)（MIT），详见 [NOTICE](NOTICE)。
