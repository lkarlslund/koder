package browsertool

import (
	"encoding/json"
	"strings"

	"github.com/lkarlslund/koder/internal/browserapi"
	"github.com/lkarlslund/koder/internal/tools"
)

// browserRoutes maps each action of the single browser tool to the
// operation that runs it. open names the engine; every other action works on
// the chat's selected tab, in whichever engine that tab lives.
var browserRoutes = []tools.ActionRoute{
	{Action: "open", Tool: tools.BrowserTabNew, Required: []string{"browser", "url"}},
	{Action: "tabs", Tool: tools.BrowserTabList},
	{Action: "switch_tab", Tool: tools.BrowserTabSelect},
	{Action: "claim_tab", Tool: tools.BrowserTabClaim},
	{Action: "close_tab", Tool: tools.BrowserTabClose},
	{Action: "goto", Tool: tools.BrowserNavigate},
	{Action: "back", Tool: tools.BrowserBack},
	{Action: "forward", Tool: tools.BrowserForward},
	{Action: "reload", Tool: tools.BrowserReload},
	{Action: "snapshot", Tool: tools.BrowserSnapshot},
	{Action: "find", Tool: tools.BrowserFind},
	{Action: "wait", Tool: tools.BrowserWait},
	{Action: "click", Tool: tools.BrowserClick},
	{Action: "fill", Tool: tools.BrowserFill},
	{Action: "type", Tool: tools.BrowserType},
	{Action: "press", Tool: tools.BrowserPress},
	{Action: "select_option", Tool: tools.BrowserSelect},
	{Action: "check", Tool: tools.BrowserCheck},
	{Action: "uncheck", Tool: tools.BrowserUncheck},
	{Action: "hover", Tool: tools.BrowserHover},
	{Action: "drag", Tool: tools.BrowserDrag},
	{Action: "scroll", Tool: tools.BrowserScroll},
	{Action: "upload", Tool: tools.BrowserUpload},
	{Action: "evaluate", Tool: tools.BrowserEvaluate},
	{Action: "console", Tool: tools.BrowserConsole},
	{Action: "screenshot", Tool: tools.BrowserScreenshot},
	{Action: "image", Tool: tools.BrowserImage},
	{Action: "pdf", Tool: tools.BrowserPDF},
	{Action: "requests", Tool: tools.BrowserRequests},
	{Action: "request", Tool: tools.BrowserRequest},
	{Action: "response_body", Tool: tools.BrowserResponseBody},
	{Action: "downloads", Tool: tools.BrowserDownloadsOld},
	{Action: "download", Tool: tools.BrowserDownload},
	{Action: "save_url", Tool: tools.BrowserSaveURL},
	{Action: "status", Tool: tools.BrowserStatus},
	{Action: "task", Tool: tools.BrowserTask, Required: []string{"goal", "outcome"}},
}

const browserDescription = "Drive a web browser. Start with action=open, which names the browser to use and opens a tab there; every other action works on the selected tab, in the browser that tab lives in, until you open or switch to another tab.\n" +
	"Tabs: open (browser, url), tabs lists this chat's tabs and which browser each is in, switch_tab and close_tab take a tab_id from tabs or open, claim_tab takes over a tab the user opened.\n" +
	"Navigation: goto (url), back, forward, reload.\n" +
	"Reading: snapshot returns the visible page as compact text; find returns up to 10 matching elements with ready-to-use locator arguments; wait waits for text, a target, a URL, a page change or network idle.\n" +
	"Interaction: click, fill, type, press, select_option, check, uncheck, hover, drag, scroll and upload find their element by target (accessible name, label or visible text) and return the resulting page state.\n" +
	"Output: screenshot, image and pdf return an attachment, or write save_to_file. evaluate runs JavaScript; console, requests, request, response_body, downloads and download inspect the tab.\n" +
	"Files: save_url fetches a file link (url) with the tab's cookies and saves it to save_to_file; use it for downloads instead of fetching from evaluate, which cross-origin and signed links refuse.\n" +
	"task completes a bounded goal from the selected tab's page (or start_url): outcome=information reads pages outward and returns facts for the goal; outcome=download finds and verifies a file."

// browserParameters is the union of every action's arguments; each action
// uses only its own.
var browserParameters = `{"type":"object","properties":{` +
	`"action":{"type":"string"},` +
	`"browser":{"type":"string","description":"For open: the browser to open the tab in."},` +
	`"url":{"type":"string","description":"For open and goto: the page URL. For save_url: the file URL. For wait with condition=url: a URL fragment."},` +
	`"wait_until":{"type":"string","enum":["domcontentloaded","load","networkidle"]},` +
	`"tab_id":{"type":"string","description":"Exact opaque tab ID from tabs or open; never a title or URL."},` +
	`"query":{"type":"string","description":"For find: text to look for."},` +
	`"depth":{"type":"integer"},"max_chars":{"type":"integer"},` +
	`"condition":{"type":"string","enum":["text","target","url","page_change","network_idle"]},` +
	`"text":{"type":"string"},` +
	`"state":{"type":"string","enum":["present","absent","visible","hidden","enabled","disabled","checked","unchecked"]},` +
	`"timeout_ms":{"type":"integer","minimum":1,"maximum":120000},"idle_ms":{"type":"integer","minimum":100,"maximum":10000},` +
	locatorProperties("") + `,` + locatorProperties("source") + `,` +
	`"value":{"type":"string","description":"For fill, type and select_option."},` +
	`"key":{"type":"string","description":"For press: a key or chord such as Enter, Tab or Control+a."},` +
	`"x":{"type":"integer"},"y":{"type":"integer"},` +
	`"paths":{"type":"array","items":{"type":"string"},"description":"For upload: workspace files."},` +
	`"expression":{"type":"string","description":"For evaluate: JavaScript to run in the tab."},` +
	`"full_page":{"type":"boolean"},"format":{"type":"string","enum":["png","jpeg"]},"quality":{"type":"integer"},` +
	`"level":{"type":"string"},"limit":{"type":"integer"},` +
	`"request_id":{"type":"string"},"download_id":{"type":"string"},` +
	`"goal":{"type":"string","description":"For task: the concrete outcome to complete."},` +
	`"start_url":{"type":"string","description":"For task: where to start; defaults to the selected tab's page."},` +
	`"outcome":{"type":"string","enum":["download","information"],"description":"For task: information returns facts for the goal; download returns a verified file."},` +
	saveToFileProperty +
	`},"required":["action"],"additionalProperties":false}`

// engineDescriptions tells the model what each browser is for.
var engineDescriptions = map[string]string{
	browserapi.EngineChrome:     "chrome: Koder's own sandboxed Chrome. Full JavaScript, a separate profile without the user's logins. The default for interactive sites.",
	browserapi.EngineUserChrome: "user_chrome: the user's own running Chrome, with their logins and cookies. Use it when a site needs the user's account; tabs open in the background of the user's browser.",
	browserapi.EngineObscura:    "obscura: a fast, lightweight headless browser. Good for reading public pages and documentation; weak on heavy JavaScript apps.",
}

func registerBrowserTool() {
	tools.Register(tools.ActionTool{
		Kind:     tools.Browser,
		Routes:   browserRoutes,
		Describe: describeBrowserTool,
	}, tools.ToolSpec{
		Title:       "Browser",
		Description: browserDescription,
		Usage:       browserDescription,
		Parameters:  browserParameters,
		ExposeToLLM: true,
	})
}

// describeBrowserTool offers only the browsers the settings enable, and hides
// the tool when none is.
func describeBrowserTool(runtime tools.Runtime, spec tools.ToolSpec) (tools.ToolSpec, bool) {
	engines := []string{browserapi.EngineChrome}
	if service, ok := runtime.Browser.(browserapi.EngineService); ok {
		engines = service.EnabledEngines()
	}
	if len(engines) == 0 {
		return tools.ToolSpec{}, false
	}
	var schema map[string]any
	if err := json.Unmarshal([]byte(spec.Parameters), &schema); err != nil {
		return tools.ToolSpec{}, false
	}
	properties, _ := schema["properties"].(map[string]any)
	browser, _ := properties["browser"].(map[string]any)
	if browser == nil {
		return tools.ToolSpec{}, false
	}
	browser["enum"] = engines
	parameters, err := json.Marshal(schema)
	if err != nil {
		return tools.ToolSpec{}, false
	}
	spec.Parameters = string(parameters)
	lines := make([]string, 0, len(engines))
	for _, engine := range engines {
		lines = append(lines, "- "+engineDescriptions[engine])
	}
	spec.Description += "\nBrowsers you can open:\n" + strings.Join(lines, "\n")
	spec.Usage = spec.Description
	return spec, true
}
