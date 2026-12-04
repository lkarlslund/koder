package permissionprofile

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/domain"
)

// ToolPolicy decides whether a tool call runs, waits for the user's approval,
// or is refused. It is a tree read from the most specific level down:
// a rule for one function of a tool ("mcp" + "exchange/send_email"), then a
// rule for a whole tool ("bash"), then the default for everything else.
type ToolPolicy struct {
	// Default applies when no rule matches.
	Default accesssettings.PermissionMode `toml:"default" json:"default"`
	// AskReadOnlyMCP makes rules that cover many MCP functions also ask for
	// functions their server declares read-only. Off, such functions run
	// without asking unless a rule names the function itself.
	AskReadOnlyMCP bool       `toml:"ask_read_only_mcp" json:"ask_read_only_mcp"`
	Rules          []ToolRule `toml:"rules" json:"rules"`
}

// ToolRule sets the action for one tool, or for the calls of a tool whose
// target matches Pattern. Pattern is "server/function" for MCP tools, the
// command for shell tools, the action for tools that take one, and the path
// for file tools. "*" and "?" are wildcards; empty means every call.
type ToolRule struct {
	Tool    string                        `toml:"tool" json:"tool"`
	Pattern string                        `toml:"pattern,omitempty" json:"pattern,omitempty"`
	Action  accesssettings.PermissionMode `toml:"action" json:"action"`
}

// ToolRequest is the part of a tool call a ToolPolicy looks at.
type ToolRequest struct {
	Tool domain.ToolKind
	// Target is what a rule's Pattern is matched against.
	Target string
	// ReadOnly is true for MCP functions their server declares read-only.
	ReadOnly bool
}

// DefaultToolPolicy runs every tool without asking, except MCP functions
// that may change something: those wait for the user's approval, since they
// reach other people and systems (mail, chat, tickets) Koder cannot undo.
func DefaultToolPolicy() ToolPolicy {
	return ToolPolicy{
		Default: accesssettings.PermissionModeAllow,
		Rules: []ToolRule{
			{Tool: domain.ToolKindMCP.String(), Pattern: "*", Action: accesssettings.PermissionModeAsk},
		},
	}
}

// Normalize trims rules and drops ones that name no tool.
func (p ToolPolicy) Normalize() ToolPolicy {
	rules := make([]ToolRule, 0, len(p.Rules))
	for _, rule := range p.Rules {
		rule.Tool = strings.TrimSpace(rule.Tool)
		rule.Pattern = strings.TrimSpace(rule.Pattern)
		if rule.Pattern == "" {
			rule.Pattern = "*"
		}
		if rule.Tool == "" {
			continue
		}
		rules = append(rules, rule)
	}
	p.Rules = rules
	return p
}

// Validate reports rules with an unknown action.
func (p ToolPolicy) Validate() error {
	if err := Validate(p.Default); err != nil {
		return fmt.Errorf("default: %w", err)
	}
	for idx, rule := range p.Rules {
		if strings.TrimSpace(rule.Tool) == "" {
			return fmt.Errorf("rule %d: tool is required", idx+1)
		}
		if err := Validate(rule.Action); err != nil {
			return fmt.Errorf("rule %d (%s): %w", idx+1, rule.Tool, err)
		}
	}
	return nil
}

// Evaluate returns the decision for req. Rules the user granted during this
// session (overrides) come first, newest first. Then the most specific
// matching rule wins; among equally specific rules the later one wins.
func (p ToolPolicy) Evaluate(overrides []accesssettings.PermissionOverride, req ToolRequest) Decision {
	target := strings.TrimSpace(req.Target)
	for _, rule := range slices.Backward(overrides) {
		if toolMatches(rule.Tool, req.Tool) && wildcardMatch(strings.TrimSpace(rule.Pattern), target) {
			return Decision{Mode: rule.Action, Reason: "approved for this session"}
		}
	}
	best, bestScore := -1, -1
	for idx, rule := range p.Rules {
		if !toolMatches(rule.Tool, req.Tool) || !wildcardMatch(strings.TrimSpace(rule.Pattern), target) {
			continue
		}
		if score := ruleSpecificity(rule); score >= bestScore {
			best, bestScore = idx, score
		}
	}
	if best < 0 {
		return Decision{Mode: p.Default, Reason: "default tool permission"}
	}
	rule := p.Rules[best]
	decision := Decision{Mode: rule.Action, Reason: ruleLabel(rule)}
	if decision.Mode == accesssettings.PermissionModeAsk && req.ReadOnly && req.Tool == domain.ToolKindMCP &&
		!p.AskReadOnlyMCP && patternSpecificity(rule.Pattern) < exactPattern {
		return Decision{Mode: accesssettings.PermissionModeAllow, Reason: "read-only MCP function"}
	}
	return decision
}

const (
	anyPattern = iota
	wildcardPattern
	exactPattern
)

// ruleSpecificity ranks a rule for one tool above a rule for all tools, and
// within a tool an exact target above a wildcard one above every target.
func ruleSpecificity(rule ToolRule) int {
	score := patternSpecificity(rule.Pattern)
	if tool := strings.TrimSpace(rule.Tool); tool != "*" && !strings.ContainsAny(tool, "*?") {
		score += 10
	}
	return score
}

func patternSpecificity(pattern string) int {
	pattern = strings.TrimSpace(pattern)
	switch {
	case pattern == "" || pattern == "*" || pattern == "**":
		return anyPattern
	case strings.ContainsAny(pattern, "*?"):
		return wildcardPattern
	default:
		return exactPattern
	}
}

func ruleLabel(rule ToolRule) string {
	label := strings.TrimSpace(rule.Tool)
	if pattern := strings.TrimSpace(rule.Pattern); pattern != "" && pattern != "*" {
		label += " " + pattern
	}
	return "rule " + label + ": " + rule.Action.String()
}
