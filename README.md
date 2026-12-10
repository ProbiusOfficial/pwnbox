# pwnbox

便携的 PWN 练习环境，让 PWN 入门教学更方便。

源码与问题反馈：**<https://github.com/ProbiusOfficial/pwnbox>**

Windows 上开箱即用，不装 Docker、不装 WSL。整个目录拷进 U 盘，到任何一台机器上双击就能做题。

## 界面

![主界面](docs/screenshot-main.png)

左边是文件树，右边是终端和编辑器，可以自由左右/上下分屏。

## 和传统 PWN 环境一样

pwnbox 里的容器就是一个标准 Ubuntu 24.04，你在 Docker 里怎么用，在这里就怎么用。

**保护检查**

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

`checksec`、`pwn checksec` 都在 PATH 里，不用先 source 环境。

**查找 gadget**

![ROPgadget](docs/screenshot-ropgadget.png)

```bash
$ ROPgadget --binary ./pwn2 | grep "pop rdi"
0x0000000000401656 : pop rdi ; ret
```

**pwndbg 联动调试**

![pwndbg](docs/screenshot-pwndbg.png)

`pwnbox_dbg` 把 gdb 直接开在右边的分屏里，脚本和调试器同屏可见——这才是教栈溢出最需要的东西。
它是镜像里预装的模块（`/opt/pwn-venv/lib/python3.12/site-packages`），直接 `import` 就能用，不会在你的工作目录里留文件。

```python
from pwn import *
import pwnbox_dbg

p = process('./pwn2')
pwnbox_dbg.attach_proc(p, gdbscript='b *0x401699\nc')
```

右边立刻出现 pwndbg，断点、寄存器、栈布局、泄漏的栈上数据全在同一屏。

**写脚本、跑脚本**

![编辑器](docs/screenshot-editor.png)

右侧编辑器内置语法高亮，`Ctrl+Enter` 直接在当前容器里运行。`python3` 就是带 pwntools 的那个 python3，不用 `python3 -m pip` 折腾。

## 内置工具链

| 工具 | 说明 |
|---|---|
| pwntools | `/opt/pwn-venv`，`python3` 默认指向它 |
| pwndbg | `/opt/pwndbg`，`gdb` 默认加载 |
| gdb | 16.3，带 `.gdbinit` |
| gcc / g++ | 支持 `-m32`（multilib） |
| ROPgadget / ropper | 已装，PATH 可用 |
| checksec | 已装 |
| python3 | 3.12 + pwntools |
| vim / tmux / git / strings | 常规工具齐全 |

## 为什么不用 Docker

| | Docker Desktop | pwnbox |
|---|---|---|
| Windows 依赖 | WSL2 或 Hyper-V | 只依赖 QEMU（已内置） |
| 内核 | WSL2 的微软内核，行为和真实 Linux 有差异 | 真 Linux 内核，可自选版本 |
| 便携 | 需要安装、需要管理员 | 解压即用，U 盘拷走 |
| 教学场景 | 学员环境装不齐，一半时间在修环境 | 统一分发，打开就能跟着做 |

## 快速开始

### 方式一：只下主程序（推荐）

1. 下载 `pwnbox.exe` —— **约 13 MB**
   —— <https://github.com/ProbiusOfficial/pwnbox/releases/latest>
2. 双击运行，向导里选安装位置 → 「下一步」
3. 向导会列出所需的四个组件，点「下载」即可：

   | 组件 | 体积 | 说明 |
   |---|---|---|
   | 运行时 | 16 MB | 本地服务，**装完才能进主界面** |
   | QEMU 虚拟机体 | 63 MB | 起虚拟机 |
   | 启动内核 | 55 MB | vmlinuz + initramfs |
   | 工具链镜像 | 546 MB | pwntools / pwndbg / gdb，可以稍后再装 |

4. 前三个就绪后就能进沙箱；镜像装完才能做题，首次启动解包约 1 分钟。

之后的小更新完全不用重新下载这些：**设置 → 更新 → 检查更新**，改界面的改动走差分补丁，
通常 **1 MB 以内**，装完自动重启。

### 方式二：全量安装器（没网 / 要装到自选目录）

1. 下载 `pwnbox-full-setup-0.1.1-win64.exe`（约 152 MB）—— 自带运行时、QEMU 与内核
2. 双击 → 选安装位置 → 「开始安装」
3. 镜像仍需单独准备（见下方），装完导入一次即可

适合机房、教学批量分发，或目标机器网络不稳的场景。

### 方式三：从源码构建

见 [docs/build.md](docs/build.md)。

## 工具链镜像

镜像约 546 MB，三种拿到它的方式：

- 应用内「设置 → 更新 → 工具链镜像 → 下载」
- 已有的 `.oci.tar` 直接拖进「镜像」页，或用「导入离线包」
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

`dist/SHA256SUMS.txt` 里是每个产物的哈希（全量安装器、镜像、组件包）。
Release 页面也会贴上当次发布的哈希，下载后建议核一次：

```powershell
Get-FileHash .\pwnbox.exe -Algorithm SHA256
```

## 仓库结构

```
app/                  桌面端（Wails，Go + 原生 JS）
runtime/              容器运行时（Go + QEMU，管 VM 与容器）
dist/                 打包产物（分发包目录、安装器、zip）
docs/                 文档与截图
scripts/              打包、镜像构建脚本 + pwnbox_dbg 源码（见 scripts/README.md）
```

## 文档

- [最佳实践](docs/best-practices.md) —— 从 checksec 到 pwndbg 联动，一个完整流程
- [构建说明](docs/build.md) —— 从源码到可分发包
- [AI 接管](docs/AI-RAW-PROMPT.md) —— 把终端交给 AI 操作的提示词

## 许可

GNU Affero General Public License v3.0，全文见 [LICENSE](LICENSE)。

**商业授权**：如果你的组织不允许 AGPL 代码进入产品线，或需要闭源分发、免于开源义务，可联系作者取得商业许可，条款另行商定。

容器底座的思路与实现参考了 [pvm](https://github.com/huangzheng2016/pvm)（MIT），详见 [NOTICE](NOTICE)。
