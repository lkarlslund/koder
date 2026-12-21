// Package toolsearchtool lets the model find deferred MCP tools.
//
// Deferred tools are left out of model requests to save prompt space. The
// model sees their names in the tool_search description, loads a schema with
// tool_search and runs the tool with tool_call. Both tool definitions stay the
// same while the MCP tool set does, so loading a schema does not change the
// request prefix and the provider's prompt cache keeps working.
package toolsearchtool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/tools"
)

const (
	defaultResults = 5
	maxResults     = 20
	// catalogSummaryChars bounds each tool's line in the tool_search
	// description.
	catalogSummaryChars = 90
)

const searchParameters = `{
  "type": "object",
  "properties": {
    "query": {
      "type": "string",
      "description": "\"select:name1,name2\" loads those tools by exact name. Anything else is a keyword search over tool names, servers and descriptions."
    },
    "max_results": {
      "type": "integer",
      "description": "Most tools a keyword search returns. Default 5, at most 20."
    }
  },
  "required": ["query"]
}`

type tool struct{}

func init() {
	tools.Register(tool{}, tools.ToolSpec{
		Title:       "Tool search",
		Description: "Load the parameter schema of a deferred MCP tool.",
		Parameters:  searchParameters,
		// The tool runtime adds the definition, with the current catalog,
		// only when there are deferred tools.
		ExposeToLLM: false,
	})
}

func (tool) ID() tools.ID { return tools.ToolSearch }

// BypassesPermission: the search only reads tool metadata. Running a tool it
// finds goes through that tool's own permissions.
func (tool) BypassesPermission() bool { return true }

func (tool) NormalizeArgs(args map[string]string) (map[string]string, error) {
	query := strings.TrimSpace(args["query"])
	if query == "" {
		return nil, errors.New("query is required")
	}
	out := map[string]string{"query": query}
	if raw := strings.TrimSpace(args["max_results"]); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 {
			return nil, fmt.Errorf("max_results must be a positive integer, got %q", raw)
		}
		out["max_results"] = strconv.Itoa(min(limit, maxResults))
	}
	return out, nil
}

func (tool) Preview(req tools.Request) string {
	return strings.TrimSpace(req.Args["query"])
}

func (tool) Call(_ context.Context, opts tools.Options) (tools.Result, error) {
	catalog, ok := opts.Runtime.MCP.(tools.DeferredToolCatalog)
	if !ok || catalog == nil {
		return tools.Result{}, errors.New("no MCP servers are connected")
	}
	deferred := catalog.DeferredTools(tools.Definitions(opts.Runtime))
	limit := defaultResults
	if raw := opts.Request.Args["max_results"]; raw != "" {
		limit, _ = strconv.Atoi(raw)
	}
	found, missing := Search(deferred, opts.Request.Args["query"], limit)
	return tools.Result{Output: formatResult(found, missing, deferred)}, nil
}

// Search returns the deferred tools a query matches: by exact name for
// "select:a,b", otherwise the best keyword matches, at most limit. missing
// lists the selected names that matched no tool.
func Search(deferred []tools.DeferredTool, query string, limit int) (found []tools.DeferredTool, missing []string) {
	query = strings.TrimSpace(query)
	if names, ok := strings.CutPrefix(query, "select:"); ok {
		for name := range strings.SplitSeq(names, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			idx := slices.IndexFunc(deferred, func(tool tools.DeferredTool) bool { return strings.EqualFold(tool.Name, name) })
			if idx < 0 {
				missing = append(missing, name)
				continue
			}
			if !slices.ContainsFunc(found, func(tool tools.DeferredTool) bool { return tool.Name == deferred[idx].Name }) {
				found = append(found, deferred[idx])
			}
		}
		return found, missing
	}
	terms := searchTerms(query)
	if len(terms) == 0 {
		return nil, nil
	}
	type scored struct {
		tool  tools.DeferredTool
		score int
	}
	var matches []scored
	for _, tool := range deferred {
		if score := matchScore(tool, terms); score > 0 {
			matches = append(matches, scored{tool, score})
		}
	}
	slices.SortStableFunc(matches, func(a, b scored) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return strings.Compare(a.tool.Name, b.tool.Name)
	})
	if limit <= 0 {
		limit = defaultResults
	}
	for _, match := range matches[:min(limit, len(matches))] {
		found = append(found, match.tool)
	}
	return found, nil
}

func searchTerms(query string) []string {
	return strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-'
	})
}

// matchScore ranks a tool for a keyword query: a term in the tool's name
// counts most, then its server, then its description.
func matchScore(tool tools.DeferredTool, terms []string) int {
	name := strings.ToLower(tool.Name)
	server := strings.ToLower(tool.Server + " " + tool.ServerName)
	description := strings.ToLower(tool.Description)
	score := 0
	for _, term := range terms {
		switch {
		case name == term:
			score += 30
		case strings.Contains(name, term):
			score += 10
		}
		if strings.Contains(server, term) {
			score += 5
		}
		if strings.Contains(description, term) {
			score += 2
		}
	}
	return score
}

func formatResult(found []tools.DeferredTool, missing []string, deferred []tools.DeferredTool) string {
	var b strings.Builder
	if len(missing) > 0 {
		fmt.Fprintf(&b, "No deferred tool is named %s.\n", strings.Join(missing, ", "))
	}
	if len(found) == 0 {
		b.WriteString("No deferred tool matched. The deferred tools are:\n")
		writeCatalog(&b, deferred)
		return strings.TrimSpace(b.String())
	}
	fmt.Fprintf(&b, "Run a tool below with %s: {\"name\": \"<name>\", \"arguments\": {<its parameters>}}.\n", tools.ToolCallName)
	for _, tool := range found {
		b.WriteString("\n<function>")
		b.Write(functionJSON(tool))
		b.WriteString("</function>")
	}
	return b.String()
}

func functionJSON(tool tools.DeferredTool) []byte {
	parameters := tool.Parameters
	if len(parameters) == 0 {
		parameters = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(struct {
		Name        string          `json:"name"`
		Server      string          `json:"server"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	}{tool.Name, tool.Server, strings.TrimSpace(tool.Description), parameters})
	return bytes.TrimSpace(buf.Bytes())
}

// Definitions returns the tool_search and tool_call definitions for the
// deferred tools, or nothing when there are none.
func Definitions(deferred []tools.DeferredTool) []provider.ToolDefinition {
	if len(deferred) == 0 {
		return nil
	}
	var catalog strings.Builder
	catalog.WriteString("Load the parameter schemas of deferred tools, then run them with " + tools.ToolCallName + ". ")
	catalog.WriteString("These MCP tools are deferred: only their names are listed here, and they cannot be called directly or guessed at. ")
	catalog.WriteString("Load the ones you need, several at once with \"select:name1,name2\".\n\nDeferred tools:\n")
	writeCatalog(&catalog, deferred)

	names := make([]string, 0, len(deferred))
	for _, tool := range deferred {
		names = append(names, tool.Name)
	}
	nameSchema, _ := json.Marshal(names)
	callParameters := `{
  "type": "object",
  "properties": {
    "name": {"type": "string", "enum": ` + string(nameSchema) + `, "description": "The deferred tool to run."},
    "arguments": {"type": "object", "description": "The tool's arguments, following the parameters ` + tools.ToolSearch.String() + ` returned for it."}
  },
  "required": ["name"]
}`
	return []provider.ToolDefinition{
		{Type: "function", Function: provider.FunctionDefinition{
			Name:        tools.ToolSearch.String(),
			Description: strings.TrimSpace(catalog.String()),
			Parameters:  json.RawMessage(searchParameters),
		}},
		{Type: "function", Function: provider.FunctionDefinition{
			Name:        tools.ToolCallName,
			Description: "Run a deferred tool. Load its parameter schema with " + tools.ToolSearch.String() + " first.",
			Parameters:  json.RawMessage(callParameters),
		}},
	}
}

// writeCatalog lists the deferred tools by server, one short line each.
func writeCatalog(b *strings.Builder, deferred []tools.DeferredTool) {
	server := ""
	for i, tool := range deferred {
		if i == 0 || tool.Server != server {
			server = tool.Server
			label := server
			if name := strings.TrimSpace(tool.ServerName); name != "" && !strings.EqualFold(name, server) {
				label += " (" + name + ")"
			}
			fmt.Fprintf(b, "%s:\n", label)
		}
		fmt.Fprintf(b, "- %s", tool.Name)
		if summary := summarize(tool.Description); summary != "" {
			fmt.Fprintf(b, ": %s", summary)
		}
		b.WriteByte('\n')
	}
}

// summarize returns the first sentence of a description, cut to
// catalogSummaryChars.
func summarize(description string) string {
	text := strings.Join(strings.Fields(description), " ")
	if end := strings.Index(text, ". "); end >= 0 {
		text = text[:end+1]
	}
	runes := []rune(text)
	if len(runes) > catalogSummaryChars {
		text = strings.TrimSpace(string(runes[:catalogSummaryChars-1])) + "…"
	}
	return text
}
