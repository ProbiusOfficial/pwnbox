# Container Runtime

使用 Go 和 QEMU 构建的跨平台容器运行时。在 Linux、macOS、Windows 上通过统一的 QEMU 虚拟化层运行 Linux 容器，保证内核行为一致。

## 为什么做这个

Docker Desktop 在非 Linux 平台上依赖各自的虚拟化方案（WSL2、HyperKit/Virtualization.framework），导致不同平台上的内核版本和行为不一致。本项目的核心思路是：**所有平台统一走 QEMU**，用户可以选择 Linux 内核版本，从而获得完全一致的容器运行环境。

## 架构

```
┌──────────────────────────────────────────────────────┐
│  Host (Linux / macOS / Windows)                      │
│                                                      │
│  ┌────────────────────────────────────────────────┐  │
│  │  CLI / local clients / platform container       │  │
│  └──────────────────┬─────────────────────────────┘  │
│                     │ HTTP over Unix socket          │
│  ┌──────────────────▼─────────────────────────────┐  │
│  │  Pwnbox Daemon (PWNBOX_SOCK)              │  │
│  │  Container/Network state · Host port proxy     │  │
│  └──────────────────┬─────────────────────────────┘  │
│                     │                                │
│  ┌──────────────────▼─────────────────────────────┐  │
│  │  Image Manager  ·  VM Daemon · Host Registry   │  │
│  │  OCI 镜像管理    ·  QEMU 后台 · 只读 HTTP /v2/  │  │
│  │  9p（优先）· 无 9p 时经 slirp 走 registry 回退   │  │
│  └──────────────────┬─────────────────────────────┘  │
│                     │ gRPC (virtio-net port forward) │
└─────────────────────┼────────────────────────────────┘
                      ▼
┌──────────────────────────────────────────────────────┐
│  Guest VM (Alpine Linux initramfs)                   │
│  default-arm64 / default-amd64 (多架构并行)           │
│                                                      │
│  ┌────────────────────────────────────────────────┐  │
│  │  Guest Agent (gRPC Server)                     │  │
│  │  9p 或 HTTP 拉取 Host 镜像 · 管理容器           │  │
│  └──────────────────┬─────────────────────────────┘  │
│                     ▼                                │
│  ┌────────────────────────────────────────────────┐  │
│  │  containerd + runc                             │  │
│  └──────────────────┬─────────────────────────────┘  │
│                     ▼                                │
│  ┌──────────┐ ┌──────────┐ ┌──────────┐              │
│  │ busybox  │ │ alpine   │ │ nginx    │  ...         │
│  └──────────┘ └──────────┘ └──────────┘              │
└──────────────────────────────────────────────────────┘
```

**关键设计**：
- **镜像传输（9p 优先，HTTP 回退）**
  - **首选**：若 QEMU 带 virtio-9p（`-device help` 中含 `virtio-9p-pci`），则将 `~/.helloctf/images` 通过 `-fsdev` + `virtio-9p-pci` 只读挂到 Guest `/mnt/hostimages`，Guest 内 containerd 通过自定义传输从该目录拉取，**不经网络**。
  - **回退**：若无 9p（例如部分 Windows 官方 QEMU 构建未启用 VirtFS），VM 启动时不加 9p 设备；Host 在 `127.0.0.1:0` 动态选择可用端口启动**只读 OCI Distribution** 兼容服务（与 `~/.helloctf/images` 布局一致），并在 VM 启动参数中注入实际端口；Guest 经 QEMU user 网络访问 **`10.0.2.2:<动态端口>`**（slirp 到宿主机）拉取镜像。`runtime run` / `create` 前会自动 `ensureRegistry()`。
  - **端口**：Host registry 不再占用固定端口，也不再要求 VM 的 gRPC agent 避让 `19091`；旧版 `19091` 仅作为没有动态端口注入时的兼容回退。
- **多架构 VM** 自动按镜像架构选择 VM（default-arm64 / default-amd64），跨架构用 TCG 模拟
- **硬件加速** 自动探测：Linux KVM、macOS HVF、Windows WHPX → HAXM → TCG 逐级回退
- **前台/交互模式** 前台模式同步运行容器直接捕获输出；`-it` 模式通过双向流 gRPC + PTY 实现终端交互
- **Guest Agent 预编译嵌入** runtime 二进制（arm64 + amd64），无需本地 Go 环境即可构建 VM
- **本机 daemon 控制面** CLI 会自动启动后台 daemon，并通过 Unix socket 调用本机 Pwnbox API；默认 socket 为 `~/.helloctf/run/pwnbox.sock`（Wails 桌面版与 CLI 共用），可用 `PWNBOX_SOCK` 覆盖
- **用户自定义网络与端口发布** bridge 网络 + veth pair + IPAM；`-p` 端口发布由 Host 侧 proxy listener 负责，每条连接通过 guest-agent 的 gRPC/HTTP2 stream 转发到 VM 内 container IP:port，不再为业务容器端口改 QEMU `hostfwd`
- **容器网络隔离** 默认禁止容器访问外网（仅允许 RFC1918 内网通信）；`--internet` 放行外网但阻止容器访问 guest-agent 端口
- **QEMU 自动安装** 首次运行时交互式引导（brew/apt 或下载预编译二进制），Windows 自动搜索 Program Files
- **VM initramfs 内存构建** 首次启动 VM 时自动下载 Alpine + containerd 并在内存中合并打包（MemFS，不落盘展开）

## 全局配置

所有数据存储在 `~/.helloctf/` 下：

```
~/.helloctf/
├── config.json          # 全局配置（内核、镜像源、VM 定义）
├── kernels/             # 下载的内核文件（vmlinuz-6.18-lts 等）
├── images/              # Host 端镜像存储（9p 挂载或 Host registry 读同一路径）
├── initramfs/           # 构建好的 VM initramfs（按架构区分）
├── templates/           # 预烘焙 VM 模板磁盘（可选），按 initramfs 版本匹配
├── cache/               # 下载缓存（APK、rootfs 等）
├── vms/                 # VM 运行状态（PID、端口、qcow2 磁盘）
├── bin/                 # 预编译的 QEMU（可选）
├── run/                 # pwnbox.sock 与 daemon pid
└── state/               # 容器/网络/proxy 持久化状态
```

## 命令一览

```bash
# 容器
runtime run [-d|-it] [--rm] [--privileged] [--internet] [-e KEY=VAL] [-p HOST:CONTAINER[/PROTO]]
            [--restart POLICY] [--cpus N] [--memory SIZE] [--vm NAME] [--network NAME] IMAGE [CMD...]
runtime create [OPTIONS] IMAGE [CMD...]
runtime start CONTAINER...
runtime ps [-a] [--vm NAME]
runtime exec [-it] CONTAINER COMMAND...
runtime stop CONTAINER...  [--all]
runtime rm [-f] CONTAINER...  [--all]
runtime logs [-f] [-n LINES] CONTAINER
runtime cp SRC DEST                    # host↔container 文件复制（CONTAINER:PATH 格式）

# 镜像
runtime pull IMAGE
runtime pull IMAGE --registry-username USER --registry-password-stdin
runtime load [-i IMAGE.tar[.gz|.bz2|.xz|.zst]] [--tag IMAGE[:TAG]] [--platform OS/ARCH[/VARIANT]]
runtime login REGISTRY -u USER --password-stdin
runtime logout REGISTRY
runtime images
runtime rmi IMAGE

# VM
runtime vm build [--arch ARCH] [--force-rebuild] [--no-cache]
runtime vm start [--name NAME] [--arch ARCH] [-m MEM] [-c CPUS] [--disk SIZE]
runtime vm stop [NAME]
runtime vm status [NAME]
runtime vm list
runtime vm logs [NAME]
runtime vm exec [-it] [--name VM] COMMAND...
runtime vm snapshot [NAME]          # 保存 VM RAM 快照，后续启动可快速恢复

# 网络
runtime network create NAME [--subnet CIDR] [--vm NAME]
runtime network ls
runtime network rm NAME

# Daemon
runtime daemon start
runtime daemon status
runtime daemon stop
runtime daemon --foreground

# 系统
runtime config init|show|path
runtime doctor
```

## Daemon 与 Socket API

Gamebox 现在采用 Docker-like 的本机 daemon 形态，但 API 是 Gamebox 原生协议，不兼容 Docker Engine API。CLI 是前台 client；容器、网络、端口 proxy 状态由后台 daemon 持有。

默认 socket：

```bash
~/.helloctf/run/pwnbox.sock
```

Wails 离线版默认 socket：

```bash
~/.helloctf/run/pwnbox.sock
```

可用环境变量覆盖：

```bash
export PWNBOX_SOCK=/var/run/pwnbox.sock
```

主要本机 API：

| API | 说明 |
|-----|------|
| `GET /v1/health` | daemon 健康状态，并恢复持久化 proxy listener |
| `POST /v1/containers/create` | 创建容器，支持 `ports` 如 `18080:80/tcp` 或 `0:80/tcp` 自动分配宿主端口 |
| `POST /v1/containers/{id}/start` | 启动容器并注册 Host 侧 proxy listener |
| `POST /v1/containers/{id}/stop` | 停止容器并关闭 proxy listener |
| `DELETE /v1/containers/{id}` | 删除容器、proxy 状态与 listener |
| `POST /v1/containers/{id}/exec` | 非交互 exec |
| `POST /v1/containers/{id}/exec/stream` | 交互式 exec，HTTP Upgrade 后使用 Gamebox framed stream |
| `POST /v1/containers/{id}/logs` | 读取容器日志 |
| `POST /v1/networks/create` | 创建 bridge 网络 |
| `DELETE /v1/networks/{name}` | 删除 bridge 网络 |
| `GET /v1/proxies` | 查看持久化 host port proxy 映射 |
| `POST /v1/vm/snapshot?name=...` | 保存 VM RAM 快照（迁移源停止），用于后续快速恢复 |

Platform 或其他本地服务可以挂载该 socket 后调用 Pwnbox API，例如把宿主机 socket 挂载到容器内 `/var/run/pwnbox.sock`，并在 platform 配置中设置 `container.backends.pwnbox.socket`。挂载方式由部署侧负责，Gamebox 不要求修改调用方 Dockerfile。

## 构建

```bash
make                    # guest_agent 嵌入 + 当前平台 runtime
make all                # 全平台（linux/darwin/windows × amd64/arm64）
make release            # 全平台 + upx 压缩
```

## 测试

```bash
go test ./...                          # Host 端
cd guest-agent && go test ./...        # Guest Agent
```

Daemon 的 Unix socket/API/proxy 行为有普通单测覆盖，默认不会启动 VM 或拉取真实镜像。需要验证 daemon 是否能通过 socket 拉镜像、创建容器、启动容器内 HTTP 服务，并从 Host 访问发布端口时，先启动 daemon，再显式开启 e2e：

```bash
runtime daemon start
PWNBOX_DAEMON_E2E=1 PWNBOX_SOCK=~/.helloctf/run/pwnbox.sock go test ./cmd/runtime -run TestDaemonE2EContainerLifecycle -count=1 -v
```

默认镜像为 `busybox:latest`，可用 `PWNBOX_E2E_IMAGE=alpine:latest` 覆盖。源码调试时如果改过 guest-agent 或 proto，先执行 `make agent && runtime vm build --force-rebuild`，并重启 VM，确保 initramfs 内的 agent 与 Host 侧 API 一致。

## RAM 快照快速启动

TCG 模式下冷启动 VM 需要数十秒。首次 guest-agent 就绪后，可以通过快照把 VM 完整状态（RAM + 设备）保存下来，后续启动直接恢复到 agent-ready 状态。

```bash
# 先启动 VM（首次为冷启动）
runtime vm start --name default-amd64

# 等 agent 就绪后保存快照；保存过程会停止源 VM
runtime vm snapshot default-amd64

# 之后通过 daemon ensure 或直接 start 会自动从快照恢复
runtime vm start --name default-amd64
```

快照文件保存在 `~/.helloctf/vms/<name>.*`：

- `<name>.snapshot.json`：快照清单（kernel/initramfs/内存/CPU/架构/加速器/token/端口）
- `<name>.snapshot.zst`：zstd 压缩的迁移流
- `<name>.snap.qcow2`：快照时刻的磁盘基盘（只读复用）
- `<name>.restore.qcow2`：恢复时生成的 COW 覆盖层，写入不会污染基盘

当 kernel、initramfs、内存、CPU、架构、加速器或磁盘被重建时，快照会自动失效并删除，下次走普通冷启动。停止 VM 会保留快照文件；`runtime vm start` 在配置匹配时会优先恢复。

## 预烘焙模板磁盘

VM 磁盘默认创建为空盘，首次启动时需要从 Host 拉取镜像到 guest containerd 内容库。

如需预烘焙模板磁盘以加速首次启动，可按运行时自身的匹配规则自行准备：把模板放在
`templates/template-<rootfs_version>-<arch>.qcow2`，`pkg/vm/daemon.go` 会拿它与当前
initramfs 的 `build-version` 侧车文件比对，版本不一致时忽略模板并回退到空盘。
模板缺失时行为与默认情况完全一致。

## 环境变量

| 变量 | 说明 |
|------|------|
| `PWNBOX_DEBUG=1` | 开启调试日志（gRPC 连接、RPC 调用、TCP 探测） |
| `PWNBOX_GUEST_ARCH=amd64\|arm64` | 明确 guest 架构；doctor、health、QEMU、kernel/initramfs 与默认镜像平台均使用该值，未设置时跟随宿主架构 |
| `PWNBOX_OFFLINE=1` | 禁止 runtime 自动联网；优先使用本地镜像与下载缓存，缺件时立即返回明确错误 |
| `PWNBOX_QEMU_ACCEL=kvm\|hvf\|whpx\|hax\|tcg` | 强制指定 QEMU 加速器（默认自动探测） |
| `PWNBOX_SOCK=/path/to/pwnbox.sock` | 覆盖 daemon Unix socket 路径 |
| `PWNBOX_DAEMON_E2E=1` | 开启 daemon 真实容器生命周期 e2e 测试 |
| `PWNBOX_E2E_IMAGE=image:tag` | 覆盖 daemon e2e 测试使用的镜像 |
| `PWNBOX_PROXY_BIND=127.0.0.1` | 端口代理默认绑定的宿主机地址；默认 127.0.0.1，在线部署可设为 0.0.0.0 以暴露到平台网络（注意：这会直接把容器端口暴露到网络，需部署在平台后方） |

## 技术栈

Go / QEMU + KVM/HVF/WHPX/HAXM / containerd + runc / gRPC (protobuf) / virtio-9p（可选）/ 宿主机只读 OCI registry（回退）/ cobra / OCI image-spec

## License

MIT
