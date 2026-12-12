# pwnbox

> 便携、开箱即用的跨平台 PWN 练习与教学沙箱环境。

[![Release](https://img.shields.io/github/v/release/ProbiusOfficial/pwnbox?label=Release)](https://github.com/ProbiusOfficial/pwnbox/releases/latest)
[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
![Platform: Windows, macOS, Linux](https://img.shields.io/badge/Platform-Windows%20%7C%20macOS%20%7C%20Linux-0078D6.svg)

**无需安装 Docker。** Windows 无需配置 WSL2 / Hyper-V；Windows、macOS、Linux 的 full 包均内置便携 QEMU、真实 Linux 内核与工具链镜像，适合 PWN 入门教学和统一环境分发。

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

### 方式一：下载 full 包（离线首装推荐）

从 [Releases](https://github.com/ProbiusOfficial/pwnbox/releases/latest) 选择对应平台：

| 平台 | full 资产 |
|---|---|
| Windows amd64 | `pwnbox-full-setup-<版本>-win64.exe` |
| macOS Intel | `pwnbox-full-setup-<版本>-darwin-amd64.zip` |
| macOS Apple Silicon | `pwnbox-full-setup-<版本>-darwin-arm64.zip` |
| Linux amd64 | `pwnbox-full-setup-<版本>-linux-amd64.tar.gz` |

所有 full 包都包含桌面 app、对应宿主 runtime、平台原生便携 QEMU、amd64
kernel/initramfs 与 OCI 工具链镜像。首次安装时，应用会按构建时内嵌快照校验包内镜像的
大小与 SHA-256，启动 daemon 后自动导入；重新安装 full 时会再次导入，确保同 tag 的新镜像生效。

- Windows：运行 `.exe`，选择安装位置后按向导完成。
- macOS：解压后打开 `pwnbox.app`。瘦包要求 macOS 13+；full 的最低版本取包内原生 QEMU
  的实际 `minos`，并写入 `Info.plist`。当前包使用 ad-hoc 签名且未公证；如 Gatekeeper 拦截，到
  「系统设置 → 隐私与安全性 → 仍要打开」，或执行
  `xattr -dr com.apple.quarantine /path/to/pwnbox.app`。
- Linux：解压后运行 `pwnbox/pwnbox`。full 已含 QEMU 与启动资产，但仍需系统提供
  WebKitGTK 4.1 GUI 运行库。

### 方式二：Unix 瘦包 / Windows 按需组件

Unix 瘦包继续使用以下名字，runtime 已内置：

```text
pwnbox-<版本>-darwin-amd64.zip
pwnbox-<版本>-darwin-arm64.zip
pwnbox-<版本>-linux-amd64.tar.gz
```

瘦包可使用系统包管理器提供的 QEMU，或按应用组件页提示处理；kernel/initramfs 与工具链镜像
可在线下载或从离线包导入。Linux 瘦包同样需要系统 WebKitGTK 4.1。

Windows 也可只下载 `pwnbox.exe`，在首次向导中按需下载或导入 runtime、QEMU、kernel 与 image
四个组件。前三个就绪后可启动沙箱，image 导入后即可做题。组件版本相互独立，后续日常更新无需
重复下载未变化的组件。

> 安装目录请避开网盘同步目录（OneDrive / 坚果云等），否则每次启动都会触发大文件同步。

### 方式三：从源码构建

- 总览与 Linux：[docs/build.md](docs/build.md)
- macOS：[docs/build-macos.md](docs/build-macos.md)

沙箱固定使用 `arch: amd64` 客户机。Intel Mac 可用 HVF；Apple Silicon 上 x86-64 客户机自动
回退 TCG，能正常做题但明显更慢。macOS 数据目录位于
`~/Library/Application Support/pwnbox/data`。

## 工具链镜像

full 包已含镜像并会在首装时自动导入。瘦包或组件安装可通过以下方式取得：

- 应用内「设置 → 更新 → 工具链镜像 → 下载」
- 在「镜像」页导入已有的 `.oci.tar`，或一次性导入离线包
- 夸克网盘 <https://pan.quark.cn/s/aa30d0a30ee5>

当前镜像校验值（不一致就是文件不完整或版本不同）：

```text
SHA256  d97c8b717a755aa50f51da9a1531f5b112f2e03d0154d8a52aaa7c84bee22502
```

> 更换镜像只需要重新导入一次，安装目录与已装组件不受影响。

## 离线与便携

full 包本身就是离线首装介质。Windows 安装完成后，整个安装目录（含 `data/`）可整块拷到
U 盘，在没有网络的机器上直接运行。

- 教学分发：设置 → 更新 → **导出离线包**，把运行时 / QEMU / 内核 / 镜像打成一个 zip
- 已经拿到离线包的人：向导里点「导入离线包」，或者直接解压到对应目录
- 完全离线时设置 `PWNBOX_OFFLINE=1`，程序不会发出任何网络请求

## 校验

Release 页面附有 `SHA256SUMS.txt`（本地构建时生成于 `out/release/SHA256SUMS.txt`），
包含主程序、Unix 瘦包、各平台 full 包、镜像与组件包的哈希，下载后建议核验一次：

```powershell
Get-FileHash .\pwnbox.exe -Algorithm SHA256
```

## 仓库结构

```text
app/                  桌面端（Wails v2，Go + 原生静态 HTML/JS，见 app/README.md）
runtime/              容器运行时（Go + QEMU，管理 VM 与容器，见 runtime/README.md）
scripts/              镜像构建、打包脚本与 pwnbox_dbg 源码（见 scripts/README.md）
docs/                 使用文档、构建指南与界面截图
out/                  打包输出目录（stage / components / release / state 等）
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
