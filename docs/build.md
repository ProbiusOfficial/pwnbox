# 从源码构建

只做 Windows 版本，其他平台原理相同（`runtime` 是跨平台的）。

## 依赖

| 依赖 | 版本 | 说明 |
|---|---|---|
| Go | 1.25+ | runtime 与 app 都需要 |
| Wails CLI | v2 | `go install github.com/wailsapp/wails/v2/cmd/wails@latest` |
| WebView2 | 系统自带 | Windows 10/11 默认有 |
| QEMU | 10.x | 开发时可装系统版；分发时用便携版 |
| Python | 3.9+ | 只有 `scripts/build-pwn-image.py` 用 |

不需要 Node / npm——前端是纯静态 HTML + JS，用 `//go:embed` 打包，没有构建步骤。

## 1. 编 runtime

```bash
cd runtime
go build -ldflags="-s -w" -o runtime_windows_amd64.exe ./cmd/runtime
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
wails build -clean -s -o pwnbox.exe
```

`-s` 跳过前端构建（前端没有构建流程）。**必须用 `wails build`**，
直接 `go build` 出来的二进制启动会弹
`Wails applications will not build without the correct build tags`。

产物在 `app/build/bin/pwnbox.exe`。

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
python scripts/make-installer.py           # → dist/pwnbox-setup-0.1.0-win64.exe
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
