# Guest Agent

运行在 QEMU VM 内的 gRPC 服务，通过 containerd 管理真实容器。

## 功能

- gRPC 服务端（端口 9090）
- 通过 containerd 管理容器生命周期（创建、启动、停止、删除）
- 自动 pull 镜像（CreateContainer 时检测，不存在则从 Docker Hub 拉取）
- 容器内命令执行（`ctr task exec`）
- 文件传输（Host <-> Guest）
- 网络配置（bridge/veth/iptables）
- overlay2 存储管理
- 健康检查

## 编译

```bash
# 静态链接，用于放入 VM initramfs
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -trimpath -o guest_agent .
```

## 测试

```bash
go test ./...
```

## 环境变量

- `AGENT_PORT` — 监听端口（默认 9090）
- `CONTAINERD_SOCKET` — containerd socket 路径（默认 /run/containerd/containerd.sock）
