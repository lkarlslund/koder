package toolruntime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/mcp"
	"github.com/lkarlslund/koder/internal/provider"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func toolNames(defs []provider.ToolDefinition) []string {
	names := make([]string, 0, len(defs))
	for _, def := range defs {
		names = append(names, def.Function.Name)
	}
	return names
}

// A chat keeps the MCP tools it was first given while servers disconnect
// and reconnect, so its tool list, and the provider's prompt cache, stay
// the same; a new chat, a compaction or an MCP configuration change gets
// the current tools.
func TestChatKeepsItsMCPToolsWhileServersReconnect(t *testing.T) {
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "notes", Version: "1"}, nil)
	server.AddTool(&sdkmcp.Tool{Name: "read_note", Description: "Read a note.", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
			return &sdkmcp.CallToolResult{}, nil
		})
	httpServer := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, &sdkmcp.StreamableHTTPOptions{JSONResponse: true}))
	defer httpServer.Close()
	servers := map[string]config.MCPServer{"notes": {URL: httpServer.URL, AlwaysLoad: true}}
	manager, err := mcp.NewManager(servers)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()

	// Discovery has begun but not finished: the list is still filling in,
	// so nothing is kept yet.
	discovered := manager.BeginDiscovery()
	runtime := New(Config{MCP: manager})
	session := domain.Session{}
	first, second := domain.Chat{ID: "chat-1"}, domain.Chat{ID: "chat-2"}
	if names := toolNames(runtime.Definitions(session, first)); slices.Contains(names, "read_note") {
		t.Fatalf("the MCP tool is listed before its server connected: %v", names)
	}
	if err := manager.ConnectAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	discovered()
	kept := runtime.Definitions(session, first)
	if !slices.Contains(toolNames(kept), "read_note") {
		t.Fatalf("the MCP tool is missing after discovery: %v", toolNames(kept))
	}

	// A settings save reloads the servers, which drops their tools until
	// they reconnect.
	if err := manager.LoadConfig(servers); err != nil {
		t.Fatal(err)
	}
	if again := runtime.Definitions(session, first); !slices.Equal(toolNames(again), toolNames(kept)) {
		t.Fatalf("the chat's tool list changed while the server reconnected:\n%v\n%v", toolNames(kept), toolNames(again))
	}
	if names := toolNames(runtime.Definitions(session, second)); slices.Contains(names, "read_note") {
		t.Fatalf("a new chat was given a tool whose server is down: %v", names)
	}

	// After compaction the chat gets the current tools.
	runtime.ForgetToolDefinitions(first.ID)
	if names := toolNames(runtime.Definitions(session, first)); slices.Contains(names, "read_note") {
		t.Fatalf("after compaction the chat still has the old tools: %v", names)
	}

	// Changing the MCP configuration reaches a chat at once.
	if err := manager.ConnectAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = runtime.Definitions(session, second)
	servers["notes"] = config.MCPServer{URL: httpServer.URL, AlwaysLoad: true, Disabled: true}
	if err := manager.LoadConfig(servers); err != nil {
		t.Fatal(err)
	}
	if names := toolNames(runtime.Definitions(session, second)); slices.Contains(names, "read_note") {
		t.Fatalf("a disabled server's tool stayed after the configuration changed: %v", names)
	}
}
