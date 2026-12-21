package toolsearchtool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/tools"
)

var testDeferred = []tools.DeferredTool{
	{Name: "exchange_search", Server: "exchange", ServerName: "Work Exchange", Description: "Search mail, calendar and contacts. Supports folders.", Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`)},
	{Name: "exchange_send", Server: "exchange", ServerName: "Work Exchange", Description: "Send an email message.", Parameters: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"}}}`)},
	{Name: "measure", Server: "solidcraft", Description: "Measure the volume and bounding box of the design."},
}

type fakeCatalog struct{ deferred []tools.DeferredTool }

func (f fakeCatalog) ExecuteTool(context.Context, string, string, map[string]any) (tools.Result, error) {
	return tools.Result{}, nil
}

func (f fakeCatalog) DeferredTools([]provider.ToolDefinition) []tools.DeferredTool {
	return f.deferred
}

func names(found []tools.DeferredTool) string {
	var out []string
	for _, tool := range found {
		out = append(out, tool.Name)
	}
	return strings.Join(out, ",")
}

func TestSearchSelectsByExactName(t *testing.T) {
	found, missing := Search(testDeferred, "select:Exchange_Send, measure,nope,measure", 1)
	if got := names(found); got != "exchange_send,measure" {
		t.Fatalf("found %s, want exchange_send,measure (select ignores the limit and duplicates)", got)
	}
	if strings.Join(missing, ",") != "nope" {
		t.Fatalf("missing = %v", missing)
	}
}

func TestSearchRanksNameMatchesFirst(t *testing.T) {
	found, _ := Search(testDeferred, "send email", 5)
	if got := names(found); got != "exchange_send" {
		t.Fatalf("found %s", got)
	}
	found, _ = Search(testDeferred, "exchange", 1)
	if got := names(found); got != "exchange_search" {
		t.Fatalf("limit 1 found %s", got)
	}
	found, _ = Search(testDeferred, "solidcraft", 5)
	if got := names(found); got != "measure" {
		t.Fatalf("server search found %s", got)
	}
	if found, _ := Search(testDeferred, "   ", 5); len(found) != 0 {
		t.Fatalf("empty query found %s", names(found))
	}
}

func TestToolSearchReturnsSchemasThroughToolCall(t *testing.T) {
	runtime := tools.Runtime{MCP: fakeCatalog{testDeferred}}
	result, err := tools.Call(context.Background(), tools.Options{Runtime: runtime, Request: tools.Request{
		Tool: tools.ToolSearch, ToolCallID: "c1", Args: map[string]string{"query": "select:exchange_send"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := `<function>{"name":"exchange_send","server":"exchange","description":"Send an email message.","parameters":{"type":"object","properties":{"to":{"type":"string"}}}}</function>`
	if !strings.Contains(result.Output, want) || !strings.Contains(result.Output, tools.ToolCallName) {
		t.Fatalf("output = %s", result.Output)
	}

	result, err = tools.Call(context.Background(), tools.Options{Runtime: runtime, Request: tools.Request{
		Tool: tools.ToolSearch, ToolCallID: "c2", Args: map[string]string{"query": "zzz"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Output, "No deferred tool matched") || !strings.Contains(result.Output, "- measure: Measure the volume") {
		t.Fatalf("no-match output should list the catalog, got %s", result.Output)
	}
}

func TestToolSearchNeedsAQuery(t *testing.T) {
	if _, err := tools.Normalize(tools.Request{Tool: tools.ToolSearch, ToolCallID: "c1", Args: map[string]string{"query": " "}}); err == nil {
		t.Fatal("expected an empty query to be rejected")
	}
	req, err := tools.Normalize(tools.Request{Tool: tools.ToolSearch, ToolCallID: "c1", Args: map[string]string{"query": "mail", "max_results": "99"}})
	if err != nil || req.Args["max_results"] != "20" {
		t.Fatalf("max_results = %q, %v; want capped at 20", req.Args["max_results"], err)
	}
}

func TestDefinitionsListTheCatalogAndConstrainToolCall(t *testing.T) {
	if Definitions(nil) != nil {
		t.Fatal("no deferred tools should add no definitions")
	}
	definitions := Definitions(testDeferred)
	if len(definitions) != 2 || definitions[0].Function.Name != "tool_search" || definitions[1].Function.Name != "tool_call" {
		t.Fatalf("definitions = %#v", definitions)
	}
	description := definitions[0].Function.Description
	for _, want := range []string{"exchange (Work Exchange):\n- exchange_search: Search mail, calendar and contacts.\n- exchange_send: Send an email message.\n", "solidcraft:\n- measure: Measure the volume"} {
		if !strings.Contains(description, want) {
			t.Fatalf("catalog lacks %q:\n%s", want, description)
		}
	}
	var schema struct {
		Properties struct {
			Name struct {
				Enum []string `json:"enum"`
			} `json:"name"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(definitions[1].Function.Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	if strings.Join(schema.Properties.Name.Enum, ",") != "exchange_search,exchange_send,measure" {
		t.Fatalf("tool_call name enum = %v", schema.Properties.Name.Enum)
	}
	for _, definition := range definitions {
		if !json.Valid(definition.Function.Parameters) {
			t.Fatalf("%s parameters are not valid JSON", definition.Function.Name)
		}
	}
}

func TestSummarizeKeepsTheFirstSentence(t *testing.T) {
	if got := summarize("Find things.  Then more text."); got != "Find things." {
		t.Fatalf("summary = %q", got)
	}
	long := strings.Repeat("word ", 40)
	if got := []rune(summarize(long)); len(got) > catalogSummaryChars || got[len(got)-1] != '…' {
		t.Fatalf("long summary = %q", string(got))
	}
}
