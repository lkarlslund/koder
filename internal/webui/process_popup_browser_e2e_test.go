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

// The process console and the tool call popup show a long command and a
// large output in boxes that scroll on their own, inside the popup, down
// to the last line, and each box has a button that copies all of it.
func TestProcessPopupsScrollAndCopyCommandAndOutput(t *testing.T) {
	ctrl := newTestControllerWithWorkdir(t, t.TempDir())
	state := selectedTestState(t, ctrl)
	serverCtx, stopServer := context.WithCancel(context.Background())
	srv := startBrowserTestServer(t, serverCtx, ctrl)
	t.Cleanup(func() { stopServer(); _ = srv.server.Close() })
	ctx := mobileBrowser(t)

	const app = `Alpine.$data(document.documentElement)`
	// A process and an exec_command call with a 40-line command and 2000
	// lines of output; copies are recorded instead of reaching the
	// clipboard.
	const setup = `(() => {
		const app = ` + app + `;
		window.__cmd = 'cd /work && ./bin/sweep -host example:1337 -mode progress\n' + Array.from({length: 40}, (_, i) => 'echo line ' + i).join('\n');
		window.__out = Array.from({length: 2000}, (_, i) => 'output line ' + i + ' ' + 'x'.repeat(i % 7 === 0 ? 300 : 40)).join('\n') + '\nLAST LINE';
		window.__proc = {process_id: 'exec_9', command: window.__cmd, state: 'running', label: 'Sweep', output: window.__out, stream: [{source: 'stdout', text: window.__out}]};
		app.execProcessByID = () => window.__proc;
		window.__tool = {tool_call_id: 't1', tool: 'exec_command', status: 'done', args: {cmd: window.__cmd, description: 'Sweep'}, result: {data: {exit_code: 0, output: window.__out}}};
		app.copyText = text => { window.__copied = text; return Promise.resolve(true); };
		// visible finds the button in the open popup; the closed one keeps its markup.
		window.visible = selector => [...document.querySelectorAll('.tool-command-modal-split ' + selector)].find(el => {
			const r = el.getBoundingClientRect();
			return r.width > 0 && r.left >= 0 && r.right <= innerWidth && r.top >= 0 && r.bottom <= innerHeight;
		});
		return true;
	})()`
	// check scrolls both boxes to the end and reports what does not hold.
	const check = `(() => {
		const modal = [...document.querySelectorAll('.tool-command-modal-split')].find(m => m.getClientRects().length);
		const r = el => el.getBoundingClientRect();
		const command = modal.querySelector('.tool-command-full');
		const section = modal.querySelector('.tool-command-output');
		const output = modal.querySelector('.tool-command-output-body');
		const problems = [];
		if (!(command.scrollHeight > command.clientHeight + 50)) problems.push('command does not scroll');
		if (!(command.clientHeight >= 100)) problems.push('command box is ' + command.clientHeight + ' px');
		if (!(output.scrollHeight > output.clientHeight + 50)) problems.push('output does not scroll');
		if (!(output.clientHeight >= 150)) problems.push('output box is ' + output.clientHeight + ' px');
		if (r(output).bottom > r(section).bottom + 1) problems.push('output is cut off by its frame');
		if (r(modal).bottom > innerHeight + 1 || r(modal).top < -1) problems.push('popup runs off the screen');
		output.scrollTop = output.scrollHeight;
		if (!output.textContent.includes('LAST LINE') || output.scrollTop + output.clientHeight < output.scrollHeight - 1) problems.push('cannot scroll to the last line');
		return problems.join('; ');
	})()`
	open := map[string]string{
		"process console": app + `.openExecProcessConsole(window.__proc)`,
		"tool call":       app + `.openToolInspector(window.__tool, {id: 'a1', kind: 'assistant'})`,
	}
	for _, width := range []int64{1440, 820, 420} {
		for _, name := range []string{"process console", "tool call"} {
			var problems string
			var commandCopied, outputCopied bool
			if err := chromedp.Run(ctx,
				chromedp.EmulateViewport(width, 900),
				chromedp.Navigate(srv.URL()+"/s/"+string(state.Session.ID)),
				chromedp.Poll(`window.Alpine && `+app+`.connected`, nil, chromedp.WithPollingTimeout(15*time.Second)),
				chromedp.Evaluate(setup, nil),
				chromedp.Evaluate(open[name], nil),
				chromedp.Poll(`!!visible('[data-copy-command]')`, nil, chromedp.WithPollingTimeout(3*time.Second)),
				chromedp.Sleep(400*time.Millisecond), // the popup grows in
				chromedp.Evaluate(check, &problems),
				chromedp.Evaluate(`visible('[data-copy-command]').click()`, nil),
				chromedp.Evaluate(`window.__copied === window.__cmd`, &commandCopied),
				chromedp.Evaluate(`visible('[data-copy-output]').click()`, nil),
				chromedp.Evaluate(`window.__copied === window.__out`, &outputCopied),
			); err != nil {
				t.Fatalf("%s at %d px: %v", name, width, err)
			}
			if problems != "" {
				t.Errorf("%s at %d px: %s", name, width, problems)
			}
			if !commandCopied || !outputCopied {
				t.Errorf("%s at %d px: copied the command %v, the output %v", name, width, commandCopied, outputCopied)
			}
			if dir := os.Getenv("KODER_UI_SHOTS"); dir != "" {
				var shot []byte
				if err := chromedp.Run(ctx, chromedp.CaptureScreenshot(&shot)); err != nil {
					t.Fatal(err)
				}
				_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("process-popup-%s-%d.png", map[string]string{"process console": "console", "tool call": "tool"}[name], width)), shot, 0o644)
			}
		}
	}
}
