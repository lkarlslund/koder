package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lkarlslund/koder/internal/agents"
	"github.com/lkarlslund/koder/internal/attachment"
	"github.com/lkarlslund/koder/internal/browser"
	"github.com/lkarlslund/koder/internal/browserapi"
	"github.com/lkarlslund/koder/internal/browserext"
	chatpkg "github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/chatrole"
	"github.com/lkarlslund/koder/internal/claudedriver"
	"github.com/lkarlslund/koder/internal/codexapp"
	"github.com/lkarlslund/koder/internal/codexdriver"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/cron"
	"github.com/lkarlslund/koder/internal/debugsrv"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/execruntime"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/mcp"
	"github.com/lkarlslund/koder/internal/memory"
	"github.com/lkarlslund/koder/internal/modeloverlay"
	"github.com/lkarlslund/koder/internal/modelruntime"
	"github.com/lkarlslund/koder/internal/offeredfile"
	"github.com/lkarlslund/koder/internal/phonedevice"
	"github.com/lkarlslund/koder/internal/planning"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/reference"
	sessionpkg "github.com/lkarlslund/koder/internal/session"
	"github.com/lkarlslund/koder/internal/settings"
	"github.com/lkarlslund/koder/internal/store"
	"github.com/lkarlslund/koder/internal/textutil"
	"github.com/lkarlslund/koder/internal/tokenestimate"
	"github.com/lkarlslund/koder/internal/toolruntime"
	_ "github.com/lkarlslund/koder/internal/tools/all"
	"github.com/lkarlslund/koder/internal/tools/sessiontool"
)

type Engine struct {
	cfg           config.Config
	store         *store.Store
	debug         *debugsrv.Recorder
	files         *attachment.Manager
	offeredFiles  *offeredfile.Manager
	caps          *provider.CapabilityStore
	health        *provider.HealthTracker
	agents        *agents.Manager
	mcp           *mcp.Manager
	settings      *settings.Store
	modelOverlays modeloverlay.Catalog
	*modelruntime.Runtime
	toolsRuntime *toolruntime.Runtime
	browser      *browser.Router
	// browserExtension relays to Koder's Chrome extension in the user's
	// Chrome; nil if its state could not be loaded.
	browserExtension *browserext.Relay
	codex            *codexdriver.Manager
	claude           *claudedriver.Manager
	registry         *sessionpkg.Registry
	cron             *cron.Scheduler
	stopCron         context.CancelFunc
	stopMemory       context.CancelFunc
	retryPause       func(context.Context, time.Duration, func(time.Duration)) error
}

// SetVoiceSessionControl connects the native voice profile to process-wide
// work-session coordination after the application controller is constructed.
func (e *Engine) SetVoiceSessionControl(control sessiontool.Control) {
	if e != nil && e.toolsRuntime != nil {
		e.toolsRuntime.SetVoiceSessionControl(control)
	}
}

// SetPhoneDeviceControl connects permission-gated Android capabilities to
// voice chats without exposing them to other chat roles.
func (e *Engine) SetPhoneDeviceControl(control phonedevice.Control) {
	if e != nil && e.toolsRuntime != nil {
		e.toolsRuntime.SetPhoneDeviceControl(control)
	}
}

// memoryConfigDir is where global memory lives: beside the config file, or
// in the state directory for a config without a file, as in tests.
func memoryConfigDir(cfg config.Config) string {
	if strings.TrimSpace(cfg.Path()) == "" {
		return cfg.StateDir()
	}
	return filepath.Dir(cfg.Path())
}

// StartMemoryWatch follows the memory folders until Shutdown, so running
// chats hear about memories other chats or the user changed without
// re-reading every memory before each model step. Only the server calls it.
func (e *Engine) StartMemoryWatch() {
	store := e.Memory()
	if store == nil || e.stopMemory != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := store.Watch(ctx); err != nil {
		cancel()
		slog.Warn("memory folder watch unavailable; checking memory before each model step", "error", err)
		return
	}
	e.stopMemory = cancel
}

// Memory returns the notes the model keeps across chats.
func (e *Engine) Memory() *memory.Store {
	if e == nil {
		return nil
	}
	return e.toolsRuntime.Memory()
}

const (
	// Bound only the visible summary. Provider generation limits commonly include
	// hidden reasoning, so compaction requests deliberately do not set one.
	compactionMaxBytes                = 64 * 1024
	compactionReductionCheckMinTokens = 32 * 1024
	// compactionSummaryRoom is the context the summary needs, reasoning
	// included, when it is asked for at the end of the chat's own request.
	compactionSummaryRoom = 16 * 1024
	// compactionSharedAttempts is how often the summary is asked for at the
	// end of the chat's own request. Each try costs only its reply, since the
	// prompt is cached; some models now and then stop after a few words of
	// reasoning.
	compactionSharedAttempts = 3
)

// sharedCompactionPreamble marks the summary request appended to the chat's
// own request as Koder's, not the user's.
const sharedCompactionPreamble = "[Koder context compaction request. This message is from Koder, not the user. Tools are disabled for this reply.]"

// errSharedCompactionUnusable means the summary could not be had from the
// chat's own request, and the separate compaction request should be tried.
var errSharedCompactionUnusable = errors.New("shared compaction request unusable")

func New(cfg config.Config, st *store.Store, debug *debugsrv.Recorder, mcpManagers ...*mcp.Manager) *Engine {
	var mcpManager *mcp.Manager
	if len(mcpManagers) > 0 {
		mcpManager = mcpManagers[0]
	}
	execRuntime := execruntime.NewManager()
	execRuntime.SetRestartJournal(filepath.Join(cfg.StateDir(), "running-execs.json"))
	settingsStore := settings.New(cfg)
	healthTracker := provider.NewHealthTracker()
	e := &Engine{
		cfg:           cfg,
		store:         st,
		debug:         debug,
		files:         attachment.NewManager(cfg.StateDir()),
		offeredFiles:  offeredfile.NewManager(st),
		caps:          provider.NewCapabilityStore(cfg.StateDir()),
		health:        healthTracker,
		agents:        agents.NewManager(cfg.StateDir(), filepath.Join(filepath.Dir(cfg.Path()), "AGENTS.md")),
		mcp:           mcpManager,
		settings:      settingsStore,
		modelOverlays: modeloverlay.Load(cfg.ManagedAssetsDir()),
		retryPause:    modelruntime.DefaultRetryPause,
	}
	e.browser = browser.NewRouter(cfg.Browser, cfg.StateDir())
	e.browser.SetIdleNotifier(e.deliverBrowserIdleNotification)
	e.browser.SetDeciderResolver(e.resolveBrowserDecider)
	e.browser.SetExtractorResolver(e.resolveBrowserExtractor)
	if relay, err := browserext.Open(cfg.StateDir()); err != nil {
		slog.Warn("Koder's Chrome extension is unavailable", "error", err)
	} else {
		e.browserExtension = relay
		e.browser.SetExtension(relay)
	}
	e.codex = codexdriver.New(codexdriver.NewSandboxProcessFactory(codexdriver.SandboxProcessConfig{
		Client: codexapp.Config{
			Executable: cfg.Codex.Executable,
			CodexHome:  cfg.Codex.Home,
		},
		StateDir: cfg.StateDir(),
		Access:   settingsStore.Access,
	}), st, externalAgentInstructions)
	e.claude = claudedriver.New(claudedriver.NewSandboxProcessFactory(claudedriver.SandboxProcessConfig{
		Executable: cfg.Claude.Executable,
		ConfigDir:  cfg.Claude.ConfigDir,
		StateDir:   cfg.StateDir(),
		Access:     settingsStore.Access,
	}), st, externalAgentInstructions)
	e.Runtime = modelruntime.New(modelruntime.Config{
		Config:   cfg,
		Store:    st,
		Debug:    debug,
		Files:    e.files,
		Caps:     e.caps,
		Health:   healthTracker,
		Agents:   e.agents,
		Settings: settingsStore,
		MCP:      e.mcp,
	})
	e.SetRetryPause(func(ctx context.Context, delay time.Duration, onTick func(time.Duration)) error {
		if e.retryPause == nil {
			return modelruntime.DefaultRetryPause(ctx, delay, onTick)
		}
		return e.retryPause(ctx, delay, onTick)
	})
	chatSource := chatpkg.NewSource(e.ChatDeps)
	planSource := planning.NewSource(st)
	e.registry = sessionpkg.NewRegistry(st, chatSource, planSource, e.sessionRegistryConfig(settingsStore.NewSessionDefaults()))
	execRuntime.SetNotifier(e.deliverExecNotification)
	e.SetSessionSource(e)
	e.toolsRuntime = toolruntime.New(toolruntime.Config{
		Settings:         settingsStore,
		Debug:            debug,
		Sessions:         e.registry,
		Exec:             execRuntime,
		MCP:              e.mcp,
		Browser:          e.browser,
		Attachments:      e.files,
		OfferedFiles:     e.offeredFiles,
		ManagedSkillsDir: filepath.Join(cfg.ManagedAssetsDir(), "skills"),
		DisabledSkills:   cfg.Skills.Disabled,
		SkillCatalogMax:  cfg.Skills.CatalogMaxChars,
		Memory:           memory.NewStore(memoryConfigDir(cfg), cfg.StateDir()),
	})
	e.cron = cron.NewScheduler(st, e.deliverCronJob)
	e.toolsRuntime.SetCronControl(e.cron)
	e.SetToolsRuntime(e.toolsRuntime)
	if e.codex != nil {
		e.codex.SetToolBridge(codexToolBridge{engine: e})
	}
	if e.claude != nil {
		e.claude.SetToolBridge(claudeToolBridge{engine: e})
	}
	return e
}

// ProviderHealthTracker returns the process-local provider runtime health
// shared by chats, voice, discovery, and settings.
func (e *Engine) ProviderHealthTracker() *provider.HealthTracker {
	if e == nil {
		return nil
	}
	return e.health
}

func (e *Engine) UpdateConfig(cfg config.Config) {
	if err := e.updateConfig(cfg, true); err != nil {
		slog.Warn("reload MCP configuration", "error", err)
	}
}

// UpdateConfigAndReloadMCP applies configuration and waits for MCP discovery.
// Settings saves use this path so their response reflects terminal runtime state.
func (e *Engine) UpdateConfigAndReloadMCP(ctx context.Context, cfg config.Config) error {
	if err := e.updateConfig(cfg, false); err != nil {
		return err
	}
	if e.mcp == nil {
		return nil
	}
	return e.mcp.ConnectAll(ctx)
}

func (e *Engine) updateConfig(cfg config.Config, connectMCPAsync bool) error {
	e.cfg = cfg
	e.modelOverlays = modeloverlay.Load(cfg.ManagedAssetsDir())
	if e.settings != nil {
		e.settings.Update(cfg)
	} else {
		e.settings = settings.New(cfg)
	}
	e.agents = agents.NewManager(cfg.StateDir(), filepath.Join(filepath.Dir(cfg.Path()), "AGENTS.md"))
	if e.Runtime != nil {
		e.Runtime.UpdateConfig(cfg)
	}
	if e.registry != nil {
		e.registry.UpdateConfig(e.sessionRegistryConfig(e.settings.NewSessionDefaults()))
	}
	if e.toolsRuntime != nil {
		e.toolsRuntime.UpdateSettings(e.settings)
		e.toolsRuntime.UpdateSkills(cfg.Skills.Disabled, cfg.Skills.CatalogMaxChars)
	}
	if e.browser != nil {
		e.browser.UpdateConfig(cfg.Browser)
	}
	if e.codex != nil {
		if err := e.codex.UpdateProcessFactory(codexdriver.NewSandboxProcessFactory(codexdriver.SandboxProcessConfig{
			Client: codexapp.Config{
				Executable: cfg.Codex.Executable,
				CodexHome:  cfg.Codex.Home,
			},
			StateDir: cfg.StateDir(),
			Access:   e.settings.Access,
		})); err != nil {
			slog.Warn("stop stale Codex chat processes after configuration change", "error", err)
		}
	}
	if e.claude != nil {
		if err := e.claude.UpdateProcessFactory(claudedriver.NewSandboxProcessFactory(claudedriver.SandboxProcessConfig{
			Executable: cfg.Claude.Executable,
			ConfigDir:  cfg.Claude.ConfigDir,
			StateDir:   cfg.StateDir(),
			Access:     e.settings.Access,
		})); err != nil {
			slog.Warn("stop stale Claude chat processes after configuration change", "error", err)
		}
	}
	if e.mcp != nil {
		if err := e.mcp.LoadConfig(cfg.MCPServers); err != nil {
			return err
		}
		if connectMCPAsync {
			go func() {
				if err := e.mcp.ConnectAll(context.Background()); err != nil {
					slog.Warn("connect MCP servers after configuration change", "error", err)
				}
			}()
		}
	}
	return nil
}

// CancelActiveProviderRequests cancels in-flight provider HTTP requests for one chat.
func (e *Engine) CancelActiveProviderRequests(sessionID, chatID id.ID) int {
	if e == nil || e.debug == nil || sessionID == "" || chatID == "" {
		return 0
	}
	return e.debug.CancelActiveHTTPTraces(debugsrv.HTTPTraceFilter{SessionID: sessionID, ChatID: chatID})
}

func (e *Engine) ListMCPServers() []mcp.ServerState {
	if e.mcp == nil {
		return nil
	}
	return e.mcp.ListServers()
}

// ListMCPTools returns the functions the connected MCP servers offer.
func (e *Engine) ListMCPTools() []mcp.ToolDescriptor {
	if e == nil || e.mcp == nil {
		return nil
	}
	return e.mcp.ListTools()
}

// BrowserExtension returns the relay to Koder's Chrome extension, or nil.
func (e *Engine) BrowserExtension() *browserext.Relay {
	if e == nil {
		return nil
	}
	return e.browserExtension
}

func (e *Engine) BrowserStatus(chat browserapi.Chat) browserapi.Status {
	if e == nil || e.browser == nil {
		return browserapi.Status{State: "unavailable"}
	}
	return e.browser.Status(context.Background(), chat)
}

func (e *Engine) BrowserAction(ctx context.Context, action string, chat browserapi.Chat) (browserapi.Status, error) {
	if e == nil || e.browser == nil {
		return browserapi.Status{}, fmt.Errorf("browser service is unavailable")
	}
	var err error
	switch action {
	case "status":
		// Status is side-effect free.
	case "start":
		err = e.browser.Start(ctx)
	case "show":
		err = e.browser.Show(ctx, chat)
	case "stop":
		err = e.browser.Stop(ctx)
	case "restart":
		err = e.browser.Restart(ctx)
	case "reset_profile":
		err = e.browser.ResetProfile(ctx)
	default:
		err = fmt.Errorf("unknown browser action %q", action)
	}
	return e.browser.Status(ctx, chat), err
}

func (e *Engine) BrowserTabs(ctx context.Context, chat browserapi.Chat) ([]browserapi.Tab, error) {
	if e == nil || e.browser == nil {
		return nil, fmt.Errorf("browser service is unavailable")
	}
	return e.browser.Tabs(ctx, chat)
}

func (e *Engine) BrowserTabScreenshot(ctx context.Context, chat browserapi.Chat, tabID string) (browserapi.Binary, error) {
	if e == nil || e.browser == nil {
		return browserapi.Binary{}, fmt.Errorf("browser service is unavailable")
	}
	return e.browser.ScreenshotTab(ctx, chat, tabID, "jpeg", 72)
}

func (e *Engine) ReloadMCP(ctx context.Context) error {
	if e.mcp == nil {
		return nil
	}
	if err := e.mcp.LoadConfig(e.cfg.MCPServers); err != nil {
		return err
	}
	return e.mcp.ConnectAll(ctx)
}

func (e *Engine) ExecManager() *execruntime.Manager {
	if e.toolsRuntime != nil {
		return e.toolsRuntime.ExecManager()
	}
	return nil
}

func (e *Engine) SetExecManager(manager *execruntime.Manager) {
	if e == nil || manager == nil {
		return
	}
	if e.toolsRuntime != nil {
		e.toolsRuntime.SetExecManager(manager)
	}
}

func (e *Engine) clientForChat(chat domain.Chat) (*provider.Client, error) {
	model, err := e.settings.Model(chat)
	if err != nil {
		return nil, err
	}
	return provider.New(model.SourceProviderID, model.Provider, e.debug, e.health)
}

func (e *Engine) CompactChat(ctx context.Context, rt *chatpkg.Chat, instructions string, out chan<- domain.Event) error {
	if rt == nil {
		return fmt.Errorf("chat is required")
	}
	snapshot := rt.Snapshot()
	session := snapshot.Session
	chatRecord := snapshot.Chat
	client, err := e.clientForChat(chatRecord)
	if err != nil {
		return err
	}
	if out != nil {
		out <- domain.Event{Kind: domain.EventKindStatus, Text: "Compacting session..."}
	}
	if err := e.compactChat(ctx, session, rt, client, "manual", instructions, nil, out); err != nil {
		return err
	}
	if out != nil {
		out <- domain.Event{Kind: domain.EventKindMessageDone}
	}
	return nil
}

func (e *Engine) PreviewNextRequest(ctx context.Context, session domain.Session, prompt string, drafts []attachment.Draft, refs []reference.Draft, note string) (provider.ChatRequest, error) {
	owner, err := e.LoadSession(ctx, session.ID)
	if err != nil {
		return provider.ChatRequest{}, err
	}
	chat, err := owner.EnsureDefaultChat(ctx)
	if err != nil {
		return provider.ChatRequest{}, err
	}
	return e.PreviewNextRequestForChat(ctx, session, chat, prompt, drafts, refs, note)
}

func (e *Engine) PreviewNextRequestForChat(ctx context.Context, session domain.Session, chat domain.Chat, prompt string, drafts []attachment.Draft, refs []reference.Draft, note string) (provider.ChatRequest, error) {
	if err := e.ValidatePromptAttachments(chat, drafts); err != nil {
		return provider.ChatRequest{}, err
	}
	messages, err := e.buildConversationPreview(ctx, session, chat.ID, prompt, drafts, refs, chatpkg.TurnInstructionBlocks(note, ""))
	if err != nil {
		return provider.ChatRequest{}, err
	}
	return e.ChatRequest(session, chat, messages, false), nil
}

func (e *Engine) AutoCompactAtTurnBoundary(ctx context.Context, rt *chatpkg.Chat, client *provider.Client, messages []provider.Message, out chan<- domain.Event) (bool, error) {
	if rt == nil {
		return false, fmt.Errorf("chat runtime is required")
	}
	snapshot := rt.Snapshot()
	compacted, err := e.autoCompactAtTurnBoundary(ctx, snapshot.Session, snapshot.Chat, rt, client, messages, out)
	if err != nil || !compacted {
		return compacted, err
	}
	owner, err := e.LoadSession(ctx, snapshot.Session.ID)
	if err != nil {
		return false, err
	}
	rt.SetSession(owner.Snapshot().Session)
	return true, nil
}

func (e *Engine) NextAssistantTimelineItemForTurn(ctx context.Context, rt *chatpkg.Chat) (domain.TimelineItem, error) {
	return e.nextAssistantTimelineItemForTurn(ctx, "", rt)
}

func (e *Engine) MaybeUpdateChatTitle(ctx context.Context, chatID id.ID) (string, error) {
	return e.maybeUpdateChatTitle(ctx, chatID)
}

func (e *Engine) MaybeUpdateSessionTitle(ctx context.Context, session domain.Session, chat domain.Chat, client *provider.Client) (string, error) {
	return e.maybeUpdateSessionTitle(ctx, session, chat, client)
}

func (e *Engine) AutoContinueBadStopEnabled() bool {
	return e.cfg.UI.AutoContinue
}

func (e *Engine) RefreshAgents(ctx context.Context, sessionID id.ID) (domain.Session, error) {
	owner, err := e.LoadSession(ctx, sessionID)
	if err != nil {
		return domain.Session{}, err
	}
	session := owner.Snapshot().Session
	chat, err := owner.EnsureDefaultChat(ctx)
	if err != nil {
		return domain.Session{}, err
	}
	client, err := e.clientForChat(chat)
	if err != nil {
		return domain.Session{}, err
	}
	return e.refreshSessionAgents(ctx, session, chat, client)
}

func (e *Engine) refreshSessionAgents(ctx context.Context, session domain.Session, chat domain.Chat, client *provider.Client) (domain.Session, error) {
	projectRoot := sessionProjectRoot(session)
	snapshot, err := e.agents.DiscoverProject(ctx, projectRoot, projectRoot)
	if err != nil {
		return domain.Session{}, err
	}
	model, err := e.settings.Model(chat)
	if err != nil {
		return domain.Session{}, err
	}
	resolution, err := e.agents.Resolve(ctx, client, session.ID, chat.ID, model.SourceModelID, snapshot)
	if err != nil {
		return domain.Session{}, err
	}
	files := make([]domain.AgentsFile, 0, len(resolution.Snapshot.Files))
	for _, item := range resolution.Snapshot.Files {
		files = append(files, domain.AgentsFile{
			Path:         item.Path,
			Kind:         item.Kind,
			Priority:     item.Priority,
			ModTime:      item.ModTime,
			Checksum:     item.Checksum,
			Size:         item.Size,
			DiscoveredBy: item.DiscoveredBy,
		})
	}
	owner, err := e.LoadSession(ctx, session.ID)
	if err != nil {
		return domain.Session{}, err
	}
	return owner.UpdateSession(ctx, func(session *domain.Session) {
		session.ProjectChecksum = resolution.Snapshot.Checksum
		session.AgentsResolved = resolution.ResolvedAgents
		session.AgentsSummary = resolution.ConflictSummary
		session.AgentsFiles = append([]domain.AgentsFile(nil), files...)
		session.AgentsGeneratedAt = resolution.GeneratedAt
	})
}

func (e *Engine) maybeUpdateSessionTitle(ctx context.Context, session domain.Session, chat domain.Chat, client *provider.Client) (string, error) {
	now := time.Now().UTC()
	timeline, prompt, err := e.titleSummaryMessages(ctx, session.ID)
	if err != nil {
		return "", err
	}
	if !shouldRefreshSessionTitle(session, timeline) {
		return "", nil
	}
	resp, err := client.CompleteChat(ctx, e.ChatRequest(session, chat, prompt, false))
	if err != nil {
		return "", err
	}
	title := normalizeSessionTitle(resp.Text)
	if title == "" {
		return "", nil
	}
	owner, err := e.LoadSession(ctx, session.ID)
	if err != nil {
		return "", err
	}
	if _, err := owner.UpdateSession(ctx, func(session *domain.Session) {
		session.Title = title
		session.TitleUserDefined = false
		session.TitleGeneratedAt = now
		session.TitleRefreshCount = 1
	}); err != nil {
		return "", err
	}
	return title, nil
}

func shouldRefreshSessionTitle(session domain.Session, timeline []domain.TimelineItem) bool {
	if session.TitleUserDefined || session.TitleRefreshCount != 0 || hasCustomSessionTitle(session.Title) {
		return false
	}
	return hasCompletedUserAssistantExchange(timeline)
}

func (e *Engine) maybeUpdateChatTitle(ctx context.Context, chatID id.ID) (string, error) {
	if chatID == "" {
		return "", nil
	}
	chatRecord, err := e.chatByID(ctx, chatID)
	if err != nil {
		return "", err
	}
	rt, err := e.chatOwner(ctx, chatRecord.SessionID, chatID)
	if err != nil {
		return "", err
	}
	timeline, err := rt.Timeline(ctx)
	if err != nil {
		return "", err
	}
	if !shouldRefreshChatTitle(chatRecord, timeline) {
		return "", nil
	}
	title := titleFromTimeline(timeline)
	if title == "" {
		return "", nil
	}
	if _, err := rt.UpdateMetadata(ctx, chatpkg.MetadataUpdate{Title: title, GeneratedTitle: true}); err != nil {
		return "", err
	}
	return title, nil
}

func shouldRefreshChatTitle(chat domain.Chat, timeline []domain.TimelineItem) bool {
	return !chat.TitleUserDefined && isGeneratedChatTitle(chat.Title) && hasCompletedUserAssistantExchange(timeline)
}

func isGeneratedChatTitle(title string) bool {
	title = strings.TrimSpace(title)
	if title == "" || title == "Main" || title == "Chat" {
		return true
	}
	if strings.HasPrefix(title, "Chat ") {
		_, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(title, "Chat ")), 10, 64)
		return err == nil
	}
	return false
}

func titleFromTimeline(timeline []domain.TimelineItem) string {
	for _, item := range timeline {
		if user, ok := item.Content.(domain.UserMessage); ok {
			if title := normalizeSessionTitle(user.Text); title != "" {
				return title
			}
		}
	}
	for _, item := range timeline {
		role, content := timelineTitleEntry(item)
		if role != "" {
			if title := normalizeSessionTitle(content); title != "" {
				return title
			}
		}
	}
	return ""
}

func hasCompletedUserAssistantExchange(timeline []domain.TimelineItem) bool {
	var sawUser, sawAssistant bool
	for _, item := range timeline {
		switch item.Content.(type) {
		case domain.UserMessage:
			sawUser = true
		case domain.AssistantMessage:
			sawAssistant = true
		}
		if sawUser && sawAssistant {
			return true
		}
	}
	return false
}

func hasCustomSessionTitle(title string) bool {
	title = strings.TrimSpace(title)
	return title != "" && title != "New Session"
}

func (e *Engine) titleSummaryMessages(ctx context.Context, sessionID id.ID) ([]domain.TimelineItem, []provider.Message, error) {
	owner, err := e.LoadSession(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	chatRecord, err := owner.EnsureDefaultChat(ctx)
	if err != nil {
		return nil, nil, err
	}
	rt, err := owner.Chat(ctx, chatRecord.ID)
	if err != nil {
		return nil, nil, err
	}
	timeline, err := rt.Timeline(ctx)
	if err != nil {
		return nil, nil, err
	}
	start := max(0, len(timeline)-8)
	var transcript []string
	for _, item := range timeline[start:] {
		role, content := timelineTitleEntry(item)
		if strings.TrimSpace(role) == "" || strings.TrimSpace(content) == "" {
			continue
		}
		transcript = append(transcript, fmt.Sprintf("%s: %s", role, content))
	}
	return timeline, []provider.Message{
		{
			Role: provider.RoleSystem,
			Content: "Write a concise session title of exactly 5 or 6 words. " +
				"Return only the title text with no quotes, punctuation suffix, or explanation.",
		},
		{
			Role:    provider.RoleUser,
			Content: strings.Join(transcript, "\n\n"),
		},
	}, nil
}

func timelineTitleEntry(item domain.TimelineItem) (string, string) {
	switch content := item.Content.(type) {
	case domain.UserMessage:
		return provider.RoleUser.String(), content.Text
	case domain.AssistantMessage:
		if strings.TrimSpace(content.Text) != "" {
			return provider.RoleAssistant.String(), content.Text
		}
		return provider.RoleAssistant.String(), content.Reasoning.ReplayText()
	case domain.ToolExecution:
		text := ""
		if content.Result != nil {
			text = content.Result.Text
		}
		if content.Error != nil {
			text = content.Error.Message
		}
		return provider.RoleTool.String(), text
	case domain.Notice:
		return "notice", content.Text
	case domain.Compaction:
		return "compaction", content.Summary
	case domain.LintMessage:
		return "lint", content.Text
	default:
		return "", ""
	}
}

func normalizeSessionTitle(raw string) string {
	title := strings.TrimSpace(raw)
	title = strings.Trim(title, "\"'`")
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return ""
	}
	words := strings.Fields(title)
	if len(words) > 6 {
		words = words[:6]
	}
	return strings.Join(words, " ")
}

func (e *Engine) nextAssistantTimelineItemForTurn(_ context.Context, _ id.ID, rt *chatpkg.Chat) (domain.TimelineItem, error) {
	if rt == nil {
		return domain.TimelineItem{}, fmt.Errorf("chat runtime is required")
	}
	return rt.NextAssistantItem(), nil
}

func (e *Engine) buildConversationPreview(ctx context.Context, session domain.Session, chatID id.ID, prompt string, drafts []attachment.Draft, refs []reference.Draft, turnInstructions []provider.InstructionBlock) ([]provider.Message, error) {
	envelope, err := e.buildPromptEnvelopePreview(ctx, session, chatID, prompt, drafts, refs, turnInstructions)
	if err != nil {
		return nil, err
	}
	return provider.SerializePromptEnvelope(envelope), nil
}

func (e *Engine) buildPromptEnvelopePreview(ctx context.Context, session domain.Session, chatID id.ID, prompt string, drafts []attachment.Draft, refs []reference.Draft, turnInstructions []provider.InstructionBlock) (provider.PromptEnvelope, error) {
	chat := domain.Chat{WorkflowRole: chatrole.General}
	if chatID != "" {
		stored, err := e.chatByID(ctx, chatID)
		if err != nil {
			return provider.PromptEnvelope{}, err
		}
		chat = stored
	}
	var timeline []domain.TimelineItem
	if chatID != "" {
		var err error
		rt, err := e.chatOwner(ctx, chat.SessionID, chatID)
		if err != nil {
			return provider.PromptEnvelope{}, err
		}
		timeline, err = rt.Timeline(ctx)
		if err != nil {
			return provider.PromptEnvelope{}, err
		}
	}
	timeline = chatpkg.FilterQueuedTimelineItems(timeline)
	return e.BuildPromptEnvelopeForTimeline(session, chat, timeline, prompt, drafts, refs, turnInstructions)
}

func (e *Engine) compactPrompt() string {
	return modelruntime.ManagedPrompt(e.cfg.ManagedAssetsDir(), "compaction-prompt.md")
}

func (e *Engine) compactPromptWithInstructions(instructions string) string {
	prompt := e.compactPrompt()
	instructions = strings.TrimSpace(instructions)
	if instructions == "" {
		return prompt
	}
	return strings.TrimSpace(prompt + "\n\nAdditional compaction instructions:\n" + instructions)
}

func (e *Engine) autoCompactAtTurnBoundary(ctx context.Context, session domain.Session, chat domain.Chat, rt *chatpkg.Chat, client *provider.Client, messages []provider.Message, out chan<- domain.Event) (bool, error) {
	threshold := e.autoCompactThreshold()
	used, ok := e.autoCompactUsagePercent(chat, messages)
	if !ok || used < threshold {
		return false, nil
	}
	if out != nil {
		out <- domain.Event{Kind: domain.EventKindStatus, Text: fmt.Sprintf("Auto-compacting at %d%% known context used", used)}
	}
	if err := e.compactChat(ctx, session, rt, client, "auto", "", messages, out); err != nil {
		return false, err
	}
	return true, nil
}

func (e *Engine) autoCompactThreshold() int {
	return max(1, e.settings.Snapshot().Compaction.AutoAtPercent)
}

func (e *Engine) autoCompactUsagePercent(chat domain.Chat, messages []provider.Message) (int, bool) {
	return e.knownContextUsagePercent(chat)
}

func (e *Engine) knownContextUsagePercent(chat domain.Chat) (int, bool) {
	if !chat.ContextTokensKnown {
		return 0, false
	}
	model, err := e.settings.Model(chat)
	if err != nil {
		return 0, false
	}
	return contextUsagePercent(chat.LastKnownContextTokens, model.ContextWindow)
}

func contextUsagePercent(tokens, contextWindow int) (int, bool) {
	if tokens <= 0 || contextWindow <= 0 {
		return 0, false
	}
	return min(100, (tokens*100)/contextWindow), true
}

// compactChat summarizes a chat's history and records the summary as a
// compaction item.
//
// When the chat's own model does the compaction, the summary is asked for at
// the end of the chat's own next request: the same system prompt, tools and
// messages, plus one message from Koder. The provider has that prompt cached
// from the previous step, so only the new message is processed. next is that
// request's messages when the caller has them; otherwise they are rendered
// from the timeline.
//
// Otherwise, or when that does not work, the summary comes from a temporary
// chat on the compaction model: no ID, backend, tools, or stored data. Its
// history is the chat's timeline up to the cut point, rendered as for a
// normal turn (earlier compaction summaries included), and the compaction
// prompt is its user message. That request is processed from scratch.
func (e *Engine) compactChat(ctx context.Context, session domain.Session, rt *chatpkg.Chat, client *provider.Client, trigger, instructions string, next []provider.Message, out chan<- domain.Event) error {
	if rt == nil {
		return fmt.Errorf("chat runtime is required")
	}
	chat := rt.Snapshot().Chat
	timeline, err := rt.Timeline(ctx)
	if err != nil {
		return err
	}
	timeline = chatpkg.FilterQueuedTimelineItems(timeline)
	tempChat, tempClient, err := e.compactionChat(chat, client)
	if err != nil {
		return err
	}
	segmentStart, keepStart := e.compactionCut(timeline)
	if keepStart <= segmentStart {
		return nil // nothing new since the last compaction
	}
	firstKeptItemID := firstKeptItemIDForCompactionCut(timeline, keepStart)

	beforeContextTokens, _ := e.EstimateContextTokensForTimeline(session, chat, timeline)
	compactionItem, err := rt.AppendCompaction(ctx, domain.Compaction{
		Trigger:             trigger,
		Status:              "pending",
		FirstKeptItemID:     firstKeptItemID,
		BeforeContextTokens: beforeContextTokens,
	})
	if err != nil {
		return err
	}
	var performance *domain.ModelPerformance
	record := func(summary, status string, afterContextTokens int) error {
		var err error
		compactionItem, err = rt.UpdateCompaction(context.WithoutCancel(ctx), compactionItem, domain.Compaction{
			Summary:             summary,
			Trigger:             trigger,
			Status:              status,
			FirstKeptItemID:     firstKeptItemID,
			BeforeContextTokens: beforeContextTokens,
			AfterContextTokens:  afterContextTokens,
			Performance:         performance,
		})
		return err
	}
	emit(out, domain.Event{Kind: domain.EventKindStatus, Text: "Compacting session...", Item: compactionItem, Meta: map[string]string{"refresh": "details", "compaction": "started"}})

	summary, perf, err := "", domain.ModelPerformance{}, errSharedCompactionUnusable
	if shared, ok := e.sharedCompactionRequest(ctx, session, chat, timeline, tempChat, tempClient == client, next, instructions); ok {
		summary, perf, err = e.summarizeInSharedRequest(ctx, session, chat, client, shared, out)
	}
	if errors.Is(err, errSharedCompactionUnusable) {
		summary, perf, err = e.summarizeHistory(ctx, session, tempChat, tempClient, timeline, segmentStart, keepStart, instructions, out)
	}
	if perf.HasAny() {
		performance = &perf
	}
	var afterContextTokens int
	if err == nil {
		afterContextTokens = e.estimateCompactedTimelineContextTokens(session, chat, timeline, compactionItem, firstKeptItemID, summary)
		err = checkCompactionSummary(summary, beforeContextTokens, afterContextTokens)
	}
	if err != nil {
		_ = record("", "failed", 0)
		return err
	}
	if err := record(summary, "completed", afterContextTokens); err != nil {
		return err
	}
	if err := rt.ResetContextAndTokenUsage(ctx); err != nil {
		return err
	}
	// The next request starts a new prompt, so it can carry the current
	// memory index and MCP tools instead of the ones kept since the chat
	// started.
	e.ForgetMemoryIndex(chat.ID)
	e.toolsRuntime.ForgetToolDefinitions(chat.ID)
	emit(out, domain.Event{Kind: domain.EventKindStatus, Text: "Session compacted", Item: compactionItem, Meta: map[string]string{"refresh": "details", "compaction": "completed"}})
	return nil
}

// compactionChat returns the temporary chat that runs compaction, and its
// client. The compaction settings pick the model; by default that is the
// chat's own model and client.
func (e *Engine) compactionChat(chat domain.Chat, client *provider.Client) (domain.Chat, *provider.Client, error) {
	temp := domain.Chat{SessionID: chat.SessionID, ProviderID: chat.ProviderID, ModelID: chat.ModelID}
	cfg := e.settings.Snapshot()
	if strings.TrimSpace(cfg.Compaction.ProviderID) == "" && strings.TrimSpace(cfg.Compaction.ModelID) == "" {
		return temp, client, nil
	}
	compaction, err := e.settings.Compaction(chat, e.compactPrompt())
	if err != nil {
		providerID := strings.TrimSpace(cfg.Compaction.ProviderID)
		if providerID == "" {
			providerID = strings.TrimSpace(chat.ProviderID)
		}
		return domain.Chat{}, nil, fmt.Errorf("compaction provider %q is not configured or is disabled: %w", providerID, err)
	}
	temp.ProviderID, temp.ModelID = compaction.ProviderID, compaction.ModelID
	compactionClient, err := provider.New(compaction.Model.ProviderID, compaction.Provider, e.debug, e.health)
	if err != nil {
		return domain.Chat{}, nil, fmt.Errorf("create compaction provider %q: %w", compaction.Model.ProviderID, err)
	}
	return temp, compactionClient, nil
}

// sharedCompactionRequest returns the chat's own next request with the
// summary request appended, when the chat's own model and client do the
// compaction and the context window has room for the summary. next is the
// next request's messages, or nil to render them from timeline.
func (e *Engine) sharedCompactionRequest(ctx context.Context, session domain.Session, chat domain.Chat, timeline []domain.TimelineItem, tempChat domain.Chat, sameClient bool, next []provider.Message, instructions string) (provider.ChatRequest, bool) {
	if !sameClient || tempChat.ProviderID != chat.ProviderID || tempChat.ModelID != chat.ModelID {
		return provider.ChatRequest{}, false
	}
	if next == nil {
		messages, err := e.BuildConversationForTurn(ctx, chatpkg.TurnRequest{Session: session, Chat: chat, Timeline: timeline})
		if err != nil {
			return provider.ChatRequest{}, false
		}
		next = messages
	}
	messages := append(slices.Clip(next), provider.Message{
		Role:    provider.RoleUser,
		Content: sharedCompactionPreamble + "\n\n" + e.compactPromptWithInstructions(instructions),
	})
	req := e.ChatRequest(session, chat, messages, e.ProviderStreamingEnabled(chat))
	if model, err := e.settings.Model(chat); err == nil && model.ContextWindow > 0 {
		used := 0
		if chat.ContextTokensKnown {
			used = chat.LastKnownContextTokens
		}
		if payload, err := json.Marshal(req.Messages); err == nil {
			used = max(used, len(payload)/4)
		}
		if model.ContextWindow-used < compactionSummaryRoom {
			return provider.ChatRequest{}, false
		}
	}
	return req, true
}

// summarizeInSharedRequest sends the chat's own request with the summary
// request appended. A reply that calls a tool or stays in reasoning is asked
// for again, with thinking off where the server allows, which costs only the
// reply since the prompt is cached. It returns errSharedCompactionUnusable
// when the separate compaction request should be tried instead.
func (e *Engine) summarizeInSharedRequest(ctx context.Context, session domain.Session, chat domain.Chat, client *provider.Client, req provider.ChatRequest, out chan<- domain.Event) (string, domain.ModelPerformance, error) {
	var perf domain.ModelPerformance
	for range compactionSharedAttempts {
		resp, err := e.completeWithCompactionProgress(ctx, session, chat, client, req, out)
		if err != nil {
			if provider.IsContextWindowExceeded(err) {
				return "", perf, errSharedCompactionUnusable
			}
			return "", perf, err
		}
		perf = resp.Performance
		summary := strings.TrimSpace(resp.Text)
		if summary != "" && len(resp.ToolCalls) == 0 {
			return summary, perf, nil
		}
		text := "Compaction reply held no summary; asking again"
		if len(resp.ToolCalls) > 0 {
			text = "Compaction reply called a tool; asking again"
		} else if next, ok := client.WithoutThinking(req); ok {
			// Turning thinking off changes only the end of the prompt.
			req, text = next, "Compaction model only thought; asking again without thinking"
		}
		emit(out, domain.Event{Kind: domain.EventKindStatus, Text: text, Meta: map[string]string{"compaction": "progress"}})
	}
	return "", perf, errSharedCompactionUnusable
}

// compactionCut returns where the history the next compaction summarizes
// starts and ends: it starts after the last compaction and ends where the
// preserved tail of tool calls begins. They are equal when nothing is new.
func (e *Engine) compactionCut(timeline []domain.TimelineItem) (segmentStart, keepStart int) {
	segmentStart = compactionSegmentStartForNextCut(timeline, len(timeline))
	keepStart = segmentStart + modelruntime.PreservedTimelineToolCallTailStart(timeline[segmentStart:], e.CompactionKeepToolCalls())
	return segmentStart, keepStart
}

// buildCompactionRequestForTimeline builds the temporary chat's request: the
// timeline up to the cut point, rendered like a normal turn (earlier
// compaction summaries included), with the compaction prompt as the user
// message. It also returns the first item kept after the summary. The request
// has no messages when nothing is new since the last compaction.
func (e *Engine) buildCompactionRequestForTimeline(session domain.Session, tempChat domain.Chat, timeline []domain.TimelineItem, instructions string, stream bool) (provider.ChatRequest, string, error) {
	segmentStart, keepStart := e.compactionCut(timeline)
	if keepStart <= segmentStart {
		return provider.ChatRequest{}, "", nil
	}
	req, err := e.compactionPartRequest(session, tempChat, timeline, segmentStart, keepStart, keepStart, "", instructions, stream)
	if err != nil {
		return provider.ChatRequest{}, "", err
	}
	return req, firstKeptItemIDForCompactionCut(timeline, keepStart), nil
}

// compactionPartNote tells the model that a request holds only the start of
// the history being summarized.
const compactionPartNote = "This request holds only the earlier part of the session; the rest follows in a later request, which receives your summary in place of this part. Summarize this part completely, keeping every detail the rest may depend on."

// compactionPartRequest builds the temporary chat's request for the history
// in timeline[from:end], which is the whole history to summarize when end is
// keepStart. carried summarizes the history before from, from earlier
// parts; without it that history renders as in a normal turn, earlier
// compaction summaries included.
func (e *Engine) compactionPartRequest(session domain.Session, tempChat domain.Chat, timeline []domain.TimelineItem, from, end, keepStart int, carried, instructions string, stream bool) (provider.ChatRequest, error) {
	items := timeline[:end]
	if carried != "" {
		items = append(slices.Clip(items), domain.TimelineItem{Content: domain.Compaction{
			Summary:         carried,
			Status:          "completed",
			FirstKeptItemID: timeline[from].ID,
		}})
	}
	if end < keepStart {
		instructions = strings.TrimSpace(instructions + "\n\n" + compactionPartNote)
	}
	envelope, err := e.BuildPromptEnvelopeForTimeline(session, tempChat, items, e.compactPromptWithInstructions(instructions), nil, nil, nil)
	if err != nil {
		return provider.ChatRequest{}, err
	}
	return e.ChatRequest(session, tempChat, provider.SerializePromptEnvelope(envelope), stream), nil
}

// compactionBudget sizes compaction requests to the compaction model's
// context window. It starts from the configured window and four bytes per
// token, and corrects both from what the server reports.
type compactionBudget struct {
	tokens        int // prompt tokens a request may use; 0 when unknown
	bytesPerToken float64
	// measured is set once the server has counted or rejected a request,
	// so the budget is no longer a guess.
	measured bool
}

func newCompactionBudget(contextWindow int) compactionBudget {
	budget := compactionBudget{bytesPerToken: 4}
	if contextWindow > 0 {
		budget.tokens = compactionPromptTokens(contextWindow)
	}
	return budget
}

// compactionPromptTokens leaves room in the context window for the summary
// and the reasoning before it.
func compactionPromptTokens(contextWindow int) int {
	return max(contextWindow-compactionSummaryRoom, contextWindow/2)
}

func compactionRequestBytes(req provider.ChatRequest) int {
	payload, err := json.Marshal(req.Messages)
	if err != nil {
		return 0
	}
	return len(payload)
}

func (b compactionBudget) estimate(req provider.ChatRequest) int {
	return int(float64(compactionRequestBytes(req)) / b.bytesPerToken)
}

func (b compactionBudget) fits(req provider.ChatRequest) bool {
	return b.tokens <= 0 || b.estimate(req) <= b.tokens
}

// learnOverflow tightens the budget after the server rejected req as too
// large, so that req itself no longer fits.
func (b *compactionBudget) learnOverflow(req provider.ChatRequest, err error) {
	if prompt, window, ok := provider.ContextOverflowTokens(err); ok && prompt > window {
		if bytes := compactionRequestBytes(req); bytes > 0 {
			b.bytesPerToken, b.measured = float64(bytes)/float64(prompt), true
		}
		tokens := compactionPromptTokens(window)
		if b.tokens > 0 {
			tokens = min(tokens, b.tokens)
		}
		b.tokens = tokens
		return
	}
	// The server did not say how large the prompt was; aim lower.
	b.tokens, b.measured = b.estimate(req)*3/4, true
}

// learnUsage corrects the bytes per token from a request the server counted.
func (b *compactionBudget) learnUsage(req provider.ChatRequest, usage domain.Usage) {
	if bytes := compactionRequestBytes(req); usage.PromptTokens > 0 && bytes > 0 {
		b.bytesPerToken, b.measured = float64(bytes)/float64(usage.PromptTokens), true
	}
}

// summarizeHistory summarizes timeline[from:keepStart] in the temporary
// chat. History that does not fit the compaction model's context window is
// summarized in parts that end on timeline items, so a tool result never
// loses its call; each part's request carries the summary of the parts
// before it in place of their history, and the last part's summary covers
// the whole history.
func (e *Engine) summarizeHistory(ctx context.Context, session domain.Session, tempChat domain.Chat, client *provider.Client, timeline []domain.TimelineItem, from, keepStart int, instructions string, out chan<- domain.Event) (string, domain.ModelPerformance, error) {
	stream := e.ProviderStreamingEnabled(tempChat)
	contextWindow := 0
	if model, err := e.settings.Model(tempChat); err == nil {
		contextWindow = model.ContextWindow
	}
	budget := newCompactionBudget(contextWindow)
	carried := ""
	part := 1
	for {
		req, end, err := e.fittingCompactionPart(session, tempChat, timeline, from, keepStart, carried, instructions, stream, budget)
		if err != nil {
			return "", domain.ModelPerformance{}, err
		}
		if end < keepStart && part == 1 && carried == "" {
			emit(out, domain.Event{Kind: domain.EventKindStatus, Text: "History is larger than the compaction model's context window; summarizing it in parts", Meta: map[string]string{"compaction": "progress"}})
		}
		resp, err := e.summarizeInTemporaryChat(ctx, session, tempChat, client, req, out)
		if provider.IsContextWindowExceeded(err) {
			if end == from+1 {
				return "", domain.ModelPerformance{}, fmt.Errorf("compaction: history item %s alone does not fit the compaction model's context window: %w", timeline[from].ID, err)
			}
			budget.learnOverflow(req, err)
			emit(out, domain.Event{Kind: domain.EventKindStatus, Text: "Compaction prompt exceeded the context window; summarizing the history in smaller parts", Meta: map[string]string{"compaction": "progress"}})
			continue
		}
		if err != nil {
			return "", resp.Performance, err
		}
		budget.learnUsage(req, resp.Usage)
		if end >= keepStart {
			return resp.Text, resp.Performance, nil
		}
		if resp.Text == "" {
			return "", resp.Performance, fmt.Errorf("empty compaction summary for part %d of the history", part)
		}
		carried, from = resp.Text, end
		emit(out, domain.Event{Kind: domain.EventKindStatus, Text: fmt.Sprintf("Summarized part %d of the history; continuing", part), Meta: map[string]string{"compaction": "progress"}})
		part++
	}
}

// fittingCompactionPart returns the request for the longest stretch of
// history from `from` that fits the budget, and the index it ends at.
func (e *Engine) fittingCompactionPart(session domain.Session, tempChat domain.Chat, timeline []domain.TimelineItem, from, keepStart int, carried, instructions string, stream bool, budget compactionBudget) (provider.ChatRequest, int, error) {
	build := func(end int) (provider.ChatRequest, error) {
		return e.compactionPartRequest(session, tempChat, timeline, from, end, keepStart, carried, instructions, stream)
	}
	req, err := build(keepStart)
	if err != nil || budget.fits(req) {
		return req, keepStart, err
	}
	// The longest part that fits ends in (from, keepStart).
	fit, fitReq := from, provider.ChatRequest{}
	for tooLarge := keepStart; tooLarge-fit > 1; {
		mid := fit + (tooLarge-fit)/2
		req, err := build(mid)
		if err != nil {
			return provider.ChatRequest{}, 0, err
		}
		if budget.fits(req) {
			fit, fitReq = mid, req
		} else {
			tooLarge = mid
		}
	}
	switch {
	case fit > from:
		return fitReq, fit, nil
	case !budget.measured:
		// Nothing fits by a guessed estimate, so the guess or the
		// configured window is wrong: let the server judge the whole
		// history, and size the parts from its answer.
		return req, keepStart, nil
	default:
		fitReq, err = build(from + 1)
		return fitReq, from + 1, err
	}
}

// summarizeInTemporaryChat sends the temporary chat's request and returns the
// reply, its text trimmed. Streamed text stays out of the real chat; only
// progress is reported. A model that ends while still thinking is asked once
// more with thinking turned off.
func (e *Engine) summarizeInTemporaryChat(ctx context.Context, session domain.Session, tempChat domain.Chat, client *provider.Client, req provider.ChatRequest, out chan<- domain.Event) (chatpkg.ModelResponse, error) {
	thinkingRetried := false
	for {
		resp, err := e.completeWithCompactionProgress(ctx, session, tempChat, client, req, out)
		if err != nil {
			return chatpkg.ModelResponse{}, err
		}
		// Reasoning is never a summary: replacing history with it loses
		// the history. Fail instead, which keeps the history intact.
		resp.Text = strings.TrimSpace(resp.Text)
		if resp.Text == "" && strings.TrimSpace(resp.RawReasoning) != "" {
			if next, ok := client.WithoutThinking(req); ok && !thinkingRetried {
				thinkingRetried, req = true, next
				emit(out, domain.Event{Kind: domain.EventKindStatus, Text: "Compaction model only thought; retrying without thinking", Meta: map[string]string{"compaction": "progress"}})
				continue
			}
			return resp, errors.New("compaction model ended after thinking without writing a summary")
		}
		return resp, nil
	}
}

// completeWithCompactionProgress sends req through the normal model request
// path and turns its stream into compaction progress for the real chat.
func (e *Engine) completeWithCompactionProgress(ctx context.Context, session domain.Session, tempChat domain.Chat, client *provider.Client, req provider.ChatRequest, out chan<- domain.Event) (chatpkg.ModelResponse, error) {
	events := make(chan domain.Event, 64)
	forwarded := make(chan struct{})
	go func() {
		defer close(forwarded)
		summaryBytes := 0
		for evt := range events {
			switch {
			case evt.Kind == domain.EventKindMessageDelta:
				summaryBytes += len(evt.Text)
				emit(out, domain.Event{Kind: domain.EventKindStatus, Text: fmt.Sprintf("Streaming compacted results (%s)", textutil.FormatBytes(summaryBytes)), Meta: map[string]string{"compaction": "streaming"}})
			case evt.Kind == domain.EventKindStatus && evt.Meta[domain.EventMetaPromptProgress] == "true":
				evt.Meta["compaction"] = "progress"
				evt.Text = compactionPromptProgressText(evt.Meta)
				emit(out, evt)
			}
		}
	}()
	resp, err := e.CompleteModelRequest(ctx, session, tempChat, client, events, req, domain.TimelineItem{})
	close(events)
	<-forwarded
	return resp, err
}

func emit(out chan<- domain.Event, evt domain.Event) {
	if out != nil {
		out <- evt
	}
}

// checkCompactionSummary rejects summaries that would damage the chat: empty,
// oversized, or failing to shrink a large context.
func checkCompactionSummary(summary string, beforeContextTokens, afterContextTokens int) error {
	switch {
	case summary == "":
		return fmt.Errorf("empty compaction summary")
	case len(summary) > compactionMaxBytes:
		return fmt.Errorf("compaction output exceeded %s", textutil.FormatBytes(compactionMaxBytes))
	case beforeContextTokens > compactionReductionCheckMinTokens && (afterContextTokens <= 0 || afterContextTokens >= beforeContextTokens):
		return fmt.Errorf("compaction did not reduce context (%d tokens before, %d after)", beforeContextTokens, afterContextTokens)
	}
	return nil
}

func firstKeptItemIDForCompactionCut(timeline []domain.TimelineItem, keepStart int) string {
	if keepStart < 0 || keepStart >= len(timeline) {
		return ""
	}
	return timeline[keepStart].ID
}

func compactionSegmentStartForNextCut(timeline []domain.TimelineItem, keepStart int) int {
	keepStart = max(0, min(keepStart, len(timeline)))
	segmentStart := 0
	for idx, item := range timeline[:keepStart] {
		compacted, ok := item.Content.(domain.Compaction)
		if !ok || strings.TrimSpace(compacted.Summary) == "" {
			continue
		}
		if !modelruntime.ValidCompactionBoundary(timeline[segmentStart:idx], compacted.FirstKeptItemID) {
			continue
		}
		segmentStart = idx + 1
	}
	return segmentStart
}

func compactionPromptProgressText(meta map[string]string) string {
	total, totalErr := strconv.Atoi(strings.TrimSpace(meta["total"]))
	processed, processedErr := strconv.Atoi(strings.TrimSpace(meta["processed"]))
	if totalErr == nil && processedErr == nil && total > 0 {
		percent := processed * 100 / total
		if percent < 0 {
			percent = 0
		}
		if percent > 100 {
			percent = 100
		}
		return fmt.Sprintf("Compaction pre-processing %d%%", percent)
	}
	return "Compaction pre-processing"
}

func (e *Engine) estimateCompactedTimelineContextTokens(session domain.Session, chat domain.Chat, timeline []domain.TimelineItem, compactionItem domain.TimelineItem, firstKeptItemID string, summary string) int {
	simulated := make([]domain.TimelineItem, 0, len(timeline)+1)
	simulated = append(simulated, timeline...)
	compactionItem.Content = domain.Compaction{Summary: summary, Status: "completed", FirstKeptItemID: firstKeptItemID}
	simulated = append(simulated, compactionItem)
	estimated, err := e.EstimateContextTokensForTimeline(session, chat, simulated)
	if err != nil || estimated <= 0 {
		return tokenestimate.Text(summary)
	}
	return estimated
}
