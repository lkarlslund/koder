package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestNewTimelineIDReturnsUUIDv7(t *testing.T) {
	id := NewTimelineID(time.UnixMilli(0x019aa0000000).UTC())
	parts := strings.Split(id, "-")
	if len(parts) != 5 {
		t.Fatalf("expected uuid format, got %q", id)
	}
	if len(parts[0]) != 8 || len(parts[1]) != 4 || len(parts[2]) != 4 || len(parts[3]) != 4 || len(parts[4]) != 12 {
		t.Fatalf("expected uuid group lengths, got %q", id)
	}
	if parts[2][0] != '7' {
		t.Fatalf("expected uuidv7 version nibble, got %q", id)
	}
	switch parts[3][0] {
	case '8', '9', 'a', 'b':
	default:
		t.Fatalf("expected RFC 4122 variant nibble, got %q", id)
	}
}

func TestTimelineItemMarshalRoundTripsLintMessage(t *testing.T) {
	item := TimelineItem{
		ID:      "019aa000-0000-7000-8000-000000000001",
		ChatID:  "019aa000-0000-7000-8000-000000000002",
		Seq:     1,
		Content: LintMessage{Text: "bad.json\n- [syntax error] Line 1: invalid", Files: []string{"bad.json"}},
	}
	data, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"kind":"lint"`) {
		t.Fatalf("expected lint discriminator, got %s", data)
	}
	var decoded TimelineItem
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	lint, ok := decoded.Content.(LintMessage)
	if !ok {
		t.Fatalf("expected lint content, got %#v", decoded.Content)
	}
	if lint.Text != "bad.json\n- [syntax error] Line 1: invalid" || len(lint.Files) != 1 || lint.Files[0] != "bad.json" {
		t.Fatalf("unexpected lint payload: %#v", lint)
	}
}

func TestTimelineItemMarshalOmitsZeroSealedAt(t *testing.T) {
	data, err := json.Marshal(TimelineItem{ID: "item-1", Content: AssistantMessage{Text: "streaming"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"sealed_at"`) {
		t.Fatalf("unsealed item exposed a completion timestamp: %s", data)
	}
}

func TestReasoningReplayTextUsesOnlyShorterCaveman(t *testing.T) {
	original := "inspect repository carefully before changing anything"
	short := ReasoningContent{Text: original, Caveman: "me inspect first"}
	if got := short.ReplayText(); got != "me inspect first" {
		t.Fatalf("expected shorter caveman replay, got %q", got)
	}

	long := ReasoningContent{Text: "short thought", Caveman: "me say many many many extra words and make context worse"}
	if got := long.ReplayText(); got != "short thought" {
		t.Fatalf("expected original replay for longer caveman, got %q", got)
	}

	explicit := ReasoningContent{Text: original, Caveman: "same text but marked worse", Tokens: 4, CavemanTokens: 4}
	if got := explicit.ReplayText(); got != original {
		t.Fatalf("expected original replay when caveman is not strictly smaller, got %q", got)
	}
}

func TestToolPayloadUnmarshalAcceptsCurrentFileToolKeys(t *testing.T) {
	var part Part
	err := json.Unmarshal([]byte(`{
		"kind": "tool_output",
		"payload": {
			"tool": "file_glob",
			"tool_call_id": "call_1",
			"status": "ok",
			"text": "matched",
			"result": {"pattern": "*.go", "matches": ["main.go"]}
		}
	}`), &part)
	if err != nil {
		t.Fatal(err)
	}
	payload, ok := part.Payload.(ToolOutputPayload)
	if !ok {
		t.Fatalf("expected tool output payload, got %#v", part.Payload)
	}
	if payload.Tool != ToolKindFileGlob {
		t.Fatalf("expected file_glob tool kind, got %s", payload.Tool)
	}
	raw, ok := payload.Result.(json.RawMessage)
	if !ok {
		t.Fatalf("expected raw tool result, got %#v", payload.Result)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["pattern"] != "*.go" {
		t.Fatalf("unexpected raw tool result data: %#v", decoded)
	}
}

func TestToolPayloadUnmarshalAcceptsLintToolResult(t *testing.T) {
	var part Part
	err := json.Unmarshal([]byte(`{
		"kind": "tool_output",
		"payload": {
			"tool": "lint",
			"tool_call_id": "call_1",
			"status": "ok",
			"text": "diagnostics",
			"result": {
				"path": "bad.json",
				"mode": "auto",
				"summary": "Diagnostics found.",
				"diagnostics": "bad.json:1:1: invalid",
				"diagnostic_report": {
					"diagnostics": [{
						"source": "lint",
						"path": "bad.json",
						"line": 1,
						"column": 1,
						"severity": "error",
						"tool": "json",
						"message": "invalid"
					}]
				}
			}
		}
	}`), &part)
	if err != nil {
		t.Fatal(err)
	}
	payload, ok := part.Payload.(ToolOutputPayload)
	if !ok {
		t.Fatalf("expected tool output payload, got %#v", part.Payload)
	}
	raw, ok := payload.Result.(json.RawMessage)
	if !ok {
		t.Fatalf("expected raw lint result, got %#v", payload.Result)
	}
	var result struct {
		Path             string `json:"path"`
		Diagnostics      string `json:"diagnostics"`
		DiagnosticReport struct {
			Diagnostics []struct {
				Message string `json:"message"`
			} `json:"diagnostics"`
		} `json:"diagnostic_report"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Path != "bad.json" || result.Diagnostics == "" || len(result.DiagnosticReport.Diagnostics) != 1 {
		t.Fatalf("unexpected raw lint result: %#v", result)
	}
}

func TestToolCallPayloadUnmarshalAcceptsCurrentFileToolKeys(t *testing.T) {
	var part Part
	err := json.Unmarshal([]byte(`{
		"kind": "tool_call",
		"payload": {
			"tool": "file_read",
			"tool_call_id": "call_1",
			"args": {"path": "README.md"}
		}
	}`), &part)
	if err != nil {
		t.Fatal(err)
	}
	payload, ok := part.Payload.(ToolCallPayload)
	if !ok {
		t.Fatalf("expected tool call payload, got %#v", part.Payload)
	}
	if payload.Tool != ToolKindFileRead {
		t.Fatalf("expected file_read tool kind, got %s", payload.Tool)
	}
}

func TestToolCallUnmarshalAcceptsCurrentFileToolKeys(t *testing.T) {
	var call ToolCall
	err := json.Unmarshal([]byte(`{
		"tool_call_id": "call_1",
		"tool": "file_grep",
		"status": "done",
		"result": {
			"status": "ok",
			"text": "matched",
			"data": {"pattern": "needle", "output": "main.go:1:needle"}
		}
	}`), &call)
	if err != nil {
		t.Fatal(err)
	}
	if call.Tool != ToolKindFileGrep {
		t.Fatalf("expected file_grep tool kind, got %s", call.Tool)
	}
	if call.Result == nil {
		t.Fatal("expected result")
	}
	raw, ok := call.Result.Data.(json.RawMessage)
	if !ok {
		t.Fatalf("expected raw tool result data, got %#v", call.Result.Data)
	}
	var decoded map[string]string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["pattern"] != "needle" || decoded["output"] != "main.go:1:needle" {
		t.Fatalf("unexpected raw tool result data: %#v", decoded)
	}
}

// file_edit and file_write results from before r2195 carried the whole
// file as their diff; loading them drops it. Other tools keep their diff.
func TestToolCallUnmarshalDropsWholeFileDiffOfFileTools(t *testing.T) {
	for tool, keep := range map[string]bool{"file_edit": false, "file_write": false, "exec_command": true} {
		var call ToolCall
		if err := json.Unmarshal([]byte(`{"tool_call_id":"call_1","tool":"`+tool+`","status":"done","result":{"text":"done","diff":"the whole file","data":{"diff":"--- a\n+++ b\n"},"status":"ok"}}`), &call); err != nil {
			t.Fatal(err)
		}
		if call.Result == nil {
			t.Fatalf("%s: no result", tool)
		}
		if got := call.Result.Diff != ""; got != keep {
			t.Errorf("%s: diff kept = %v, want %v", tool, got, keep)
		}
		if raw, _ := call.Result.Data.(json.RawMessage); !strings.Contains(string(raw), "+++ b") {
			t.Errorf("%s: the stored data lost its diff: %s", tool, raw)
		}
	}
}

// A tool error can quote megabytes of command output. Stored errors are cut
// down when they are loaded, and new ones when they are recorded.
func TestToolErrorMessagesAreLimited(t *testing.T) {
	huge := "rg failed: " + strings.Repeat("x", 4*ToolErrorMessageLimit) + " tail"
	raw, err := json.Marshal(struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	}{huge, "failed"})
	if err != nil {
		t.Fatal(err)
	}
	var stored ToolError
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Message) > ToolErrorMessageLimit+100 || !strings.HasPrefix(stored.Message, "rg failed: ") || !strings.HasSuffix(stored.Message, " tail") || stored.Code != "failed" {
		t.Fatalf("stored error is %d bytes, code %q", len(stored.Message), stored.Code)
	}

	message := AssistantMessage{Tools: []ToolCall{{ToolCallID: "call-1"}}}
	if err := message.SetToolError("call-1", ToolError{Message: huge}); err != nil {
		t.Fatal(err)
	}
	if got := len(message.Tools[0].Error.Message); got > ToolErrorMessageLimit+100 {
		t.Fatalf("recorded error is %d bytes", got)
	}
}
