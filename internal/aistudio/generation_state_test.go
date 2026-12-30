package aistudio

import (
	"context"
	"errors"
	"net/url"
	"testing"
)

func TestGenerationStateCustomLimitAndMCPGuard(t *testing.T) {
	t.Run("default limit", func(t *testing.T) {
		var state GenerationState
		if got := state.Limit(); got != DefaultMaxRegenerations {
			t.Fatalf("Limit() = %d, want %d", got, DefaultMaxRegenerations)
		}
		for want := int32(1); want <= DefaultMaxRegenerations; want++ {
			if got := state.claim(); got != want {
				t.Fatalf("claim() = %d, want %d", got, want)
			}
		}
		if got := state.claim(); got != 0 || !state.Exhausted() {
			t.Fatalf("expected exhausted state, claim=%d exhausted=%v", got, state.Exhausted())
		}
	})

	t.Run("zero disables regeneration", func(t *testing.T) {
		var state GenerationState
		state.SetLimit(0)
		if got := state.Limit(); got != 0 {
			t.Fatalf("Limit() = %d, want 0", got)
		}
		if !state.Exhausted() {
			t.Fatal("expected Exhausted()=true when limit is 0")
		}
		if got := state.claim(); got != 0 {
			t.Fatalf("claim() = %d, want 0", got)
		}
	})

	t.Run("custom positive limit and negative ignored", func(t *testing.T) {
		var state GenerationState
		state.SetLimit(-1)
		if got := state.Limit(); got != DefaultMaxRegenerations {
			t.Fatalf("negative SetLimit should keep default, got %d", got)
		}
		state.SetLimit(5)
		if got := state.Limit(); got != 5 {
			t.Fatalf("Limit() = %d, want 5", got)
		}
		for want := int32(1); want <= 5; want++ {
			if got := state.claim(); got != want {
				t.Fatalf("claim() = %d, want %d", got, want)
			}
		}
		if got := state.claim(); got != 0 || !state.Exhausted() {
			t.Fatalf("expected exhausted after 5 claims, claim=%d exhausted=%v", got, state.Exhausted())
		}
	})

	t.Run("mcp resendable guard", func(t *testing.T) {
		var state GenerationState
		ctx := ContextWithGenerationState(context.Background(), &state, Tools{
			MCPServers: []MCPServer{{URL: "https://mcp.example.com"}},
		})
		netErr := &url.Error{Op: "Post", URL: "https://example.com", Err: errors.New("eof")}
		rpcErr := &RPCError{Method: "GenerateContent", StatusCode: 500, Message: "internal"}
		if !Resendable(ctx, rpcErr) {
			t.Fatal("unsent stage should be resendable")
		}
		state.stage.Store(stageSent)
		if !Resendable(ctx, netErr) {
			t.Fatal("sent stage with connectionLost should be resendable")
		}
		if Resendable(ctx, rpcErr) {
			t.Fatal("sent stage with non-connectionLost error should not be resendable")
		}
		state.stage.Store(stageAnswered)
		if Resendable(ctx, netErr) {
			t.Fatal("answered stage should not be resendable for MCP requests")
		}
		var unresent *UnresentError
		if wrapped := NotResent(ctx, rpcErr); !errors.As(wrapped, &unresent) {
			t.Fatalf("expected UnresentError, got %T (%v)", wrapped, wrapped)
		}
	})
}
