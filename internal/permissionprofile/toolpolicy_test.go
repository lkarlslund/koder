package permissionprofile

import (
	"testing"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/domain"
)

const (
	allow = accesssettings.PermissionModeAllow
	ask   = accesssettings.PermissionModeAsk
	deny  = accesssettings.PermissionModeDeny
)

// "Allow all, ask before exchange sends mail, never run bash."
func TestToolPolicyTree(t *testing.T) {
	policy := ToolPolicy{
		Default: allow,
		Rules: []ToolRule{
			{Tool: "mcp", Pattern: "exchange/send_email", Action: ask},
			{Tool: "bash", Action: deny},
		},
	}.Normalize()

	cases := []struct {
		name string
		req  ToolRequest
		want accesssettings.PermissionMode
	}{
		{"function rule", ToolRequest{Tool: domain.ToolKindMCP, Target: "exchange/send_email"}, ask},
		{"other function of same server falls to default", ToolRequest{Tool: domain.ToolKindMCP, Target: "exchange/list_messages"}, allow},
		{"tool rule", ToolRequest{Tool: domain.ToolKindBash, Target: "ls"}, deny},
		{"unmatched tool uses default", ToolRequest{Tool: domain.ToolKindFileWrite, Target: "main.go"}, allow},
	}
	for _, tc := range cases {
		if got := policy.Evaluate(nil, tc.req); got.Mode != tc.want {
			t.Errorf("%s: got %s (%s), want %s", tc.name, got.Mode, got.Reason, tc.want)
		}
	}
}

// A rule for one function beats a rule for its server, which beats a rule
// for the whole tool, whatever order they are listed in.
func TestToolPolicyMostSpecificRuleWins(t *testing.T) {
	policy := ToolPolicy{
		Default: deny,
		Rules: []ToolRule{
			{Tool: "mcp", Pattern: "exchange/send_email", Action: allow},
			{Tool: "mcp", Pattern: "exchange/*", Action: ask},
			{Tool: "mcp", Action: deny},
			{Tool: "*", Action: ask},
		},
	}.Normalize()

	cases := map[string]accesssettings.PermissionMode{
		"exchange/send_email": allow,
		"exchange/delete":     ask,
		"github/create_issue": deny,
	}
	for target, want := range cases {
		if got := policy.Evaluate(nil, ToolRequest{Tool: domain.ToolKindMCP, Target: target}); got.Mode != want {
			t.Errorf("%s: got %s (%s), want %s", target, got.Mode, got.Reason, want)
		}
	}
	if got := policy.Evaluate(nil, ToolRequest{Tool: domain.ToolKindBash, Target: "ls"}); got.Mode != ask {
		t.Errorf("tool wildcard rule: got %s, want ask", got.Mode)
	}
}

func TestToolPolicyLaterRuleWinsTie(t *testing.T) {
	policy := ToolPolicy{Rules: []ToolRule{
		{Tool: "bash", Action: deny},
		{Tool: "bash", Action: ask},
	}}.Normalize()
	if got := policy.Evaluate(nil, ToolRequest{Tool: domain.ToolKindBash, Target: "ls"}); got.Mode != ask {
		t.Fatalf("got %s, want ask", got.Mode)
	}
}

// Approving "for this session" in the approval prompt outranks the policy.
func TestToolPolicySessionOverrideWins(t *testing.T) {
	policy := DefaultToolPolicy()
	req := ToolRequest{Tool: domain.ToolKindMCP, Target: "exchange/send_email"}
	if got := policy.Evaluate(nil, req); got.Mode != ask {
		t.Fatalf("default policy: got %s, want ask", got.Mode)
	}
	overrides := []accesssettings.PermissionOverride{{Tool: "mcp", Pattern: "exchange/send_email", Action: allow}}
	if got := policy.Evaluate(overrides, req); got.Mode != allow {
		t.Fatalf("with session override: got %s, want allow", got.Mode)
	}
}

// Read-only MCP functions run without asking under a broad ask rule, but a
// rule naming the function itself still asks, and so does the opt-in flag.
func TestToolPolicyReadOnlyMCP(t *testing.T) {
	read := ToolRequest{Tool: domain.ToolKindMCP, Target: "exchange/list_messages", ReadOnly: true}
	write := ToolRequest{Tool: domain.ToolKindMCP, Target: "exchange/send_email"}

	policy := DefaultToolPolicy()
	if got := policy.Evaluate(nil, read); got.Mode != allow {
		t.Errorf("read-only under broad ask: got %s, want allow", got.Mode)
	}
	if got := policy.Evaluate(nil, write); got.Mode != ask {
		t.Errorf("write under broad ask: got %s, want ask", got.Mode)
	}

	policy.Rules = append(policy.Rules, ToolRule{Tool: "mcp", Pattern: "exchange/list_messages", Action: ask})
	if got := policy.Evaluate(nil, read); got.Mode != ask {
		t.Errorf("read-only with its own rule: got %s, want ask", got.Mode)
	}

	strict := DefaultToolPolicy()
	strict.AskReadOnlyMCP = true
	if got := strict.Evaluate(nil, read); got.Mode != ask {
		t.Errorf("read-only with ask_read_only_mcp: got %s, want ask", got.Mode)
	}

	denied := ToolPolicy{Rules: []ToolRule{{Tool: "mcp", Action: deny}}}
	if got := denied.Evaluate(nil, read); got.Mode != deny {
		t.Errorf("read-only never relaxes deny: got %s, want deny", got.Mode)
	}
}

func TestToolPolicyValidate(t *testing.T) {
	if err := DefaultToolPolicy().Validate(); err != nil {
		t.Fatalf("default policy: %v", err)
	}
	bad := ToolPolicy{Rules: []ToolRule{{Tool: "bash", Action: accesssettings.PermissionMode(9)}}}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error for unknown action")
	}
	if got := (ToolPolicy{Rules: []ToolRule{{Tool: "  ", Action: deny}}}).Normalize(); len(got.Rules) != 0 {
		t.Fatalf("rule without tool kept: %#v", got.Rules)
	}
}

// A rule made from a concrete call ("always allow rm -rf *") must match that
// command only, not every command the wildcard would cover.
func TestEscapePatternMatchesOnlyTheValue(t *testing.T) {
	for _, value := range []string{"rm -rf *", "ls ?.go", `echo a\b`, "plain"} {
		pattern := EscapePattern(value)
		if !wildcardMatch(pattern, value) {
			t.Errorf("%q does not match its own escaped pattern %q", value, pattern)
		}
		if hasWildcard(pattern) {
			t.Errorf("escaped pattern %q still has a wildcard", pattern)
		}
	}
	if wildcardMatch(EscapePattern("rm -rf *"), "rm -rf /home") {
		t.Fatal("escaped * matched other text")
	}
	if wildcardMatch(EscapePattern("ls ?.go"), "ls a.go") {
		t.Fatal("escaped ? matched other text")
	}

	policy := ToolPolicy{Rules: []ToolRule{
		{Tool: "bash", Pattern: "rm *", Action: deny},
		{Tool: "bash", Pattern: EscapePattern("rm -rf *"), Action: allow},
	}}
	if got := policy.Evaluate(nil, ToolRequest{Tool: domain.ToolKindBash, Target: "rm -rf *"}); got.Mode != allow {
		t.Errorf("exact escaped rule should beat the wildcard rule: got %s", got.Mode)
	}
	if got := policy.Evaluate(nil, ToolRequest{Tool: domain.ToolKindBash, Target: "rm -rf /"}); got.Mode != deny {
		t.Errorf("other rm command: got %s, want deny", got.Mode)
	}
}
