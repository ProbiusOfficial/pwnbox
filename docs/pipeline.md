# pwnbox 构建 / 发布 / 更新 全链路

> 本文按当前仓库（2026-12-11，main 1bda8ed）实际脚本与工作流整理，不含推测。
> 涉及文件：`runtime/Makefile`、`app/`、`scripts/*.py`、`.github/workflows/{ci,release}.yml`、`app/components.go`、`app/update.go`。

---

## 0. 一图看懂

```
              ┌──────────────┐        ┌──────────────┐
  源码 ──────►│ runtime.exe  │        │  pwnbox.exe  │◄────── wails build
              │  (Go 静态)   │        │  (Wails+前端)│
              └──────┬───────┘        └──────┬───────┘
                     │                       │
                     └────────┬──────────────┘
                              ▼
              out/stage/   ← 分发包目录（含 qemu/ assets/ LICENSE NOTICE）
                              │
                     make-release.py
                              ▼
              out/components/  ← 4 个组件 zip + manifest.json + bsdiff 补丁
                              │
              make-installer.py / gen-sums.py
                              ▼
              out/release/pwnbox-full-setup-<ver>-win64.exe + SHA256SUMS.txt
                              │
                  gh release create（CI 或 upload-release.py）
                              ▼
                     GitHub Release（固定资产名）
                              │
                              ▼
   客户端：manifest → 自更新(bsdiff/全量) → 组件按需下载 / 离线导入
```

---

## 1. 目录与文件树

### 1.1 目录角色

| 路径 | 作用 |
|---|---|
| `app/` | 桌面端（Wails v2 + Go），内嵌 `frontend/` 与 `manifest_snapshot.json` |
| `runtime/` | 本地守护服务（Go），负责 VM / 容器 / exec / 文件接口 |
| `runtime/guest-agent/` | 虚拟机内代理，预编译成 `embed/*.zst` 提交进仓库 |
| `scripts/` | 构建、打包、发布、校验脚本（Python） |
| `out/stage/` | **组装区**：分发包形态（pwnbox.exe + runtime + qemu/ + assets/），`make-release` 的输入 |
| `out/components/` | 组件 zip、`manifest.json`、差分补丁 |
| `out/bundle/` | 学员整包 / 离线包（本地分发，不上传） |
| `out/release/` | **唯一上传出口**：主程序、清单、安装器、`SHA256SUMS.txt` |
| `out/state/` | 缓存与中间件：`.release-state.json`、`artifacts.json`、`payload-*.zip` |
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
│   ├── paths.py                      **产物目录唯一约定**（out/ 五个子目录）
│   ├── build.py                      唯一入口：runtime / app / release / bundle / publish / migrate / clean
│   ├── components.json               组件版本唯一来源（runtime/qemu/kernel/image）
│   ├── make-release.py               组件 zip + manifest.json + bsdiff + 快照 + 同步 release
│   ├── make-installer.py             单文件安装器（直接从 out/stage 打 payload）
│   ├── make-package.py               学员全量 zip → out/bundle
│   ├── make-offline.py               离线一键包（从 components 复制）→ out/bundle
│   ├── gen-sums.py                   SHA256SUMS.txt + artifacts.json（上传索引）
│   ├── list-release-assets.py        按索引列资产（CI 用）
│   ├── upload-release.py             手动发布（读索引，可重复运行）
│   ├── build-pwn-image.py            构建 pwnbox/pwn:ubuntu24 镜像
│   └── pwnbox_dbg.py                 镜像内调试辅助
├── out/                              全部产物（不进 git，见 scripts/paths.py）
│   ├── stage/                        组装区：分发包形态
│   │   ├── pwnbox.exe
│   │   ├── runtime_windows_amd64.exe
│   │   ├── LICENSE / NOTICE
│   │   ├── qemu/{bin,share}
│   │   └── assets/{initramfs-*, vmlinuz-*, pwnbox-pwn-ubuntu24.oci.tar}
│   ├── components/
│   │   ├── manifest.json             ← 发布清单（schema 3）
│   │   ├── pwnbox-runtime-1.0.0-win64.zip
│   │   ├── pwnbox-qemu-8.2.0-r1-win64.zip
│   │   ├── pwnbox-kernel-6.12-lts-r1.zip
│   │   └── pwnbox-<from>-to-<to>.bsdiff        （有历史版本才有）
│   ├── bundle/                       学员整包 / 离线包（不上传）
│   ├── release/                      **只放要上传的**
│   │   ├── pwnbox.exe                （与 stage 硬链接，不额外占空间）
│   │   ├── manifest.json
│   │   ├── pwnbox-full-setup-<ver>-win64.exe
│   │   └── SHA256SUMS.txt
│   └── state/
│       ├── .release-state.json       组件缓存状态（决定「复用/新建」）
│       ├── artifacts.json            上传索引：name/path/size/sha256/kind
│       └── payload-<ver>.zip         安装器中间件（构建完即删）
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
| `app/manifest_snapshot.json` | `make-release.py` | 否（会被 embed 进 exe） |
| `out/release/pwnbox.exe`、`manifest.json` | `make-release.py`（硬链接 + 复制） | 否 |
| `out/release/pwnbox-full-setup-*.exe` | `make-installer.py` | 否 |
| `out/release/SHA256SUMS.txt`、`out/state/artifacts.json` | `gen-sums.py` | 否 |
| `out/bundle/*.zip` | `make-package.py` / `make-offline.py` | 否 |
| Release 资产 | `build.py publish` → `upload-release.py` | 否 |

### 1.5 改了哪一层 → 一条命令

| 改动 | 命令 |
|---|---|
| 只改 app 代码 / 前端 | `python scripts/build.py release X --build`（自动编 app+runtime、组件内容没变则复用） |
| 改 runtime（内容变了） | 升 `scripts/components.json` 里的 runtime 版本 → `python scripts/build.py release X --build` |
| 换 qemu / 内核 | 覆盖 `out/stage/qemu`、`out/stage/assets` → 升版本号 → `python scripts/build.py release X` |
| 换工具链镜像 | `build-pwn-image.py` → 覆盖 `out/stage/assets/*.oci.tar` → 升 `image` 版本 → `build.py release X` |
| 出补丁 / 换版本号 | `python scripts/build.py release X --from Y --from-exe out/state/old-pwnbox.exe` |
| 只想本地验包 | `python scripts/build.py bundle X --offline`（不碰 Release） |
| 上传 | `python scripts/build.py publish X`（只传 out/release + 镜像） |

---

## 2. 构建流程（本地）

### 2.1 编 runtime

```bash
python scripts/build.py runtime
# 等价手写：
# cd runtime && CGO_ENABLED=0 go build -ldflags="-s -w" -trimpath \
#   -o ../out/stage/runtime_windows_amd64.exe ./cmd/runtime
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

### 2.5 工具链镜像（可延后）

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

`.github/workflows/release.yml`（windows-latest）：

1. **准备**：checkout、Go、Python 3.12、`bsdiff4`、`wails@v2.17.2`；`PYTHONUTF8=1` 防中文输出崩。
2. **解析版本**：tag 去 `v`，或用 `inputs.version`；自动挑上一个非 draft release 作为 `prev_tag`。
3. **复用大件**：从上一 release 下载 `qemu zip`、`kernel zip`、`image tar`、旧 `pwnbox.exe`（→ `out/state/old-pwnbox.exe`），解到 `out/stage`。
4. **编 runtime**：`go build ... -o ..\out\stage\runtime_windows_amd64.exe`（**在 runner 上编，字节与本地不同**）。
5. **编 app**：`wails build -ldflags "-X main.appVersion=$ver"` → 覆盖 `out/stage/pwnbox.exe`。
6. **生成组件与清单**：`python scripts/make-release.py --version X [--from Y --from-exe out/state/old-pwnbox.exe]`。
   - 组件按 `components.json` 版本 + 内容指纹决定「复用 / 新建」。
   - 生成 `manifest.json`（schema 3）、`.release-state.json`、bsdiff 补丁。
   - 顺带同步 `app/manifest_snapshot.json`（**剔除 app 与 generated 节点**，避免 exe 自我引用哈希）。
7. **快照变了就重编 app**：`git status` 发现 `manifest_snapshot.json` 变化 → 重新 `wails build` → `make-release.py --only app`（只更新 app 节点与补丁）。
8. **安装器与校验**：`make-installer.py` → `pwnbox-full-setup-X-win64.exe`；`gen-sums.py` → `SHA256SUMS.txt`。
9. **发布**：`list-release-assets.py` 列资产 → `gh release create/upload --clobber` → **回读自证**（资产数 < 8 直接 fail）。

### 3.2 本地手动发布

```bash
python scripts/build.py release 0.1.3 --from 0.1.2 --from-exe out/state/old-0.1.2-pwnbox.exe
python scripts/build.py publish 0.1.3 --dry-run   # 先看清单
python scripts/build.py publish 0.1.3             # 真传（需 GITHUB_TOKEN）

# 等价的底层脚本（路径同样由 scripts/paths.py 决定）
# make-release.py → make-installer.py → gen-sums.py → upload-release.py
```

### 3.3 Release 资产（名字固定，客户端按规则拼 URL）

```
manifest.json
pwnbox.exe
pwnbox-runtime-<ver>-win64.zip
pwnbox-qemu-<ver>-win64.zip
pwnbox-kernel-<ver>.zip
pwnbox-pwn-ubuntu24.oci.tar
pwnbox-<from>-to-<to>.bsdiff        （可选，有历史版本才有）
pwnbox-full-setup-<ver>-win64.exe
SHA256SUMS.txt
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

### 4.2 主程序自更新

```
CheckUpdate → 比对 appVersion vs manifest.app.version
   ├─ 有匹配 from 的 patch → 只下 bsdiff（几百 KB）
   └─ 否则 → 下完整 pwnbox.exe（~13 MB）
ApplyUpdate:
   staging（安装目录/.update；不可写则 %TEMP%）
   → 下载 → applyPatchTo / fetchAsset(sha 校验)
   → 再算一次 sha256 复核 → replaceExe
   → 安装目录不可写时走提权助手（applyUpdateElevated）
   → relaunch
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

### 4.4 离线路径

- `ImportComponent(id, zip)`：本地选包，**以解压后文件为准**校验；不一致只提示不阻断。
- `ImportBundle(zip)`：解到数据目录，顺带把根上的 `runtime_windows_amd64.exe` 挪进安装目录。
- `PWNBOX_OFFLINE=1`：不发出任何网络请求，只认本地缓存/内置快照。

### 4.5 组件状态判定（`ComponentsStatus`）

清单版本 vs 本地登记版本 + 文件存在性 → `ok / outdated / missing`。
尺寸与哈希只用来提示「文件与官方包不同」，**不再据此判未安装**（`checkComponentFiles`）。
结果供组件页、更新检查（`Components++`）使用。

---

## 5. 产物位置总表

| 产物 | 路径 |
|---|---|
| 组装区（分发包形态） | `out/stage/` |
| 组装区主程序 | `out/stage/pwnbox.exe` |
| 组装区 runtime | `out/stage/runtime_windows_amd64.exe` |
| QEMU / 固件 | `out/stage/qemu/{bin,share}` |
| 内核与 initramfs | `out/stage/assets/` |
| 工具链镜像 | `out/stage/assets/pwnbox-pwn-ubuntu24.oci.tar` |
| 组件包 | `out/components/pwnbox-{runtime,qemu,kernel}-*.zip` |
| 发布清单 | `out/components/manifest.json`（另有一份副本在 `out/release/`） |
| 组件缓存状态 | `out/state/.release-state.json` |
| 上传索引 | `out/state/artifacts.json` |
| 增量补丁 | `out/components/pwnbox-<from>-to-<to>.bsdiff` |
| 单文件安装器 | `out/release/pwnbox-full-setup-<ver>-win64.exe` |
| 上传用主程序 | `out/release/pwnbox.exe`（与 stage 硬链接） |
| 学员全量包 / 离线包 | `out/bundle/*.zip` |
| 校验清单 | `out/release/SHA256SUMS.txt` |
| 安装器中间件 | `out/state/payload-<ver>.zip`（**构建完自动删除**） |
| 内嵌快照 | `app/manifest_snapshot.json`（`go:embed` 进 exe） |
| 客户端运行态 | `<安装位置>`（exe/runtime/qemu）+ `<数据目录>/run/{manifest.json,components.json,app.log}` |

---

## 6. 关键机制

### 6.1 组件与应用版本解耦

- `scripts/components.json` 是组件版本的唯一来源；`app` 版本由 `--version` 传入。
- `make-release.py` 用「版本号 + 内容指纹（files 的 path/size/sha256 摘要）」判断能否复用上次 zip；
  内容变但版本号没升 → 会**重新打包并更新 manifest 的 size/sha256**。
- `--only app` 完全跳过组件；`--force` 强制重打。

### 6.2 为什么快照要剔除 app 节点

快照里若含 exe 自身 sha256，嵌入后哈希即变 → 每次启动都提示更新（自我引用）。`generated` 同理，避免每次打包产生无意义 diff。

### 6.3 CI 的角色

- `ci.yml`：app 单测、runtime 构建、guest-agent 测试、`go vet`、Python 语法检查、`components.json` 与快照版本一致性校验。
- `release.yml`：只有它会把东西发到 Release；本地手动发布走 `upload-release.py`。

---

## 7. 已知薄弱点（当前版本）

1. **runtime 字节不可复现**：本地构建 26,747,392 / CI 构建 27,027,968（版本号同为 `1.0.0`）。
   → **已改判据**：状态只看文件存在 + 版本号，字节差异只提示（`checkComponentFiles`）。
2. **首页与组件页口径**：`EnvStatus.runtime_ok` 仍只 `os.Stat` 存在，但新增 `runtime_note`
   说明「本地构建，与官方包不同」；组件页不再因字节数判未安装，两处结论一致。
3. **sandbox 的 runtime 归位**：`docs/build.md` 已补 `cp runtime/...`；`make-release.py`
   在不一致时会打警告（只提示，不阻断）。
4. **runtime 版本号策略仍靠自觉**：内容变了却没升 `components.json` 的 `1.0.0` 时，
   客户端不会提示升级（只会显示「文件与官方包不同」）。发 runtime 前务必升版本。
5. **旧产物会混版本**：以前 `dist/` 是多次跑脚本的叠加态（`pwnbox-full-setup-0.1.3` 与
   `0.1.1-to-0.1.2.bsdiff` 并存）。现已收敛到 `out/`：`release/` 只放当期上传物，
   `components/` 里保留的旧补丁需要在发版时确认是否还有效。
6. **构建后不留中间件**：安装器的 payload 直接流式打进 exe，只产生一个
   `out/state/payload-<ver>.zip` 且用完即删；`build.py clean` 可再清一次，
   `build.py clean --all` 连 `out/` 一起删。

