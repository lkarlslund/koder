package webui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/domain"
)

// The transcript holds long tool output shortened, and the inspector loads
// the whole of it.
func TestToolInspectorLoadsOutputTheTranscriptShortens(t *testing.T) {
	chromium := chromiumForTest(t)
	ctrl, engine, _ := newTestControllerAndEngine(t, t.TempDir())
	state := selectedTestState(t, ctrl)
	ctx := context.Background()
	owner, err := engine.LoadSession(ctx, state.Session.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := owner.Chat(ctx, state.ActiveChatID)
	if err != nil {
		t.Fatal(err)
	}
	output := strings.Repeat("line of output\n", 8000) + "FINAL-LINE"
	now := time.Now().UTC()
	if _, err := rt.AppendAssistantMessage(ctx, domain.TimelineItem{ID: chat.NewTimelineID(now), ChatID: state.ActiveChatID, CreatedAt: now, UpdatedAt: now}, domain.AssistantMessage{
		Text: "Ran it.",
		Tools: []domain.ToolCall{{
			ToolCallID: "long-call", Tool: "file_grep", Status: domain.ToolStatusDone,
			Args:   map[string]string{"pattern": "line"},
			Result: &domain.ToolResult{Text: output},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	serverCtx, stopServer := context.WithCancel(ctx)
	server := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() {
		stopServer()
		_ = server.server.Close()
	})
	allocatorCtx, stopAllocator := chromedp.NewExecAllocator(ctx, append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromium),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-dev-shm-usage", true),
	)...)
	t.Cleanup(stopAllocator)
	browserCtx, stopBrowser := chromedp.NewContext(allocatorCtx)
	t.Cleanup(stopBrowser)
	browserCtx, cancel := context.WithTimeout(browserCtx, 60*time.Second)
	t.Cleanup(cancel)

	var held int
	if err := chromedp.Run(browserCtx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(server.URL()+"/s/"+string(state.Session.ID)+"/c/"+string(state.ActiveChatID)),
		chromedp.WaitVisible(`.tool-line`, chromedp.ByQuery),
		chromedp.Evaluate(`(() => {
			const app = document.documentElement._x_dataStack[0];
			const item = app.renderedTimeline().find(item => (item.content?.tools || []).length);
			return item.content.tools[0].result.text.length;
		})()`, &held),
		chromedp.Click(`.tool-line`, chromedp.ByQuery),
		// The whole output ends in FINAL-LINE, as the shortened one does, but
		// has no note about what was left out.
		chromedp.Poll(`(() => {
			const html = document.documentElement._x_dataStack[0].toolInspector.resultHTML;
			return html.includes('FINAL-LINE') && !html.includes('left out here');
		})()`, nil),
	); err != nil {
		t.Fatalf("inspect tool: %v", err)
	}
	if held >= len(output) || held > browserToolTextLimit+200 {
		t.Fatalf("the transcript holds %d bytes of a %d byte output, want it shortened", held, len(output))
	}
}
