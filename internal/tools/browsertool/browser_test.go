package browsertool

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/attachment"
	"github.com/lkarlslund/koder/internal/browserapi"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/tools"
)

func TestBrowserToolSchemasAndRequiredArguments(t *testing.T) {
	for _, spec := range specs {
		if !json.Valid([]byte(spec.parameters)) {
			t.Errorf("%s has invalid schema: %s", spec.id, spec.parameters)
		}
		if strings.Contains(spec.parameters, `"ref"`) || strings.Contains(spec.parameters, `"source_ref"`) {
			t.Errorf("%s still exposes element refs: %s", spec.id, spec.parameters)
		}
	}
	var selectSchema string
	for _, spec := range specs {
		if spec.id == tools.BrowserSelect {
			selectSchema = spec.parameters
			break
		}
	}
	for _, forbidden := range []string{`"selector"`, `"anyOf"`, `"allOf"`} {
		if strings.Contains(selectSchema, forbidden) {
			t.Fatalf("browser_select exposes llama.cpp-incompatible schema keyword %s: %s", forbidden, selectSchema)
		}
	}
	if !strings.Contains(selectSchema, `"required":["value","target"]`) {
		t.Fatalf("browser_select does not directly require value and target: %s", selectSchema)
	}
	if _, err := (tool{id: tools.BrowserClick}).NormalizeArgs(map[string]string{}); err == nil {
		t.Fatal("browser_click should require target")
	}
	if args, err := (tool{id: tools.BrowserClick}).NormalizeArgs(map[string]string{"target": " Submit "}); err != nil || args["target"] != "Submit" {
		t.Fatalf("browser_click semantic target normalization failed: %#v, %v", args, err)
	}
	for _, target := range []string{"css=#submit", "xpath=//button[@type='submit']"} {
		if _, err := (tool{id: tools.BrowserClick}).NormalizeArgs(map[string]string{"target": target}); err != nil {
			t.Fatalf("browser_click rejected advanced target %q: %v", target, err)
		}
	}
	if _, err := (tool{id: tools.BrowserNavigate}).NormalizeArgs(map[string]string{"url": "ftp://example.com"}); err == nil {
		t.Fatal("browser_navigate should reject unsupported URL schemes")
	}
}

func TestPermittedBrowserURLHonorsReadAccess(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "page.html")
	if err := os.WriteFile(path, []byte("<title>local</title>"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := tools.Runtime{Workdir: root, AccessSettings: accesssettings.AllowAll()}
	want := (&url.URL{Scheme: "file", Path: path}).String()
	got, err := permittedBrowserURL(runtime, want)
	if err != nil || got != want {
		t.Fatalf("permittedBrowserURL() = %q, %v", got, err)
	}
	locked := runtime
	locked.AccessSettings.Project = accesssettings.ModeNone
	if _, err := permittedBrowserURL(locked, want); err == nil {
		t.Fatal("expected file URL read access rejection")
	}
}

func TestBrowserDefinitionsRequireRuntimeService(t *testing.T) {
	if _, enabled := tools.DefinitionFor(tools.Browser, tools.Runtime{}); enabled {
		t.Fatal("browser definition should be hidden without browser service")
	}
	def, enabled := tools.DefinitionFor(tools.Browser, tools.Runtime{Browser: fakeBrowser{}})
	if !enabled {
		t.Fatal("browser definition should be exposed with browser service")
	}
	if strings.Contains(string(def.Function.Parameters), `"task"`) {
		t.Fatal("the task action should be hidden when the browser lacks task capability")
	}
	def, _ = tools.DefinitionFor(tools.Browser, tools.Runtime{Browser: taskBrowser{}})
	if !strings.Contains(string(def.Function.Parameters), `"task"`) {
		t.Fatal("the task action should be offered with task capability")
	}
}

func TestBrowserTaskRequiresGoalAndAbsoluteStartURL(t *testing.T) {
	task := tool{id: tools.BrowserTask}
	if _, err := task.NormalizeArgs(map[string]string{"start_url": "https://example.com"}); err == nil {
		t.Fatal("browser task accepted an empty goal")
	}
	if _, err := task.NormalizeArgs(map[string]string{"goal": "find manual", "start_url": "/support"}); err == nil {
		t.Fatal("browser task accepted a relative start URL")
	}
	if _, err := task.NormalizeArgs(map[string]string{"goal": "find manual", "start_url": "https://example.com/support"}); err != nil {
		t.Fatal(err)
	}
}

func TestBrowserDefinitionsExposeResourceTools(t *testing.T) {
	defs := tools.Definitions(tools.Runtime{Browser: fakeBrowser{}})
	names := make(map[string]string, len(defs))
	for _, def := range defs {
		names[def.Function.Name] = string(def.Function.Parameters)
	}
	if names[tools.Browser.String()] == "" {
		t.Fatal("missing the browser tool definition")
	}
	for _, legacy := range []tools.ID{
		tools.BrowserStatus, tools.BrowserTask, tools.BrowserTabs, tools.BrowserNavigation, tools.BrowserPage,
		tools.BrowserInteract, tools.BrowserCapture, tools.BrowserConsole, tools.BrowserEvaluate,
		tools.BrowserNetwork, tools.BrowserDownloads,
		tools.BrowserTabList, tools.BrowserNavigate, tools.BrowserClick, tools.BrowserScreenshot, tools.BrowserRequests, tools.BrowserDownload,
	} {
		if _, ok := names[legacy.String()]; ok {
			t.Errorf("retired browser tool remained visible: %s", legacy)
		}
	}
	for _, action := range []string{"open", "tabs", "switch_tab", "goto", "snapshot", "click", "fill", "select_option", "drag", "upload", "screenshot", "evaluate", "save_url", "status"} {
		if !strings.Contains(names[tools.Browser.String()], `"`+action+`"`) {
			t.Errorf("browser is missing %q: %s", action, names[tools.Browser.String()])
		}
	}
}

// engineBrowser is a browser service with several engines, of which only
// some are enabled.
type engineBrowser struct {
	fakeBrowser
	opened *string
}

func (engineBrowser) EnabledEngines() []string {
	return []string{browserapi.EngineChrome, browserapi.EngineObscura}
}

func (b engineBrowser) NewTabIn(_ context.Context, _ browserapi.Chat, engine, url string) (browserapi.Tab, error) {
	*b.opened = engine
	return browserapi.Tab{ID: "tab-1", URL: url, Browser: engine, Selected: true, Owned: true}, nil
}

func TestBrowserToolOffersEnabledEnginesAndOpensInOne(t *testing.T) {
	var opened string
	service := engineBrowser{opened: &opened}
	def, ok := tools.DefinitionFor(tools.Browser, tools.Runtime{Browser: service})
	if !ok {
		t.Fatal("browser tool should be offered")
	}
	params := string(def.Function.Parameters)
	if !strings.Contains(params, `"enum":["chrome","obscura"]`) {
		t.Fatalf("browser enum should list the enabled engines: %s", params)
	}
	if strings.Contains(def.Function.Description, "user_chrome:") || !strings.Contains(def.Function.Description, "obscura:") {
		t.Fatalf("description should describe only the enabled engines: %s", def.Function.Description)
	}

	runtime := tools.Runtime{Browser: service, SessionID: "session-1", ChatID: "chat-1"}
	if _, err := tools.Call(t.Context(), tools.Options{Runtime: runtime, Request: tools.Request{
		Tool: tools.Browser, Args: map[string]string{"action": "open", "url": "https://example.com"},
	}}); err == nil || !strings.Contains(err.Error(), "browser") {
		t.Fatalf("open without a browser should be rejected, got %v", err)
	}
	if _, err := tools.Call(t.Context(), tools.Options{Runtime: runtime, Request: tools.Request{
		Tool: tools.Browser, Args: map[string]string{"action": "open", "browser": "obscura", "url": "https://example.com"},
	}}); err != nil {
		t.Fatal(err)
	}
	if opened != browserapi.EngineObscura {
		t.Fatalf("open went to %q, want obscura", opened)
	}
}

func TestBrowserResourceDispatchAndLegacyDownloadsDefault(t *testing.T) {
	runtime := tools.Runtime{Browser: fakeBrowser{}, SessionID: "session-1", ChatID: "chat-1"}
	if _, err := tools.Call(t.Context(), tools.Options{Runtime: runtime, Request: tools.Request{
		Tool: tools.BrowserNavigation, Args: map[string]string{"action": "goto", "url": "https://example.com"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tools.Call(t.Context(), tools.Options{Runtime: runtime, Request: tools.Request{
		Tool: tools.BrowserDownloads,
	}}); err != nil {
		t.Fatalf("historical browser_downloads call without action: %v", err)
	}
}

func TestBrowserToolsRequireNetworkAccess(t *testing.T) {
	_, err := tools.Call(t.Context(), tools.Options{Runtime: tools.Runtime{Browser: fakeBrowser{}, AccessSettings: accesssettings.LockedDown()}, Request: tools.Request{Tool: tools.BrowserStatus, Args: map[string]string{}}})
	if err == nil || !tools.IsDenied(err) {
		t.Fatalf("expected network access denial, got %v", err)
	}
}

func TestBrowserSnapshotSavesExtractedResult(t *testing.T) {
	workdir := t.TempDir()
	result, err := (tool{id: tools.BrowserSnapshot, title: "Browser snapshot"}).Call(t.Context(), tools.Options{
		Runtime: tools.Runtime{Workdir: workdir, Browser: savingBrowser{}, SessionID: "session-1", ChatID: "chat-1"},
		Request: tools.Request{Tool: tools.BrowserSnapshot, Args: map[string]string{"save_to_file": "captures/page.json"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(workdir, "captures", "page.json")
	data, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "extracted page text" {
		t.Fatalf("unexpected saved snapshot: %s", data)
	}
	if result.Meta["path"] != "captures/page.json" || !strings.Contains(result.Output, "Saved to captures/page.json") {
		t.Fatalf("unexpected result: %#v", result)
	}
	if strings.Contains(result.Output, "extracted page text") {
		t.Fatalf("saved result should not repeat extracted data to the model: %q", result.Output)
	}
	stored, ok := result.Stored.(tools.BrowserStoredResult)
	if !ok || stored.Path != "captures/page.json" {
		t.Fatalf("unexpected stored result: %#v", result.Stored)
	}
}

func TestBrowserScreenshotSavesBinaryInsteadOfAttachment(t *testing.T) {
	workdir := t.TempDir()
	attachments := attachment.NewManager(t.TempDir())
	result, err := (tool{id: tools.BrowserScreenshot}).Call(t.Context(), tools.Options{
		Runtime: tools.Runtime{Workdir: workdir, Browser: savingBrowser{}, Attachments: attachments, SessionID: "session-1", ChatID: "chat-1"},
		Request: tools.Request{Tool: tools.BrowserScreenshot, Args: map[string]string{"save_to_file": "captures/page.png"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(workdir, "captures", "page.png"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(savedPNG) {
		t.Fatalf("saved screenshot differs: %q", data)
	}
	if result.Meta["path"] != "captures/page.png" || result.Meta["attachment_id"] != "" {
		t.Fatalf("unexpected result metadata: %#v", result.Meta)
	}
	stored, ok := result.Stored.(tools.BrowserStoredResult)
	if !ok || stored.Path != "captures/page.png" || stored.Attachment != nil {
		t.Fatalf("unexpected stored result: %#v", result.Stored)
	}
}

func TestBrowserScreenshotWithoutFileReturnsAttachment(t *testing.T) {
	attachments := attachment.NewManager(t.TempDir())
	result, err := (tool{id: tools.BrowserScreenshot}).Call(t.Context(), tools.Options{
		Runtime: tools.Runtime{Workdir: t.TempDir(), Browser: savingBrowser{}, Attachments: attachments, SessionID: "session-1", ChatID: "chat-1"},
		Request: tools.Request{Tool: tools.BrowserScreenshot, Args: map[string]string{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, ok := result.Stored.(tools.BrowserStoredResult)
	if !ok || stored.Path != "" || stored.Attachment == nil || result.Meta["attachment_id"] == "" {
		t.Fatalf("unexpected stored result: %#v", result.Stored)
	}
}

func TestBrowserImageDefaultsSemanticTargetToImageRole(t *testing.T) {
	browser := &locatorBrowser{}
	_, err := (tool{id: tools.BrowserImage}).Call(t.Context(), tools.Options{
		Runtime: tools.Runtime{
			Workdir:     t.TempDir(),
			Browser:     browser,
			Attachments: attachment.NewManager(t.TempDir()),
			SessionID:   "session-1",
			ChatID:      "chat-1",
		},
		Request: tools.Request{Tool: tools.BrowserImage, Args: map[string]string{"target": "Profile photo"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if browser.locator.Target != "Profile photo" || browser.locator.Role != "image" {
		t.Fatalf("browser image locator = %#v", browser.locator)
	}
	if browser.imageCalls != 1 || browser.screenshotCalls != 0 {
		t.Fatalf("browser image calls: image=%d screenshot=%d", browser.imageCalls, browser.screenshotCalls)
	}
}

func TestBrowserBinaryCanSaveWithoutAttachmentStorage(t *testing.T) {
	workdir := t.TempDir()
	result, err := (tool{id: tools.BrowserResponseBody}).Call(t.Context(), tools.Options{
		Runtime: tools.Runtime{Workdir: workdir, Browser: savingBrowser{}, SessionID: "session-1", ChatID: "chat-1"},
		Request: tools.Request{Tool: tools.BrowserResponseBody, Args: map[string]string{"request_id": "request-1", "save_to_file": "captures/body.bin"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(workdir, "captures", "body.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "raw response bytes" || result.Meta["path"] != "captures/body.bin" || result.Meta["attachment_id"] != "" {
		t.Fatalf("unexpected saved response: data=%q meta=%#v", data, result.Meta)
	}
}

func TestBrowserExtractionPathRequiresWriteAccess(t *testing.T) {
	settings := accesssettings.Default()
	settings.Project = accesssettings.ModeReadOnly
	_, err := tools.Call(t.Context(), tools.Options{
		Runtime: tools.Runtime{Workdir: t.TempDir(), Browser: savingBrowser{}, AccessSettings: settings},
		Request: tools.Request{Tool: tools.BrowserSnapshot, Args: map[string]string{"save_to_file": "capture.json"}},
	})
	if err == nil || !tools.IsDenied(err) || !strings.Contains(err.Error(), "write access") {
		t.Fatalf("expected write access denial, got %v", err)
	}
}

func TestBrowserWaitUsesServiceCondition(t *testing.T) {
	browser := &waitBrowser{}
	result, err := (tool{id: tools.BrowserWait, title: "Browser wait"}).Call(t.Context(), tools.Options{
		Runtime: tools.Runtime{Browser: browser, SessionID: "session-1", ChatID: "chat-1"},
		Request: tools.Request{Tool: tools.BrowserWait, Args: map[string]string{"text": "ready", "timeout_ms": "100"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if browser.waitCalls != 1 || browser.options.Condition != "text" || browser.options.Text != "ready" || browser.options.Timeout != 100*time.Millisecond {
		t.Fatalf("unexpected wait call: calls=%d options=%#v", browser.waitCalls, browser.options)
	}
	if !strings.Contains(result.Output, `"matched": true`) || !strings.Contains(result.Output, `"observation": "status ready"`) {
		t.Fatalf("unexpected wait output: %s", result.Output)
	}
}

func TestBrowserWaitValidatesConditionInputs(t *testing.T) {
	wait := tool{id: tools.BrowserWait}
	for name, args := range map[string]map[string]string{
		"text":    {"condition": "text"},
		"target":  {"condition": "target"},
		"url":     {"condition": "url"},
		"unknown": {"condition": "sleep"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := wait.NormalizeArgs(args); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestSemanticLocatorArguments(t *testing.T) {
	locator, err := locatorFromArgs(map[string]string{
		"target": "Submit order", "role": "button", "within": "Checkout", "exact": "true", "occurrence": "2.00000",
	}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	want := browserapi.Locator{Target: "Submit order", Role: "button", Within: "Checkout", Exact: true, Occurrence: 2}
	if locator != want {
		t.Fatalf("locatorFromArgs() = %#v, want %#v", locator, want)
	}
	partial, err := locatorFromArgs(map[string]string{"target": "Submit"}, "", true)
	if err != nil || partial.Exact {
		t.Fatalf("default partial locator = %#v, %v", partial, err)
	}
	css, err := locatorFromArgs(map[string]string{"target": "css=#submit"}, "", true)
	if err != nil || css.Target != "" || css.Selector != "#submit" {
		t.Fatalf("CSS locator = %#v, %v", css, err)
	}
	xpath, err := locatorFromArgs(map[string]string{"target": "xpath=//button"}, "", true)
	if err != nil || xpath.Target != "" || xpath.Selector != "xpath=//button" {
		t.Fatalf("XPath locator = %#v, %v", xpath, err)
	}
	if _, err := (tool{id: tools.BrowserPress}).NormalizeArgs(map[string]string{"key": "Enter"}); err != nil {
		t.Fatalf("browser_press should allow the focused element: %v", err)
	}
	if _, err := (tool{id: tools.BrowserDrag}).NormalizeArgs(map[string]string{"source": "Card", "target": "Column"}); err != nil {
		t.Fatalf("browser_drag semantic locators rejected: %v", err)
	}
}

var savedPNG = []byte("\x89PNG\r\n\x1a\nimage")

type savingBrowser struct{ fakeBrowser }

type locatorBrowser struct {
	fakeBrowser
	locator         browserapi.Locator
	imageCalls      int
	screenshotCalls int
}

type waitBrowser struct {
	fakeBrowser
	waitCalls int
	options   browserapi.WaitOptions
}

func (b *waitBrowser) Wait(_ context.Context, _ browserapi.Chat, options browserapi.WaitOptions) (browserapi.WaitOutcome, error) {
	b.waitCalls++
	b.options = options
	return browserapi.WaitOutcome{Condition: options.Condition, Matched: true, Observation: "status ready"}, nil
}

func (savingBrowser) Snapshot(context.Context, browserapi.Chat, string, int, int) (browserapi.Snapshot, error) {
	return browserapi.Snapshot{TabID: "tab-1", Text: "extracted page text"}, nil
}

func (savingBrowser) Screenshot(context.Context, browserapi.Chat, browserapi.Locator, bool, string, int) (browserapi.Binary, error) {
	return browserapi.Binary{Name: "browser-screenshot.png", MIME: "image/png", Data: savedPNG}, nil
}

func (savingBrowser) Image(context.Context, browserapi.Chat, browserapi.Locator) (browserapi.Binary, error) {
	return browserapi.Binary{Name: "browser-image.png", MIME: "image/png", Data: savedPNG}, nil
}

func (b *locatorBrowser) Screenshot(_ context.Context, _ browserapi.Chat, locator browserapi.Locator, _ bool, _ string, _ int) (browserapi.Binary, error) {
	b.locator = locator
	b.screenshotCalls++
	return browserapi.Binary{Name: "browser-screenshot.png", MIME: "image/png", Data: savedPNG}, nil
}

func (b *locatorBrowser) Image(_ context.Context, _ browserapi.Chat, locator browserapi.Locator) (browserapi.Binary, error) {
	b.locator = locator
	b.imageCalls++
	return browserapi.Binary{Name: "browser-image.png", MIME: "image/png", Data: savedPNG}, nil
}

func (savingBrowser) ResponseBody(context.Context, browserapi.Chat, string) (browserapi.Binary, error) {
	return browserapi.Binary{Name: "response.bin", MIME: "application/octet-stream", Data: []byte("raw response bytes")}, nil
}

type fakeBrowser struct{}

type taskBrowser struct{ fakeBrowser }

func (taskBrowser) Task(context.Context, browserapi.Chat, browserapi.TaskRequest) (browserapi.TaskResult, error) {
	return browserapi.TaskResult{Status: "needs_browser", Backend: "chrome"}, nil
}

func (fakeBrowser) Status(context.Context, browserapi.Chat) browserapi.Status {
	return browserapi.Status{}
}
func (fakeBrowser) Start(context.Context) error                                     { return nil }
func (fakeBrowser) Stop(context.Context) error                                      { return nil }
func (fakeBrowser) Restart(context.Context) error                                   { return nil }
func (fakeBrowser) ResetProfile(context.Context) error                              { return nil }
func (fakeBrowser) Show(context.Context, browserapi.Chat) error                     { return nil }
func (fakeBrowser) Tabs(context.Context, browserapi.Chat) ([]browserapi.Tab, error) { return nil, nil }
func (fakeBrowser) NewTab(context.Context, browserapi.Chat, string) (browserapi.Tab, error) {
	return browserapi.Tab{}, nil
}
func (fakeBrowser) ClaimTab(context.Context, browserapi.Chat, string) (browserapi.Tab, error) {
	return browserapi.Tab{}, nil
}
func (fakeBrowser) SelectTab(context.Context, browserapi.Chat, string) (browserapi.Tab, error) {
	return browserapi.Tab{}, nil
}
func (fakeBrowser) CloseTab(context.Context, browserapi.Chat, string) error { return nil }
func (fakeBrowser) Navigate(context.Context, browserapi.Chat, string, string) (browserapi.Tab, error) {
	return browserapi.Tab{}, nil
}
func (fakeBrowser) History(context.Context, browserapi.Chat, string) (browserapi.Tab, error) {
	return browserapi.Tab{}, nil
}
func (fakeBrowser) Snapshot(context.Context, browserapi.Chat, string, int, int) (browserapi.Snapshot, error) {
	return browserapi.Snapshot{}, nil
}
func (fakeBrowser) Find(context.Context, browserapi.Chat, string, string, int) (browserapi.Snapshot, error) {
	return browserapi.Snapshot{}, nil
}
func (fakeBrowser) Interact(context.Context, browserapi.Chat, string, browserapi.Locator, string) error {
	return nil
}
func (fakeBrowser) InteractOutcome(context.Context, browserapi.Chat, string, browserapi.Locator, string) (browserapi.InteractionOutcome, error) {
	return browserapi.InteractionOutcome{}, nil
}
func (fakeBrowser) Wait(context.Context, browserapi.Chat, browserapi.WaitOptions) (browserapi.WaitOutcome, error) {
	return browserapi.WaitOutcome{}, nil
}
func (fakeBrowser) Drag(context.Context, browserapi.Chat, browserapi.Locator, browserapi.Locator) error {
	return nil
}
func (fakeBrowser) Scroll(context.Context, browserapi.Chat, browserapi.Locator, int, int) error {
	return nil
}
func (fakeBrowser) Upload(context.Context, browserapi.Chat, browserapi.Locator, []string) error {
	return nil
}
func (fakeBrowser) Evaluate(context.Context, browserapi.Chat, string) (string, error) { return "", nil }
func (fakeBrowser) Screenshot(context.Context, browserapi.Chat, browserapi.Locator, bool, string, int) (browserapi.Binary, error) {
	return browserapi.Binary{}, errors.New("unused")
}
func (fakeBrowser) Image(context.Context, browserapi.Chat, browserapi.Locator) (browserapi.Binary, error) {
	return browserapi.Binary{}, errors.New("unused")
}
func (fakeBrowser) PDF(context.Context, browserapi.Chat) (browserapi.Binary, error) {
	return browserapi.Binary{}, errors.New("unused")
}
func (fakeBrowser) Console(context.Context, browserapi.Chat, string, int) ([]browserapi.ConsoleRecord, error) {
	return nil, nil
}
func (fakeBrowser) Requests(context.Context, browserapi.Chat, int) ([]browserapi.RequestRecord, error) {
	return nil, nil
}
func (fakeBrowser) ResponseBody(context.Context, browserapi.Chat, string) (browserapi.Binary, error) {
	return browserapi.Binary{}, nil
}
func (fakeBrowser) Downloads(context.Context, browserapi.Chat) ([]browserapi.DownloadRecord, error) {
	return nil, nil
}
func (fakeBrowser) Download(context.Context, browserapi.Chat, string) (browserapi.Binary, error) {
	return browserapi.Binary{}, nil
}
func (fakeBrowser) CleanupChat(context.Context, id.ID)    {}
func (fakeBrowser) CleanupSession(context.Context, id.ID) {}

// resultTaskBrowser answers browser tasks with a fixed result.
type resultTaskBrowser struct {
	fakeBrowser
	result browserapi.TaskResult
}

func (b resultTaskBrowser) Task(context.Context, browserapi.Chat, browserapi.TaskRequest) (browserapi.TaskResult, error) {
	return b.result, nil
}

func TestBrowserTaskDoesNotSaveAnUnfinishedTask(t *testing.T) {
	workdir := t.TempDir()
	browser := resultTaskBrowser{result: browserapi.TaskResult{Status: "needs_browser", Backend: "chrome", Trace: []string{"Examined https://example.com"}}}
	result, err := (tool{id: tools.BrowserTask, title: "Browser task"}).Call(t.Context(), tools.Options{
		Runtime: tools.Runtime{Workdir: workdir, Browser: browser, SessionID: "session-1", ChatID: "chat-1"},
		Request: tools.Request{Tool: tools.BrowserTask, Args: map[string]string{"goal": "find facts", "start_url": "https://example.com", "save_to_file": "notes/facts.md"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(workdir, "notes", "facts.md")); !os.IsNotExist(statErr) {
		t.Fatalf("unfinished task was saved: %v", statErr)
	}
	if !strings.Contains(result.Output, `"needs_browser"`) || result.Meta["status"] != "needs_browser" {
		t.Fatalf("result = %#v, want the needs_browser status returned", result)
	}
}

func TestBrowserTaskReturnsInformationPagesAsMarkdown(t *testing.T) {
	workdir := t.TempDir()
	browser := resultTaskBrowser{result: browserapi.TaskResult{Status: "completed", Backend: "obscura", SourceURL: "https://dr.dk", Pages: []browserapi.TaskPage{
		{URL: "https://dr.dk/cpr", Title: "CPR-læk", Relevance: 0.82, Text: "8,8 millioner CPR-numre"},
	}}}
	call := func(args map[string]string) tools.Result {
		result, err := (tool{id: tools.BrowserTask, title: "Browser task"}).Call(t.Context(), tools.Options{
			Runtime: tools.Runtime{Workdir: workdir, Browser: browser, SessionID: "session-1", ChatID: "chat-1"},
			Request: tools.Request{Tool: tools.BrowserTask, Args: args},
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	result := call(map[string]string{"goal": "find facts", "start_url": "https://dr.dk", "outcome": "information"})
	for _, want := range []string{"## CPR-læk", "URL: https://dr.dk/cpr", "Relevance: 0.82", "8,8 millioner CPR-numre"} {
		if !strings.Contains(result.Output, want) {
			t.Fatalf("output %q lacks %q", result.Output, want)
		}
	}
	saved := call(map[string]string{"goal": "find facts", "start_url": "https://dr.dk", "outcome": "information", "save_to_file": "notes/facts.md"})
	data, err := os.ReadFile(filepath.Join(workdir, "notes", "facts.md"))
	if err != nil || !strings.Contains(string(data), "8,8 millioner CPR-numre") {
		t.Fatalf("saved pages = %q, %v", data, err)
	}
	if saved.Output != "Saved 1 pages to notes/facts.md" {
		t.Fatalf("saved output = %q", saved.Output)
	}
}

func TestBrowserTaskReturnsFactsAndSaysWhenThereAreNone(t *testing.T) {
	callArgs := func(result browserapi.TaskResult, args map[string]string) string {
		out, err := (tool{id: tools.BrowserTask, title: "Browser task"}).Call(t.Context(), tools.Options{
			Runtime: tools.Runtime{Workdir: t.TempDir(), Browser: resultTaskBrowser{result: result}, SessionID: "session-1", ChatID: "chat-1"},
			Request: tools.Request{Tool: tools.BrowserTask, Args: args},
		})
		if err != nil {
			t.Fatal(err)
		}
		return out.Output
	}
	args := map[string]string{"goal": "house prices", "start_url": "https://example.com", "outcome": "information"}
	call := func(result browserapi.TaskResult) string { return callArgs(result, args) }
	facts := browserapi.TaskResult{Status: "completed", Backend: "obscura", SourceURL: "https://example.com", Pages: []browserapi.TaskPage{
		{URL: "https://example.com/prices", Title: "Prices", Facts: "- Lisbon: €6,124/m²"},
	}, Trace: []string{"Read https://example.com/prices: found facts for the goal, following 0 of its 3 links"}}
	output := call(facts)
	for _, want := range []string{"facts for the goal from 1 of them", "## Prices", "- Lisbon: €6,124/m²", "## Steps"} {
		if !strings.Contains(output, want) {
			t.Fatalf("output %q lacks %q", output, want)
		}
	}
	if strings.Contains(output, "Relevance:") {
		t.Fatalf("output %q shows a relevance the task did not judge", output)
	}
	// Saved facts are returned too, so the model need not read the file.
	args["save_to_file"] = "facts.md"
	if saved := callArgs(facts, args); !strings.HasPrefix(saved, "Saved facts from 1 pages to facts.md:") || !strings.Contains(saved, "- Lisbon: €6,124/m²") {
		t.Fatalf("saved output = %q", saved)
	}
	delete(args, "save_to_file")
	none := call(browserapi.TaskResult{Status: "completed", Backend: "obscura", SourceURL: "https://example.com", Trace: []string{"Read https://example.com: nothing for the goal, following 0 of its 0 links"}})
	if !strings.Contains(none, "none had facts for the goal") || !strings.Contains(none, "nothing for the goal") {
		t.Fatalf("output without facts = %q", none)
	}
}
