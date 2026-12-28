package modelruntime

import (
	"context"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/mcp"
)

// A model turn started while Koder is still connecting to its MCP servers
// waits for that, and says so, before the request is built.
func TestModelTurnWaitsForMCPDiscovery(t *testing.T) {
	manager, err := mcp.NewManager(nil)
	if err != nil {
		t.Fatal(err)
	}
	discovered := manager.BeginDiscovery()
	runtime := New(Config{Config: config.Default().WithStateDir(t.TempDir()), MCP: manager})

	out := make(chan domain.Event, 4)
	started := make(chan struct{})
	go func() {
		_ = runtime.BeginModelTurn(context.Background(), "session", "chat", 1, out)
		close(started)
	}()
	select {
	case evt := <-out:
		if evt.Text != "Waiting for MCP servers to connect" {
			t.Fatalf("status = %q", evt.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no waiting status")
	}
	select {
	case <-started:
		t.Fatal("the turn began before discovery finished")
	case <-time.After(50 * time.Millisecond):
	}
	discovered()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the turn did not begin after discovery finished")
	}
}
