package modelruntime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/mcp"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/settings"
	"github.com/lkarlslund/koder/internal/toolruntime"
	"github.com/lkarlslund/koder/internal/tools"
	_ "github.com/lkarlslund/koder/internal/tools/mcptool"
	_ "github.com/lkarlslund/koder/internal/tools/readtool"
	_ "github.com/lkarlslund/koder/internal/tools/toolsearchtool"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// deferredTestManager connects an "exchange" MCP server with two tools.
func deferredTestManager(t *testing.T, alwaysLoad bool) *mcp.Manager {
	t.Helper()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "exchange", Version: "1"}, nil)
	for _, name := range []string{"exchange_send", "exchange_search"} {
		server.AddTool(&sdkmcp.Tool{
			Name:        name,
			Description: "Exchange " + name + ".",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"to": map[string]any{"type": "string"}}},
		}, func(context.Context, *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
			return &sdkmcp.CallToolResult{}, nil
		})
	}
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, &sdkmcp.StreamableHTTPOptions{JSONResponse: true})
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	manager, err := mcp.NewManager(map[string]config.MCPServer{"exchange": {URL: httpServer.URL, AlwaysLoad: alwaysLoad}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.ConnectAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	return manager
}

func deferredTestRuntime(t *testing.T, manager *mcp.Manager) *Runtime {
	cfg := config.Default().WithStateDir(t.TempDir())
	return New(Config{Config: cfg, MCP: manager, Tools: toolruntime.New(toolruntime.Config{Settings: settings.New(cfg), MCP: manager})})
}

func requestToolNames(runtime *Runtime) []string {
	session := domain.Session{ID: "session-1"}
	chat := domain.Chat{ID: "chat-1", SessionID: session.ID}
	req := runtime.ChatRequest(session, chat, []provider.Message{{Role: provider.RoleUser, Content: "hi"}}, false)
	var names []string
	for _, definition := range req.Tools {
		names = append(names, definition.Function.Name)
	}
	return names
}

func TestRequestsDeferMCPToolsBehindToolSearch(t *testing.T) {
	names := requestToolNames(deferredTestRuntime(t, deferredTestManager(t, false)))
	if slices.Contains(names, "exchange_send") || slices.Contains(names, "exchange_search") {
		t.Fatalf("deferred MCP tools were sent in full: %v", names)
	}
	if !slices.Contains(names, "tool_search") || !slices.Contains(names, "tool_call") || !slices.Contains(names, "file_read") {
		t.Fatalf("tools = %v, want built-in tools plus tool_search and tool_call", names)
	}

	names = requestToolNames(deferredTestRuntime(t, deferredTestManager(t, true)))
	if !slices.Contains(names, "exchange_send") || slices.Contains(names, "tool_search") || slices.Contains(names, "tool_call") {
		t.Fatalf("always-loaded server: tools = %v, want its tools and no bridge", names)
	}
}

func TestToolCallBecomesTheMCPCallItNames(t *testing.T) {
	runtime := deferredTestRuntime(t, deferredTestManager(t, false))
	parse := func(arguments string) (tools.Request, error) {
		return runtime.parseProviderToolCall(provider.ToolCall{ID: "call-1", Type: "function", Function: provider.FunctionCall{Name: "tool_call", Arguments: arguments}})
	}
	for _, arguments := range []string{
		`{"name":"exchange_send","arguments":{"to":"a@example.com"}}`,
		`{"name":"exchange_send","arguments":"{\"to\":\"a@example.com\"}"}`,
	} {
		req, err := parse(arguments)
		if err != nil {
			t.Fatalf("%s: %v", arguments, err)
		}
		want := map[string]string{"server": "exchange", "tool": "exchange_send", "arguments_raw": `{"to":"a@example.com"}`, "via": "tool_call"}
		if req.Tool != domain.ToolKindMCP || req.ToolCallID != "call-1" || !mapsEqual(req.Args, want) {
			t.Fatalf("%s parsed to %#v", arguments, req)
		}
	}
	req, err := parse(`{"name":"exchange_search"}`)
	if err != nil || req.Args["arguments_raw"] != "{}" {
		t.Fatalf("missing arguments: %#v, %v", req, err)
	}

	for arguments, want := range map[string]string{
		`{"name":"nope","arguments":{}}`:           "find it with tool_search",
		`{"name":"file_read","arguments":{}}`:      "call it directly",
		`{"arguments":{}}`:                         "needs the name",
		`{"name":"exchange_send","arguments":[1]}`: "must be a JSON object",
		`{"name":`: "must be a JSON object with name",
	} {
		result := runtime.ParseProviderToolCallsForTranscript([]provider.ToolCall{{ID: "call-2", Type: "function", Function: provider.FunctionCall{Name: "tool_call", Arguments: arguments}}}, "session-1")
		if len(result.ToolCalls) != 1 || result.ToolCalls[0].Status != domain.ToolStatusErrored || !strings.Contains(result.ToolCalls[0].Error.Message, want) {
			t.Fatalf("%s: tool calls = %#v, want an errored call saying %q", arguments, result.ToolCalls, want)
		}
	}
}

func TestDeferredToolCalledDirectlyStillRuns(t *testing.T) {
	runtime := deferredTestRuntime(t, deferredTestManager(t, false))
	req, err := runtime.parseProviderToolCall(provider.ToolCall{ID: "call-1", Type: "function", Function: provider.FunctionCall{Name: "exchange_send", Arguments: `{"to":"b"}`}})
	if err != nil || req.Args["tool"] != "exchange_send" || req.Args["via"] != "" {
		t.Fatalf("direct call parsed to %#v, %v", req, err)
	}
}

func TestToolCallReplaysThroughTheBridge(t *testing.T) {
	runtime := deferredTestRuntime(t, deferredTestManager(t, false))
	chat := domain.Chat{ID: "chat-1", SessionID: "session-1"}
	item := domain.TimelineItem{ID: "assistant-1", ChatID: chat.ID, Content: domain.AssistantMessage{
		Tools: []domain.ToolCall{{
			Tool:       domain.ToolKindMCP,
			ToolCallID: "call-1",
			Args:       map[string]string{"server": "exchange", "tool": "exchange_send", "arguments_raw": `{"to":"a"}`, "via": "tool_call"},
			Status:     domain.ToolStatusDone,
			Result:     &domain.ToolResult{Status: domain.ToolResultStatusOK, Text: "sent"},
		}},
	}}
	messages, err := runtime.ConversationMessagesForTimelineItem(domain.Session{ID: "session-1"}, chat, item, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || len(messages[0].ToolCalls) != 1 {
		t.Fatalf("messages = %#v", messages)
	}
	call := messages[0].ToolCalls[0]
	if call.Function.Name != "tool_call" || call.Function.Arguments != `{"name":"exchange_send","arguments":{"to":"a"}}` {
		t.Fatalf("replayed call = %#v", call)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if b[key] != value {
			return false
		}
	}
	return true
}
