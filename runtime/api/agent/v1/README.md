# Guest Agent gRPC API

## 概述

此目录包含 Host 与 Guest VM 之间通信的 gRPC 协议定义。

## 文件说明

- `agent.proto` - gRPC 服务和消息定义
- 生成的 Go 代码与 proto 同目录：`agent.pb.go`、`agent_grpc.pb.go`（包 `agentv1`，import 路径 `pwnbox/runtime/api/agent/v1`）

## 接口说明

### 1. 健康检查接口
- `Ping()` - 心跳检测
- `GetStatus()` - 获取 Agent 状态和资源使用情况

### 2. 容器管理接口
- `CreateContainer()` - 创建容器
- `StartContainer()` - 启动容器
- `StopContainer()` - 停止容器（支持超时）
- `DeleteContainer()` - 删除容器
- `ListContainers()` - 列出所有容器
- `GetContainer()` - 获取单个容器信息

### 3. 容器执行接口
- `ExecCommand()` - 在容器中执行命令，返回退出码和输出

### 4. 文件传输接口
- `CopyFileToGuest()` - 从 Host 复制文件到 Guest
- `GetFileFromGuest()` - 从 Guest 获取文件到 Host

## 重新生成代码

在仓库根目录执行（输出写入 `api/agent/v1/`，与 `agent.proto` 同级）：

```bash
protoc --go_out=. --go_opt=paths=source_relative \
       --go-grpc_out=. --go-grpc_opt=paths=source_relative \
       api/agent/v1/agent.proto
```

## 使用示例

以下为说明性片段；实际监听端口由 VM 端口转发决定（常见为 Guest 9090 映射到 Host 某端口）。Host 侧连接请使用与 [`pkg/vm/guest_agent_dial.go`](../../../pkg/vm/guest_agent_dial.go) 一致的 `grpc.NewClient` + `insecure` + tcp4，或项目中的 `vm.DialGuestAgent`。

### Server 端（Guest Agent）

```go
import (
    "context"
    "net"
    "time"

    agentv1 "pwnbox/runtime/api/agent/v1"
    "google.golang.org/grpc"
)

type guestAgentServer struct {
    agentv1.UnimplementedAgentServiceServer
}

func (s *guestAgentServer) Ping(ctx context.Context, req *agentv1.PingRequest) (*agentv1.PingResponse, error) {
    return &agentv1.PingResponse{
        Message: "pong",
        Timestamp: time.Now().Unix(),
    }, nil
}

lis, _ := net.Listen("tcp", ":9090")
grpcServer := grpc.NewServer()
agentv1.RegisterAgentServiceServer(grpcServer, &guestAgentServer{})
grpcServer.Serve(lis)
```

### Client 端（Host）

```go
import (
    agentv1 "pwnbox/runtime/api/agent/v1"
    "pwnbox/runtime/pkg/vm"
)

conn, _ := vm.DialGuestAgent("127.0.0.1:19090") // 示例：以实际 hostfwd 端口为准
defer conn.Close()

client := agentv1.NewAgentServiceClient(conn)
resp, err := client.Ping(context.Background(), &agentv1.PingRequest{})
```
