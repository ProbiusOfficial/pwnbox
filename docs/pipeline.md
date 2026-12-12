# pwnbox 构建 / 发布 / 更新 全链路

> 本文按当前仓库脚本与 Release workflow 整理。正式矩阵包含 Windows amd64、macOS
> amd64/arm64、Linux amd64；Unix 同时构建瘦包与 full。
> 涉及文件：`runtime/`、`app/`、`scripts/*.py`、`.github/workflows/{ci,release}.yml`。

---

## 0. 一图看懂

```
                              ┌─ Windows：app/runtime + 4 组件 ─► full .exe
源码 ─► reusable CI ─► 原生矩阵 ├─ macOS Intel/arm64：瘦 .app.zip ─► full .app.zip
                              └─ Linux amd64：瘦 tar.gz ─────────► full tar.gz
                                                    │
                    stage-qemu.py ─────────────────┤
                    platform-components.py ────────┤  原生 QEMU + 锁定 kernel/image
                    materialize-full-assets.py ────┘
                                                    ▼
                                  Windows 汇总 job：验证上一版组件、合并 schema 4
                                  channels + 可选 bundles.full + embedded snapshot
                                                    ▼
                         out/release/：全部 app、瘦包、full、组件、manifest、SHA256SUMS
                                                    ▼
                              verified draft ──读回 size/digest/资产集合──► latest
                                                    ▼
客户端：按 channel 读取 app.asset；Windows 原地更新，Unix 手动整包更新；
        full 首装按内嵌 snapshot 校验 OCI image 并自动导入
```

所有 full 的固定内容包括 app、对应 runtime、平台原生便携 QEMU、amd64 kernel/initramfs 与 OCI
工具链镜像。

---

## 1. 目录与文件树

### 1.1 目录角色

| 路径 | 作用 |
|---|---|
| `app/` | 桌面端（Wails v2 + Go），内嵌 `frontend/` 与 `manifest_snapshot.json` |
| `runtime/` | 本地守护服务（Go），负责 VM / 容器 / exec / 文件接口 |
| `runtime/guest-agent/` | 虚拟机内代理，预编译成 `embed/*.zst` 提交进仓库 |
| `scripts/` | 构建、打包、发布、校验脚本（Python） |
| `out/stage/` | 按 target 分名的 app/runtime 组装区；Windows 组件链还放 `qemu/` 与 `assets/` |
| `out/components/` | Windows 组件 zip、schema 4 `manifest.json`、差分补丁 |
| `out/bundle/` | 学员整包 / 离线包（本地分发，不由 Release workflow 上传） |
| `out/release/` | **唯一上传出口**：主程序、Unix 瘦包、四平台 full、组件、清单、`SHA256SUMS.txt` |
| `out/state/` | 缓存、平台 metadata 与中间件：`artifacts.json`、`payload-*.zip` 等 |
| `docs/` | 构建与运维文档 |

### 1.2 仓库文件树（源码与脚本）

```
pwnbox/
├── app/                              桌面端（Wails v2 + Go）
│   ├── main.go                       入口；//go:embed all:frontend/src
│   ├── app.go                        App 方法、EnvStatus、runtimePath、daemon 拉起
│   ├── components.go                 清单 / 状态 / 安装 / 导入
│   ├── fetch.go                      下载（断点续传、多源回退、sha256）
│   ├── update.go                     CheckUpdate / ApplyUpdate / installDir
│   ├── update_windows.go             replaceExe、只读目录提权更新
│   ├── paths.go                      安装目录 / 数据目录 / settings 解析
│   ├── payload.go                    单文件安装器自解包
│   ├── bspatch.go                    bsdiff 应用
│   ├── vmadmin.go                    QEMU / VM 管理接口
│   ├── uninstall_windows.go          卸载
│   ├── manifest_snapshot.json        组件快照（make-release 生成，go:embed）
│   ├── frontend/src/                 纯静态前端（HTML/CSS/JS，无构建步骤）
│   ├── frontend/wailsjs/             绑定生成物（wails 自动写，别手改）
│   └── build/bin/pwnbox.exe          wails build 产物
├── runtime/                          本地守护服务（Go）
│   ├── cmd/runtime/                  主程序：daemon start、vm build、image load…
│   ├── cmd/embedcompress/            guest-agent → .zst
│   ├── cmd/prebuild-assets/          initramfs / 内核预构建
│   ├── cmd/export-layer/             镜像层导出（build-pwn-image 用）
│   ├── pkg/{vm,container,image,network,registry,paths,portutil,…}
│   ├── guest-agent/                  虚拟机内代理（Linux 静态）
│   ├── embed/*.zst                   预编译 guest-agent（提交进仓库）
│   ├── Makefile                      build / all / release(UPX)
│   └── runtime_windows_amd64.exe     go build 产物
├── scripts/                          构建 / 发布 / 校验（Python 3.12）
│   ├── paths.py                      固定 out/ 目录约定
│   ├── build.py                      Windows 本地入口：runtime/app/release/bundle/publish/...
│   ├── components.json               Windows 组件版本来源（runtime/qemu/kernel/image）
│   ├── qemu-components.lock.json     三平台原生 QEMU 组件总锁
│   ├── make-release.py               Windows 组件 + schema 4 manifest + bsdiff
│   ├── make-installer.py             Windows full 单文件安装器（manifest 精确 payload）
│   ├── stage-qemu.py                 原生 runner 上的 QEMU producer/verifier
│   ├── qemu-component.py             平台 QEMU 确定性打包、验证、解包与总锁
│   ├── platform-components.py        QEMU metadata + reviewed snapshot → Unix fragment
│   ├── materialize-full-assets.py    锁定 kernel/image → full assets + metadata
│   ├── make-platform-package.py      Unix 瘦包 / full 确定性 ZIP 或 tar.gz
│   ├── make-package.py               学员全量 zip → out/bundle
│   ├── make-offline.py               离线一键包 → out/bundle
│   ├── gen-sums.py                   遍历所有 channel 引用生成 sums + artifacts index
│   ├── upload-release.py             按索引发布（可重复运行）
│   └── build-pwn-image.py            构建 pwnbox/pwn:ubuntu24 镜像
├── out/                              全部产物（不进 git）
│   ├── stage/                        按 target 分名的 app/runtime；Windows qemu/assets
│   ├── qemu-payload/                 Unix job 的便携 QEMU 临时输出
│   ├── full-assets/assets/           已验证的 amd64 boot pair + 唯一 OCI image
│   ├── platform-meta/                QEMU、fragment、assets metadata
│   ├── components/
│   │   ├── manifest.json             schema 4，顶层 Windows 兼容镜像
│   │   ├── pwnbox-{runtime,qemu,kernel}-*.zip
│   │   └── pwnbox-<from>-to-<to>-win64.bsdiff
│   ├── bundle/                       学员整包 / 离线包（不上传）
│   ├── release/                      精确上传集合
│   │   ├── pwnbox.exe
│   │   ├── pwnbox-<ver>-darwin-*.zip
│   │   ├── pwnbox-<ver>-linux-amd64.tar.gz
│   │   ├── pwnbox-full-setup-<ver>-win64.exe
│   │   ├── pwnbox-full-setup-<ver>-darwin-*.zip
│   │   ├── pwnbox-full-setup-<ver>-linux-amd64.tar.gz
│   │   ├── manifest.json
│   │   └── SHA256SUMS.txt
│   └── state/                        caches、metadata、artifacts.json、临时 payload
├── docs/                             构建 / 流程 / 路径审计
└── .github/workflows/{ci,release}.yml
```

### 1.3 客户端运行态

```
<安装位置>                            默认 %USERPROFILE%\.helloctf\pwnbox
├── pwnbox.exe
├── runtime_windows_amd64.exe
├── pwnbox-settings.json              {dataDir, installDir, runtimePath?}
└── data\                             数据目录（可自定义）
    ├── initramfs\                    initramfs-<kver>-amd64.img
    ├── kernels\                      vmlinuz-<kver>-amd64 / current
    ├── images\                       镜像 manifest 与 blob
    ├── incoming\                     落地的 .oci.tar
    ├── qemu\                         组件 target=data 时解到这里
    └── run\
        ├── manifest.json             联网拿到的清单缓存
        ├── components.json           本地登记：version / sha256 / installed
        ├── app.log                   清单加载失败等故障
        ├── admin.token               daemon 鉴权
        └── downloads\                组件包下载缓存（.part 支持续传）
```

### 1.4 谁生成谁（别手改的一列）

| 产物 | 生成者 | 能手改吗 |
|---|---|---|
| `out/stage/pwnbox.exe` | `build.py app`（wails） | 否，改代码重编 |
| `out/stage/runtime_windows_amd64.exe` | `build.py runtime`（go build） | 否 |
| `out/components/*.zip`、`manifest.json` | `make-release.py` | 否 |
| `out/components/*.bsdiff` | `make-release.py --from … --from-exe …` | 否 |
| `out/state/.release-state.json` | `make-release.py` | 否（删掉 = 强制重打所有组件） |
| `app/manifest_snapshot.json` | `make-release.py` + Release 汇总 channel components | 否（会 embed 进 app） |
| `out/release/pwnbox.exe`、`manifest.json` | `make-release.py` / 汇总 job | 否 |
| `out/release/pwnbox-full-setup-*.exe` | `make-installer.py` | 否 |
| `out/platform-meta/qemu-*.json` | `stage-qemu.py` | 否 |
| `out/platform-meta/components-*.json` | `platform-components.py` | 否 |
| `out/full-assets/` 与 assets metadata | `materialize-full-assets.py` | 否 |
| Unix 瘦包/full | `make-platform-package.py` | 否 |
| `out/release/SHA256SUMS.txt`、`out/state/artifacts.json` | `gen-sums.py` | 否 |
| `out/bundle/*.zip` | `make-package.py` / `make-offline.py` | 否 |
| Release 资产 | workflow verified draft；手动链走 `upload-release.py` | 否 |

### 1.5 改了哪一层 → 入口

| 改动 | 入口 |
|---|---|
| Windows app/runtime/组件 | `python scripts/build.py release X --build`；组件内容没变则复用 |
| Windows runtime/QEMU/kernel/image 内容 | 先升 `components.json` 对应版本，再运行 Windows release 链 |
| Unix 平台 app | push tag 触发 workflow；macOS/Linux 原生 job 自动出 slim + full |
| Unix full QEMU | 原生 runner 上由 `stage-qemu.py` 生成，不能从另一 OS 交叉拼装 |
| shared kernel/image | workflow 从 reviewed snapshot 取名字、从上一稳定版下载并按 SHA-256 锁定 |
| 出 Windows 补丁 | `python scripts/build.py release X --from Y --from-exe out/state/old-pwnbox.exe` |
| 本地离线学员包 | `python scripts/build.py bundle X --offline`（不碰 Release） |
| 手动上传既有精确索引 | `python scripts/build.py publish X` |

---

## 2. 构建流程（本地）

本节命令是 Windows 本地 release 链；macOS/Linux slim/full 需要对应原生 runner，见第 3 节。

### 2.1 编 runtime

```bash
python scripts/build.py runtime
# 等价手写：
# cd runtime && CGO_ENABLED=0 go build -mod=readonly -buildvcs=false \
#   -ldflags="-s -w" -trimpath -o ../out/stage/runtime_windows_amd64.exe ./cmd/runtime
```

- 产物直接落 `out/stage/`，源码树不留副本。
- `make build` / `make all` / `make release`（UPX）仍是 runtime 目录里的手动入口。

### 2.2 编桌面端

```bash
python scripts/build.py app --version 0.1.3
# 等价手写：
# cd app && wails build -clean -s -o pwnbox.exe -ldflags "-X main.appVersion=0.1.3"
# cp build/bin/pwnbox.exe ../out/stage/
```

- 必须 `wails build`（`go build` 缺 build tag 会直接弹错）。
- 版本号必须从 `-ldflags` 注入；源码默认 `0.1.0-dev` 会被判成开发版。
- 复制的活儿由脚本做，顺手删掉 `app/` 下的旧 exe 副本。

### 2.3 归位（已自动化）

`build.py app` / `build.py runtime` 直接把产物写进 `out/stage`，**不再需要手工 `cp`**。
以前文档只写了 app 的 `cp`，runtime 靠人记，是「本地包与清单对不上」的来源之一。

### 2.4 启动资产（initramfs / 内核）

```bash
cd runtime
go run ./cmd/runtime vm build --arch amd64
# 产物覆盖到 out/stage/assets/
```

### 2.5 工具链镜像（full 必需）

```bash
python scripts/build-pwn-image.py --load
# pwnbox-pwn-ubuntu24.v2.oci.tar → out/stage/assets/
```

### 2.6 组包

| 命令 | 产物 | 用途 |
|---|---|---|
| `python scripts/build.py release X [--from Y --from-exe out/state/old-pwnbox.exe]` | `out/components/*`、`out/release/*` | 一条链：组件 + 清单 + 补丁 + 安装器 + 校验清单 |
| `python scripts/build.py bundle X` | `out/bundle/pwnbox-sandbox-win64.zip` | 学员整包（本地/离线，不上传） |
| `python scripts/build.py bundle X --offline` | `out/bundle/pwnbox-offline-X-win64.zip` | 离线一键包（从 components 复制） |
| `python scripts/build.py publish X` | Release 资产 | 只读 `out/release` + `artifacts.json` |

> 底层脚本仍可单独调用（`make-release.py` / `make-installer.py` / `gen-sums.py`），
> 路径统一由 `scripts/paths.py` 提供，默认 `out/`，`PWNBOX_OUT` 可改根目录。

---

## 3. 发布流程

### 3.1 CI 发布（推荐）：push tag `v*` 或手动 dispatch

`.github/workflows/release.yml`：

1. **独立 QEMU 组件**：组件 workflow 在 `macos-15-intel`、`macos-latest`、`ubuntu-22.04`
   原生 runner 上一次性 stage、验证、确定性打包、attest 并发布；总锁提交到仓库。
2. **原生矩阵**：app release 的 macOS/Linux job 按总锁下载组件，安全解包并再次执行原生验证，
   然后构建瘦包和 full。
3. **锁定共享资产**：从仓库内 reviewed Windows snapshot 读取 kernel/image 资产名，从上一稳定版
   下载同名资产；平台 fragment 保留锁定节点，物化脚本按 size/SHA-256 逐文件验证。
4. **构建 Unix 包**：瘦包内置 app/runtime；full 另含 QEMU 与 materialized assets。macOS
   full 对嵌套内容逐项签名并递归验证；Linux full 仍要求目标系统 WebKitGTK 4.1。
5. **验证并组装 Windows**：读取上一稳定版 manifest、SHA256SUMS、GitHub digest 和组件成员，
   编 app/runtime；内容变化但组件版本未升时失败；生成含全部组件和镜像的 full `.exe`。
6. **生成 schema 4 清单**：四个 channel 的 `app.asset` 都指瘦包/主程序；Unix full 写在可选
   `bundles.full`，顶层始终镜像 Windows app/components。
7. **生成快照与补丁**：快照剔除 app/bundles/generated，只保留各 channel components；快照变化
   时重编一次 Windows app。Windows patch 使用规范 `-win64.bsdiff` 名称。
8. **精确索引与验包**：`gen-sums.py` 收集所有 app/patch/component/bundle 引用；汇总 job 解包
   Unix full，逐文件核对 QEMU/kernel/image 与 fragment。
9. **事务式发布**：`artifacts.json` 绑定目标 commit/ref；先创建 draft，上传后等待 GitHub
   size/digest 就绪并核对精确资产集合，为 `SHA256SUMS.txt` 生成 provenance，全部通过后才公开
   为 stable/latest。

### 3.2 Windows 本地手动发布

```bash
python scripts/build.py release 0.1.3 --from 0.1.2 --from-exe out/state/old-0.1.2-pwnbox.exe
python scripts/build.py publish 0.1.3 --dry-run   # 先看清单
python scripts/build.py publish 0.1.3             # 真传（需 GITHUB_TOKEN）

# 等价的底层脚本（路径同样由 scripts/paths.py 决定）
# make-release.py → make-installer.py → gen-sums.py → upload-release.py
```

### 3.3 Release 资产（名字固定，客户端按规则拼 URL）

```text
manifest.json
SHA256SUMS.txt

pwnbox.exe
pwnbox-<ver>-darwin-amd64.zip
pwnbox-<ver>-darwin-arm64.zip
pwnbox-<ver>-linux-amd64.tar.gz

pwnbox-full-setup-<ver>-win64.exe
pwnbox-full-setup-<ver>-darwin-amd64.zip
pwnbox-full-setup-<ver>-darwin-arm64.zip
pwnbox-full-setup-<ver>-linux-amd64.tar.gz

pwnbox-runtime-<ver>-win64.zip
pwnbox-qemu-<ver>-win64.zip
pwnbox-kernel-<ver>.zip
pwnbox-pwn-ubuntu24.oci.tar
pwnbox-<from>-to-<to>-win64.bsdiff    （可选，有历史版本才有）
```

下载地址规则：

```
https://github.com/ProbiusOfficial/pwnbox/releases/latest/download/manifest.json
https://github.com/ProbiusOfficial/pwnbox/releases/latest/download/<asset>
```

---

## 4. 客户端更新流程

### 4.1 清单加载（每次启动）

`loadManifest()` 三级降级：

1. 联网 `PWNBOX_UPDATE_URL` / 默认 latest 的 `manifest.json` → 写缓存 `<数据目录>/run/manifest.json`
2. 本地缓存（要求 schema≥3 且组件非空）
3. 内置快照 `app/manifest_snapshot.json`（`go:embed`，离线首装靠它）

### 4.2 应用更新与 full 入口

客户端先按 `runtime.GOOS/runtime.GOARCH` 选择 channel。`channel.app.asset` 始终指瘦包或
Windows 主程序；Unix full 位于可选 `channel.bundles.full`，不会被误当成原地自更新包。

```text
Windows CheckUpdate
   ├─ 有匹配 from 的 patch → 下载 bsdiff
   └─ 否则 → 下载 pwnbox.exe
   → SHA-256 复核 → replaceExe（只读目录走提权助手）→ relaunch

macOS / Linux CheckUpdate
   → 读取 app.asset（瘦包，updateMode=manual）
   → 提示下载并替换整个 app 包
   → bundles.full 作为独立完整包入口，不原地修改 .app 签名
```

### 4.3 组件安装

```
组件页「下载」→ FetchComponent(id)
   → 磁盘空间检查（size*2 + 256MB）
   → 复用 downloads 里已校验过的包
   → fetchAsset（断点续传 .part、多镜像回退、sha256 严格校验）
   → 校验压缩包 sha → installZip（逐文件 sha256 复核）/ installSingleFile（镜像交 daemon 导入）
   → 写 <数据目录>/run/components.json 登记
```

full 安装向导在 daemon 就绪后执行额外镜像步骤：

```text
包内 assets/*.oci.tar
   → 优先读取构建时内嵌 snapshot 的当前 channel image.files[0]
   → 校验 regular file + size + SHA-256
   → 固定使用默认 pwnbox/pwn:ubuntu24 tag
   → 流式上传 /v1/images/load，并等待导入成功
   → 把目标数据目录的镜像偏好同步为默认 tag
```

校验失败时不会上传损坏镜像；内嵌 metadata 不可用时才回退到缓存/在线清单。

### 4.4 离线路径

- 各平台 full 本身就是完整离线首装包，镜像无需另行下载。
- `ImportComponent(id, zip)`：本地选包，**以解压后文件为准**校验；不一致只提示不阻断。
- `ImportBundle(zip)`：解到暂存区，核对平台后安放对应 runtime、QEMU/kernel/image。
- `PWNBOX_OFFLINE=1`：不发出任何网络请求，只认本地缓存/内置快照。

### 4.5 组件状态判定（`ComponentsStatus`）

清单版本 vs 本地登记版本 + 文件存在性 → `ok / outdated / missing`。
尺寸与哈希只用来提示「文件与官方包不同」，**不再据此判未安装**（`checkComponentFiles`）。
结果供组件页、更新检查（`Components++`）使用。

---

## 5. 产物位置总表

| 产物 | 路径 |
|---|---|
| 通用 stage | `out/stage/`（按 target 分名的 app/runtime） |
| Windows QEMU / 固件 | `out/stage/qemu/{bin,share}` |
| Windows full assets | `out/stage/assets/{initramfs-*,vmlinuz-*,*.oci.tar}` |
| Unix 便携 QEMU | `out/qemu-payload/` + `out/platform-meta/qemu-<platform>.json` |
| Unix full assets | `out/full-assets/assets/` + `out/platform-meta/assets-<platform>.json` |
| Unix component fragment | `out/platform-meta/components-<platform>.json` |
| Windows 组件包 | `out/components/pwnbox-{runtime,qemu,kernel}-*.zip` |
| 发布清单 | `out/components/manifest.json`（副本在 `out/release/`） |
| 上传索引 | `out/state/artifacts.json` |
| Windows 增量补丁 | `out/components/pwnbox-<from>-to-<to>-win64.bsdiff` |
| Windows full | `out/release/pwnbox-full-setup-<ver>-win64.exe` |
| macOS 瘦/full | `out/release/pwnbox{,-full-setup}-<ver>-darwin-{amd64,arm64}.zip` |
| Linux 瘦/full | `out/release/pwnbox{,-full-setup}-<ver>-linux-amd64.tar.gz` |
| 学员全量包 / 离线包 | `out/bundle/*.zip` |
| 校验清单 | `out/release/SHA256SUMS.txt` |
| Windows 安装器中间件 | `out/state/payload-<ver>.zip`（构建完自动删除） |
| 内嵌快照 | `app/manifest_snapshot.json`（`go:embed` 进各平台 app） |
| 客户端运行态 | `<安装位置>` + 平台数据目录中的 `run/{manifest.json,components.json,app.log}` |

---

## 6. 关键机制

### 6.1 组件与应用版本解耦

- `scripts/components.json` 是组件版本的唯一来源；`app` 版本由 `--version` 传入。
- `make-release.py` 用「版本号 + 内容指纹（files 的 path/size/sha256 摘要）」判断能否复用上次 zip。
- 本地链会重打内容变化的包；正式 Release 进一步要求 runtime/QEMU 内容变化必须同步升组件版本，
  否则 seed/final contract 直接失败。
- `--only app` 完全跳过组件；`--force` 强制重打。

### 6.2 为什么快照要剔除 app/bundles 节点

快照只保留 channel components。若含 app 自身 sha256，嵌入后哈希会自我引用；`bundles.full`
也含 app 包哈希，`generated` 则每次发布变化。三者都剔除，避免循环依赖和无意义重编。

### 6.3 full 的共享资产复用锁

- reviewed `app/manifest_snapshot.json` 固定 kernel/image 的资产名、版本、size、SHA-256 与文件清单。
- Unix job 从上一稳定版下载这两个同名资产；`platform-components.py` 不重新解释内容，原样复制
  锁定节点；`materialize-full-assets.py` 在使用前验证 archive/image 及每个输出文件。
- Windows 汇总验证上一 Release 的 manifest、sums、GitHub digest 和 ZIP 成员，并要求 Unix
  fragment 的 kernel/image 与 Windows 节点完全相等。
- 因而 full 变大不会导致 kernel/image 重复上传；变更必须显式升组件版本并更新 reviewed snapshot。

### 6.4 CI 的角色

- `ci.yml`：app 单测、runtime 构建、guest-agent 测试、`go vet`、Python 语法检查、`components.json` 与快照版本一致性校验。
- `release.yml`：构建四通道 slim/full、验证复用锁和包内容，并通过 verified draft 发到 Release；
  Windows 本地手动发布走 `upload-release.py`。

---

## 7. 已知薄弱点（当前版本）

1. **runtime 字节不可复现**：本地构建 26,747,392 / CI 构建 27,027,968（版本号同为 `1.0.0`）。
   → **已改判据**：状态只看文件存在 + 版本号，字节差异只提示（`checkComponentFiles`）。
2. **首页与组件页口径**：`EnvStatus.runtime_ok` 仍只 `os.Stat` 存在，但新增 `runtime_note`
   说明「本地构建，与官方包不同」；组件页不再因字节数判未安装，两处结论一致。
3. **sandbox 的 runtime 归位**：平台构建脚本会把对应 runtime 放入 stage 或 app bundle；full
   打包和最终 Release contract 会检查 app/runtime/QEMU/assets 是否齐全。
4. **runtime 版本号**：正式 workflow 会在内容变化但版本未升时失败；绕过 workflow 手工组装时，
   仍需显式维护 `components.json`，否则客户端不会提示组件升级。
5. **旧产物会混版本**：以前 `dist/` 是多次跑脚本的叠加态（`pwnbox-full-setup-0.1.3` 与
   `0.1.1-to-0.1.2.bsdiff` 并存）。现已收敛到 `out/`：`release/` 只放当期上传物，
   `components/` 里保留的旧补丁需要在发版时确认是否还有效。
6. **构建后不留中间件**：安装器的 payload 直接流式打进 exe，只产生一个
   `out/state/payload-<ver>.zip` 且用完即删；`build.py clean` 可再清一次，
   `build.py clean --all` 连 `out/` 一起删。

