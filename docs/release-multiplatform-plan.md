# pwnbox 多平台发版方案（Windows / macOS / Linux）

> 状态：**P1 已实施，P2 已进入 workflow**：客户端支持 schema 4 精确通道；Release 矩阵会构建 Windows amd64、macOS amd64/arm64 与 Linux amd64，尚待下一个真实 tag 首发验证。
> 配套 PR：#5（Unix/Linux 适配）、#6（macOS 桌面端）。
> 本文只写**增量与改动**；现有 Windows 单平台链路见 [docs/pipeline.md](pipeline.md)。

---

## 0. 已定决策

| 决策 | 结论 | 直接后果 |
|---|---|---|
| Apple 开发者账号 | 暂无 → 首批 **ad-hoc 签名 + 不公证**，P3 再补 Developer ID | `.app.zip` 首次打开需 `xattr` 或「系统设置 → 仍要打开」；Release 必须置顶说明 |
| macOS QEMU | 用户 `brew install qemu`，**不随包分发** | 免 GPL 分发义务、免逐二进制签名、省 170MB；首启向导要检测并给可复制命令 |
| Linux 基线 | `container: ubuntu:22.04` + `-tags webkit2_41`（glibc 2.35 + libsoup3） | 一份 Linux 二进制覆盖 22.04 / 24.04 / Debian 12+ / Fedora 40+ / Arch |
| arm64 客户机 | **不做**，客户机固定 amd64 | kernel / image 仍是单一版本，不出现第二套组件 |
| 发布通道 | **latest**（不做 prerelease） | 依赖 schema 4 的顶层 Windows 镜像 + 同 tag 重传 manifest 的回滚手段 |

---

## 1. 产物矩阵与命名

| 通道 | 主程序 | runtime | QEMU | 更新方式 | 补丁 |
|---|---|---|---|---|---|
| `windows-amd64` | `pwnbox.exe` + `pwnbox-full-setup-<v>-win64.exe` | 独立组件 zip | 随包 | 原地替换 + 提权助手 | bsdiff |
| `darwin-arm64` | `pwnbox-<v>-darwin-arm64.zip`（内 `.app`，runtime 在 bundle 内） | **内置** | 系统 brew | 整包替换 / 引导下载 | 无 |
| `darwin-amd64` | 同上 | 内置 | 系统 brew | 同上 | 无 |
| `linux-amd64` | `pwnbox-<v>-linux-amd64.tar.gz`（AppImage/deb 后置） | 独立组件（无签名约束） | 系统 apt | 原地替换 | 可选 |

命名规范（一次性定死，脚本与客户端都按它走）：

```
app       pwnbox.exe                                   ← windows 不变（老客户端兼容）
app       pwnbox-<ver>-<os>-<arch>.zip | .tar.gz
runtime   pwnbox-runtime-<ver>-<os>-<arch>.zip         ← 原 -win64.zip 停用（仅新 manifest 引用）
qemu      pwnbox-qemu-<ver>-win64.zip                  ← 只有 windows 有
kernel    pwnbox-kernel-<ver>.zip                      ← 共享
image     pwnbox-pwn-ubuntu24.oci.tar                  ← 共享
patch     pwnbox-<from>-to-<to>-win64.bsdiff           ← 只有 windows 有
```

**三点说明**

1. **共享组件只有两份**：kernel 与 image 是**客户机侧**资产（amd64 客户机），与宿主无关，所有平台共用同一份 —— 这是整件事最省成本的地方。
2. **macOS 不设 runtime 组件**：`.app` 内的 `Contents/MacOS/runtime_darwin_arm64` 与主程序一起签名，单独替换会破坏签名。manifest 里 `bundled: true`，客户端跳过下载。
3. **Linux 的 runtime 可以走组件通道**（无签名约束），但首版建议**随 tar.gz 一起发**，少一条链路；组件通道留到需要瘦客户端时再开。

---

## 2. 平台抽象层：怎么合 PR #5 与 PR #6

### 2.1 目标文件布局（以 PR #5 的 build-tag 风格为骨架）

| 文件 | 覆盖范围 | 来源 |
|---|---|---|
| `app/platform_unix.go` (`!windows`) / `platform_windows.go` | exe 名、runtime 名、qemu 名、open/openDir、systemQEMUDirs | PR #5 保留 |
| `app/disk_unix.go` / `disk_windows.go` | `diskSpace` | PR #5 保留 |
| `app/procwait_common.go` / `procattr_unix.go` / `procattr_windows.go` | `waitForPreviousInstance`、`procAttrs` | PR #5 保留 |
| `app/procwait_darwin.go` / `procwait_linux.go` / `procwait_windows.go` | `waitPIDGone` | PR #6 的 darwin 版 + 新增 linux 版（`kill(pid,0)` 可直接共用 PR #5 的 unix 实现） |
| `app/proxy_common.go` + `proxy_darwin.go`（scutil）/ `proxy_linux.go`（env + 常见端口）/ `proxy_windows.go`（注册表） | `readSystemProxy` | 合并：#5 的结构 + #6 的 scutil |
| `app/uninstall_plan.go`（结构）+ `uninstall_darwin.go` / `uninstall_linux.go` / `uninstall_windows.go` | 卸载计划 | #6 的 darwin 实现 + #5 的结构；linux 先给「手动删除 + 归属标记校验」 |
| `app/update_darwin.go` / `update_linux.go` / `update_windows.go` | 提权更新助手 / 整包更新 | #6 的 darwin + #5 的占位（linux 返回 2，不静默 0） |
| `app/paths.go` | `.app` 检测、数据目录、qemu 搜索、kernel arch 回退 | #6 的 `.app` 逻辑 + #5 的 kernel 回退 |

### 2.2 合并动作（顺序执行）

1. `git cherry-pick` PR #6 的 runtime 修复（`daemon_api.go` + `main.go` 的 arch 落盘），单独合、单独发一个小版本也行。
2. 合 PR #5（底座）。
3. PR #6 rebase：**只保留** `proxy_darwin.go`、`uninstall_darwin.go`、`update_darwin.go`、`.app` 路径逻辑、`build-macos.sh`、`docs/build-macos.md`；丢掉 `platform.go`（switch GOOS 版本）、`procwait_common.go`（与 #5 重复）、`exe_suffix_*.go`（并入 platform_*）。
4. 新增 `procwait_linux.go` / `proxy_linux.go` / `uninstall_linux.go` / `update_linux.go` —— 不允许只靠 `!windows` 兜底当实现。
5. `wails.json` 的 `outputfilename` 改成 `pwnbox`（#6 的做法），Windows 侧靠 `-o pwnbox.exe` 显式覆盖，不受影响。
6. 文档需区分模块语言基线与构建工具链：app、runtime、guest-agent 三个模块的语言基线均为 **1.26.0**，发布统一使用 `toolchain go1.27.5`。

### 2.3 明确不要的做法

- ❌ `switch runtime.GOOS` 的大函数（不可测、平台分支都在一个文件里）。
- ❌ 用资产名含 `win64` 判断平台（PR #5 的 `isWindowsOnlyAsset`）—— 平台归属必须写在 manifest 里。
- ❌ 无 build tag 的共用文件直接调用平台函数（`proxy_common.go` 在 Linux 上编不过）。规则：**共用文件不得直接依赖平台符号，要么放在 tag 文件里，要么由调用方注入**。

---

## 3. manifest schema 4

### 3.1 形状

```json
{
  "schema": 4,
  "generated": "2026-12-11T00:00:00Z",
  "channels": {
    "windows-amd64": { "app": {...}, "components": [...] },
    "darwin-arm64":  { "app": {...}, "components": [...] },
    "linux-amd64":   { "app": {...}, "components": [...] }
  },
  "app": {...},            // = channels["windows-amd64"].app 的镜像（自动生成）
  "components": [...]      // = channels["windows-amd64"].components 的镜像
}
```

组件节点新增字段：

```json
{
  "id": "qemu", "platforms": ["windows-amd64"],
  "asset": "pwnbox-qemu-8.2.0-r1-win64.zip", "kind": "zip", "target": "data"
}
{
  "id": "runtime", "platforms": ["darwin-arm64", "darwin-amd64"],
  "bundled": true, "asset": null
}
{
  "id": "qemu", "platforms": ["darwin-*", "linux-*"],
  "provider": "system", "installHint": "brew install qemu"
}
```

### 3.2 客户端选取

```go
key := runtime.GOOS + "-" + runtime.GOARCH
ch, ok := m.Channels[key]
if !ok {                       // 老清单 / 本平台未发布
    ch = Channel{App: m.App, Components: m.Components}   // 回落顶层（= Windows 行为）
}
```

### 3.3 兼容红线（不可破）

1. `manifest.json` 顶层**必须**始终带 Windows 的 `app` + `components`：0.1.x 的老客户端只会读这里，且 `schema < 3` 直接报错。
2. schema 只增字段、不改已有字段语义；`4` 对老客户端必须是「能读、忽略未知键」。
3. 任何客户端要用的清单（联网、缓存、内置快照）都遵守同一条结构规则。
4. 校验只认 `platforms`，不认文件名。

### 3.4 内置快照（`app/manifest_snapshot.json`）

- 内容 = `{schema:4, channels:{本平台通道}, components:[Windows 镜像]}`，剔除 `app` 与 `generated`（避免 exe 自引用哈希，同现有约定）。
- **每个平台构建时各自生成**（`scripts/gen-snapshot.py --platform <os>-<arch>`），只写本 job 的 workspace，不回仓库。
- 仓库里那份保持 Windows 通道，供本地开发和 CI 的 components 一致性校验使用。

---

## 4. CI 流水线

### 4.1 job graph

```
resolve  ──► build(windows | macos-arm64 | macos-amd64 | linux) ──► assemble ──► publish ──► verify
（版本/通道/上一版）    各自出二进制 + manifest fragment           合并 manifest/快照   gh release   读回自证
```

### 4.2 各 job 要点

| job | runner | 关键动作 |
|---|---|---|
| resolve | ubuntu-latest | 解析 tag/版本、取 `prev_tag`、读 `components.json`、输出通道矩阵 |
| build:windows | windows-latest | `wails build -o pwnbox.exe`；`go build` runtime；`make-installer.py`；bsdiff（拉上一版 exe） |
| build:macos-arm64 | macos-latest | `wails build -o pwnbox`（arm64）；runtime 打进 `.app/Contents/MacOS/`；`codesign`；打确定性 ZIP |
| build:macos-amd64 | macos-13（或 14 上 `GOARCH=amd64` 交叉） | 同上 |
| build:linux | ubuntu-latest + `container: ubuntu:22.04` | apt `libgtk-3-dev libwebkit2gtk-4.1-dev`；`wails build -tags webkit2_41 -o pwnbox`；打 tar.gz |
| assemble | ubuntu-latest | 下载全部 artifact；`release-manifest.py` 合并 fragment → `manifest.json` + 每平台快照；`gen-sums.py` |
| publish | ubuntu-latest | `gh release create/upload`（已存在则 upload --clobber） |
| verify | ubuntu-latest | 逐通道断言资产存在 + 逐资产 sha256 对 manifest + `SHA256SUMS` 自洽 |

**统一 `shell: bash`**（windows-latest 自带 bash），避免为每个 OS 写一套 PowerShell。

### 4.3 把 PowerShell 逻辑搬进 Python（必做）

现在 `release.yml` 里「下载上一版资产 / 解 zip / 调脚本 / 回读校验」全是 PowerShell，多平台会被复制四份。改成：

| 新脚本 | 职责 |
|---|---|
| `scripts/release-prepare.py` | 按 `prev_tag` 拉上一版资产、解到 `out/stage`、铺 LICENSE/NOTICE（跨平台） |
| `scripts/release-manifest.py` | 合并各平台 fragment → `manifest.json`（含顶层镜像）、每平台快照、`.release-state.json` |
| `scripts/release-verify.py` | 读回 release，逐通道校验资产清单 + sha256 + 安装器/补丁齐全 |

`make-release.py` 加 `--platform windows-amd64|darwin-arm64|...`，只处理该通道的组件与 app 节点；`make-installer.py` 保持 Windows 专用。

### 4.4 校验替代 `assets.Count -lt 8`

| 通道 | 必存在资产 |
|---|---|
| windows-amd64 | `pwnbox.exe`、`pwnbox-full-setup-<v>-win64.exe`、`pwnbox-runtime-<v>-win64.zip`、`pwnbox-qemu-*.zip`、`pwnbox-kernel-*.zip`、`pwnbox-pwn-ubuntu24.oci.tar`、`manifest.json`、`SHA256SUMS.txt`（有历史版本再加 `.bsdiff`） |
| darwin-arm64 | `pwnbox-<v>-darwin-arm64.zip`（+ 校验它存在 `manifest.json` 的对应 app 节点） |
| darwin-amd64 | `pwnbox-<v>-darwin-amd64.zip` |
| linux-amd64 | `pwnbox-<v>-linux-amd64.tar.gz` |
| 全局 | `manifest.json` 里每个被引用的 asset 都必须在 release 中，且 sha256 一致 |

### 4.5 失败与回滚

- **不做 prerelease，风险靠两件事兜**：① verify job 断言 Windows 通道的资产名/版本与上一版结构一致；② 回滚手段 = **同 tag 重新上传一份修正后的 `manifest.json`**，客户端下次检查立即生效（`/releases/latest/download/manifest.json` 直读），不需要删 release。
- 平台资产坏了不影响 Windows：老客户端根本不会请求 `pwnbox-*-darwin-*`。

---

## 5. macOS 分发

### 5.1 当前 ZIP 与后续 DMG

P2 当前由 `scripts/make-platform-package.py` 生成保留 `.app` 的确定性 ZIP，并在解压后重新执行
`codesign --verify --deep --strict`。Developer ID/公证启用后再切换为 DMG；以下 DMG 流程属于 P3：

```bash
# 1) 组装
mkdir -p dist/pwnbox.app/Contents/MacOS
cp app/build/bin/pwnbox.app/...  # wails 产物
cp runtime_darwin_arm64 dist/pwnbox.app/Contents/MacOS/

# 2) 签名（无账号时 ad-hoc）
codesign --force --options runtime --timestamp --sign "Developer ID Application: X (TEAMID)" \
  dist/pwnbox.app/Contents/MacOS/runtime_darwin_arm64
codesign --force --options runtime --timestamp --sign "Developer ID Application: X (TEAMID)" \
  dist/pwnbox.app

# 3) 打 DMG + 签名 DMG
hdiutil create -volname pwnbox -srcfolder dist -ov -format UDZO pwnbox-<v>-darwin-arm64.dmg
codesign --force --sign "Developer ID Application: X (TEAMID)" pwnbox-<v>-darwin-arm64.dmg

# 4) 公证（有账号才做）
xcrun notarytool submit pwnbox-<v>-darwin-arm64.dmg --keychain-profile pwnbox --wait
xcrun stapler staple pwnbox-<v>-darwin-arm64.dmg
spctl -a -vvv -t install pwnbox.app     # 期望 accepted / Notarized Developer ID
```

无账号阶段把 2) 换成 `codesign --force --deep --sign - dist/pwnbox.app`（PR #6 的做法），跳过 4)。

### 5.2 未签名时的用户路径（必须写进 Release 与 DMG 内 README）

```bash
xattr -dr com.apple.quarantine /Applications/pwnbox.app
```

或「系统设置 → 隐私与安全性 → 仍要打开」。**macOS 15 起 Ctrl+右键绕过已取消**，只能走设置页或 `xattr`。
ad-hoc 签名比完全未签名好：至少不会报「已损坏」，只报「无法验证开发者」。

### 5.3 自更新策略

- `.app` 内二进制替换 = 签名失效 → **macOS 不做原地自更新，不做 bsdiff**。
- 应用内「检查更新」只负责：查版本 → 打开下载页；或下载 zip 到 `~/Downloads` 后提示手动替换。
- 后续若要自动化，接 Sparkle（EdDSA 签名）比自研签名包更新省事。

---

## 6. Linux 分发

### 6.1 两个概念，别混

1. **WebKitGTK ABI 分裂**：Wails v2 有两套绑定 —— 默认 `webkit2gtk-4.0` + libsoup**2**，`-tags webkit2_41` 用 `webkit2gtk-4.1` + libsoup**3**。这是**两个不同的 .so**，不是功能开关；编错 ABI 的现象是「编过了，一启动就崩」（libsoup2/3 同进程冲突）。
2. **glibc 基线**：cgo 二进制绑定编译机的 glibc 符号版本。24.04（2.39）编出来的在 22.04（2.35）上直接 `GLIBC_2.38 not found`。所以 **runner 的选择 = 最低支持的发行版**。

### 6.2 结论：22.04 + `-tags webkit2_41`，只要一份二进制

- Jammy 的 universe 里有 `libwebkit2gtk-4.1-dev`（当前 2.50.x），所以 22.04 能编 4.1。
- 22.04 + 4.1 = glibc 2.35 + soup3 → 覆盖 22.04 / 24.04 / Debian 12+ / Fedora 40+ / Arch。
- 用 `container: ubuntu:22.04` 而不是 `runs-on: ubuntu-22.04`：基线不随 runner label 退役而变。
- 反向不成立：24.04 编的只能跑 24.04+。

**代价与缓解**

| 风险 | 缓解 |
|---|---|
| 目标机缺 `libwebkit2gtk-4.1-0` | doctor 检查 + Release 写明 `sudo apt install libwebkit2gtk-4.1-0` |
| 编译机 webkit 版本新于目标机 → 符号缺失 | 固定容器镜像 tag；doctor 检查 webkit 版本并提示 `apt upgrade` |
| 22.04 容器内 Go 版本过旧 | `setup-go` 下载官方 1.27.5 toolchain，不走 apt |

### 6.3 包形态

- 首版：`tar.gz`（解压即用，含 `pwnbox` + `runtime_linux_amd64` + `README.md`）。
- 次版：AppImage（单文件、可原地自更新）与 `.deb`（走 apt 升级，禁用应用内自更新）。
- 都不做裸露 `.deb` 的自动更新 —— 包管理器管的东西别抢。

---

## 7. Release 文案模板

### 7.1 固定八段（脚本生成骨架，人只补 7、8）

1. 一句话摘要 + 版本 + 日期
2. **下载选择表**（OS × 架构 → 文件 → 前置条件）
3. 变更：`feat` / `fix` / `perf` / `refactor` 分组，破坏性变更置顶
4. 组件版本表（runtime / qemu / kernel / image + 是否需升级）
5. 升级方式（Windows 应用内增量 xx MB；macOS 替换 .app；Linux 解压覆盖）
6. 校验：`SHA256SUMS.txt` + 逐资产 sha256
7. 已知限制（Apple Silicon 走 TCG 慢、是否公证、Linux 需 4.1、Windows arm64 未测）
8. 链接（`docs/build-windows.md` / `build-macos.md` / `build-linux.md`）

### 7.2 `.github/release.yml` 做自动分类

```yaml
changelog:
  exclude:
    labels: [skip-changelog]
  categories:
    - title: 平台支持
      labels: [platform, macos, linux]
    - title: 修复
      labels: [bug, fix]
    - title: 其他变更
      labels: ["*"]
```

### 7.3 每版必写的三句话

- 哪些平台**受支持 / 实验性 / 未测试**（一句话，别让用户猜）。
- 每个平台的**前置依赖**（macOS：QEMU；Linux：webkit2gtk-4.1）。
- **签名状态**（未签名 → 贴 `xattr` 命令；已公证 → 说明双击即开）。

---

## 8. 分阶段实施

| 阶段 | 内容 | 触及 | 验收 |
|---|---|---|---|
| **P0** 平台地基（1 天） | cherry-pick arch 修复；合 PR #5；PR #6 转 darwin 覆盖层；补 linux 平台实现；CI 加 mac/linux **只编译不发布** | `app/*_darwin.go`、`app/*_linux.go`、`ci.yml` | 三平台 CI 全绿；Windows 发布产物名/数量与 v0.1.3 完全一致 |
| **P1** 清单多通道（已完成） | schema 4（channels/platforms/bundled/provider）；客户端按精确平台选取；顶层保留 Windows 镜像 | `components.go`、`update.go`、`make-release.py`、`manifest_snapshot.json` | v0.1.3 老客户端继续读顶层 Windows 节点；新客户端不会跨平台误选 |
| **P2** 三平台出包（已实现，待首发） | macOS `.app.zip`（ad-hoc）+ Linux tar.gz；`release.yml` 原生矩阵；schema 4 汇总验证 | `release.yml`、`make-platform-package.py`、平台构建脚本 | 下一个 tag 验证 macOS/Linux 候选包、Windows 兼容资产与全部通道契约 |
| **P3** 打磨（按需） | Developer ID + 公证 + staple；AppImage/deb；补丁保留策略；`docs/release.md` 固化流程 | `release.yml`、`docs/release.md` | 冷启动无 Gatekeeper 拦截；发版手册可交付他人执行 |

---

## 9. 风险台账

| 风险 | 影响 | 处置 |
|---|---|---|
| 未签名 DMG 被 Gatekeeper 拦 | 首启劝退；安全工具报「已损坏」尤其伤信任 | DMG 内放 README + Release 置顶 + ad-hoc 签名；P3 补公证 |
| Apple Silicon 走 TCG | 首次起 VM / 编译 / pwndbg 明显慢 | Release 明写；向导提示「建议 Intel Mac 或 Linux 服务器」；不做 arm64 客户机 |
| libsoup2/3 ABI 混用 | 一启动就崩，且报错无指向性 | CI 固定 `-tags webkit2_41` + 容器基线；doctor 检查 .so |
| 22.04 runner/容器退役 | 构建基线漂移 | 用 `container: ubuntu:22.04` 自定镜像，并在 CI 里断言 `ldd --version` |
| manifest 顶层镜像漏生成 | 老客户端拿不到更新（最严重） | `release-manifest.py` 强制从 windows 通道复制；CI 断言顶层 `app.asset == "pwnbox.exe"` |
| 组件内容变了但版本没升 | 客户端以为已最新，静默不升级 | 由 warning 改 **fail**（现有 `make-release.py` 已有指纹比对，只差退出码） |
| 4 平台资产总量上涨 | 单 release 约 1GB+ | 共享 kernel/image；runtime 只发发生变化的平台（内容指纹复用） |

---

## 10. 文件改动清单

**新增**

```
app/proxy_linux.go  app/uninstall_linux.go  app/update_linux.go  app/procwait_linux.go
scripts/release-prepare.py  scripts/release-manifest.py  scripts/release-verify.py
scripts/gen-snapshot.py  scripts/gen-release-notes.py
scripts/build-macos.sh  scripts/build-linux.sh
docs/build-macos.md  docs/build-linux.md  docs/release.md
.github/release.yml
```

**修改**

```
app/platform_unix.go app/platform_windows.go app/paths.go app/components.go app/update.go
app/manifest_snapshot.json（快照结构）
scripts/make-release.py（--platform / channels / platforms 字段 / 版本未升即失败）
scripts/components.json（如需按平台拆版本）
.github/workflows/{ci,release}.yml
README.md docs/pipeline.md docs/build.md
```

**不动**

```
scripts/make-installer.py（Windows 专用，保持）
app/payload.go（单文件安装器自解包，Windows 形态）
runtime/（已跨平台：kvm/hvf/whpx 探测、sysinfo_darwin 均已具备）
```
