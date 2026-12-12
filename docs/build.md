# 从源码构建

Windows 安装器由 `scripts/build.py release` 组装；Linux 桌面端用 `scripts/build-linux.sh`
原生构建，macOS 用 `scripts/build-macos.sh` 构建双架构 `.app`。Release workflow 为 Windows
amd64、macOS amd64/arm64、Linux amd64 生成 schema 4 清单；macOS/Linux 同时发布瘦包与 full，
Windows 发布主程序、组件和 full 单文件安装器。`runtime` 可由 `build.py` 交叉编译；macOS
签名和 full bundle 细节见 [build-macos.md](build-macos.md)。

## 构建平台参数

`runtime` 与 `app` 子命令都接受显式的 host（运行构建命令的机器）和 target（产物平台）：

```text
--host OS/ARCH       --target OS/ARCH
--host-os OS         --host-arch ARCH
--target-os OS       --target-arch ARCH
```

OS 可取 `windows`、`linux`、`darwin`，架构可取 `amd64`、`arm64`；`runtime` 支持这三个
OS，`build.py app` 的实际构建接 `windows`/`linux`（Darwin 可 dry-run），macOS app 交给
`scripts/build-macos.sh`。
`--host` 和 `--target` 是分别成对指定 OS/arch 的简写，`--platform` 也是 `--target` 的别名。
未指定时 host 从当前机器检测；若环境中明确设置了 `GOOS`/`GOARCH`，它们作为 target
缺省值；否则 Windows host 的默认 target 仍为 `windows/amd64`，以保持旧 CLI，其他 host 默认
target 为本机平台。真实构建时显式 host 还必须与当前机器一致；`--dry-run` 可用声明的 host
预览其他构建机。无效 OS、架构或成对参数冲突会在调用 Go/Wails 前报错。

`--dry-run` 只打印经过校验的命令和环境，不检查工具、不创建 `out/`、不写产物；可在 macOS
上预览 Linux 构建：

```bash
python3 scripts/build.py runtime --target linux/arm64 --dry-run
python3 scripts/build.py app --version 0.1.3 --target linux/amd64 --dry-run
scripts/build-linux.sh 0.1.3 --arch amd64 --dry-run
```

## 依赖

| 依赖 | 版本 | 说明 |
|---|---|---|
| Go | 精确 1.27.5 | app、runtime、guest-agent 三个 `go.mod` 的语言基线均为 1.26；本地、CI 与发布构建统一校验 `toolchain go1.27.5` |
| Wails CLI | v2.17.2 | `go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.2`；Linux app 通过 Wails 链接 WebKitGTK |
| WebView2 / WebKit2GTK | 系统自带 / 4.1 | Windows 10/11 默认有；Linux 需 `libgtk-3-dev` + `libwebkit2gtk-4.1-dev`（Arch 为 `gtk3` + `webkit2gtk-4.1`） |
| QEMU | 版本化组件 | Windows 沿用现有组件包；macOS/Linux 原生组件由独立 workflow 一次性 stage、验证和发布，app release 按 `qemu-components.lock.json` 下载复用（Linux 推荐启用 KVM） |
| Python | 3.9+ | `scripts/build.py`、Linux wrapper 和镜像脚本使用；只用标准库 |

不需要 Node / npm——前端是纯静态 HTML + JS，用 `//go:embed` 打包，没有构建步骤。

## 1. 编 runtime

`runtime` 是纯 Go 构建，脚本强制 `CGO_ENABLED=0`，因此可以在任意受支持的 host 上交叉编译
Linux amd64/arm64；不需要在目标架构上启动 Wails。

```bash
# Windows 兼容 CLI（在 Windows amd64 host 上仍输出旧文件名）：
python scripts/build.py runtime                 # → out/stage/runtime_windows_amd64.exe

# Linux amd64 / arm64；host/target 写全，结果分别落在不同文件名：
python3 scripts/build.py runtime \
  --host-os linux --host-arch amd64 \
  --target-os linux --target-arch amd64
python3 scripts/build.py runtime \
  --host-os linux --host-arch amd64 \
  --target-os linux --target-arch arm64

# 也可以从 macOS 交叉编 runtime；这一步不需要 WebKitGTK：
python3 scripts/build.py runtime --target linux/arm64
```

产物命名为 `runtime_<target_os>_<target_arch>`，Windows 额外带 `.exe`：
`out/stage/runtime_linux_amd64`、`out/stage/runtime_linux_arm64`，以及兼容旧链路的
`out/stage/runtime_windows_amd64.exe`。不同 target 使用不同文件名，连续构建不会相互覆盖。

`runtime/embed/guest_agent_linux_{amd64,arm64}.zst` 是预编译的虚拟机内代理，已经提交在仓库里，
不需要重新编译。只有改动 `guest-agent/` 时才需要重做（在 Linux 或 CI 环境执行）：

```bash
cd runtime
make -j2 agent
```

该目标从独立 guest-agent module 同时构建 linux/amd64、linux/arm64，使用 `-mod=readonly`、
`-buildvcs=false`、`-trimpath` 和 `-s -w`，再压缩为 tracked `.zst`。CI 会干净重建并逐字比较，
防止源码或依赖更新后嵌入产物漂移。

## 2. 编桌面端

版本号**必须**从命令行注入 `-ldflags "-X main.appVersion=<ver>"`。源码里的默认值是
`0.1.2-dev`，带 `-dev` 后缀的构建会被更新检查判定为开发版，不要用它发版。`-s` 跳过前端构建，
因为前端是纯静态资源。

### Windows（兼容入口）

在 Windows amd64 上，旧命令和旧文件名保持不变：

```bash
python scripts/build.py app --version 0.1.3       # → out/stage/pwnbox.exe
```

`release`、`make-release.py` 和 `make-installer.py` 仍读取 `pwnbox.exe` 与
`runtime_windows_amd64.exe`，所以 Windows 组装链的资产名不变。

### Linux amd64 / arm64

Linux app 通过 Wails 的 CGO 代码链接 WebKitGTK，必须在 Linux host 上做原生构建；wrapper 会
强制传入 `webkit2_41`，并把 Wails 产物复制到带平台的 stage 名称。先在 Ubuntu/Debian 安装
依赖：

```bash
sudo apt-get update
sudo apt-get install -y libgtk-3-dev libwebkit2gtk-4.1-dev
# Wails CLI：
go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.2
```

在对应架构的 Linux 机器上执行（从仓库根目录）：

```bash
# Linux amd64 host → amd64 app + runtime
scripts/build-linux.sh 0.1.3 --arch amd64

# Linux arm64 host → arm64 app + runtime
scripts/build-linux.sh 0.1.3 --arch arm64

# 只编纯 Go runtime，可在 amd64 host 交叉得到 arm64：
scripts/build-linux.sh 0.1.3 --arch arm64 --runtime-only
```

等价且便于 CI 审计的直接入口是：

```bash
python3 scripts/build.py app --version 0.1.3 \
  --host-os linux --host-arch amd64 \
  --target-os linux --target-arch amd64
```

`build.py` 实际调用的 Wails 参数包含 `-tags webkit2_41`，并设置 `CGO_ENABLED=1`。这是
WebKitGTK 4.1 + libsoup3 的 ABI 选择，不能用默认的 4.0 标签替代。Wails app 依赖 CGO，
不能像 runtime 一样仅凭 `GOOS/GOARCH` 可靠地从 macOS/Windows 交叉编译；`host` 与
`target` 的 OS、架构必须一致。若只需另一架构的 runtime，使用 `--runtime-only` 或单独运行
`build.py runtime`。

Linux app 的 stage 产物为：

```text
out/stage/pwnbox_linux_amd64
out/stage/pwnbox_linux_arm64
```

Linux 当前不提供提权自更新。Release 保留瘦包
`pwnbox-<v>-linux-amd64.tar.gz`（app + `runtime_linux_amd64`），同时提供 full
`pwnbox-full-setup-<v>-linux-amd64.tar.gz`（另含独立组件 workflow 在 Ubuntu 22.04 原生
stage 并锁定的便携 QEMU、amd64 kernel/initramfs 与 OCI image）。两种形态都仍需系统 WebKitGTK 4.1 GUI 运行库；瘦包 QEMU
可由系统包管理器或组件流程提供。单独的 `pwnbox-runtime-*-win64.zip` 和
`pwnbox-qemu-*-win64.zip` 仍是 Windows 组件。macOS 瘦包/full 均使用 `.app.zip`，runtime
内置于 `Contents/MacOS/` 并与主程序一起签名，见 [build-macos.md](build-macos.md)。

如果不使用 Wails CLI，在已经具备 Linux CGO/WebKitGTK 环境的 Linux host 上可执行等价的 Go
命令（Wails 通常还会注入 `desktop,production` 标签）：

```bash
cd app
CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -buildvcs=false \
  -tags "desktop,production,webkit2_41" \
  -ldflags "-s -w -X main.appVersion=0.1.3" \
  -o build/bin/pwnbox .
```

## 3. 构建 initramfs

首次启动虚拟机会自动下载 Alpine 包并内存构建 initramfs，但**教学场景不要依赖这个过程**——
现场网络不可控，而且不同时间构建出的 guest-agent 版本可能不一致。

预构建：

```bash
cd runtime
go run ./cmd/runtime vm build --arch amd64
```

产物落在数据目录（默认 `<安装位置>\data/initramfs/`，开发态回退 `~/.helloctf/initramfs/`）：

```
initramfs-6.12-lts-amd64.img                 约 44 MB
initramfs-6.12-lts-amd64.img.build-version   记录了 guest_agent_sha256 与内核模块版本
```

`.build-version` 里的 `guest_agent_sha256` 必须与 `runtime/embed/guest_agent_linux_amd64`
的 sha256 一致，否则 runtime 会认为 initramfs 过期并重建。**分发时 runtime 二进制和
initramfs 必须成对提供。**

## 4. 构建工具链镜像

前提：runtime daemon 已启动，且有一台运行中的 VM，其中容器里装好了工具链
（pwntools / pwndbg / gdb / gcc-multilib）。

```bash
python scripts/build-pwn-image.py --export          # 从容器增量层导出
python scripts/build-pwn-image.py --build-archive   # 构造 OCI archive
python scripts/build-pwn-image.py --load            # 导入本地镜像库
```

产物 `pwnbox-pwn-ubuntu24.oci.tar`，约 546 MB。

往成品镜像里补预置文件（不再重启容器）：

```bash
# 1) 准备覆盖层，路径要与容器内一致
mkdir -p .tmp-overlay/opt/pwn-venv/lib/python3.12/site-packages
cp scripts/pwnbox_dbg.py .tmp-overlay/opt/pwn-venv/lib/python3.12/site-packages/

# 2) 打成新层，追加到现有镜像上
#    PWNBOX_HOME 指向任意数据目录（便携安装的 <安装位置>\data 也行），不设则用 ~/.helloctf
PWNBOX_HOME=/path/to/data python scripts/build-pwn-image.py --add-layer

# 产物 pwnbox-pwn-ubuntu24.v2.oci.tar，覆盖到 out/stage/assets/
```

层是增量叠加的：要删掉下层已有的文件，在同目录放一个空的 `.wh.<文件名>` 作为白障。

## 5. 组装分发包

所有产物统一在 `out/`（固定约定见 `scripts/paths.py`）：

```
out/
├── stage/        按平台保留 app/runtime；Windows 链还放 QEMU 与共享资产
├── components/   Windows 组件 zip + schema 4 manifest.json + bsdiff
├── bundle/       学员整包 / 离线包（本地分发，不上传）
├── release/      所有待上传资产、manifest.json、SHA256SUMS.txt
└── state/        metadata、artifacts.json、payload-<ver>.zip 等中间件
```

`out/stage/` 的二进制按 target 分名，Windows 安装器链仍读取兼容名：

```
stage/
├── pwnbox.exe                         # Windows amd64 app
├── pwnbox_linux_amd64                 # Linux amd64 app
├── pwnbox_linux_arm64                 # Linux arm64 app
├── runtime_windows_amd64.exe
├── runtime_linux_amd64
├── runtime_linux_arm64
├── LICENSE / NOTICE
├── qemu/                              # Windows 组件链
└── assets/                            # Windows full 的 boot pair + OCI image
```

这些名字可以同时存在；脚本只会重写相同 target 的文件。Unix full 在原生 job 中按
`qemu-components.lock.json` 下载组件，经 `qemu-component.py` 验证和解包后再用
`stage-qemu.py verify` 复核；`materialize-full-assets.py` 输出 `full-assets/assets/`，最后交给
`make-platform-package.py`。最终资产为：

| 平台 | 瘦包（channel `app.asset`） | full（可选 `bundles.full.asset`） |
|---|---|---|
| Windows amd64 | `pwnbox.exe` | `pwnbox-full-setup-<v>-win64.exe` |
| macOS Intel | `pwnbox-<v>-darwin-amd64.zip` | `pwnbox-full-setup-<v>-darwin-amd64.zip` |
| macOS Apple Silicon | `pwnbox-<v>-darwin-arm64.zip` | `pwnbox-full-setup-<v>-darwin-arm64.zip` |
| Linux amd64 | `pwnbox-<v>-linux-amd64.tar.gz` | `pwnbox-full-setup-<v>-linux-amd64.tar.gz` |

所有 full 都含 app、对应 runtime、平台原生便携 QEMU、amd64 kernel/initramfs 与 OCI image。
Unix 瘦包也内置 runtime；QEMU 可由系统包管理器或组件流程提供。Linux 两种包都依赖系统
WebKitGTK 4.1 GUI 运行库。

首次运行 full 时，向导完成目录选择、文件释放和 daemon 启动，并按构建时内嵌 schema 4 快照
中当前 channel 的 `image.files[0]` 校验包内 OCI image；校验通过后自动导入。重新安装 full
时会再次导入，确保同 tag 的新镜像生效。

**打 Windows 单文件 full 安装器**：

```bash
python scripts/build.py release 0.1.3 --build
# 只要安装器：python scripts/make-installer.py --version 0.1.3
```

payload 按 Windows channel 的 manifest 精确选择 app、runtime、QEMU、kernel/initramfs 与镜像，
直接从 `out/stage` 流式打进 exe；中间只产生一个 `out/state/payload-<ver>.zip`，打完即删。

**打学员分发包 zip**：

```bash
python scripts/build.py bundle 0.1.3       # → out/bundle/pwnbox-sandbox-win64.zip
python scripts/build.py bundle 0.1.3 --offline   # → 离线一键包
```

装完产物用 `out/release/SHA256SUMS.txt` 校验；`out/state/artifacts.json` 是上传索引。

**便携 QEMU 的注意点**：QEMU 不认相对 exe 的固件目录，会去找编译期前缀。
所以 `runtime` 启动 QEMU 时会主动探测 `<bin>/../share/qemu` 并追加 `-L`。
缺了这一步会报 `could not load PC BIOS 'bios-256k.bin'`。

## 6. 验证清单

Windows full 可手动检查包内 QEMU、镜像导入和工具链：

```bash
# runtime 能识别包内 QEMU
PWNBOX_QEMU_DIR=<包>/qemu/bin ./runtime_windows_amd64.exe daemon start
curl -H "Authorization: Bearer <token>" http://127.0.0.1:19735/v1/health
# 期望 QEMU status=ok，且路径指向包内

# 镜像能导入
curl -X POST -H "Authorization: Bearer <token>" \
  "http://127.0.0.1:19735/v1/images/load?tag=pwnbox%2Fpwn:ubuntu24" \
  --data-binary @pwnbox-pwn-ubuntu24.oci.tar

# 容器里工具链完整
python3 -c "import pwn; print(pwn.__version__)"
gdb -q -batch -ex "pi print('pwndbg ok')"
```

Release workflow 还会解包每个 Unix full，逐文件核对平台 fragment 中的 QEMU、kernel/image
size/SHA-256，并执行包内 `qemu-system-x86_64 --version` 与 `qemu-img --version`。

## 7. 发版：schema 4 channel、瘦包与 full

schema 4 的每个 channel 中，`app.asset` 始终指向该平台的瘦包/主程序；macOS 与 Linux channel
另用可选 `bundles.full` 描述 full 资产。顶层 `app` 与 `components` 继续镜像
`channels["windows-amd64"]`，供旧客户端读取。Unix channel 的 runtime 为 bundled，瘦包 QEMU
使用 system provider；full 内的 bundled QEMU 逐文件契约由平台 fragment 与整包 SHA-256 校验。
kernel/image 与 Windows 共享同一锁定组件节点。

Windows 的在线按需安装仍使用「主程序 + 四个独立组件」：

| 资产 | 体积 | 变动频率 | 装到哪 |
|---|---|---|---|
| `pwnbox.exe` | 13 MB | 每次改动 | 安装目录 |
| `pwnbox-runtime-<v>-win64.zip` | 16 MB | 偶尔 | 安装目录 |
| `pwnbox-qemu-<v>-win64.zip` | 约 53 MB | 极少 | `data/qemu`（已去除重复固件） |
| `pwnbox-kernel-<v>.zip` | 55 MB | 极少 | `data/initramfs` `data/kernels` |
| `pwnbox-pwn-ubuntu24.oci.tar` | 546 MB | 换环境时 | `data/incoming` 后导入 |
| `manifest.json` | 几 KB | 每次 | — |

**版本解耦与复用锁**：`scripts/components.json` 维护组件版本，组件内容变了才升版本号。
app 版本与组件版本互不牵连。Unix full 从上一稳定版下载快照锁定的 kernel/image，并按 snapshot
中的资产名、size 和 SHA-256 复核；最终 channel fragment 还必须等于已评审的内嵌组件锁。

### 发版（Windows amd64）

```bash
# 在 Windows amd64 host 上一条命令：编 runtime + app、组件、清单、补丁、安装器、校验清单
python scripts/build.py release 0.1.3 --build \
    --from 0.1.2 --from-exe out/state/old-0.1.2-pwnbox.exe
```

`release --build` 有意固定使用 Windows/amd64 的 `pwnbox.exe` 与
`runtime_windows_amd64.exe`，因为现有组件、补丁和安装器脚本的兼容契约仍是 Windows；Linux
源码构建请使用上面的 `scripts/build-linux.sh`，不要把 Linux stage 文件直接传给 Windows 安装器。

Windows 本地链产物：

- `out/components/`：4 个组件包 + `manifest.json`（内容没变就复用上次的包，只重算 app 节点与补丁）
- `out/release/`：`pwnbox.exe`、`manifest.json`、含镜像的
  `pwnbox-full-setup-0.1.3-win64.exe`、`SHA256SUMS.txt`
- `out/state/artifacts.json`：上传索引（唯一的上传清单）

完整 Release workflow 还会把三个 Unix channel 的瘦包/full 和 `bundles.full` 元数据汇入同一
清单与上传索引。

`make-release.py` 仍可单独跑，参数与上面一致（`--version` / `--from` / `--from-exe` / `--only app` / `--force`）。
安装器中间件（`out/state/payload-<ver>.zip`）构建完自动删除，`build.py clean` 可再清一次。

Release 资产名不能改，客户端按固定规则拼 URL：

```
https://github.com/ProbiusOfficial/pwnbox/releases/latest/download/manifest.json
https://github.com/ProbiusOfficial/pwnbox/releases/latest/download/<asset>
```

### 客户端怎么工作

**应用更新**（设置 → 更新）：客户端按宿主 channel 读取 `app.asset`。Windows 有匹配 `from`
的补丁时只下 `.bsdiff`，否则更新 `pwnbox.exe`，校验 SHA-256 后原子替换并重启；旧 `.old`
要等新版本活满 20 秒才删，启动即崩还能回滚。macOS/Linux 的 `app.asset` 指向瘦包，当前
`updateMode` 为 `manual`，提示用户替换整包；`bundles.full` 是独立的完整包入口。

**组件安装**（首次向导 / 设置页组件区）：逐组件下载 → 校验 → 解压 → **逐个文件复核 sha256**
→ 写 `data/run/components.json` 登记。状态判定以「文件在不在 + 版本号」为准，
尺寸/哈希只用来提示「文件与官方包不同」，不据此判未安装（避免换机器重编后误报）。

**安全边界**：清单里所有路径都过 `safeJoin`（拒绝 `..`、绝对路径、盘符），
下载客户端禁止 https→http 降级、限制重定向次数、连接 2 分钟无数据即放弃。

**离线**：`PWNBOX_OFFLINE=1` 不发出任何网络请求，只用本地缓存清单；
镜像与 QEMU 也可通过「设置 → 导出离线包」整包带走。

本地联调把 `PWNBOX_UPDATE_URL` 指到自建 http 服务即可：

```bash
python -m http.server 8080 --directory out/components
set PWNBOX_UPDATE_URL=http://127.0.0.1:8080/manifest.json
```
