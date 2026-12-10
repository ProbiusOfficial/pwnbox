package main

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestValidateAgentToken(t *testing.T) {
	err := validateAgentToken(context.Background(), "secret")
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing token code = %v, want %v", status.Code(err), codes.Unauthenticated)
	}

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-gamebox-agent-token", "wrong"))
	err = validateAgentToken(ctx, "secret")
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("wrong token code = %v, want %v", status.Code(err), codes.Unauthenticated)
	}

	ctx = metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-gamebox-agent-token", "secret"))
	if err := validateAgentToken(ctx, "secret"); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
}
