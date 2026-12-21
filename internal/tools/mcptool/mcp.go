package mcptool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lkarlslund/koder/internal/tools"
)

type tool struct{}

func init() {
	tools.Register(tool{}, tools.ToolSpec{
		Title:       "MCP",
		Description: "Run a tool exposed by a connected MCP server.",
	})
}

func (tool) ID() tools.ID             { return tools.MCP }
func (tool) BypassesPermission() bool { return false }

func (tool) NormalizeArgs(args map[string]string) (map[string]string, error) {
	serverID := strings.TrimSpace(args["server"])
	toolName := strings.TrimSpace(args["tool"])
	if serverID == "" {
		return nil, errors.New("mcp server is required")
	}
	if toolName == "" {
		return nil, errors.New("mcp tool is required")
	}
	raw := strings.TrimSpace(args["arguments_raw"])
	if raw == "" {
		raw = "{}"
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("mcp tool arguments must be a JSON object: %w", err)
	}
	out := map[string]string{
		"server":        serverID,
		"tool":          toolName,
		"arguments_raw": raw,
	}
	if strings.TrimSpace(args["via"]) == tools.ToolCallVia {
		out["via"] = tools.ToolCallVia
	}
	return out, nil
}

func (tool) Preview(req tools.Request) string {
	serverID := strings.TrimSpace(req.Args["server"])
	toolName := strings.TrimSpace(req.Args["tool"])
	switch {
	case serverID != "" && toolName != "":
		return serverID + "/" + toolName
	case toolName != "":
		return toolName
	default:
		return req.Tool.String()
	}
}

func (tool) Call(ctx context.Context, opts tools.Options) (tools.Result, error) {
	runtime, req := opts.Runtime, opts.Request
	if runtime.MCP == nil {
		return tools.Result{}, errors.New("mcp manager is unavailable")
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(req.Args["arguments_raw"]), &args); err != nil {
		return tools.Result{}, fmt.Errorf("decode mcp arguments: %w", err)
	}
	return runtime.MCP.ExecuteTool(ctx, req.Args["server"], req.Args["tool"], args)
}

func (tool) SummarizeResult(req tools.Request, result tools.Result) (string, string) {
	preview := tool{}.Preview(req)
	body := strings.TrimSpace(result.Output)
	if body == "" {
		body = "MCP tool completed with no output"
	}
	return "mcp:" + preview, body
}
