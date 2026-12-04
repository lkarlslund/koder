package toolruntime

import (
	"context"
	"testing"

	"github.com/lkarlslund/koder/internal/accesssettings"
	chatpkg "github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/modeltest"
	"github.com/lkarlslund/koder/internal/permissionprofile"
	"github.com/lkarlslund/koder/internal/settings"
	"github.com/lkarlslund/koder/internal/store"
	"github.com/lkarlslund/koder/internal/tools"
	_ "github.com/lkarlslund/koder/internal/tools/tasktool"
)

func permissionTestChat(t *testing.T, rules []accesssettings.PermissionOverride) *chatpkg.Chat {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenWithOptions(t.TempDir(), store.Options{Backend: store.BackendJSONFS})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	session, err := modeltest.CreateSession(ctx, st, "test", "provider", "model", nil)
	if err != nil {
		t.Fatal(err)
	}
	chatRecord, err := modeltest.DefaultChat(ctx, st, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	session.PermissionRules = rules
	rt, err := chatpkg.Load(ctx, session, chatRecord, chatpkg.Deps{Store: st}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	return rt
}

func mcpRequest(server, tool string) tools.Request {
	return tools.Request{Tool: tools.MCP, ToolCallID: "c1", Args: map[string]string{"server": server, "tool": tool, "arguments_raw": "{}"}}
}

func TestToolPermissionDefaultAsksForMCPOnly(t *testing.T) {
	runtime := New(Config{Settings: settings.New(config.Default())})
	rt := permissionTestChat(t, nil)
	ctx := context.Background()

	if got := runtime.ToolPermission(ctx, rt, mcpRequest("exchange", "send_email")); got.Mode != accesssettings.PermissionModeAsk {
		t.Fatalf("MCP call under default policy: %s (%s), want ask", got.Mode, got.Reason)
	}
	bash := tools.Request{Tool: tools.Bash, Args: map[string]string{"command": "ls"}}
	if got := runtime.ToolPermission(ctx, rt, bash); got.Mode != accesssettings.PermissionModeAllow {
		t.Fatalf("bash under default policy: %s, want allow", got.Mode)
	}
}

func TestToolPermissionUsesConfiguredTreeAndSessionRules(t *testing.T) {
	cfg := config.Default()
	cfg.ToolPermissions = permissionprofile.ToolPolicy{
		Default: accesssettings.PermissionModeDeny,
		Rules: []permissionprofile.ToolRule{
			{Tool: "bash", Pattern: "git *", Action: accesssettings.PermissionModeAllow},
			{Tool: "mcp", Pattern: "exchange/*", Action: accesssettings.PermissionModeAsk},
		},
	}
	runtime := New(Config{Settings: settings.New(cfg)})
	ctx := context.Background()

	rt := permissionTestChat(t, nil)
	cases := []struct {
		req  tools.Request
		want accesssettings.PermissionMode
	}{
		{tools.Request{Tool: tools.Bash, Args: map[string]string{"command": "git status"}}, accesssettings.PermissionModeAllow},
		{tools.Request{Tool: tools.Bash, Args: map[string]string{"command": "rm -rf /"}}, accesssettings.PermissionModeDeny},
		{tools.Request{Tool: tools.ExecCommand, Args: map[string]string{"cmd": "git log"}}, accesssettings.PermissionModeDeny},
		{mcpRequest("exchange", "send_email"), accesssettings.PermissionModeAsk},
		{mcpRequest("github", "create_issue"), accesssettings.PermissionModeDeny},
		// Coordination tools that bypass permissions are never gated.
		{tools.Request{Tool: tools.Task}, accesssettings.PermissionModeAllow},
	}
	for _, tc := range cases {
		if got := runtime.ToolPermission(ctx, rt, tc.req); got.Mode != tc.want {
			t.Errorf("%s %q: got %s (%s), want %s", tc.req.Tool, tools.PermissionTarget(tc.req), got.Mode, got.Reason, tc.want)
		}
	}

	granted := permissionTestChat(t, []accesssettings.PermissionOverride{{Tool: "mcp", Pattern: "exchange/send_email", Action: accesssettings.PermissionModeAllow}})
	if got := runtime.ToolPermission(ctx, granted, mcpRequest("exchange", "send_email")); got.Mode != accesssettings.PermissionModeAllow {
		t.Fatalf("session grant: got %s, want allow", got.Mode)
	}
}

func TestPermissionTarget(t *testing.T) {
	cases := map[string]tools.Request{
		"exchange/send_email": mcpRequest("exchange", "send_email"),
		"git push":            {Tool: tools.Bash, Args: map[string]string{"command": "git push"}},
		"make test":           {Tool: tools.ExecCommand, Args: map[string]string{"cmd": "make test"}},
		"send":                {Tool: tools.PhoneMessages, Args: map[string]string{"action": "send", "path": "x"}},
		"main.go":             {Tool: tools.FileWrite, Args: map[string]string{"path": "main.go"}},
	}
	for want, req := range cases {
		if got := tools.PermissionTarget(req); got != want {
			t.Errorf("%s: got %q, want %q", req.Tool, got, want)
		}
	}
}
