# pwnbox

> 便携、开箱即用的 Windows PWN 练习与教学沙箱环境。

[![Release](https://img.shields.io/github/v/release/ProbiusOfficial/pwnbox?label=Release)](https://github.com/ProbiusOfficial/pwnbox/releases/latest)
[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
![Platform: Windows x64](https://img.shields.io/badge/Platform-Windows%20x64-0078D6.svg)

**无需安装 Docker，无需配置 WSL2 / Hyper-V。** 内置 QEMU 与真实 Linux 内核，将目录拷进 U 盘即可在任意 Windows 机器上双击做题，专为 PWN 入门教学与统一环境分发设计。

- 源码与问题反馈：<https://github.com/ProbiusOfficial/pwnbox>
- 快速跳转：[界面与功能](#界面与功能) · [内置工具链](#内置工具链) · [为什么选择 pwnbox](#为什么选择-pwnbox) · [快速开始](#快速开始) · [离线与便携](#离线与便携) · [仓库结构](#仓库结构) · [相关文档](#相关文档)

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

### 方式一：只下主程序（推荐）

1. 下载 `pwnbox.exe` —— **约 13 MB**
   —— <https://github.com/ProbiusOfficial/pwnbox/releases/latest>
2. 双击运行，向导里选安装位置 → 「下一步（在线下载组件）」
3. 向导会列出所需的四个组件，点「下载」即可：

   | 组件 | 体积 | 说明 |
   |---|---|---|
   | 运行时 | 约 18 MB | 本地服务，**装完才能进主界面** |
   | QEMU 虚拟机体 | 约 53 MB | 起虚拟机（已去除重复固件） |
   | 启动内核 | 55 MB | vmlinuz + initramfs |
   | 工具链镜像 | 546 MB | pwntools / pwndbg / gdb，可以稍后再装 |

4. 前三个就绪后就能进沙箱；镜像装完才能做题，首次启动解包约 1 分钟。

> **网络不好或机房没网**：每一行都有「导入」按钮，把从别的机器拷来的
> `pwnbox-<组件>-<版本>.zip` 选进去即可，和在线下载装出来的结果一样。
> 也可以点「导入离线包」，一次性导入别人用「导出离线包」打出来的整合包。

之后的小更新无需重下这些组件：**设置 → 更新 → 检查更新**，日常界面与交互改动走差分补丁，
通常 **1 MB 以内**，装完自动重启。

> 安装目录请避开网盘同步目录（OneDrive / 坚果云等），否则每次启动都会触发大文件同步。

### 方式二：全量安装器（没网 / 要装到自选目录）

1. 从 [Releases](https://github.com/ProbiusOfficial/pwnbox/releases/latest) 下载 `pwnbox-full-setup-<版本>-win64.exe`（约 152 MB）—— 自带运行时、QEMU 与内核
2. 双击 → 选安装位置 → 「开始安装」
3. 镜像仍需单独准备（见下方），装完导入一次即可

适合机房、教学批量分发，或目标机器网络不稳的场景。

### 方式三：从源码构建

见 [docs/build.md](docs/build.md)。

### 方式四：macOS（实验性）

macOS 没有单文件 `.exe` 安装包，直接构建 `.app`：

```bash
brew install go qemu
go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.2
scripts/build-macos.sh
open app/build/bin/pwnbox.app
```

沙箱固定请求 `arch: amd64`（PWN 镜像与工具链是 x86-64）：Intel Mac 走 HVF 全速；
Apple Silicon 上 x86-64 客户机用不了 HVF，runtime 会自动回退 TCG，能正常做题但明显更慢。
数据目录在 `~/Library/Application Support/pwnbox/data`，卸载走「设置 → 卸载」。
细节与限制见 [docs/build-macos.md](docs/build-macos.md)。Go 1.27 构建要求 macOS 13 或更高。

### 方式五：Linux（实验性）

Ubuntu 22.04+ 安装 WebKitGTK 4.1 与 QEMU 后，可构建 app 与同平台 runtime：

```bash
sudo apt install libgtk-3-dev libwebkit2gtk-4.1-dev qemu-system-x86
scripts/build-linux.sh 0.1.3 --arch amd64
```

Linux arm64 可交叉构建 runtime；Wails app 因 CGO/WebKitGTK 需要在对应架构的原生 Linux 环境构建。
完整边界与产物位置见 [docs/build.md](docs/build.md)。

## 工具链镜像

镜像约 546 MB，三种拿到它的方式：

- 应用内「设置 → 更新 → 工具链镜像 → 下载」
- 已有的 `.oci.tar` 可在「镜像」页点「导入离线包」（或在向导 / 设置页单行点「导入」）选择导入
- 夸克网盘 <https://pan.quark.cn/s/aa30d0a30ee5>

镜像校验（不一致就是没下完整）：

```
SHA256  d97c8b717a755aa50f51da9a1531f5b112f2e03d0154d8a52aaa7c84bee22502
```

> 换镜像只需要重新导入一次，安装目录与已装的组件都不受影响。

## 离线与便携

下载过一次之后，整个安装目录（含 `data/`）可以整块拷到 U 盘，在没有网络的机器上直接运行。

- 教学分发：设置 → 更新 → **导出离线包**，把运行时 / QEMU / 内核 / 镜像打成一个 zip
- 已经拿到离线包的人：向导里点「导入离线包」，或者直接解压到对应目录
- 完全离线时设置 `PWNBOX_OFFLINE=1`，程序不会发出任何网络请求

## 校验

Release 页面附有 `SHA256SUMS.txt`（本地构建时生成于 `dist/SHA256SUMS.txt`），
包含主程序、全量安装器、镜像与各组件包的哈希，下载后建议核验一次：

```powershell
Get-FileHash .\pwnbox.exe -Algorithm SHA256
```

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
