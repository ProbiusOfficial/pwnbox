# 从源码构建

官方分发包与安装器面向 Windows，Linux 可直接从源码构建 `runtime` 与 `app`（macOS 同理，`runtime` 本身跨平台）。

## 依赖

| 依赖 | 版本 | 说明 |
|---|---|---|
| Go | 1.25+ | runtime 与 app 都需要 |
| Wails CLI | v2 | `go install github.com/wailsapp/wails/v2/cmd/wails@latest`（Linux 也可直接 `go build`） |
| WebView2 / WebKit2GTK | 系统自带 / 4.1 | Windows 10/11 默认有；Linux 需 `libgtk-3-dev` + `libwebkit2gtk-4.1-dev`（Arch 为 `gtk3` + `webkit2gtk-4.1`） |
| QEMU | 10.x | 开发时可装系统版（Linux 推荐启用 KVM）；分发时用便携版 |
| Python | 3.9+ | 只有 `scripts/build-pwn-image.py` 用 |

不需要 Node / npm——前端是纯静态 HTML + JS，用 `//go:embed` 打包，没有构建步骤。

## 1. 编 runtime

```bash
cd runtime
# Windows amd64：
go build -ldflags="-s -w" -o runtime_windows_amd64.exe ./cmd/runtime
# Linux（按本机架构直接编 runtime，复用仓库内预编译的 guest_agent_*.zst）：
go build -ldflags="-s -w" -o runtime_linux_amd64 ./cmd/runtime
```

`embed/guest_agent_linux_{amd64,arm64}.zst` 是预编译的虚拟机内代理，已经提交在仓库里，
不需要重新编译。只有改动 `guest-agent/` 时才需要重做：

```bash
cd runtime
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o embed/guest_agent_linux_amd64 ./guest-agent
go run ./cmd/embedcompress -in embed/guest_agent_linux_amd64 -out embed/guest_agent_linux_amd64.zst
```

## 2. 编桌面端

```bash
cd app
# Windows：
wails build -clean -s -o pwnbox.exe -ldflags "-X main.appVersion=0.1.1"
# Linux（WebKit2GTK 4.1）：
wails build -clean -s -tags webkit2_41 -o pwnbox -ldflags "-X main.appVersion=0.1.1"
# 或者不装 wails CLI 直接 go build：
go build -tags "desktop,production,webkit2_41" -ldflags "-s -w -X main.appVersion=0.1.1" -o build/bin/pwnbox .
```

版本号**必须**从命令行注入 `-ldflags "-X main.appVersion=<ver>"`。源码里的默认值是
`0.1.0-dev`，带 `-dev` 后缀的构建会被更新检查判定为开发版，不要用它发版。

`-s` 跳过前端构建（前端没有构建流程）。**Windows / 无标签 `go build` 必须用 `wails build` 或显式传 `-tags "desktop,production"`**，
否则直接 `go build` 出来的二进制启动会弹
`Wails applications will not build without the correct build tags`。

产物在 `app/build/bin/pwnbox.exe`（Linux 下为 `app/build/bin/pwnbox`；暂不提供 Linux 离线安装器与提权自更新）。
Linux 首次启动向导会自动识别本机 `runtime` 与系统 QEMU，可直接在线下载跨平台的启动内核与工具链镜像。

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

# 产物 pwnbox-pwn-ubuntu24.v2.oci.tar，覆盖到 dist/pwnbox-sandbox/assets/
```

层是增量叠加的：要删掉下层已有的文件，在同目录放一个空的 `.wh.<文件名>` 作为白障。

## 5. 组装分发包

目录结构（`dist/pwnbox-sandbox/`）：

```
pwnbox-sandbox/
├── pwnbox.exe
├── runtime_windows_amd64.exe
├── 使用说明.txt
├── LICENSE
├── NOTICE
├── qemu/
│   ├── bin/      qemu-system-x86_64.exe + qemu-img.exe + *.dll
│   └── share/qemu/  bios-256k.bin 等固件
└── assets/
    ├── initramfs-6.12-lts-amd64.img
    ├── initramfs-6.12-lts-amd64.img.build-version
    ├── vmlinuz-6.12-lts-amd64
    ├── vmlinuz-6.12-lts.info
    └── pwnbox-pwn-ubuntu24.oci.tar
```

首次运行的准备工作全部由应用向导完成（选安装位置/数据目录 → 释放文件 → 导入镜像）。
向导检测到 `assets\*.oci.tar` 时会直接给出「使用内置镜像」按钮，
学员不用去文件对话框里翻目录。

**打单文件安装器**（不含 545 MB 镜像）：

```bash
python scripts/make-installer.py           # → dist/pwnbox-full-setup-0.1.1-win64.exe
```

**打学员分发包 zip**：

```bash
python scripts/make-package.py             # → dist/pwnbox-sandbox-win64.zip
```

两个脚本都是"覆盖写 + 白名单剔除残留"，不做整树删除（部分机器的删除保护会拦
批量递归删除）。装完产物可以用 `dist/SHA256SUMS.txt` 里的 hash 校验。

**便携 QEMU 的注意点**：QEMU 不认相对 exe 的固件目录，会去找编译期前缀。
所以 `runtime` 启动 QEMU 时会主动探测 `<bin>/../share/qemu` 并追加 `-L`。
缺了这一步会报 `could not load PC BIOS 'bios-256k.bin'`。

## 6. 验证清单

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

## 7. 发版：主程序与组件分开

分发结构是「一个主程序 + 四个独立组件」，不再用一个 685 MB 的包：

| 资产 | 体积 | 变动频率 | 装到哪 |
|---|---|---|---|
| `pwnbox.exe` | 13 MB | 每次改动 | 安装目录 |
| `pwnbox-runtime-<v>-win64.zip` | 16 MB | 偶尔 | 安装目录 |
| `pwnbox-qemu-<v>-win64.zip` | 63 MB | 极少 | `data/qemu` |
| `pwnbox-kernel-<v>.zip` | 55 MB | 极少 | `data/initramfs` `data/kernels` |
| `pwnbox-pwn-ubuntu24.oci.tar` | 546 MB | 换环境时 | `data/incoming` 后导入 |
| `manifest.json` | 几 KB | 每次 | — |

**版本解耦**：`scripts/components.json` 维护组件版本，组件内容变了才升版本号。
app 版本与组件版本互不牵连——换 QEMU 不必让 pwnbox 版本号跟着涨。

### 发版

```bash
cd app
wails build -clean -s -o pwnbox.exe -ldflags "-X main.appVersion=0.1.1"
cp build/bin/pwnbox.exe ../dist/pwnbox-sandbox/

cd ..
python scripts/make-release.py --version 0.1.1 \
    --from 0.1.0 --from-exe dist/old-0.1.0-pwnbox.exe
```

产物在 `dist/components/`：4 个组件包 + `manifest.json`。

- 组件内容与 `components.json` 版本都没变 → **复用上次的包**，只重算 app 节点与补丁
- `--only app` 完全跳过组件
- `--force` 强制重打

Release 资产名不能改，客户端按固定规则拼 URL：

```
https://github.com/ProbiusOfficial/pwnbox/releases/latest/download/manifest.json
https://github.com/ProbiusOfficial/pwnbox/releases/latest/download/<asset>
```

### 客户端怎么工作

**主程序更新**（设置 → 更新）：比对 `app.version`，有匹配 `from` 的补丁就只下 `.bsdiff`
（通常 1 MB 以内），否则下完整 `pwnbox.exe`（13 MB）。校验 sha256 → 旧 exe 改名 `.old`
→ 落新文件 → 重启（新进程带 `--after-update=<pid>`，等旧进程退出再初始化）。
旧 `.old` 要等新版本活满 20 秒才删，启动即崩还能回滚。

**组件安装**（首次向导 / 设置页组件区）：逐组件下载 → 校验 → 解压 → **逐个文件复核 sha256**
→ 写 `data/run/components.json` 登记。状态判定只看"文件在不在、大小对不对"，
避免每次启动哈希 170 MB 的 qemu。

**安全边界**：清单里所有路径都过 `safeJoin`（拒绝 `..`、绝对路径、盘符），
下载客户端禁止 https→http 降级、限制重定向次数、连接 2 分钟无数据即放弃。

**离线**：`PWNBOX_OFFLINE=1` 不发出任何网络请求，只用本地缓存清单；
镜像与 QEMU 也可通过「设置 → 导出离线包」整包带走。

本地联调把 `PWNBOX_UPDATE_URL` 指到自建 http 服务即可：

```bash
python -m http.server 8080 --directory dist/components
set PWNBOX_UPDATE_URL=http://127.0.0.1:8080/manifest.json
```
