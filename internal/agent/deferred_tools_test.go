package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/mcp"
	"github.com/lkarlslund/koder/internal/modeltest"
	"github.com/lkarlslund/koder/internal/store"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A model finds a deferred MCP tool with tool_search, runs it with tool_call,
// and sees the result, with the tool definitions unchanged between requests.
func TestDeferredMCPToolRunsThroughToolSearchAndToolCall(t *testing.T) {
	mcpServer := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "notes", Version: "1"}, nil)
	var noted []string
	var notedMu sync.Mutex
	mcpServer.AddTool(&sdkmcp.Tool{
		Name:        "read_note",
		Description: "Read a note by its title.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"title": map[string]any{"type": "string"}}},
		Annotations: &sdkmcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		notedMu.Lock()
		noted = append(noted, string(req.Params.Arguments))
		notedMu.Unlock()
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "note body: buy milk"}}}, nil
	})
	mcpHTTP := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return mcpServer }, &sdkmcp.StreamableHTTPOptions{JSONResponse: true}))
	defer mcpHTTP.Close()
	manager, err := mcp.NewManager(map[string]config.MCPServer{"notes": {URL: mcpHTTP.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	if err := manager.ConnectAll(context.Background()); err != nil {
		t.Fatal(err)
	}

	var requests []string
	toolsJSON := func(body string) string {
		start := strings.Index(body, `"tools":`)
		if start < 0 {
			return ""
		}
		return body[start:]
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, string(body))
		switch len(requests) {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"tool_search","arguments":"{\"query\":\"select:read_note\"}"}}]}}],"usage":{"total_tokens":1}}`))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_2","type":"function","function":{"name":"tool_call","arguments":"{\"name\":\"read_note\",\"arguments\":{\"title\":\"shopping\"}}"}}]}}],"usage":{"total_tokens":1}}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"final answer"}}],"usage":{"total_tokens":1}}`))
		}
	}))
	defer provider.Close()

	cfg := testConfig(t)
	cfg.Providers = map[string]config.Provider{"test": {BaseURL: provider.URL + "/v1", Timeout: time.Second}}
	cfg.Defaults.ProviderID = "test"
	cfg.Defaults.ModelID = "test-model"
	cfg.MCPServers = map[string]config.MCPServer{"notes": {URL: mcpHTTP.URL}}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	engine := New(cfg, st, nil, manager)
	session, err := modeltest.CreateSession(context.Background(), st, "test", "test", "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := setSessionToolStates(context.Background(), st, session.ID, map[domain.ToolKind]bool{domain.ToolKindMCP: true}); err != nil {
		t.Fatal(err)
	}

	events := runLivePromptDefault(t, engine, st, session, "what is on my shopping note?")
	for _, evt := range events {
		if evt.Kind == domain.EventKindError || evt.Kind == domain.EventKindApprovalAsk {
			t.Fatalf("unexpected event %#v", evt)
		}
	}
	if len(requests) < 3 {
		t.Fatalf("expected search, call and answer requests, got %d", len(requests))
	}
	first := toolsJSON(requests[0])
	if !strings.Contains(first, `"name":"tool_search"`) || !strings.Contains(first, `"name":"tool_call"`) || strings.Contains(first, `"name":"read_note"`) {
		t.Fatalf("first request tools should defer read_note: %s", first)
	}
	if !strings.Contains(first, "- read_note: Read a note by its title.") {
		t.Fatalf("tool_search should list the deferred tool: %s", first)
	}
	for i, body := range requests[1:3] {
		if toolsJSON(body) != first {
			t.Fatalf("request %d changed the tool definitions", i+2)
		}
	}
	if !strings.Contains(requests[1], `\u003cfunction\u003e{\"name\":\"read_note\",\"server\":\"notes\"`) {
		t.Fatalf("tool_search result should carry the schema: %s", requests[1])
	}
	if !strings.Contains(requests[2], "note body: buy milk") {
		t.Fatalf("tool_call result missing from follow-up request: %s", requests[2])
	}
	if !strings.Contains(requests[2], `"name":"tool_call","arguments":"{\"name\":\"read_note\",\"arguments\":{\"title\":\"shopping\"}}"`) {
		t.Fatalf("tool_call should replay as it was made: %s", requests[2])
	}
	notedMu.Lock()
	defer notedMu.Unlock()
	if len(noted) != 1 || noted[0] != `{"title":"shopping"}` {
		t.Fatalf("MCP tool received %v", noted)
	}
}
