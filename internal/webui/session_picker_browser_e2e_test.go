package webui

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func TestSessionPickerListsEverythingByLastUse(t *testing.T) {
	chromium := chromiumForTest(t)
	ctrl := newTestController(t)
	ctx := context.Background()
	older, err := ctrl.CreateSession(ctx, "Older session", t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	quick, _, err := ctrl.CreateQuickChat(ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	newer, err := ctrl.CreateSession(ctx, "Newer session", t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{string(newer.ID), string(quick.ID), string(older.ID)}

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

	var rows []string
	if err := chromedp.Run(browserCtx,
		chromedp.Navigate(server.URL()),
		chromedp.Poll(`document.querySelectorAll('.session-list .session-selector-row').length >= 3`, nil),
		chromedp.Evaluate(`(() => {
			const app = document.documentElement._x_dataStack[0];
			return app.sessionPickerRows().map(s => app.sessionID(s));
		})()`, &rows),
	); err != nil {
		t.Fatalf("read session picker: %v", err)
	}
	var got []string
	for _, id := range rows {
		if slices.Contains(want, id) {
			got = append(got, id)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("picker order = %v, want newest session, then quick chat, then older session %v", got, want)
	}
	var rendered int
	if err := chromedp.Run(browserCtx, chromedp.Evaluate(`document.querySelectorAll('.session-list > .session-selector-row').length`, &rendered)); err != nil {
		t.Fatal(err)
	}
	if rendered != len(rows) {
		t.Fatalf("rendered %d rows directly in the list, want %d", rendered, len(rows))
	}
}

// Opening the picker shows only what the server returns for that opening,
// never rows the page held from before, and says so when the load fails.
func TestSessionPickerLoadsFromServerOnEachOpen(t *testing.T) {
	chromium := chromiumForTest(t)
	ctrl := newTestController(t)
	state := selectedTestState(t, ctrl)

	serverCtx, stopServer := context.WithCancel(context.Background())
	server := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() {
		stopServer()
		_ = server.server.Close()
	})
	allocatorCtx, stopAllocator := chromedp.NewExecAllocator(context.Background(), append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromium),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-dev-shm-usage", true),
	)...)
	t.Cleanup(stopAllocator)
	browserCtx, stopBrowser := chromedp.NewContext(allocatorCtx)
	t.Cleanup(stopBrowser)
	browserCtx, cancel := context.WithTimeout(browserCtx, 60*time.Second)
	t.Cleanup(cancel)

	if err := chromedp.Run(browserCtx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(server.URL()+"/s/"+string(state.Session.ID)+"/c/"+string(state.ActiveChatID)),
		chromedp.WaitVisible(`.sidebar`, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("open page: %v", err)
	}
	added, err := ctrl.CreateSession(context.Background(), "Added after page load", t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}

	// Plant a row the server does not have, and hold back the server's answer
	// so the picker can be read before it arrives.
	if err := chromedp.Run(browserCtx, chromedp.Evaluate(`(() => {
		const app = document.documentElement._x_dataStack[0];
		const ghost = {ID: 'ghost-session', Title: 'Ghost session', Kind: 'regular', UpdatedAt: new Date().toISOString()};
		app.sessionState = {project_root: '', sessions: [ghost, ...app.sessionState.sessions], quick_chats: []};
		app.state.sessions = app.sessionState.sessions;
		const rpc = app.rpc.bind(app);
		window.releaseSessions = null;
		app.rpc = (method, params) => {
			if (method !== 'list_sessions') return rpc(method, params);
			if (window.failSessions) return Promise.reject(new Error('server unreachable'));
			return new Promise(resolve => { window.releaseSessions = resolve; }).then(() => rpc(method, params));
		};
	})()`, nil)); err != nil {
		t.Fatal(err)
	}

	var pending struct {
		Rows    []string `json:"rows"`
		Loading bool     `json:"loading"`
	}
	if err := chromedp.Run(browserCtx,
		chromedp.Click(`button[title="Sessions & Chats"]`, chromedp.ByQuery),
		chromedp.Poll(`typeof window.releaseSessions === 'function'`, nil),
		chromedp.Poll(`!!document.querySelector('.session-selector-host')?.getClientRects().length`, nil),
		chromedp.Sleep(300*time.Millisecond),
		chromedp.Evaluate(`({
			rows: [...document.querySelectorAll('.session-list .session-selector-row .fw-semibold')].filter(el => el.offsetParent).map(el => el.textContent.trim()),
			loading: [...document.querySelectorAll('.session-results .list-group-item')].some(el => el.offsetParent && el.textContent.includes('Loading sessions')),
		})`, &pending),
	); err != nil {
		t.Fatalf("open picker: %v", err)
	}
	if len(pending.Rows) != 0 || !pending.Loading {
		t.Fatalf("before the server answered the picker showed rows %v (loading shown: %v), want only the loading line", pending.Rows, pending.Loading)
	}
	saveUIShots(t, browserCtx, "session-picker-loading")

	var rows []string
	if err := chromedp.Run(browserCtx,
		chromedp.Evaluate(`window.releaseSessions()`, nil),
		chromedp.Poll(`!document.documentElement._x_dataStack[0].sessionLoading`, nil),
		chromedp.Sleep(200*time.Millisecond),
		chromedp.Evaluate(`[...document.querySelectorAll('.session-list .session-selector-row')].filter(el => el.offsetParent).map(el => el.textContent)`, &rows),
	); err != nil {
		t.Fatalf("load picker: %v", err)
	}
	joined := strings.Join(rows, "\n")
	if strings.Contains(joined, "Ghost session") {
		t.Fatalf("picker kept a row the server did not return: %q", rows)
	}
	if !strings.Contains(joined, added.Title) {
		t.Fatalf("picker rows %q lack the session created after page load", rows)
	}
	saveUIShots(t, browserCtx, "session-picker-loaded")

	var failed struct {
		Rows  int    `json:"rows"`
		Error string `json:"error"`
	}
	if err := chromedp.Run(browserCtx,
		chromedp.Evaluate(`document.documentElement._x_dataStack[0].closeSessionDialog(); window.failSessions = true`, nil),
		chromedp.Poll(`!document.querySelector('.session-selector-host')?.getClientRects().length`, nil),
		chromedp.Click(`button[title="Sessions & Chats"]`, chromedp.ByQuery),
		chromedp.Poll(`!!document.querySelector('[data-session-load-error]')?.getClientRects().length`, nil),
		chromedp.Evaluate(`({
			rows: [...document.querySelectorAll('.session-list .session-selector-row')].filter(el => el.offsetParent).length,
			error: document.querySelector('[data-session-load-error]').textContent.trim(),
		})`, &failed),
	); err != nil {
		t.Fatalf("failed load: %v", err)
	}
	if failed.Rows != 0 || !strings.Contains(failed.Error, "server unreachable") {
		t.Fatalf("after a failed load the picker showed %d rows and error %q, want no rows and the error", failed.Rows, failed.Error)
	}
	saveUIShots(t, browserCtx, "session-picker-error")
}
