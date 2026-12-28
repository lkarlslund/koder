package webui

import (
	"context"
	"strings"
	"testing"
	"time"

	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/lkarlslund/koder/internal/domain"
)

// A memory notification is a row like Koder's other notifications: it names
// what changed, and the inspector shows the note as written.
func TestMemoryNotificationRendersAsKoderNotice(t *testing.T) {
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
	notice := "Memory changed since the memory index in your instructions was written, by another chat or by hand.\n- updated global memory time-zone, now: Europe/Copenhagen time zone"
	if _, err := rt.AppendUserMessage(ctx, domain.UserMessage{Text: notice, Source: domain.UserMessageSourceMemory}); err != nil {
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

	var got struct {
		Title, Detail, Output string
		Icon, Header          bool
	}
	if err := chromedp.Run(browserCtx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(server.URL()+"/s/"+string(state.Session.ID)+"/c/"+string(state.ActiveChatID)),
		chromedp.Poll(`!!document.querySelector('.user-turn .exec-notice-line')?.offsetParent`, nil),
		chromedp.Evaluate(`(async () => {
			const row = document.querySelector('.user-turn .exec-notice-line');
			const turn = row.closest('.user-turn');
			const visible = el => el && el.offsetParent ? el.textContent.trim() : '';
			const result = {
				Title: visible(row.querySelector('.tool-line-title')),
				Detail: visible(row.querySelector('.tool-line-detail')),
				Icon: !!row.querySelector('.bi-journal-bookmark'),
				Header: !!visible(turn.querySelector('.turn-header')),
			};
			row.click();
			await new Promise(r => setTimeout(r, 80));
			result.Output = document.querySelector('.tool-inspector .tool-command-output-body')?.textContent || '';
			return result;
		})()`, &got, func(p *cdpruntime.EvaluateParams) *cdpruntime.EvaluateParams { return p.WithAwaitPromise(true) }),
	); err != nil {
		t.Fatalf("memory notification: %v", err)
	}
	if got.Title != "Memory changed" || got.Detail != "updated global memory time-zone" || !got.Icon || got.Header || !strings.Contains(got.Output, "- updated global memory time-zone, now: Europe/Copenhagen time zone") {
		t.Fatalf("memory notification = %+v", got)
	}
}
