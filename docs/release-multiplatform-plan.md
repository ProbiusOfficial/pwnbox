# pwnbox 多平台发版方案（Windows / macOS / Linux）

> 状态：**schema 4 与 slim/full 矩阵已进入 Release workflow**：Windows amd64、macOS
> amd64/arm64、Linux amd64 均有明确 channel；Unix 瘦包与 full 由原生 runner 构建，尚待真实
> tag 完成首发验证。
> 配套 PR：#5（Unix/Linux 适配）、#6（macOS 桌面端）。
> 本文记录多平台增量契约；完整流水线见 [docs/pipeline.md](pipeline.md)。

---

## 0. 已定决策

| 决策 | 结论 | 直接后果 |
|---|---|---|
| Apple 开发者账号 | 暂无 → 当前 **ad-hoc 签名 + 不公证**，后续再补 Developer ID | `.app.zip` 首次打开需 `xattr` 或「系统设置 → 仍要打开」；Release 必须置顶说明 |
| macOS QEMU | 瘦包可用系统 Homebrew/组件流程；full 消费独立组件 Release | Intel/Apple Silicon 只在 QEMU 组件 workflow 中原生 stage、锁定和发布一次，app release 下载复用 |
| Linux 基线 | `ubuntu-22.04` + `-tags webkit2_41`（glibc 2.35 + libsoup3） | app 仍需系统 WebKitGTK 4.1；full QEMU 由独立组件 workflow 在 Ubuntu 22.04 原生 stage 并锁定 |
| full 内容 | 四个平台均含 app、对应 runtime、平台原生 QEMU、amd64 kernel/initramfs、OCI image | 首装按内嵌快照校验镜像并自动导入，不再要求用户另备镜像 |
| arm64 客户机 | **不做**，客户机固定 amd64 | kernel / image 仍是单一版本，不出现第二套客户机组件 |
| 发布通道 | schema 4 `channels` + 可选 `bundles.full`，Release 走 verified draft | `app.asset` 保持瘦包语义；full 有独立资产、哈希和 `includes` 契约 |

---

## 1. 产物矩阵与命名

| 通道 | 瘦包 / `app.asset` | full / `bundles.full.asset` | runtime 与 QEMU | 更新 |
|---|---|---|---|---|
| `windows-amd64` | `pwnbox.exe` | `pwnbox-full-setup-<v>-win64.exe` | runtime/QEMU 有独立组件；full 全部内置 | Windows app 可 bsdiff/原地替换 |
| `darwin-amd64` | `pwnbox-<v>-darwin-amd64.zip` | `pwnbox-full-setup-<v>-darwin-amd64.zip` | 瘦包内置 runtime；full 另含锁定的 Intel 原生 QEMU 组件 | 手动替换 `.app` |
| `darwin-arm64` | `pwnbox-<v>-darwin-arm64.zip` | `pwnbox-full-setup-<v>-darwin-arm64.zip` | 同上，使用 ARM 原生 QEMU 组件 | 手动替换 `.app` |
| `linux-amd64` | `pwnbox-<v>-linux-amd64.tar.gz` | `pwnbox-full-setup-<v>-linux-amd64.tar.gz` | 瘦包内置 runtime，QEMU 可由系统/组件流程提供；full 含锁定的 Linux 原生 QEMU 组件 | 手动替换 |

命名规范：

```text
Windows app       pwnbox.exe
Unix 瘦包         pwnbox-<ver>-<os>-<arch>.zip | .tar.gz
全平台 full       pwnbox-full-setup-<ver>-<platform>.exe | .zip | .tar.gz
Windows runtime   pwnbox-runtime-<ver>-win64.zip
Windows QEMU      pwnbox-qemu-<ver>-win64.zip
共享 kernel       pwnbox-kernel-<ver>.zip
共享 image        pwnbox-pwn-ubuntu24.oci.tar
Windows patch     pwnbox-<from>-to-<to>-win64.bsdiff
```

**说明**

1. 所有 full 的内容契约固定为 `app/runtime/qemu/kernel/image`；kernel/initramfs 与 OCI image
   是 amd64 客户机资产，所有宿主平台共享。
2. Unix 瘦包保留 app + 内置 runtime；QEMU 可由系统包管理器或组件流程提供，kernel/image
   可按需下载或离线导入。
3. macOS runtime 位于 `.app/Contents/MacOS/` 并随 bundle 签名；Linux runtime 与 app 同目录。
4. 当前发布格式是 Windows `.exe`、macOS ZIP、Linux tar.gz；DMG、AppImage、deb 均属于后续
   可选工作，不在当前资产集合中。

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
  "generated": "<RFC3339 timestamp>",
  "channels": {
    "windows-amd64": {
      "app": { "asset": "pwnbox.exe" },
      "components": []
    },
    "darwin-arm64": {
      "app": { "asset": "pwnbox-<v>-darwin-arm64.zip" },
      "components": [],
      "bundles": {
        "full": {
          "asset": "pwnbox-full-setup-<v>-darwin-arm64.zip",
          "format": "zip",
          "updateMode": "manual",
          "includes": ["app", "runtime", "qemu", "kernel", "image"]
        }
      }
    },
    "linux-amd64": {
      "app": { "asset": "pwnbox-<v>-linux-amd64.tar.gz" },
      "components": [],
      "bundles": { "full": {} }
    }
  },
  "app": { "asset": "pwnbox.exe" },
  "components": []
}
```

顶层 `app/components` 仍是 Windows channel 镜像。Unix channel 的 `app.asset` 始终指瘦包，
full 只放在可选 `bundles.full`；其节点还含 `version/size/sha256`，上传索引会收集该引用。

组件节点示例：

```json
{
  "id": "qemu", "platforms": ["windows-amd64"],
  "asset": "pwnbox-qemu-8.2.0-r2-win64.zip", "kind": "zip", "target": "data"
}
{
  "id": "runtime", "platforms": ["darwin-arm64"],
  "bundled": true, "kind": "bundled", "asset": ""
}
{
  "id": "qemu", "platforms": ["darwin-arm64"],
  "bundled": true, "kind": "bundled", "asset": "",
  "files": ["..."]
}
```

Unix 组件节点同时记录 full 内的 bundled 文件集合与 QEMU 来源/许可 metadata；瘦包运行时可
使用系统 QEMU 或组件流程。`bundles.full.includes` 则独立描述完整包内容，两者用途不同。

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
3. `channel.app.asset` 始终表示瘦包/主程序；增加 full 时只加可选 `bundles.full`，不把 full 塞进 `app.asset`。
4. 任何客户端要用的清单（联网、缓存、内置快照）都遵守同一条结构规则。
5. 校验只认 `platforms`，不认文件名。

### 3.4 内置快照（`app/manifest_snapshot.json`）

- 快照形状为 `{schema:4, channels:{各发布通道的 components}, components:[Windows 镜像]}`，
  剔除所有 `app`、`bundles` 与 `generated`，避免 app 自引用哈希。
- 仓库中的已评审版本是组件复用锁：Windows 顶层组件顺序固定为 runtime/qemu/kernel/image，
  kernel/image 的资产名和逐文件元数据由此传给 Unix full。
- 每个 Unix 平台 job 用 `platform-components.py --snapshot-output` 临时加入本 channel 后再编 app；
  最终 Windows 汇总 job 会生成包含全部 channel components 的快照并重建 Windows app（若快照变化）。

---

## 4. CI 流水线

### 4.1 job graph

```text
                         ┌─ macOS amd64：slim + full ─┐
reusable CI ─────────────┼─ macOS arm64：slim + full ─┼─► Windows 汇总 job ─► draft 校验 ─► latest
                         └─ Linux amd64：slim + full ──┘    ├─ Windows slim/full
                                                            ├─ 合并 schema 4 / snapshot
                                                            └─ checksums / index / verify
```

### 4.2 各 job 要点

| job | runner | 关键动作 |
|---|---|---|
| reusable CI | 各 CI runner | app 单测、runtime/guest-agent 检查、Python 语法与组件快照一致性 |
| QEMU components | 三个原生 runner | 仅在组件版本变化时 stage、验证、确定性打包、attest 并发布平台 QEMU 组件 |
| macOS amd64 | `macos-15-intel` | 下载并验证锁定 QEMU 组件；生成平台 fragment；构建、签名并校验 slim/full `.app.zip` |
| macOS arm64 | `macos-latest` | 同上，目标为原生 arm64 app/runtime 与 x86-64 客户机 QEMU |
| Linux amd64 | `ubuntu-22.04` | 安装 WebKitGTK 4.1 构建依赖；下载并验证锁定 QEMU 组件；构建 slim/full tar.gz |
| Windows 汇总 | `windows-latest` | 验证上一版组件锁；构建 Windows app/runtime/full；合并 channels；生成 snapshot、patch、checksums/index；验包并事务式发布 |

Windows 汇总的运行步骤统一用 `shell: bash`；macOS/Linux job 也使用 runner 的原生 bash。

### 4.3 三个 full 辅助脚本与复用锁

| 脚本 | 职责 |
|---|---|
| `scripts/stage-qemu.py` | 只接受目标原生 runner；在独立 QEMU 组件 workflow 中从 Homebrew/Ubuntu 收集 x86-64 QEMU、依赖、插件和固件，并在 app release 中复核下载组件。 |
| `scripts/qemu-component.py` | 确定性封装/验证/解包平台 QEMU ZIP，维护三平台总锁，并交叉验证 metadata 与 platform fragment。 |
| `scripts/platform-components.py` | 将 QEMU metadata 转成 Unix full fragment；full runtime/QEMU 为 bundled，瘦包 snapshot 的 QEMU 使用 system provider，kernel/image 从已评审 Windows snapshot 复制。 |
| `scripts/materialize-full-assets.py` | 按 fragment 验证 kernel ZIP 和 OCI tar 的资产级/文件级 size+SHA-256，物化一对 amd64 boot assets 与唯一镜像，生成 full 资产 metadata。 |

复用锁的流程是：Unix job 从仓库内已评审 snapshot 读取 kernel/image 资产名，从上一稳定版下载
同名资产；`platform-components.py` 保留其锁定节点，`materialize-full-assets.py` 做内容校验。
Windows 汇总 job 再次验证上一 Release 的 manifest、`SHA256SUMS.txt`、GitHub digest 和 ZIP 成员，
并要求最终构建/复用节点等于 reviewed embedded component lock。组件内容变化必须显式更新版本与
快照，不能只替换二进制后继续沿用旧版本。

### 4.4 精确资产契约

| 通道 | 必存在资产 |
|---|---|
| windows-amd64 | `pwnbox.exe`、`pwnbox-full-setup-<v>-win64.exe`、runtime/QEMU/kernel/image 组件、`manifest.json`、`SHA256SUMS.txt`；有历史版本时另有 `.bsdiff` |
| darwin-amd64 | `pwnbox-<v>-darwin-amd64.zip`、`pwnbox-full-setup-<v>-darwin-amd64.zip` |
| darwin-arm64 | `pwnbox-<v>-darwin-arm64.zip`、`pwnbox-full-setup-<v>-darwin-arm64.zip` |
| linux-amd64 | `pwnbox-<v>-linux-amd64.tar.gz`、`pwnbox-full-setup-<v>-linux-amd64.tar.gz` |
| 全局 | `manifest.json` 中每个 app/patch/component/`bundles.full` 引用都必须在精确上传索引中，且 size/SHA-256 一致 |

每个 Unix full 还会被解包检查：必须含 app、runtime、QEMU 必需文件、成对 amd64
kernel/initramfs 和唯一 OCI image；这些成员的 size/SHA-256 必须等于 channel fragment。

### 4.5 失败与回滚

- 发布先创建 draft，上传精确索引后等待 GitHub size/digest 就绪，并验证 tag 指向目标 commit；
  全部通过后才取消 draft 并设为 latest，失败 run 不会留下半套公开资产。
- 已公开同 tag 仅在资产完全一致时幂等成功；需要替换时必须显式 `republish=true`，先降为 draft，
  再上传并重新执行同一套校验。
- 回滚可同 tag 重传修正后的 `manifest.json`，但替换后仍需保证所有 channel 引用与哈希自洽。

---

## 5. macOS 分发

### 5.1 当前 ZIP

当前只发布保留 `.app` 的确定性 ZIP：瘦包和 `pwnbox-full-setup-*-darwin-*.zip`。full 在
`Contents/Resources/payload/` 内增加锁定原生 QEMU 组件与共享 amd64 assets；workflow 解压两种包后
都执行 `codesign --verify --deep --strict`，并对 full QEMU 做 `--version` 冒烟。DMG 是后续可选
格式，不属于当前资产集合。

### 5.2 ad-hoc 签名与未公证提示

默认使用 ad-hoc 签名，未做 Developer ID 公证。跨机器首次打开需在「系统设置 → 隐私与安全性 →
仍要打开」，或执行：

```bash
xattr -dr com.apple.quarantine /Applications/pwnbox.app
```

Release 文案必须保留这条提示，不能写成已公证或双击即开。

### 5.3 更新策略

- `.app` 内二进制替换会使签名失效，因此 macOS 不做原地自更新或 bsdiff。
- channel 的 `app.asset` 是瘦 ZIP，`bundles.full.asset` 是完整 ZIP；当前 `updateMode` 均为
  `manual`，检查更新后提示用户下载并替换整个 `.app`。

---

## 6. Linux 分发

### 6.1 ABI 与基线

1. Wails 默认绑定 WebKitGTK 4.0/libsoup2；本链路固定 `-tags webkit2_41`，使用
   WebKitGTK 4.1/libsoup3，不能混用。
2. CGO 二进制受构建机 glibc 符号版本约束，因此 Release 固定原生 `ubuntu-22.04` runner，
   而不是在较新系统构建后假设向后兼容。

### 6.2 构建与运行依赖

- workflow 在 Ubuntu 22.04 安装 `libgtk-3-dev`、`libwebkit2gtk-4.1-dev`，app 以
  `webkit2_41` 构建。
- full QEMU 组件由独立 workflow 在 Ubuntu 22.04 通过 `stage-qemu.py` 原生便携化，收集非
  glibc 动态依赖、插件、Seabios/x86 固件、wrapper、许可和 `SOURCE.txt`；app release 只下载
  `qemu-components.lock.json` 指定的已验证 ZIP。
- **full 仍需目标系统提供 WebKitGTK 4.1 GUI 运行库**；便携化只覆盖 QEMU，不把 Wails GUI
  依赖打进 tar.gz。
- 瘦包还需系统包管理器提供 QEMU，或按组件流程处理。

### 6.3 当前包形态

```text
pwnbox-<v>-linux-amd64.tar.gz
    app + runtime_linux_amd64 + LICENSE/NOTICE/README
pwnbox-full-setup-<v>-linux-amd64.tar.gz
    app + runtime + 便携 QEMU + amd64 kernel/initramfs + OCI image + 文档
```

当前不发布 AppImage 或 deb；后续若增加包管理器格式，再单独定义更新策略。

---

## 7. Release 文案模板

### 7.1 固定八段（脚本生成骨架，人只补 7、8）

1. 一句话摘要 + 版本 + 日期
2. **下载选择表**（OS × 架构 → 文件 → 前置条件）
3. 变更：`feat` / `fix` / `perf` / `refactor` 分组，破坏性变更置顶
4. 组件版本表（runtime / qemu / kernel / image + 是否需升级）
5. 下载/升级方式（Windows app 更新；Unix 瘦包与 full 的选择；macOS 替换 `.app`；Linux 解压覆盖）
6. 校验：`SHA256SUMS.txt` + 逐资产 sha256
7. 已知限制（Apple Silicon 走 TCG 慢、macOS ad-hoc/未公证、Linux full/瘦包均需 WebKitGTK 4.1、Windows arm64 未测）
8. 链接（`docs/build.md` / `docs/build-macos.md` / `docs/pipeline.md`）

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
- 每个平台、每种包形态的**前置依赖**：macOS full 已含 QEMU，瘦包可用系统 QEMU；Linux
  full/瘦包都需 WebKitGTK 4.1，瘦包另需系统/组件 QEMU。
- **签名状态**：当前 macOS 为 ad-hoc + 未公证，必须贴 `xattr` 命令。

---

## 8. 分阶段实施

| 阶段 | 内容 | 触及 | 验收 |
|---|---|---|---|
| **P0** 平台地基（1 天） | cherry-pick arch 修复；合 PR #5；PR #6 转 darwin 覆盖层；补 linux 平台实现；CI 加 mac/linux **只编译不发布** | `app/*_darwin.go`、`app/*_linux.go`、`ci.yml` | 三平台 CI 全绿；Windows 发布产物名/数量与 v0.1.3 完全一致 |
| **P1** 清单多通道（已完成） | schema 4（channels/platforms/bundled/provider）；客户端按精确平台选取；顶层保留 Windows 镜像 | `components.go`、`update.go`、`make-release.py`、`manifest_snapshot.json` | v0.1.3 老客户端继续读顶层 Windows 节点；新客户端不会跨平台误选 |
| **P2** slim/full 出包（已实现，待首发） | macOS/Linux 瘦包 + full；Windows full 纳入镜像；原生 QEMU 便携化；`bundles.full` 与精确资产验证 | `release.yml`、三个 full 辅助脚本、`make-platform-package.py`、平台构建脚本 | 下一个 tag 验证四通道、四种 full 内容、首装自动导入与 Windows 兼容资产 |
| **P3** 打磨（按需） | Developer ID + 公证 + staple；AppImage/deb；补丁保留策略；`docs/release.md` 固化流程 | `release.yml`、`docs/release.md` | 冷启动无 Gatekeeper 拦截；发版手册可交付他人执行 |

---

## 9. 风险台账

| 风险 | 影响 | 处置 |
|---|---|---|
| macOS ZIP 未公证 | Gatekeeper 首次拦截 | 保持 ad-hoc 逐层签名；Release 置顶 `xattr`/设置页路径；后续再补 Developer ID |
| Apple Silicon 走 TCG | 首次起 VM、编译、pwndbg 明显慢 | Release 明写；不做 arm64 客户机 |
| Linux WebKitGTK 4.1 缺失 | slim/full GUI 都无法启动 | Release 与包内 README 明写系统依赖；构建固定 `webkit2_41` |
| QEMU 来源/版本漂移 | 许可与排障信息不准确 | 原生 runner 便携化；每包带 `SOURCE.txt`，metadata 记录 Homebrew/dpkg 包版本与文件哈希 |
| Linux 基线漂移 | 新 glibc 构建无法在旧系统运行 | 固定 `runs-on: ubuntu-22.04`，Go toolchain 由 setup-go 精确安装 |
| manifest 顶层镜像漏生成 | 老客户端拿不到更新 | 汇总代码从 Windows channel 复制；最终验证顶层 `app.asset == "pwnbox.exe"` |
| shared kernel/image 被静默替换 | 各平台 full 内容不一致 | 资产名来自 reviewed snapshot；下载后按 size/SHA-256 验证；最终 fragment 与锁比较 |
| 组件内容变了但版本没升 | 客户端以为已最新 | Windows seed 与最终 contract 都比较内容身份并 fail |
| 四平台 slim/full 体积上涨 | Release 资产总量增加 | kernel/image 只上传一份共享组件；full 内复用相同已验证内容 |

---

## 10. 当前实现文件

**full 增量脚本与测试**

```text
scripts/stage-qemu.py
scripts/platform-components.py
scripts/materialize-full-assets.py
app/bundled_install_test.go
```

**主要组装/客户端改动**

```text
.github/workflows/release.yml
app/app.go app/components.go app/manifest_snapshot.json
scripts/artifact_utils.py scripts/build-macos.sh scripts/make-installer.py
scripts/make-platform-package.py scripts/gen-sums.py
```

**文档**

```text
README.md NOTICE scripts/README.md
docs/build.md docs/build-macos.md docs/pipeline.md
docs/release-multiplatform-plan.md
```

`make-installer.py` 与 `app/payload.go` 仍是 Windows 单文件自解包形态；Unix full 由
`make-platform-package.py` 生成 ZIP/tar.gz。runtime 继续使用既有 KVM/HVF/WHPX/TCG 平台抽象。
