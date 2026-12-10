package vm

import (
	"context"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
)

// DialGuestAgent 建立到 Guest Agent 的 gRPC 连接（惰性；passthrough + tcp4，与 QEMU hostfwd 一致）。
func DialGuestAgent(address string) (*grpc.ClientConn, error) {
	return DialGuestAgentWithToken(address, "")
}

// DialGuestAgentWithToken 建立到 Guest Agent 的 gRPC 连接，并在 token 非空时为所有 RPC 附加认证 metadata。
func DialGuestAgentWithToken(address, token string) (*grpc.ClientConn, error) {
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
		}),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	}
	if token != "" {
		opts = append(opts,
			grpc.WithUnaryInterceptor(agentTokenUnaryInterceptor(token)),
			grpc.WithStreamInterceptor(agentTokenStreamInterceptor(token)),
		)
	}
	return grpc.NewClient("passthrough:///"+address,
		opts...,
	)
}

func agentTokenUnaryInterceptor(token string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return invoker(withAgentToken(ctx, token), method, req, reply, cc, opts...)
	}
}

func agentTokenStreamInterceptor(token string) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		return streamer(withAgentToken(ctx, token), desc, cc, method, opts...)
	}
}

func withAgentToken(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "x-gamebox-agent-token", token)
}
