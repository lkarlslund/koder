package webui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// An MCP server's tools load on demand unless "Load tools up front" is on.
// The editor's switch sets always_load in the saved draft, and the server
// list says how each server's tools load.
func TestMCPEditorChoosesHowToolsLoad(t *testing.T) {
	chromium := chromiumForTest(t)
	ctrl := newTestController(t)
	serverCtx, stopServer := context.WithCancel(context.Background())
	server := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() { stopServer(); _ = server.server.Close() })
	allocCtx, stopAlloc := chromedp.NewExecAllocator(context.Background(), append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromium), chromedp.Flag("no-sandbox", true), chromedp.Flag("disable-dev-shm-usage", true))...)
	t.Cleanup(stopAlloc)
	ctx, stopBrowser := chromedp.NewContext(allocCtx)
	t.Cleanup(stopBrowser)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	t.Cleanup(cancel)

	const app = `document.documentElement._x_dataStack[0]`
	const label = `document.querySelector('label.toggle-switch:has(> [data-mcp-always-load]) .toggle-switch-label').textContent`
	var badges []string
	var before, after string
	var draftOn, payloadOn bool
	if err := chromedp.Run(ctx,
		chromedp.EmulateViewport(1440, 1000),
		chromedp.Navigate(server.URL()),
		chromedp.WaitVisible(`[data-settings-open]`, chromedp.ByQuery),
		chromedp.Evaluate(app+`.openSettingsDialog('integrations')`, nil),
		chromedp.Poll(`!!`+app+`.settings`, nil),
		chromedp.Evaluate(app+`.settings.mcp_servers = [{id: 'exchange', name: 'Exchange', url: 'https://mcp.example/exchange', always_load: false}, {id: 'docs', name: 'Docs', url: 'https://mcp.example/docs', always_load: true}]`, nil),
		chromedp.Poll(`document.querySelectorAll('.settings-item-badges .badge').length >= 2`, nil),
		chromedp.Evaluate(`[...document.querySelectorAll('.settings-item-badges .badge')].filter(el => el.offsetParent).map(el => el.textContent)`, &badges),
		chromedp.Evaluate(app+`.addMCPServer()`, nil),
		chromedp.WaitVisible(`label.toggle-switch:has(> [data-mcp-always-load])`, chromedp.ByQuery),
		chromedp.Evaluate(label, &before),
		chromedp.Click(`label.toggle-switch:has(> [data-mcp-always-load])`, chromedp.ByQuery),
		chromedp.Poll(label+` === 'Always'`, nil),
		chromedp.Evaluate(label, &after),
		chromedp.Evaluate(app+`.mcpDraft.always_load === true`, &draftOn),
		chromedp.Evaluate(`(() => { const a = `+app+`; a.mcpDraft.id = 'notes'; a.mcpDraft.url = 'https://mcp.example/notes'; return a.mcpDraftPayload().always_load === true; })()`, &payloadOn),
	); err != nil {
		t.Fatalf("MCP editor: %v", err)
	}
	if !contains(badges, "tools on demand") || !contains(badges, "tools always loaded") {
		t.Errorf("server list badges = %v, want one of each loading mode", badges)
	}
	if before != "On demand" || after != "Always" {
		t.Errorf("switch label %q -> %q, want On demand -> Always", before, after)
	}
	if !draftOn || !payloadOn {
		t.Errorf("draft always_load = %v, payload always_load = %v; want both on", draftOn, payloadOn)
	}
	if dir := os.Getenv("KODER_UI_SHOTS"); dir != "" {
		for _, width := range []int64{1440, 820, 420} {
			var shot []byte
			if err := chromedp.Run(ctx, chromedp.EmulateViewport(width, 1000), chromedp.Sleep(250*time.Millisecond),
				chromedp.Evaluate(`(() => { const el = document.querySelector('[data-mcp-always-load]'); const form = el.closest('.settings-item-form'); form.scrollTop += el.getBoundingClientRect().top - form.getBoundingClientRect().top - form.clientHeight / 2; })()`, nil),
				chromedp.Sleep(250*time.Millisecond), chromedp.CaptureScreenshot(&shot)); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("mcp-tool-loading-%d.png", width)), shot, 0o644)
		}
		var shot []byte
		if err := chromedp.Run(ctx, chromedp.EmulateViewport(1440, 1000),
			chromedp.Evaluate(app+`.closeMCPEditor()`, nil),
			chromedp.Sleep(300*time.Millisecond), chromedp.CaptureScreenshot(&shot)); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, "mcp-tool-loading-list-1440.png"), shot, 0o644)
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
