# 可配置项与硬编码排查清单

> 排查范围：`app/`（GUI）+ `runtime/`（守护进程与 CLI），排除 `_test.go`。
> 口径：只列**实测或读码确认**的项，不列猜测。级别定义见文末。

## 0. 结论

Windows 便携版「ensure VM 失败 → qemu-system-x86_64 not found」不是偶发，而是**两套目录契约从没对齐**：
组件安装器按 manifest 的 `qemu/bin/...` 落盘，运行时解析器只找 `< HOME >/qemu/<goos>_<goarch>/bin`。
当前已修（`P0-1`）。除此之外还有 **一个同类契约问题（P1）** 和 **一批写死常量**，它们平时不响，一换布局/换版本/多实例就响。

## 1. 清单

### A. 路径与布局契约

| 编号 | 位置 | 写死了什么 | 触发条件 | 后果 | 级别 | 现在能改吗 |
|---|---|---|---|---|---|---|
| A1 | `runtime/pkg/vm/qemusetup/install.go` `bundledQEMUDirs()` | 只找 `<PWNBOX_HOME>/qemu/<goos>_<goarch>/bin` | 组件落在 `<HOME>/qemu/bin` | QEMU 永远 not found | **P0 已修** | 环境变量 `PWNBOX_QEMU_DIR` |
| A2 | `app/app.go:1321` `startDaemonProcess()` | daemon 只拿到 `PWNBOX_HOME` / `PWNBOX_ADDR` | 用户想覆盖 qemu / runtime / 内核路径 | daemon 无法感知任何覆盖，只能靠自解析 | **P1** | 否（必须改代码） |
| A3 | `app/app.go:1344` `runtimePath()` | 只认 `exe/runtime_windows_amd64.exe` 或向上 4 层 `runtime/…` | 改名、换架构、放别处 | 「runtime 未就绪」，且报错不说是找了哪些路径 | P1 | 环境变量 `PWNBOX_RUNTIME`（未暴露 UI） |
| A4 | `app/app.go:1516-1517` | `initramfs-6.12-lts-amd64.img`、`kernels/current`、内容 `6.12-lts` | 升级内核版本 | 名称失配 → 「组件已装但不可用」 | P1 | 否 |
| A5 | `app/app.go:1539` + `app/components.go:207` | `images/manifests/pwnbox/pwn/ubuntu24.json` | 换镜像 repo/tag | 判不出镜像已导入，向导反复要求导入 | P1 | 否 |
| A6 | `app/app.go:1554` | `strings.Contains(name,"pwnbox/pwn")` + `tag=="ubuntu24"` | 同上 | 同上，且是字符串模糊匹配 | P1 | 否 |
| A7 | `app/app.go:1441`、`runtime/pkg/config/config.go:113` | 默认数据目录 `~/.helloctf` | 无 `PWNBOX_HOME`、无便携 `data/` | 与便携版各起一套环境、抢同一端口 | P2 | 设置页「数据目录」✅ |
| A8 | `app/app.go:1387` `settingsFilePath()` | 固定写在 exe 旁 | 装在 Program Files | 设置写入失败（有 UserConfig 兜底，但**读**仍读 exe 旁 → 写入与读取不同源） | P2 | 否 |
| A9 | `runtime/cmd/runtime/daemon_api.go:244` | `run/pwnbox-daemon.pid` | 多实例/异常退出残留 | `daemon stop` 拒绝执行并删 pid 文件（实测触发） | P1 | 否 |

### B. 端口与地址

| 编号 | 位置 | 值 | 冲突/失效场景 | 级别 | 现在能改吗 |
|---|---|---|---|---|---|
| B1 | `app/app.go:29` | daemon `127.0.0.1:19735` | 同机多实例、端口被占 | P1 | 否 |
| B2 | `app/app.go:1081` | RAW `127.0.0.1:9222` | 残留进程占用（注释里已承认会闪退） | P1 | 否 |
| B3 | `runtime/pkg/config/config.go:150` | `AgentBasePort: 19090` | 端口被占、与别的服务撞车 | P2 | config.json 可改，UI 无入口 |
| B4 | `runtime/pkg/config/config.go:264` `NextPort()` | 端口**动态计算**（base + 已有 VM 数） | VM 重启后端口漂移；GUI 若缓存旧端口就断 | P1 | 否 |
| B5 | `runtime/cmd/runtime/daemon_api.go:191` | CLI 默认走 `<HOME>/run/pwnbox.sock` | GUI 拉起的 daemon 只听 TCP → CLI 全部 connection refused（实测） | P1 | 环境变量 `PWNBOX_ADDR` |
| B6 | `runtime/cmd/runtime/daemon_api.go:201` | 代理绑定 `127.0.0.1` | 需要局域网访问容器端口 | P2 | 环境变量 `PWNBOX_PROXY_BIND` |

### C. 名字与标识（同名常量分散多处）

| 编号 | 位置 | 常量 | 风险 | 级别 |
|---|---|---|---|---|
| C1 | `app/app.go:30` vs `runtime/pkg/vm/rootfs/initscripts.go:4` | `helloctf-vm` | 两处各自定义，改一处必漏 | P2 |
| C2 | `app/app.go:1825` 默认 `config.json` | VM 定义键 `default-amd64`（运行时侧 `image_platform.go:58` 也特判这个名字） | 实际 VM 名是 `helloctf-vm` → 命中「未定义 VM」兜底分支 → 端口走 B4 | P1 |
| C3 | `runtime/cmd/runtime/daemon_api.go:253`、`app/app.go:1364` | `run/admin.token` | 名字分散在两侧 | P2 |

### D. 环境假设

| 编号 | 假设 | 不成立时 | 级别 |
|---|---|---|---|
| D1 | exe 目录可写（设置、日志） | 装入 Program Files → 设置静默丢失 | P2 |
| D2 | 单实例单用户（固定端口 + pid 文件） | 双开抢 19735/9222 | P1 |
| D3 | SSH / 非交互上下文能拉起常驻进程 | 会话结束被回收（实测：PID 6480 直接消失） | P2（只影响自动化，不影响终端用户） |
| D4 | 用户机器可 `choco/winget install qemu` | 无网/无权限；且装了第二个 QEMU 会盖住 A1 类问题（doctor 的提示就是这么写的） | P2 |

### E. 错误信息可诊断性

| 编号 | 位置 | 现状 | 建议 |
|---|---|---|---|
| E1 | `install.go:33` `"%s not found, install it and retry"` | 只说"没找到"，不说找了哪些目录 | 列出实际搜索过的路径 + 解析来源（env / bundled / PATH / Program Files） |
| E2 | `runtime doctor` | 只给 `[MISS]` 一行 | 加 `--json`，把搜索路径与命中结果给 UI 渲染 |

## 2. 设置页应该暴露什么（建议）

现在 `appSettings` 只有 `dataDir` 一个字段。建议扩成下面这张表，**全部可选，缺省即当前行为**：

```go
type appSettings struct {
    DataDir       string `json:"dataDir,omitempty"`       // 已有
    QemuDir       string `json:"qemuDir,omitempty"`       // → PWNBOX_QEMU_DIR
    QemuBiosDir   string `json:"qemuBiosDir,omitempty"`   // → PWNBOX_QEMU_BIOS
    RuntimePath   string `json:"runtimePath,omitempty"`   // → PWNBOX_RUNTIME
    KernelDir     string `json:"kernelDir,omitempty"`     // 内核 + initramfs 根
    ImageDir      string `json:"imageDir,omitempty"`      // OCI 镜像库根
    DaemonAddr    string `json:"daemonAddr,omitempty"`    // 默认 127.0.0.1:19735
    RawPort       int    `json:"rawPort,omitempty"`       // 默认 9222
    AgentBasePort int    `json:"agentBasePort,omitempty"` // 默认 19090
    ProxyBind     string `json:"proxyBind,omitempty"`     // 默认 127.0.0.1
}
```

界面：在「设置 → 运行时」面板下加一块可折叠的「高级 · 路径与端口」，每行三件套：
`当前生效值（mono）` + `选择/编辑` + `恢复默认`，底部一行小字说明**生效方式**（重启运行时 / 重启应用）。

### 必须一起做对的四件事（否则加了设置项还是白搭）

1. **单一真源**：新增 `settings.EnvForDaemon() []string`，`startDaemonProcess()`、`releaseSandbox()`、
   CLI 调用全部走它。现在三处各写一遍 `PWNBOX_HOME`/`PWNBOX_ADDR`（`app.go:220`、`app.go:1321`），
   加一个变量就得改三处 —— 这正是 A1 漏掉 `PWNBOX_QEMU_DIR` 的结构性原因。
2. **校验前置**：改路径时立刻验（qemu 试跑 `--version`、runtime 试跑 `--version`、目录存在性），
   端口先 `net.Listen` 试绑再落盘。不要等用户点「启动」才报错。
3. **显示实际命中**：设置页展示"当前解析到的 qemu 是 `…\data\qemu\bin\qemu-system-x86_64.exe`（来源：bundled）"。
   这次排查绕的最大弯路就是不知道它到底找了哪儿。
4. **端口落盘**：把选定的 agent 端口写回 `config.json` 的 VM 定义，杜绝 B4 的漂移。

## 3. 建议实施顺序

1. `P0-1` 已修（含回归测试）
2. 统一 env 注入（第 2 节第 1 条）+ 设置项：`QemuDir` / `RuntimePath` / `AgentBasePort` / `RawPort` / `DaemonAddr`
3. 修 `B5`（CLI 传输默认值）+ `A9`（pid 身份校验容差）
4. `E1` / `E2`：错误信息与 doctor 输出搜索路径
5. `A4` / `A5` / `A6` / `C2`：把版本号、镜像 ref、VM 名收进配置，不再用字符串匹配

## 4. 级别定义

- **P0**：当前必然复现，功能直接不可用
- **P1**：特定（但常见）条件下复现，或让 CLI / 自动化能力整体失效
- **P2**：设计脆弱点，平时不响，改动/迁移/多实例时咬人

## 5. 落地状态（v0.1.2）

以下改造已随 v0.1.2 落地，清单里对应项不再是「潜在风险」。

| 原问题 | 落地方式 | 落点 |
| --- | --- | --- |
| 配置「写入兜底、读取不兜底」 | `loadSettings` / `saveSettings` 共用 `settingsCandidates()`：便携优先 → `%AppData%\pwnbox`；写入前判断目录可写 | `app/paths.go` |
| `InstallTo` / `PrepareInstall` 污染下载目录 | 新增 `saveSettingsIn(installDir, …)`，只写目标安装目录（不可写才退用户配置目录） | `app/paths.go`、`app/app.go`、`app/components.go` |
| `~/.helloctf` 静默回退 | v0.1.2 曾收窄为「仅迁移一次」；v0.1.3 起明确改回**默认数据目录**（用户目录下 `.helloctf`），自定义安装位置时数据跟随为 `<安装位置>\data`，见 6.3 | `currentDataDir` / `homeDataDir` |
| 双端环境靠散落传参 | `BuildRuntimeEnv()` 单一构造器；daemon 启动、`vm stop`、安装启动全部走它 | `app/paths.go` |
| runtime 各自拼路径 | 新增 `pkg/paths`：`env > <home>/<组件> > <exeDir>/<组件> > 系统路径`，每次解析返回命中来源与完整搜索顺序 | `runtime/pkg/paths` |
| `EnvStatus` / `components.go` 写死版本 | 由 `kernels/current`（回退 `config.json`）+ 通配兜底解析；镜像 manifest 用 glob | `kernelTagIn` / `assetProblem` / `imageManifestPathIn` |
| `C:\Program Files\qemu` 写死 | 改用 `ProgramFiles` / `ProgramFiles(x86)` / `LocalAppData` 环境变量 | `qemuSearchDirs`、`pkg/paths` |
| 端口写死、多实例串台 | `daemon.addr` 落盘在 `<DataDir>/run/`；启动前用 `/v1/health` 的 `home` 判断占用者，非本实例则自动换端口；RAW 端点同样可配置 | `daemonAddress` / `ensureDaemon` |
| 迁移后卸载脚本删旧目录 | 改为注册表卸载项里的 `PwnboxDataDir` 单一记录（v0.1.3 重做，见 6.2）；`SetDataDir` 迁移前优雅停机、流式复制、刷新记录 | `app/uninstall_windows.go`、`switchDataDir` |
| 不可写目录自更新必失败 | 安装目录不可写时暂存到 `%TEMP%`，以新 exe 作为提权助手（`ShellExecute runas`）等旧进程退出后替换并重启；`UpdateStatus.canAutoUpdate` 提前告知 | `app/update.go`、`app/update_windows.go` |
| 复杂路径 | 选目录即校验：含英文逗号/引号（QEMU 参数解析）、不可写、可用空间 < 1.5GB | `validateSetupPaths` |
| 缺少机器可读自检 | `runtime doctor --json` 输出 checks + 每条路径的 `source` / `searched` | `runtime/cmd/runtime/doctor.go` |

仍未做（保留为后续）：

- 设置页尚未提供 `qemuDir` / `qemuBios` / `proxyBind` / `daemonAddr` 的输入控件（后端已支持，前端待接）。
- `uninstall.cmd` 已改读 sidecar，但注册表未额外记录 `DataDir`；如需「注册表兜底」再加一条字符串值即可。

## 6. 后续补充（v0.1.3）

### 6.1 专业设置：四个覆盖项收进独立面板

常规设置页只留一个入口「打开专业设置」，进去之前先弹一次风险确认；进去后每行右侧显示**当前实际生效值**，
这样「留空＝自动探测」到底会发生什么一目了然，不用去翻文档。

| 项 | 覆盖字段 | 校验 |
| --- | --- | --- |
| QEMU 目录 | `qemuDir` → `PWNBOX_QEMU_DIR` | 目录存在且含 `qemu-system-*.exe`；拒绝含英文逗号/引号（QEMU 参数解析会坏） |
| 固件目录 | `qemuBios` → `PWNBOX_QEMU_BIOS` | 目录存在且含 `bios-256k.bin` |
| 代理绑定 IP | `proxyBind` → `PWNBOX_PROXY_BIND` | 必须是 IP（`127.0.0.1` / `0.0.0.0` …） |
| 本地服务地址 | `daemonAddr` | `IP:端口`，且必须是回环地址（与 runtime 的 `validateLoopbackTCPAddr` 同口径） |

改 `daemonAddr` 会**当场切换 daemon**：先优雅停旧实例 → 新地址拉起 → 失败自动回滚到原配置；
其余三项在下一次启动虚拟机/服务时生效。设置页顶部的「地址 / RAW 端点」也改为显示真实解析结果，
不再写死 `127.0.0.1:19735` 与 `9222`。

后端：`AdvancedSettings` / `SaveAdvancedSettings` / `ResetAdvancedSettings`（`app/advanced.go`）。

### 6.2 卸载：注册表单一记录 + 程序自卸载（不再生成 .cmd）

上一版用「5 处候选路径 + sidecar 文本 + 现写 `uninstall.cmd`」，这是在自造协议：
路径要靠猜、记录有多份会互相打脸、批处理还不受控（编码/UAC/杀软）。现在按 Windows 安装器
的通行做法重做：

**记录只有一处：注册表卸载项**

`HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\pwnbox` —— 「设置 → 应用 → 已安装的应用」
读的就是这里，写在这里也就自动出现在系统卸载列表里。字段沿用约定：

| 值 | 用途 |
| --- | --- |
| `DisplayName` / `DisplayVersion` / `Publisher` / `DisplayIcon` | 列表里显示的名称、版本、图标 |
| `InstallLocation` | 安装目录（卸载时删哪个目录） |
| `UninstallString` | `"<install>\pwnbox.exe" --uninstall` |
| `QuietUninstallString` | `"<install>\pwnbox.exe" --uninstall --quiet` |
| `PwnboxDataDir` | 本应用的数据目录（迁移/安装时刷新，唯一记录） |
| `NoModify` / `NoRepair` / `EstimatedSize` | 标准项 |
| `InstallSource` | 安装来源目录 |

**卸载器就是程序自己**（NSIS 的 `uninst.exe`、Inno 的 `unins000.exe`、MSI 的 `msiexec` 同一思路）：

```
pwnbox.exe --uninstall            设置→应用里点卸载；系统 MessageBox 列目录并让用户选
pwnbox.exe --uninstall --quiet    静默：保留数据
pwnbox.exe --uninstall --data=<dir> --yes   设置页里已确认过，不再二次弹窗
pwnbox.exe --purge --install=<dir> --data=<dir> --wait=<pid>   %TEMP% 里的清理副本
```

删除逻辑全在 Go 里（`removeDirWithRetry` 重试等句柄释放），没有任何脚本：

- 只结束沙箱侧进程（`runtime_windows_amd64.exe` / `qemu-system-x86_64.exe`），
  **绝不按名字杀 `pwnbox.exe`** —— 卸载程序自己就是它，另一个实例也可能在跑；
- **先删程序目录，成功后才动数据目录**：程序目录删不掉（还有实例开着）就整体失败、
  数据原封不动 —— 避免出现「数据没了、程序还在」这种最坏结果；
- 运行中的 exe 删不掉自己，所以把自身复制到 `%TEMP%\pwnbox-uninstall-<ts>.exe`，
  父进程退出后由副本删目录（Inno 的 `_iu*.tmp`、NSIS 的 `$TEMP` 副本同理）；
  副本自己留在 %TEMP%，下次运行 `cleanStaleHelpers()` 顺手清掉；
- 注册表与 `%APPDATA%\pwnbox` 只在「卸的就是登记过的那份安装」时才清，
  否则会顺手删掉另一份安装的记录与配置（隔离目录里跑卸载测试也靠这条保命）。

**数据目录只在没有记录时才让用户指定**：记录（`PwnboxDataDir`）→ 旧版本没写注册表时回落设置文件
→ 都没有就由用户在面板里选。手工指定的路径必须能验证（`.pwnbox-data` 标记或 `initramfs/`），
注册表里我们自己写的记录则直接可信 —— 不再扫 `<exe>/data`、`~/.helloctf` 这类「可能是」的位置。

老版本遗留的 `uninstall.cmd`、`pwnbox-data-dir.txt`、`%APPDATA%\pwnbox\*.txt` 在安装/迁移/启动时
被 `cleanupLegacyUninstallArtifacts()` 删掉；`UninstallString` 也在启动时被纠正回 exe。

实测（隔离目录，删的是临时的 `C:\temp\un-e2e`）：

- `--purge` 删掉 install/data 两个目录、注册表项、`%APPDATA%\pwnbox`，无关目录保留；
- 传一个没有标记的目录 → 拒绝删除、退出码 1、目录原样保留；
- `--uninstall --quiet`（等于「设置→应用」里那条）→ 复制副本、父进程退出、副本删掉整个安装目录；
- 再跑一次 → 上次留在 %TEMP% 的副本被清掉；
- 故意占住安装目录里的 DLL 模拟「实例还开着」→ 退出码 1，**安装目录与数据目录都还在**。

新增/重写测试：`app/uninstall_windows_test.go`（归属证据判定、遗留产物清理、参数解析含空格与
结尾反斜杠、包含关系判定、地址与 QEMU 路径校验）。

### 6.3 安装向导、路径选择器与虚拟机管理（v0.1.3）

**默认装到 `~/.helloctf\pwnbox`，数据在它下面的 `data\`**

- 默认安装位置 `C:\Users\<用户名>\.helloctf\pwnbox`（`defaultInstallDir`），
  默认数据目录 `<安装位置>\data`（`defaultDataDir`）。
- 用户换位置时只选 **一次安装位置**，数据目录恒为 `<该位置>\data`（`derivedDataDir`），
  不再问第二遍。
- 安装向导第一步只选安装位置，数据目录是派生的只读值（带「自动跟随」标签）。
- 单文件安装包会把自己解到 `%TEMP%\pwnbox-payload` 再运行，所以「当前 exe 目录」
  绝不能被当成默认安装位置（`EnvStatus.InstallDir` 明确给默认安装位置）。
- 已经有 `data_dir` 配置或便携包里的 `data\` 已铺好时沿用原值 —— 老用户重装不会突然换
  数据位置。想改去设置页的「更改数据目录」。

**专业设置里的路径有选择器**

`qemuDir` / `qemuBios` 两行各带一个「浏览…」按钮（`PickFolder`），选完仍由后端校验
（缺 `qemu-system-*.exe`、缺 `bios-256k.bin`、含英文逗号/引号都会被拦）。代理 IP 与
本地服务地址是地址不是路径，保持手填。

**虚拟机管理：能看见并关掉还在跑的 QEMU**

场景：装过好几份、或上一次被强杀/崩溃退出后，QEMU 还在后台占着 agent 端口与磁盘镜像，
下一次启动就会撞上「虚拟机起不来」，而界面上什么都看不到。

- `GET /v1/vm/processes`：两路合并 ——
  状态文件（`<home>/vms/*.json`，能给出 VM 名/架构/agent 端口）+
  系统进程扫描（`qemu-system-*`，能抓到「状态已丢但进程还在」的孤儿）。
  Windows 用 toolhelp 快照 + `GetProcessTimes`（不起 PowerShell 子进程，面板刷新是毫秒级）；
  类 Unix 扫 `/proc`。每条记录带 `source`（state/scan）与 `ours`（能否确认属于当前数据目录）。
- `POST /v1/vm/kill`：有状态文件的走 `Daemon.Stop`（先 sync 再让来宾自己关机，
  硬杀会丢 page cache）；扫描到的陌生 QEMU 必须 `foreign=true` 才动，界面上是一次二次确认。
  `KillQEMUProcess` 还会校验映像名，拒绝结束非 qemu 进程（PID 复用时不误杀）。
- 界面在「专业设置」弹窗下半部分：列出在跑/来源不明两类，提供刷新与「关闭全部」，
  并提示「残留的虚拟机占着端口与磁盘镜像，会让下次启动失败」。
- 桌面端遇到旧运行时（没有这两个接口）时不说「404」，直接提示「请先更新组件」。

实测：起一个假的 `qemu-system-x86_64.exe`（复制 ping.exe）→ 面板显示「1 个来源不明」
并列出 PID 与路径 → 点「关闭全部」出现二次确认 → 确认后进程消失、列表变空。
单元测试：`pkg/vm/vmprocs_test.go`（列表非 nil、拒绝非 qemu 进程）。
