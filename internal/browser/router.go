package browser

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lkarlslund/koder/internal/browserapi"
	"github.com/lkarlslund/koder/internal/browserext"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/id"
)

// Router drives several browser engines at once: Koder's sandboxed Chrome,
// the user's running Chrome and an Obscura server. A chat opens each tab in a
// named engine; every later action follows the chat's selected tab into the
// engine that tab lives in.
type Router struct {
	engines map[string]*Manager

	mu  sync.Mutex
	cfg config.Browser
	// tabEngine remembers which engine each known tab lives in.
	tabEngine map[string]string
	// chatEngine is the engine of each chat's selected tab.
	chatEngine map[id.ID]chatEngine
}

type chatEngine struct {
	chat   browserapi.Chat
	engine string
}

// NewRouter makes a router with one manager per engine. Each engine keeps its
// own state directory; the sandboxed Chrome keeps the directory and profile
// Koder has always used.
func NewRouter(cfg config.Browser, stateDir string) *Router {
	r := &Router{
		engines:    map[string]*Manager{},
		cfg:        cfg,
		tabEngine:  map[string]string{},
		chatEngine: map[id.ID]chatEngine{},
	}
	dirs := map[string]string{
		browserapi.EngineChrome:     filepath.Join(stateDir, "browser"),
		browserapi.EngineUserChrome: filepath.Join(stateDir, "browser-user-chrome"),
		browserapi.EngineObscura:    filepath.Join(stateDir, "browser-obscura"),
	}
	for _, engine := range browserapi.Engines {
		r.engines[engine] = newEngineManager(engine, engineConfig(engine, cfg), dirs[engine])
	}
	return r
}

// engineConfig derives the flat settings one engine's manager runs with.
func engineConfig(engine string, b config.Browser) config.Browser {
	out := config.Browser{
		OperationTimeout:       b.OperationTimeout,
		MaxTabsPerChat:         b.MaxTabsPerChat,
		MaxTabsGlobal:          b.MaxTabsGlobal,
		TaskEngine:             b.TaskEngine,
		TaskDecisionProviderID: b.Task.ModelProviderID,
		TaskDecisionModelID:    b.Task.ModelID,
		TaskMaxSteps:           b.Task.MaxSteps,
		Obscura:                b.Obscura,
	}
	switch engine {
	case browserapi.EngineChrome:
		out.Enabled = b.Chrome.Enabled
		out.Executable = b.Chrome.Executable
		out.Headed = b.Chrome.Headed
	case browserapi.EngineUserChrome:
		out.Enabled = b.UserChrome.Enabled
		out.Attach = cmpOr(b.UserChrome.Attach, "auto")
	case browserapi.EngineObscura:
		out.Enabled = b.Obscura.Enabled
	}
	return out
}

func cmpOr(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// engineLabel names an engine for messages.
func engineLabel(engine string) string {
	switch engine {
	case browserapi.EngineUserChrome:
		return "user Chrome"
	case browserapi.EngineObscura:
		return "Obscura"
	default:
		return "Chrome"
	}
}

// SetExtension gives the user Chrome engine the relay to Koder's Chrome
// extension.
func (r *Router) SetExtension(relay *browserext.Relay) {
	r.engines[browserapi.EngineUserChrome].SetExtension(relay)
}

// UpdateConfig applies new settings to every engine.
func (r *Router) UpdateConfig(cfg config.Browser) {
	r.mu.Lock()
	r.cfg = cfg
	r.mu.Unlock()
	for _, engine := range browserapi.Engines {
		r.engines[engine].UpdateConfig(engineConfig(engine, cfg))
	}
}

// EnabledEngines lists the engines the settings turn on, in offer order.
func (r *Router) EnabledEngines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, engine := range browserapi.Engines {
		if engineConfig(engine, r.cfg).Enabled {
			out = append(out, engine)
		}
	}
	return out
}

// Engine returns the manager for one engine, or nil for an unknown name.
func (r *Router) Engine(engine string) *Manager {
	return r.engines[engine]
}

// SetIdleNotifier, SetDeciderResolver, SetExtractorResolver and OnTabsChange
// configure every engine alike.
func (r *Router) SetIdleNotifier(notify func(browserapi.Chat, string)) {
	r.each(func(m *Manager) { m.SetIdleNotifier(notify) })
}

func (r *Router) SetDeciderResolver(resolve DeciderResolver) {
	r.each(func(m *Manager) { m.SetDeciderResolver(resolve) })
}

func (r *Router) SetExtractorResolver(resolve ExtractorResolver) {
	r.each(func(m *Manager) { m.SetExtractorResolver(resolve) })
}

func (r *Router) OnTabsChange(fn func()) {
	r.each(func(m *Manager) { m.OnTabsChange(fn) })
}

func (r *Router) each(fn func(*Manager)) {
	for _, engine := range browserapi.Engines {
		fn(r.engines[engine])
	}
}

// defaultEngine is the engine a chat works in before it opens a tab: the
// first enabled engine, or Chrome when none is.
func (r *Router) defaultEngine() string {
	if enabled := r.EnabledEngines(); len(enabled) > 0 {
		return enabled[0]
	}
	return browserapi.EngineChrome
}

// current is the engine a chat's actions run in: the engine of its selected
// tab, or the default engine.
func (r *Router) current(chat browserapi.Chat) *Manager {
	return r.engines[r.currentEngine(chat)]
}

func (r *Router) currentEngine(chat browserapi.Chat) string {
	r.mu.Lock()
	entry, ok := r.chatEngine[chat.ChatID]
	r.mu.Unlock()
	if ok {
		return entry.engine
	}
	return r.defaultEngine()
}

func (r *Router) setCurrent(chat browserapi.Chat, engine string) {
	if chat.ChatID == "" {
		return
	}
	r.mu.Lock()
	r.chatEngine[chat.ChatID] = chatEngine{chat: chat, engine: engine}
	r.mu.Unlock()
}

func (r *Router) rememberTab(tab *browserapi.Tab, engine string) {
	tab.Browser = engine
	if tab.ID == "" {
		return
	}
	r.mu.Lock()
	r.tabEngine[tab.ID] = engine
	r.mu.Unlock()
}

// tabManager finds the engine a tab lives in. A tab Koder has not seen yet,
// such as one the user opened in their Chrome, is looked up in every running
// engine.
func (r *Router) tabManager(ctx context.Context, chat browserapi.Chat, tabID string) (string, *Manager, error) {
	r.mu.Lock()
	engine, ok := r.tabEngine[tabID]
	r.mu.Unlock()
	if ok {
		return engine, r.engines[engine], nil
	}
	if _, err := r.Tabs(ctx, chat); err != nil {
		return "", nil, err
	}
	r.mu.Lock()
	engine, ok = r.tabEngine[tabID]
	r.mu.Unlock()
	if !ok {
		return "", nil, fmt.Errorf("browser tab %q not found", tabID)
	}
	return engine, r.engines[engine], nil
}

// Status reports the engine the chat works in.
func (r *Router) Status(ctx context.Context, chat browserapi.Chat) browserapi.Status {
	return r.current(chat).Status(ctx, chat)
}

// EngineStatus reports one engine.
func (r *Router) EngineStatus(ctx context.Context, engine string, chat browserapi.Chat) (browserapi.Status, error) {
	m := r.engines[engine]
	if m == nil {
		return browserapi.Status{}, unknownEngine(engine)
	}
	return m.Status(ctx, chat), nil
}

func unknownEngine(engine string) error {
	return fmt.Errorf("unknown browser %q; use one of %s", engine, strings.Join(browserapi.Engines, ", "))
}

// Start starts the default engine.
func (r *Router) Start(ctx context.Context) error {
	return r.engines[r.defaultEngine()].Start(ctx)
}

// Stop stops every engine.
func (r *Router) Stop(ctx context.Context) error {
	var errs []error
	r.each(func(m *Manager) { errs = append(errs, m.Stop(ctx)) })
	r.mu.Lock()
	r.tabEngine = map[string]string{}
	r.chatEngine = map[id.ID]chatEngine{}
	r.mu.Unlock()
	return errors.Join(errs...)
}

// Restart stops every engine and starts the default one.
func (r *Router) Restart(ctx context.Context) error {
	if err := r.Stop(ctx); err != nil {
		return err
	}
	return r.Start(ctx)
}

// ResetProfile resets the sandboxed Chrome's profile, the only engine that
// keeps one.
func (r *Router) ResetProfile(ctx context.Context) error {
	return r.engines[browserapi.EngineChrome].ResetProfile(ctx)
}

func (r *Router) Show(ctx context.Context, chat browserapi.Chat) error {
	return r.current(chat).Show(ctx, chat)
}

// Tabs lists the chat's tabs in every running engine. Only the selected tab
// of the chat's current engine is marked selected.
func (r *Router) Tabs(ctx context.Context, chat browserapi.Chat) ([]browserapi.Tab, error) {
	current := r.currentEngine(chat)
	var all []browserapi.Tab
	for _, engine := range browserapi.Engines {
		tabs, err := r.engines[engine].Tabs(ctx, chat)
		if err != nil {
			// One unhealthy engine must not hide the tabs of the others;
			// only the engine the chat works in reports its error.
			if engine == current {
				return nil, fmt.Errorf("%s: %w", engineLabel(engine), err)
			}
			slog.Warn("list browser tabs", "browser", engine, "error", err)
			continue
		}
		for i := range tabs {
			r.rememberTab(&tabs[i], engine)
			if engine != current {
				tabs[i].Selected = false
			}
		}
		all = append(all, tabs...)
	}
	return all, nil
}

// NewTab opens a tab in the chat's current engine.
func (r *Router) NewTab(ctx context.Context, chat browserapi.Chat, rawURL string) (browserapi.Tab, error) {
	return r.NewTabIn(ctx, chat, r.currentEngine(chat), rawURL)
}

// NewTabIn opens a tab in a named engine and makes it the chat's selected tab.
func (r *Router) NewTabIn(ctx context.Context, chat browserapi.Chat, engine, rawURL string) (browserapi.Tab, error) {
	m := r.engines[engine]
	if m == nil {
		return browserapi.Tab{}, unknownEngine(engine)
	}
	if !slices.Contains(r.EnabledEngines(), engine) {
		return browserapi.Tab{}, fmt.Errorf("the %s browser is disabled in settings; enabled: %s", engineLabel(engine), r.enabledList())
	}
	tab, err := m.NewTab(ctx, chat, rawURL)
	if err != nil {
		return tab, err
	}
	r.rememberTab(&tab, engine)
	r.setCurrent(chat, engine)
	return tab, nil
}

func (r *Router) enabledList() string {
	enabled := r.EnabledEngines()
	if len(enabled) == 0 {
		return "none"
	}
	return strings.Join(enabled, ", ")
}

func (r *Router) ClaimTab(ctx context.Context, chat browserapi.Chat, tabID string) (browserapi.Tab, error) {
	engine, m, err := r.tabManager(ctx, chat, tabID)
	if err != nil {
		return browserapi.Tab{}, err
	}
	tab, err := m.ClaimTab(ctx, chat, tabID)
	if err != nil {
		return tab, err
	}
	r.rememberTab(&tab, engine)
	r.setCurrent(chat, engine)
	return tab, nil
}

func (r *Router) SelectTab(ctx context.Context, chat browserapi.Chat, tabID string) (browserapi.Tab, error) {
	engine, m, err := r.tabManager(ctx, chat, tabID)
	if err != nil {
		return browserapi.Tab{}, err
	}
	tab, err := m.SelectTab(ctx, chat, tabID)
	if err != nil {
		return tab, err
	}
	r.rememberTab(&tab, engine)
	r.setCurrent(chat, engine)
	return tab, nil
}

func (r *Router) CloseTab(ctx context.Context, chat browserapi.Chat, tabID string) error {
	_, m, err := r.tabManager(ctx, chat, tabID)
	if err != nil {
		return err
	}
	if err := m.CloseTab(ctx, chat, tabID); err != nil {
		return err
	}
	r.mu.Lock()
	delete(r.tabEngine, tabID)
	r.mu.Unlock()
	return nil
}

func (r *Router) ScreenshotTab(ctx context.Context, chat browserapi.Chat, tabID, format string, quality int) (browserapi.Binary, error) {
	_, m, err := r.tabManager(ctx, chat, tabID)
	if err != nil {
		return browserapi.Binary{}, err
	}
	return m.ScreenshotTab(ctx, chat, tabID, format, quality)
}

// The actions below run on the chat's selected tab, in its engine.

func (r *Router) Navigate(ctx context.Context, chat browserapi.Chat, rawURL, wait string) (browserapi.Tab, error) {
	engine := r.currentEngine(chat)
	tab, err := r.engines[engine].Navigate(ctx, chat, rawURL, wait)
	r.rememberTab(&tab, engine)
	return tab, err
}

func (r *Router) History(ctx context.Context, chat browserapi.Chat, direction string) (browserapi.Tab, error) {
	engine := r.currentEngine(chat)
	tab, err := r.engines[engine].History(ctx, chat, direction)
	r.rememberTab(&tab, engine)
	return tab, err
}

func (r *Router) Snapshot(ctx context.Context, chat browserapi.Chat, query string, depth, maxChars int) (browserapi.Snapshot, error) {
	return r.current(chat).Snapshot(ctx, chat, query, depth, maxChars)
}

func (r *Router) Find(ctx context.Context, chat browserapi.Chat, query, role string, maxChars int) (browserapi.Snapshot, error) {
	return r.current(chat).Find(ctx, chat, query, role, maxChars)
}

func (r *Router) InteractOutcome(ctx context.Context, chat browserapi.Chat, action string, locator browserapi.Locator, value string) (browserapi.InteractionOutcome, error) {
	engine := r.currentEngine(chat)
	outcome, err := r.engines[engine].InteractOutcome(ctx, chat, action, locator, value)
	r.rememberTab(&outcome.Tab, engine)
	return outcome, err
}

func (r *Router) Wait(ctx context.Context, chat browserapi.Chat, options browserapi.WaitOptions) (browserapi.WaitOutcome, error) {
	engine := r.currentEngine(chat)
	outcome, err := r.engines[engine].Wait(ctx, chat, options)
	r.rememberTab(&outcome.Tab, engine)
	return outcome, err
}

func (r *Router) Drag(ctx context.Context, chat browserapi.Chat, source, target browserapi.Locator) error {
	return r.current(chat).Drag(ctx, chat, source, target)
}

func (r *Router) Scroll(ctx context.Context, chat browserapi.Chat, locator browserapi.Locator, x, y int) error {
	return r.current(chat).Scroll(ctx, chat, locator, x, y)
}

func (r *Router) Upload(ctx context.Context, chat browserapi.Chat, locator browserapi.Locator, paths []string) error {
	return r.current(chat).Upload(ctx, chat, locator, paths)
}

func (r *Router) Evaluate(ctx context.Context, chat browserapi.Chat, expression string) (string, error) {
	return r.current(chat).Evaluate(ctx, chat, expression)
}

func (r *Router) Screenshot(ctx context.Context, chat browserapi.Chat, locator browserapi.Locator, fullPage bool, format string, quality int) (browserapi.Binary, error) {
	return r.current(chat).Screenshot(ctx, chat, locator, fullPage, format, quality)
}

func (r *Router) Image(ctx context.Context, chat browserapi.Chat, locator browserapi.Locator) (browserapi.Binary, error) {
	return r.current(chat).Image(ctx, chat, locator)
}

func (r *Router) PDF(ctx context.Context, chat browserapi.Chat) (browserapi.Binary, error) {
	return r.current(chat).PDF(ctx, chat)
}

func (r *Router) Console(ctx context.Context, chat browserapi.Chat, level string, limit int) ([]browserapi.ConsoleRecord, error) {
	return r.current(chat).Console(ctx, chat, level, limit)
}

func (r *Router) Requests(ctx context.Context, chat browserapi.Chat, limit int) ([]browserapi.RequestRecord, error) {
	return r.current(chat).Requests(ctx, chat, limit)
}

func (r *Router) ResponseBody(ctx context.Context, chat browserapi.Chat, requestID string) (browserapi.Binary, error) {
	return r.current(chat).ResponseBody(ctx, chat, requestID)
}

func (r *Router) Downloads(ctx context.Context, chat browserapi.Chat) ([]browserapi.DownloadRecord, error) {
	return r.current(chat).Downloads(ctx, chat)
}

func (r *Router) Download(ctx context.Context, chat browserapi.Chat, downloadID string) (browserapi.Binary, error) {
	return r.current(chat).Download(ctx, chat, downloadID)
}

// SaveURL fetches a URL with the cookies of the chat's selected tab.
func (r *Router) SaveURL(ctx context.Context, chat browserapi.Chat, rawURL string, limit int64) (browserapi.Binary, error) {
	return r.current(chat).SaveURL(ctx, chat, rawURL, limit)
}

// Task runs a browser task. Its Chrome hand-off needs a Chrome engine, so a
// chat working in Obscura runs the task through the first enabled Chrome.
func (r *Router) Task(ctx context.Context, chat browserapi.Chat, request browserapi.TaskRequest) (browserapi.TaskResult, error) {
	return r.engines[r.taskEngine(chat)].Task(ctx, chat, request)
}

func (r *Router) taskEngine(chat browserapi.Chat) string {
	current := r.currentEngine(chat)
	if current != browserapi.EngineObscura {
		return current
	}
	for _, engine := range r.EnabledEngines() {
		if engine != browserapi.EngineObscura {
			return engine
		}
	}
	return current
}

// CleanupChat closes a chat's tabs in every engine.
func (r *Router) CleanupChat(ctx context.Context, chatID id.ID) {
	r.each(func(m *Manager) { m.CleanupChat(ctx, chatID) })
	r.mu.Lock()
	delete(r.chatEngine, chatID)
	r.mu.Unlock()
}

// CleanupSession closes a session's tabs in every engine.
func (r *Router) CleanupSession(ctx context.Context, sessionID id.ID) {
	r.each(func(m *Manager) { m.CleanupSession(ctx, sessionID) })
	r.mu.Lock()
	for chatID, entry := range r.chatEngine {
		if entry.chat.SessionID == sessionID {
			delete(r.chatEngine, chatID)
		}
	}
	r.mu.Unlock()
}

var (
	_ browserapi.Service     = (*Router)(nil)
	_ browserapi.TaskService = (*Router)(nil)
	_ browserapi.URLSaver    = (*Router)(nil)
)
