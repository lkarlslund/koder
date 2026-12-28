package webui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/textutil"
)

// browserToolTextLimit is the longest tool output string sent with transcript
// items. The transcript shows a tool as one line, yet a command's output can
// run to megabytes and went out again with every change to its item. Longer
// strings keep their start and end; the tool inspector loads the whole item
// with timeline_item when it opens.
const browserToolTextLimit = 16 << 10

// browserTimeline returns items with long tool output trimmed for the
// browser. Items it does not change are shared with the input.
func browserTimeline(items []domain.TimelineItem) []domain.TimelineItem {
	var out []domain.TimelineItem
	for idx, item := range items {
		trimmed, changed := browserTimelineItem(item)
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(items)
		}
		out[idx] = trimmed
	}
	if out == nil {
		return items
	}
	return out
}

func browserTimelineItem(item domain.TimelineItem) (domain.TimelineItem, bool) {
	assistant, ok := item.Content.(domain.AssistantMessage)
	if !ok || len(assistant.Tools) == 0 {
		return item, false
	}
	var calls []domain.ToolCall
	for idx, call := range assistant.Tools {
		result, changed := browserToolResult(call.Result)
		if !changed {
			continue
		}
		if calls == nil {
			calls = slices.Clone(assistant.Tools)
		}
		calls[idx].Result = result
	}
	if calls == nil {
		return item, false
	}
	assistant.Tools = calls
	item.Content = assistant
	return item, true
}

// browserToolResult trims a result's text and the strings in its data. Diffs
// stay whole: the transcript counts their lines, and an edit's diff is the
// size of the edit.
func browserToolResult(result *domain.ToolResult) (*domain.ToolResult, bool) {
	if result == nil {
		return nil, false
	}
	text, textTrimmed := trimToolText(result.Text)
	data, dataTrimmed := trimToolData(result.Data)
	if !textTrimmed && !dataTrimmed {
		return result, false
	}
	trimmed := *result
	trimmed.Text = text
	trimmed.Data = data
	return &trimmed, true
}

func trimToolData(data any) (any, bool) {
	if data == nil {
		return data, false
	}
	raw, err := json.Marshal(data)
	if err != nil || len(raw) <= browserToolTextLimit {
		return data, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return data, false
	}
	tree, trimmed := trimJSONStrings(tree)
	if !trimmed {
		return data, false
	}
	out, err := json.Marshal(tree)
	if err != nil {
		return data, false
	}
	return json.RawMessage(out), true
}

func trimJSONStrings(value any) (any, bool) {
	switch typed := value.(type) {
	case string:
		return trimToolText(typed)
	case map[string]any:
		trimmed := false
		for key, child := range typed {
			if key == "diff" || key == "Diff" {
				continue
			}
			next, changed := trimJSONStrings(child)
			if changed {
				typed[key] = next
				trimmed = true
			}
		}
		return typed, trimmed
	case []any:
		trimmed := false
		for idx, child := range typed {
			next, changed := trimJSONStrings(child)
			if changed {
				typed[idx] = next
				trimmed = true
			}
		}
		return typed, trimmed
	default:
		return value, false
	}
}

// trimToolText keeps the start and the longer end of text, where a command's
// result usually is.
func trimToolText(text string) (string, bool) {
	if len(text) <= browserToolTextLimit {
		return text, false
	}
	head := browserToolTextLimit / 4
	tail := browserToolTextLimit - head
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	tailStart := len(text) - tail
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	omitted := tailStart - head
	return text[:head] + fmt.Sprintf("\n… %s left out here; the tool inspector shows all of it …\n", textutil.FormatBytes(omitted)) + text[tailStart:], true
}
