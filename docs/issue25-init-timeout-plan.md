# Issue #25：TCG 慢启动下初始化超时强制停止 + 启动日志不完整

> 状态：已实施（2026-12-17），见文末「六、实施记录」。
> 原型：`docs/issue25-boot-log-demo.html`（独立 HTML，浏览器打开即可交互）。

## 需求原文（Issue #25）

> 在一些机器因为无法开启 WHPX 硬件加速，只能使用 TCG 情况下，因为性能原因导致初始化超时而强制停止。
> 延迟超时时间，或者弹窗询问用户：初始化进程已持续 xxxx 秒，是否继续等待。
> 另外目前初始化过程的日志显示不完全，希望在初始化的时候滚动输出日志。

目标行为：**初始化不再因为耗时超过阈值被自动终止；全过程滚动输出宿主 / 来宾日志；超过提醒阈值后询问用户「继续等待」还是「停止初始化」。**

---

## 一、现状定位

### 1. 超时强制停止的调用链（根因）

```
StartSandbox() [app/app.go:590]
  └─ ensureSandbox(true) [app/app.go:599]
       ├─ POST /v1/vm/ensure  (doJSON 超时 180s) [app/app.go:622-625]
       │    └─ handleVMEnsure [runtime/cmd/runtime/daemon_api.go:2802]
       │         └─ ensureVMRunning(r.Context(), name, arch) [main.go:512]
       │              └─ autoStartVM(ctx, ...) [runtime/cmd/runtime/main.go:930]
       │                   ├─ daemon.Start(...) [runtime/pkg/vm/daemon.go:306-382]
       │                   │    QEMU 启动后立即返回，不等待 guest 就绪
       │                   └─ connectAgentWithExited(ctx, ...) [main.go:309]
       │                        └─ waitForAgentPing(..., 90s, ...) [main.go:323 → 356-393]
       │                             └─ 90s 到点返回 timeout error
       │                   └─ if err != nil { daemon.Stop(name) } [main.go:976-982]
       │                        └─ Stop → 来宾优雅关机 6s → 未退出则 kill QEMU [daemon.go:765+]
       ├─ POST /v1/containers/create  (doJSON 超时 300s) [app/app.go:642-649]
       └─ POST /v1/containers/{id}/start (doJSON 超时 120s) [app/app.go:655-656]
```

关键点：

- `waitForAgentPing` 的 90s 是**硬截止时间**：到点直接返回 `connect agent: timeout waiting for gRPC Ping`（`main.go:375-378`）。
- `autoStartVM` 只要 `connectAgentWithExited` 返回错误就调用 `daemon.Stop(name)` 清理（`main.go:976-982`），**没有区分「VM 真失败」和「只是慢」**。TCG 冷启动来宾内核 + containerd + guest-agent 很容易超过 90s，于是被直接杀掉。
- app 侧 HTTP 请求也带硬超时：`doJSON` 用 `http.Client{Timeout: timeout}`（`app/app.go:2779-2814`）。超时/断开后 `r.Context()` 被取消，`waitForAgentPing` 同样报错并走 `daemon.Stop()` 清理分支。
- `agentConnPool.client` 也有同样的 90s `waitForAgentPing`（`main.go:438`）；`createContainer` 内部还会再次调用 `resolveVMState` → `ensureVMRunning`（`daemon_api.go:1638`）。
- `chooseAccel` / `runQEMU` 虽然会把 `QEMU accel: tcg`、加速失败回退等写入 QEMU 日志文件，但这些信息从未送到前端。

| 层级 | 位置 | 现状 |
| --- | --- | --- |
| guest-agent 探活 | `runtime/cmd/runtime/main.go:323, 356-393, 438` | 90s 硬超时 → 返回错误 |
| 启动清理 | `runtime/cmd/runtime/main.go:976-982` | 任何连接错误（含超时 / ctx cancel）→ `daemon.Stop()` |
| VM 停止 | `runtime/pkg/vm/daemon.go:765+` | 先 6s 优雅关机，再强制 kill |
| app → daemon HTTP | `app/app.go:624, 649, 656, 2800` | 180s / 300s / 120s 硬超时，无流式输出 |
| 调试追踪 | `runtime/cmd/runtime/agent_trace.go:14-31` | 仅 `PWNBOX_DEBUG` 开启时写 stderr |

### 2. 日志「显示不完全」的原因

- **后端日志只落盘，不推送**：
  - daemon 日志 `run/pwnbox-daemon.log`（`runtime/cmd/runtime/daemon_api.go:444` 重定向 stdout/stderr）；
  - VM 串口 / guest-agent 日志 `vms/.../<vm>.log`（`runtime/pkg/vm/daemon.go` 的 `logFile`）；
  - `agentTracef` 的 host → agent 拨号 / Ping 重试信息只有设置 `PWNBOX_DEBUG` 才输出。
- **前端只收阶段名**：`pwnbox:boot` 只带 `{stage, elapsed}`（`app/app.go:603-611`）；前端 `BOOT_STAGES` 只有 daemon / vm / image / start / ready 五条静态文案（`app/frontend/src/main.js:3329-3347`，渲染 `3352-3372`，监听 `3379-3388`）。`ensureSandbox` 在 `/v1/vm/ensure` 这个长调用期间不会发新事件，所以界面只有一个转圈计时，看不到卡在哪一步。
- 启动遮罩结构非常简单：`app/frontend/src/index.html:140-147`（`.boot-card`：spinner + 文案 + 秒数），样式 `app/frontend/src/main.css:528-546`。

---

## 二、修改方案（落点）

### A. runtime（Go，`runtime/cmd/runtime`、`runtime/pkg/vm`）

1. **新增初始化日志中心**（建议新文件 `runtime/cmd/runtime/init_log.go`）
   - 按 VM 维度维护内存环形缓冲（如 600–1000 行）+ 单调递增 `seq`，字段：`seq / ts / stage / source / level / text`。
   - `source`：`host | daemon | vm | kernel | init | agent | containerd | image | container | done`；`stage`：`daemon | vm | image | container | ready`。
   - 埋点位置：
     - `autoStartVM` / `ensureVMRunning`：配置、kernel/initramfs、加速器选择（WHPX 不可用 → TCG 回退）、QEMU PID；
     - `waitForAgentPing` / `agentConnPool.client`：每次 Ping 重试次数与已等待时长（限频，如每 2–5s 一行）；
     - `daemon.Start / runQEMU / Stop`：启动、回退、退出与停止原因；
     - `ensureImage`（`runtime/cmd/runtime/main.go:225`）：镜像命中 / 拉取 / 导入进度；
     - `createContainer` / `startContainer`（`daemon_api.go:1551, 1893`）：ensureImage、网络、CreateContainer、StartContainer；
     - **VM 串口日志转发**（见下方 1.1）。
   - 埋点独立于 `PWNBOX_DEBUG`；`PWNBOX_DEBUG` 继续只负责开发者 stderr 详细追踪。

1.1 **虚拟机内部日志透出（已核实源码：现成串口输出，直接 tail 即可）**

- 已有事实：
  - `QEMU` 以 `-nographic` 启动，内核命令行含 `console=ttyS0`（`runtime/pkg/vm/daemon.go:608-630`）；
  - `runQEMU` 把 QEMU 的 `Stdout` / `Stderr` 重定向到来宾日志文件 `vms/<vm>/<vm>.log`（`daemon.go:441-453`，`LogFile` 记录在 `VMState` 中）；
  - `/init` 脚本会向串口打印 `[init] Starting containerd...` / `[init] Starting guest-agent...` / `[init] VM ready.`（`runtime/pkg/vm/rootfs/initscripts.go:126-146`）；
  - `guest-agent` 后台启动时继承控制台，Go `log` 输出（前缀 `[guest-agent]`，`guest-agent/main.go:66-67`）也进同一份串口日志，如 `Guest Agent v0.1.0 listening on 0.0.0.0:9090`（guest 内 9090，host 侧映射 `127.0.0.1:<agentPort> → 10.0.2.15:9090`，`daemon.go:1139`）；
  - 因此 **guest-agent 尚未能 RPC 的冷启动阶段**也能看到内核 / init 输出——正好覆盖 TCG 卡住的主要时段。
- 实现：daemon 在 `daemon.Start` 返回 `VMState.LogFile` 后启动 `tailVMLog(vm, logFile)` goroutine：
  - 从文件偏移 0 开始每 100–200ms 读新增字节；检测文件被截断 / 重开（新一次启动）时重置偏移；
  - 按行切分，去除 ANSI / CSI 转义与控制字符，忽略空行，单行截断（如 2KB）；
  - 按内容归类 `source`：`^\[\s*\d+\.\d+\]` → `kernel`；`^\[init\]` → `init`；含 `[guest-agent]` → `agent`；`^\[containerd\]` → `containerd`；其余 → `guest`；
  - 限频（如每秒最多 10 行），超出时合并输出一行「… 已省略 N 行」避免内核/containerd 刷屏冲掉关键日志；
  - 写入同一个初始化日志环形缓冲（stage 跟随当前 `vm` 阶段）。
- `containerd` 自身输出目前在 `/init` 中被重定向到 `/var/log/containerd.log`（`initscripts.go:127`），**不在串口里**；而且 `guest-agent` 要等 socket 就绪后才启动，靠 agent 去 tail 覆盖不到等待阶段。**正确做法：在 `/init` 启动 containerd 时就接管道实时转发**，例如复用同一个静态二进制：
  `containerd -c /etc/containerd/config.toml 2>&1 | /usr/local/bin/guest-agent --log-relay --prefix containerd --tee /var/log/containerd.log &`
  `--log-relay` 在 `guest-agent/main.go` 参数入口最前面处理：逐行读 stdin，原样写入 `--tee` 文件，同时加 `[containerd] ` 前缀写到 stdout（串口）；host 侧 tail 归类为 `containerd`。这样 0s 起就能看到 `starting containerd` / `loading plugin ...` / `successfully booted in ...` 等真实推进日志，而不是等 80s 后补录。

1.2 **TCG 慢启动的隐藏风险：guest 内 30s 等不到 containerd.sock，guest-agent 会直接退出（从代码推断，待实机确认）**

- `initscripts.go:128-129`：`for i in $(seq 1 60); do [ -S /run/containerd/containerd.sock ] && break; sleep 0.5; done`，最多等 30s，随后无条件启动 guest-agent；
- `guest-agent/main.go:165-181`：`NewAgentService()` → `NewContainerManager()`；`container.go:56-64` 在 socket 不存在时返回 `containerd socket not found at ...`，随后 `log.Fatalf("Failed to create container manager: %v", err)` 退出；
- 也就是说：若 TCG 下 containerd 建 socket 超过 30s，**只放宽 host 侧 90s 等待并不会让初始化成功**，guest-agent 早已退出。
- 因此实施时必须同时改 guest 侧：
  - `/init` 脚本把等待 containerd.sock 的时间放宽（如 5 分钟 / 直到取消），并每 10s 打印**带存活证据的心跳**而非干等：
    `[init] waiting for containerd.sock ... 40s · containerd pid=217 存活 · /var/log/containerd.log 5.4 KB（2s 前写入）`（读 `/proc/<pid>` 存活与日志文件大小/mtime）；
  - `guest-agent` 启动时若 socket 尚未就绪，改为带进度重试或至少输出清晰失败日志（不要静默退出）；
  - 配合串口日志转发，这类真实死因会直接显示在启动日志里（`[guest-agent] Failed to create container manager: containerd socket not found ...`），用户和排查者都能看到；

2. **把「超时即失败」改为「阈值提醒，不终止」**
   - `waitForAgentPing` 区分交互式与非交互式（CLI `runtime vm start` / 脚本）：
     - 交互式（daemon 为桌面端启动 VM 的路径）：**移除 90s 硬截止**；到 90s 只由日志中心/状态接口暴露 `reminder` 状态并继续重试，直到 Ping 成功、VM 进程退出（`exited`）或 ctx 被取消（用户停止 / daemon 关闭）。
     - 非交互式 CLI：保留显式超时参数，避免破坏脚本行为。
   - `autoStartVM`：仅在真实失败（`daemon.Start` 报错、VM 提前退出、QEMU 进程启动失败）或用户显式取消时执行 `daemon.Stop(name)`；超时提醒本身不再触发清理。
   - `agentConnPool.client` 的 90s 同样只做软提醒（或只在 ctx / VM 退出时失败）。

3. **daemon 暴露初始化状态/日志接口**（`runtime/cmd/runtime/daemon_api.go`）
   - 最小改动方案（推荐）：
     - `GET /v1/init/status?vm=<name>&after=<seq>` 返回
       `{phase, stage, elapsed_ms, threshold_s: 90, reminder: bool, done: bool, error, lines: [...]}`；
     - `POST /v1/init/cancel`：取消当前初始化 ctx，并停止对应 VM（停掉 `waitForAgentPing` 等待与 QEMU；后台已启动的步骤同样取消）。
     - 前端/App 轮询 `after=<seq>` 增量取日志（300–400ms 间隔即可，足够实时滚动），避免把日志接口做成长连接导致超时。
   - 减少「客户端断开把启动也带走」的影响：
     - `handleVMEnsure` 不再把 `r.Context()` 直接作为初始化 ctx；改为 daemon 生命周期内可取消的 job context（由 `/v1/init/cancel` 或 daemon 退出取消）；
     - 若后续要做彻底，可改为 `POST /v1/init/start`（异步 job）+ `GET /v1/init/status` 轮询；本轮建议先按最小改动落地。

### B. app（Go / Wails，`app/app.go`）

1. `ensureSandbox(progress)`（`app/app.go:599`）：
   - 交互式启动的 `POST /v1/vm/ensure`、`/v1/containers/create`、`/containers/{id}/start` 去掉 180s / 300s / 120s 硬超时（改为无超时或可取消的长请求；取消由 `StopSandboxInit` 控制）；非启动路径（文件树、状态轮询等）的短超时保持不变。
   - 使用可取消的初始化 ctx 保存在 `App` 上；`StopSandboxInit()` 取消 ctx 并调用 daemon `/v1/init/cancel`（兜底调用现有 `/v1/vm/kill` 清理残留）。
   - 启动期间起一个 goroutine 每 300ms 轮询 daemon `/v1/init/status?after=lastSeq`，通过 Wails 事件推送：
     - `pwnbox:init-log`：新日志行（`seq/ts/stage/source/level/text`）；
     - `pwnbox:init-state`：`{phase, stage, elapsed_ms, threshold_s, reminder}`。
   - 兼容保留现有 `pwnbox:boot` 阶段事件（或由 `pwnbox:init-state` 统一替代，前端同步调整）。
2. 新增绑定方法：
   - `ContinueSandboxInit()`：确认继续等待（仅记录 ack；后端不中断，不重置已用时间）；
   - `StopSandboxInit()`：用户主动停止并清理。
3. 提醒节奏（建议，可确认）：
   - 首次在 **90s** 提醒（复用现有 90s 阈值）；用户点「继续等待」后 **每 +120s** 再提醒一次（210s、330s…）；
   - 任何情况下都不自动停止；只有用户点「停止初始化」或真实错误（VM 意外退出、镜像/容器创建失败等）才失败，后者沿用现有「沙箱未能启动」错误面板。

### C. 前端（`app/frontend/src`）

- `index.html:140-147`：把 `.boot-card` 换成启动面板结构：
  - 头部：spinner + 「正在启动沙箱」+ `阶段 n/5 · 当前阶段` + 一行当前动作说明 + 右侧已用时间；
  - 步骤条：本地服务 → 虚拟机 → 工具链镜像 → 做题容器 → 就绪（done / active / pending / stopped，带各步耗时）；
  - 实时日志控制台：等宽字体、时间戳、来源列（host / daemon / vm / kernel / init / agent / containerd / image / container / warn / done，其中 kernel、init、agent、containerd 来自 VM 串口转发）、限高滚动、默认自动滚动；**宿主侧每几秒一次的 Ping 重试不再逐行追加**，合并为一条原地更新的实时行（带次数与已等待时长，尾部呼吸点），当前重试次数与已等待时长写到标题下的描述行；用户上滚自动暂停并出现「↓ 回到最新日志」；
  - 日志头活性条：`VM 存活 · 串口 Ns 前有输出`（host 侧依据 QEMU 进程存活 + 最近一条 VM 内部日志到达时间；超过约 12s 无输出变琥珀色 `VM 存活 · 串口已静默 Ns`，不误报为失败；QEMU 退出才走失败面板）；这样即使 VM 暂时没有新日志，也能区分「活着但在算」和「已失败」；
  - 超时确认条（内嵌在面板底部，不遮挡日志）：`初始化已持续 mm:ss，是否继续等待？` + 原因说明 + `继续等待`（主）/ `停止初始化`（次）；继续后收起为细条「已选择继续等待 · 不会自动停止」并保留「停止初始化」入口；
  - 停止后底部状态条：`本次初始化已停止` + `重新开始`。
- `main.css:528-546`：复用现有 `:root` / `.dark` 变量重写启动面板样式。
- `main.js:3329-3443`：
  - `BOOT_STAGES` 增加步骤元数据；绑定 `pwnbox:init-log` / `pwnbox:init-state`（或轮询 App 绑定方法）；
  - 维护 `bootState = { phase, stage, elapsedMs, thresholdS, reminder, logs[], following }`；
  - 日志行 append + 上限裁剪（如 600 行）+ 自动贴底逻辑（`scrollHeight - scrollTop - clientHeight < 28` 视为在底部）；
  - 「继续等待」→ `api.ContinueSandboxInit()`；「停止初始化」→ `api.StopSandboxInit()`；
  - 就绪后遮罩淡出露出终端；失败仍走 `showBootError`。

---

## 三、前端 Demo 说明

文件：`docs/issue25-boot-log-demo.html`（单文件，无外部依赖，直接用浏览器打开）。

可交互验证点：

- 两个场景：**慢速 TCG**（默认，4× 演示加速；约 90s 模拟时间触发提醒）与 **正常启动**（WHPX 可用，1×）；支持 `跳到超时提醒` 立即看提醒状态、`重播`、明暗主题切换。
- 超时后**不会自动停止**：计时继续走，日志继续追加 Ping 重试行，提醒条常驻直到用户选择。
- 点击 `继续等待`：提醒条收起为「已选择继续等待 · 不会自动停止」，随后展示 guest-agent 恢复、镜像导入、容器创建、启动、就绪并淡出到终端。
- 点击 `停止初始化`：输出停止日志、步骤条当前步骤变为 stopped、底部出现「重新开始」。
- 日志控制台：默认跟随滚动；向上滚动暂停并出现「↓ 回到最新日志」；点击右上角「自动滚动」可手动暂停/恢复。
- **虚拟机内部日志**：日志来源列细分为 `kernel` / `init` / `agent` / `containerd`，展示 VM 串口里的原始日志（如 `[    0.184226] virtio_blk ...`、`[init] Starting containerd...`、containerd 的 `starting containerd` / `loading plugin ...` / `containerd successfully booted in 78.412s`、`[guest-agent] containerd detected at ...`、`[guest-agent] Guest Agent v0.1.0 listening on 0.0.0.0:9090`）；
- **降噪与活性**：
  - 宿主 Ping 重试合并为一条带呼吸点的实时行，原地更新次数/时间戳，不再刷 10+ 行；标题描述同步显示 `第 N 次重试`；
  - `[init] waiting for containerd.sock ... Ns` 每 10s 一行，带 `containerd pid=217 存活 · /var/log/containerd.log X KB（Ys 前写入）` 的存活证据；
  - 日志头活性条 `VM 存活 · 串口 Ns 前有输出`（静默超 12s 变琥珀色 `VM 存活 · 串口已静默 Ns`）；
  - 其中 `[init] waiting ...` 带存活证据的格式与 `containerd` 实时行是配套修改（1.1 / 1.2）后的新增输出。
- URL hash 直达：`#prompt`、`#normal`、`#stopped`、`#continued`、`#done`（可叠加 `-dark`，如 `#dark-prompt`）。

Demo 的宿主日志为示意，VM 内日志按现有串口真实格式（kernel 前缀 / `[init]` / `[guest-agent]` / `[containerd]`）与规划中的新增输出编写；实施时由 runtime 初始化日志中心按真实流程输出。

---

## 四、实施顺序与验证

1. runtime：`init_log.go` 日志中心 + 各阶段埋点 + `/v1/init/status` 接口（先不动超时逻辑，单元/接口测试取日志）。
2. runtime：`waitForAgentPing` 交互路径改软阈值、`autoStartVM` 清理条件收窄、`/v1/init/cancel`。
3. app：`ensureSandbox` 取消硬超时、初始化轮询转 Wails 事件、绑定 Continue/Stop 方法。
4. frontend：启动面板结构 / 样式 / 事件接入，替换旧 `.boot-card`。
5. 验证：
   - TCG 慢启动（或 `PWNBOX_QEMU_ACCEL=tcg` / 人为延迟 guest-agent）超过 90s：VM 不被杀，界面出现提醒；继续等待后能正常就绪；停止后进程与状态清理干净；
   - 真实失败（如缺镜像、VMRUN 失败、VM 退出）仍走原有错误面板，不误报为超时；
   - 正常 WHPX 启动不出现提醒，日志完整滚动；
   - `go test ./...`（`runtime`、`app`）与前端回归（`boot()` / `reconnect()`）。

## 五、需要确认的小决策

- 提醒节奏：首次 90s；继续等待后是否按每 120s 再提醒一次（默认按「是」实现）？
- 「继续等待」是否只影响本次初始化（默认是，不持久化为全局配置）？
- 停止入口：仅在提醒条 / 继续后的细条提供，还是启动期间面板右上角始终可停止（默认后者更直接，可在提醒出现前就取消）？

---

## 六、实施记录（2026-12-17）

> 状态：已实施。实际停止入口与 Demo 一致（超时提醒条 + 继续后的细条）；提醒节奏按默认：首次 90s，ack 后每 +120s 再提醒。

### runtime（Go）
- **新增 `runtime/cmd/runtime/init_log.go`**
  - `initHub`：按 VM 的初始化日志中心，`begin / add / finish / ack / status`；环形缓冲 800 行；`seq` 按 VM 单调递增（跨 `begin` 不回落，避免 App 轮询 `after` 游标错位）；提醒阈值 90s，ack 后从当前耗时 +120s 再提醒；`status` 仅透出 active 轮次的日志。
  - `tailVMLog`：每 120ms 从偏移 0 跟随 `vms/<vm>/<vm>.log`，支持截断重写；清 ANSI/CR/控制字符并截断超长行；按 `kernel / init / agent / containerd / guest` 归类；跳过 QEMU 头部噪声；内核行每秒 6 行上限并输出「已省略 N 行」。
  - HTTP：`GET /v1/init/status?vm=&after=`、`POST /v1/init/ack`、`POST /v1/init/finish`、`POST /v1/init/cancel`；`daemonServer` 增加按 VM 的 `initJob` 可取消 ctx（独立于 HTTP request ctx）。
- **`runtime/cmd/runtime/main.go`**
  - `waitForAgentPing` 重构为 `waitForAgentPingWithCallback`：`timeout>0` 保留 CLI / 连接池硬超时；`timeout<=0` 无硬截止，仅由 ctx 取消 / VM 退出结束。
  - 新增 `connectAgentInteractive`：软等待，重试进度以 `key=ping-wait` 写日志中心，成功写 `来宾 Agent Ping 成功…`。
  - `autoStartVM`：记录启动/加速器/TCG 回退/串口日志接入；启动 `tailVMLog`；仅用户取消或 VM 退出才 `daemon.Stop()` 清理，不再因慢超时自动停止；取消返回 `初始化已停止: …`。
- **`runtime/cmd/runtime/daemon_api.go`**：注册 `/v1/init/*`；`handleVMEnsure` 使用 `initJobContext` + `initHub.begin`；`createContainer` / `startContainer` 埋点（镜像检查/就绪、容器创建/启动、失败告警）；shutdown 取消全部 init job。
- **`runtime/guest-agent/log_relay.go` + `main.go`**：新增 `--log-relay --prefix containerd --tee /var/log/containerd.log`（在 `--mount-disk` 前处理），逐行把 stdin 原始内容追加到 tee 文件并以 `[containerd] ` 前缀写串口。
- **`runtime/pkg/vm/rootfs/initscripts.go`**：containerd 通过 `guest-agent --log-relay … &` 启动；等待 `containerd.sock` 上限 30s → 300s；每 10s 心跳 `waiting for containerd.sock ... Ns · containerd pid=… alive/… · /var/log/containerd.log x.y KB`；containerd 提前退出时打印并跳出。
- **嵌入资产**：重建并压缩 `runtime/embed/guest_agent_linux_amd64.zst` / `guest_agent_linux_arm64.zst`（SHA 变化自动触发 initramfs 重建）。

### app（Go / Wails）
- **`app/app.go`**：新增 `doJSONCtx`（无额外硬超时，由 ctx 控制），`doJSON` 基于它实现；`ensureSandbox` 重写：
  - 交互式初始化使用可取消 ctx（`initCancel/initRunID/initCancelled`），去掉 VM ensure / create / start 的 180s/300s/120s 硬超时；
  - `pollInitStatus` 每 300ms 增量拉 `/v1/init/status`，推 `pwnbox:init-log` / `pwnbox:init-state`（保留 `pwnbox:boot` 阶段事件）；
  - 新增绑定方法 `ContinueSandboxInit()`（POST `/v1/init/ack`）、`StopSandboxInit()`（取消本地 ctx + POST `/v1/init/cancel`）；`mapInitError` 将停止/取消统一映射为 `errSandboxInitStopped`。
- **`app/frontend/wailsjs/go/main/App.js` / `App.d.ts`**：补充两个绑定方法。

### 前端
- **`index.html`**：启动卡片替换为启动面板（标题/阶段 chip/描述/时钟/步骤/日志控制台/VM 活性条/超时确认条/继续细条/停止条）。
- **`main.css`**：新增 `--warn` / `--warn-soft`；启动面板、步骤条、终端风日志、来源着色、live 行呼吸点、提醒/继续/停止样式。
- **`main.js`**：重写 boot / reconnect 段，接入三类事件；日志按 `key` 原地更新、600 行上限、自动贴底/上滚暂停/回到最新；提醒仅在 `reminder_due && reminder_count === ackedCount` 时弹出；停止后禁用「重新开始」直到停止请求完成；VM 活性条（>12s 静默变琥珀）；就绪淡出，真实失败仍走 `showBootError`。

### 测试与验证
- 新增：`runtime/cmd/runtime/init_log_test.go`、`wait_agent_test.go`、`runtime/guest-agent/log_relay_test.go`、`app/init_test.go`。
- 通过：`cd runtime && go test -count=1 ./cmd/runtime ./embed ./pkg/vm/rootfs`、`go test ./...`；`cd app && go test ./...`（14.1s）；`GOOS=linux GOARCH=amd64 go test -c`（guest-agent）；`node --check app/frontend/src/main.js`；`sh -n` 校验 guest `/init`；无头 Chrome 加载真实 `index.html` + mock Wails API 完成启动→提醒→继续→再提醒→停止→重开→就绪全流程（无页面错误）。
