package webui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lkarlslund/koder/internal/domain"
)

func TestBrowserTimelineTrimsLongToolOutput(t *testing.T) {
	long := strings.Repeat("a", 40<<10) + "THE-END"
	diff := "+" + strings.Repeat("x", 40<<10)
	items := []domain.TimelineItem{
		{ID: "user", Content: domain.UserMessage{Text: long}},
		{ID: "small", Content: domain.AssistantMessage{Tools: []domain.ToolCall{{ToolCallID: "s", Tool: "exec_command", Result: &domain.ToolResult{Text: "ok"}}}}},
		{ID: "big", Content: domain.AssistantMessage{Tools: []domain.ToolCall{{
			ToolCallID: "b", Tool: "exec_command",
			Result: &domain.ToolResult{Text: long, Diff: diff, Data: map[string]any{"output": long, "exit_code": 0, "diff": diff}},
		}}}},
	}
	got := browserTimeline(items)
	if got[0].Content.(domain.UserMessage).Text != long {
		t.Fatal("a user message was changed")
	}
	if got[1].Content.(domain.AssistantMessage).Tools[0].Result != items[1].Content.(domain.AssistantMessage).Tools[0].Result {
		t.Fatal("a short result was copied, want it shared")
	}
	result := got[2].Content.(domain.AssistantMessage).Tools[0].Result
	if len(result.Text) > browserToolTextLimit+200 || !strings.HasSuffix(result.Text, "THE-END") || !strings.Contains(result.Text, "left out here") {
		t.Fatalf("text not trimmed to its start and end: %d bytes", len(result.Text))
	}
	if result.Diff != diff {
		t.Fatal("the diff was trimmed")
	}
	var data map[string]any
	raw, _ := json.Marshal(result.Data)
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if output, _ := data["output"].(string); len(output) > browserToolTextLimit+200 || !strings.HasSuffix(output, "THE-END") {
		t.Fatalf("data output not trimmed: %d bytes", len(output))
	}
	if data["diff"] != diff || data["exit_code"] != float64(0) {
		t.Fatalf("data diff or exit code changed: %v", data["exit_code"])
	}
	if original := items[2].Content.(domain.AssistantMessage).Tools[0].Result.Text; original != long {
		t.Fatal("trimming changed the original item")
	}
}
