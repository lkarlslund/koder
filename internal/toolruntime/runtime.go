package toolruntime

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/attachment"
	"github.com/lkarlslund/koder/internal/browserapi"
	chatpkg "github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/chatinteraction"
	"github.com/lkarlslund/koder/internal/chatrole"
	"github.com/lkarlslund/koder/internal/debugsrv"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/execruntime"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/mcp"
	"github.com/lkarlslund/koder/internal/memory"
	"github.com/lkarlslund/koder/internal/offeredfile"
	"github.com/lkarlslund/koder/internal/permissionprofile"
	"github.com/lkarlslund/koder/internal/phonedevice"
	"github.com/lkarlslund/koder/internal/provider"
	sessionpkg "github.com/lkarlslund/koder/internal/session"
	"github.com/lkarlslund/koder/internal/settings"
	"github.com/lkarlslund/koder/internal/skills"
	"github.com/lkarlslund/koder/internal/tools"
	"github.com/lkarlslund/koder/internal/tools/chattool"
	"github.com/lkarlslund/koder/internal/tools/codesearchtool"
	"github.com/lkarlslund/koder/internal/tools/crontool"
	"github.com/lkarlslund/koder/internal/tools/phonetool"
	"github.com/lkarlslund/koder/internal/tools/sessiontool"
	"github.com/lkarlslund/koder/internal/tools/toolsearchtool"
	"github.com/lkarlslund/koder/internal/websearch"
)

type Runtime struct {
	memory           *memory.Store
	settings         *settings.Store
	debug            *debugsrv.Recorder
	sessions         *sessionpkg.Registry
	exec             *execruntime.Manager
	mcp              *mcp.Manager
	browser          browserapi.Service
	attachments      *attachment.Manager
	offeredFiles     *offeredfile.Manager
	managedSkillsDir string
	skillsMu         sync.RWMutex
	disabledSkills   []string
	skillCatalogMax  int
	voiceSessions    sessiontool.Control
	phoneDevice      phonedevice.Control
	cron             crontool.Control
	mcpPinsMu        sync.Mutex
	mcpPins          map[id.ID]pinnedMCPTools
}

type Config struct {
	Settings         *settings.Store
	Debug            *debugsrv.Recorder
	Sessions         *sessionpkg.Registry
	Exec             *execruntime.Manager
	MCP              *mcp.Manager
	Browser          browserapi.Service
	Attachments      *attachment.Manager
	OfferedFiles     *offeredfile.Manager
	ManagedSkillsDir string
	DisabledSkills   []string
	SkillCatalogMax  int
	VoiceSessions    sessiontool.Control
	PhoneDevice      phonedevice.Control
	Memory           *memory.Store
}

func New(cfg Config) *Runtime {
	exec := cfg.Exec
	if exec == nil {
		exec = execruntime.NewManager()
	}
	return &Runtime{
		settings:         cfg.Settings,
		debug:            cfg.Debug,
		sessions:         cfg.Sessions,
		exec:             exec,
		mcp:              cfg.MCP,
		browser:          cfg.Browser,
		attachments:      cfg.Attachments,
		offeredFiles:     cfg.OfferedFiles,
		managedSkillsDir: strings.TrimSpace(cfg.ManagedSkillsDir),
		disabledSkills:   append([]string(nil), cfg.DisabledSkills...),
		skillCatalogMax:  cfg.SkillCatalogMax,
		voiceSessions:    cfg.VoiceSessions,
		phoneDevice:      cfg.PhoneDevice,
		memory:           cfg.Memory,
	}
}

// Memory returns the notes the model keeps across chats.
func (r *Runtime) Memory() *memory.Store {
	if r == nil {
		return nil
	}
	return r.memory
}

func (r *Runtime) SetPhoneDeviceControl(control phonedevice.Control) {
	if r != nil {
		r.phoneDevice = control
	}
}

// SetCronControl gives chats the cron tool's scheduler.
func (r *Runtime) SetCronControl(control crontool.Control) {
	if r != nil {
		r.cron = control
	}
}

func (r *Runtime) SetVoiceSessionControl(control sessiontool.Control) {
	if r != nil {
		r.voiceSessions = control
	}
}

func (r *Runtime) UpdateSettings(store *settings.Store) {
	if r == nil {
		return
	}
	r.settings = store
}

// UpdateSkills changes process-wide skill catalog policy for subsequent tool
// snapshots without interrupting active chats.
func (r *Runtime) UpdateSkills(disabled []string, catalogMax int) {
	if r == nil {
		return
	}
	r.skillsMu.Lock()
	r.disabledSkills = append([]string(nil), disabled...)
	r.skillCatalogMax = catalogMax
	r.skillsMu.Unlock()
}

func (r *Runtime) ExecManager() *execruntime.Manager {
	if r == nil {
		return nil
	}
	return r.exec
}

func (r *Runtime) SetExecManager(manager *execruntime.Manager) {
	if r == nil || manager == nil {
		return
	}
	r.exec = manager
}

func (r *Runtime) ToolRuntime(ctx context.Context, rt *chatpkg.Chat) (tools.Runtime, error) {
	if rt == nil {
		return tools.Runtime{}, fmt.Errorf("chat runtime is required")
	}
	snapshot := rt.Snapshot()
	session := snapshot.Session
	chat := snapshot.Chat
	if session.ID != "" && r.sessions != nil {
		owner, err := r.sessions.Load(ctx, session.ID)
		if err != nil {
			return tools.Runtime{}, err
		}
		session = owner.Snapshot().Session
		rt.SetSession(session)
	}
	runtime := r.Runtime(session, chat)
	return runtime, nil
}

func (r *Runtime) Runtime(session domain.Session, chat domain.Chat) tools.Runtime {
	projectRoot := chat.WorkingDirectory(session)
	r.skillsMu.RLock()
	disabledSkills := append([]string(nil), r.disabledSkills...)
	skillCatalogMax := r.skillCatalogMax
	r.skillsMu.RUnlock()
	runtime := tools.Runtime{
		Workdir:               projectRoot,
		SessionID:             session.ID,
		SessionKind:           session.Kind,
		ChatID:                chat.ID,
		ChatProviderID:        chat.ProviderID,
		ChatModelID:           chat.ModelID,
		ChatRole:              chat.EffectiveWorkflowRole(),
		InteractionMode:       chatinteraction.Text,
		ActiveMilestoneKey:    chat.ActiveMilestoneKey,
		AssignedTaskBucketKey: chat.AssignedTaskBucketKey,
		AssignedTaskRef:       chat.AssignedTaskRef,
		Exec:                  r.exec,
		MCP:                   r.mcp,
		Browser:               r.browser,
		Attachments:           r.attachments,
		OfferedFiles:          r.offeredFiles,
		AllowedTools:          r.toolStates(session),
		ManagedSkillsDir:      r.managedSkillsDir,
		DisabledSkillPaths:    disabledSkills,
		SkillCatalogMaxChars:  skillCatalogMax,
		FileTracker:           codeIntelFileTracker{root: projectRoot},
		AccessSettings:        chat.WorktreeAccess(r.accessSettings(session)),
		OutputBudgetBytes:     r.outputBudgetBytes(chat),
		Memory:                r.memory,
	}
	if r.settings != nil {
		runtime.WebSearch = websearch.Backends(r.settings.Snapshot().Search)
	}
	runtime.AccessSettings = withSkillMounts(runtime.AccessSettings, projectRoot, skills.InspectWithOptions(projectRoot, runtime.SkillOptions()))
	if owner := r.loadedSession(session.ID); owner != nil {
		// Tools follow where the running turn came from, Web UI or phone.
		runtime.InteractionMode = chatinteraction.ModeForSource(owner.ActiveTurnSource(chat.ID))
		runtime.SessionControl = owner.PlanningForChat(chat)
		runtime.TaskControl = owner
		runtime.Services = chattool.RuntimeService(owner.ChatToolControl(chat.ID))
	}
	for key, service := range sessiontool.RuntimeService(r.voiceSessions) {
		if runtime.Services == nil {
			runtime.Services = map[string]any{}
		}
		runtime.Services[key] = service
	}
	for key, service := range crontool.RuntimeService(r.cron) {
		if runtime.Services == nil {
			runtime.Services = map[string]any{}
		}
		runtime.Services[key] = service
	}
	for key, service := range phonetool.RuntimeService(r.phoneDevice) {
		if runtime.Services == nil {
			runtime.Services = map[string]any{}
		}
		runtime.Services[key] = service
	}
	return runtime
}

// outputBudgetBytes sizes tool output from the chat model's context window
// and the chat's last measured usage.
func (r *Runtime) outputBudgetBytes(chat domain.Chat) int {
	if r.settings == nil {
		return 0
	}
	model, err := r.settings.Model(chat)
	if err != nil {
		return 0
	}
	used := 0
	if chat.ContextTokensKnown {
		used = chat.LastKnownContextTokens
	}
	return tools.OutputBudgetBytes(model.ContextWindow, used)
}

// withSkillMounts makes every skill folder readable, so tools can read a
// skill's references and run its scripts whatever the session's access
// settings. Folders the session can already read keep their access, so a
// project's own skills stay writable.
func withSkillMounts(settings accesssettings.Settings, projectRoot string, catalog skills.Catalog) accesssettings.Settings {
	dirs := make([]string, 0, len(catalog.Roots)+len(catalog.Items))
	for _, root := range catalog.Roots {
		if root.Exists {
			dirs = append(dirs, root.Path)
		}
	}
	// A skill folder may be a symlink to somewhere outside its root.
	for _, skill := range catalog.Items {
		dirs = append(dirs, skill.CanonicalDirectory)
	}
	settings.Mounts = slices.Clone(settings.Mounts)
	for _, dir := range dirs {
		if dir == "" || accesssettings.Allows(settings, accesssettings.Request{Kind: accesssettings.AccessRead, Path: dir, ProjectRoot: projectRoot}) == nil {
			continue
		}
		settings.Mounts = append(settings.Mounts, accesssettings.Mount{Path: dir, Mode: accesssettings.ModeReadOnly})
	}
	return settings
}

func (r *Runtime) Definitions(session domain.Session, chat domain.Chat) []provider.ToolDefinition {
	defs := tools.Definitions(r.Runtime(session, chat))
	if r == nil || r.mcp == nil {
		return defs
	}
	if r.toolEnabled(session, domain.ToolKindMCP) && chatrole.AllowsTool(chat.WorkflowRole, domain.ToolKindMCP) {
		local := defs
		key := mcpPinKey(local, r.mcp.ConfigFingerprint())
		if pinned, ok := r.pinnedMCP(chat.ID, key); ok {
			return append(slices.Clip(local), pinned...)
		}
		deferred := r.mcp.DeferredTools(local)
		mcpDefs := append(r.mcp.LoadedToolDefinitions(local), toolsearchtool.Definitions(deferred)...)
		// Keep them only once the servers have had their first chance to
		// connect; before that the list is still filling in.
		if r.mcp.Discovered() {
			r.pinMCP(chat.ID, key, mcpDefs)
		}
		defs = append(slices.Clip(local), mcpDefs...)
	}
	return defs
}

// ToolPermission applies the configured tool permissions, and the rules the
// user granted in this session, to one call.
func (r *Runtime) ToolPermission(_ context.Context, rt *chatpkg.Chat, req tools.Request) permissionprofile.Decision {
	allowed := permissionprofile.Decision{Mode: accesssettings.PermissionModeAllow}
	if r == nil || r.settings == nil || rt == nil {
		return allowed
	}
	if tool, ok := tools.Lookup(req.Tool); ok && tool.BypassesPermission() {
		return allowed
	}
	target := permissionprofile.ToolRequest{Tool: req.Tool, Target: tools.PermissionTarget(req)}
	if req.Tool == tools.MCP {
		target.ReadOnly = r.mcp.ToolReadOnly(req.Args["server"], req.Args["tool"])
	}
	return r.settings.Snapshot().ToolPermissions.Evaluate(rt.SessionRecord().PermissionRules, target)
}

func (r *Runtime) ToolExecutionStarted(_ context.Context, rt *chatpkg.Chat, req tools.Request) {
	if r == nil || rt == nil {
		return
	}
	snapshot := rt.Snapshot()
	r.recordLifecycle(snapshot.Session.ID, "tool_execution_started", req.ContextString(), toolLifecycleMeta(req))
}

func (r *Runtime) ToolExecutionFinished(_ context.Context, rt *chatpkg.Chat, req tools.Request) {
	if r == nil || rt == nil {
		return
	}
	snapshot := rt.Snapshot()
	r.recordLifecycle(snapshot.Session.ID, "tool_execution_finished", req.ContextString(), toolLifecycleMeta(req))
}

func (r *Runtime) ToolExecutionFailed(_ context.Context, rt *chatpkg.Chat, req tools.Request, err error) {
	if r == nil || rt == nil || err == nil {
		return
	}
	snapshot := rt.Snapshot()
	r.recordLifecycle(snapshot.Session.ID, "tool_execution_failed", err.Error(), toolLifecycleMeta(req))
}

func toolLifecycleMeta(req tools.Request) map[string]string {
	meta := map[string]string{"tool": req.Tool.String(), "tool_call_id": req.ToolCallID, "tool_identity": req.Identity()}
	if action := strings.TrimSpace(req.Args["action"]); action != "" {
		meta["action"] = action
	}
	return meta
}

func (r *Runtime) ApproveToolForTurn(ctx context.Context, rt *chatpkg.Chat, toolCallID string, rule *accesssettings.PermissionOverride, out chan<- domain.Event) (bool, error) {
	if rt == nil {
		return false, fmt.Errorf("chat runtime is required")
	}
	snapshot := rt.Snapshot()
	session := snapshot.Session
	if rule != nil {
		next := *rule
		next.Pattern = strings.TrimSpace(next.Pattern)
		if next.Pattern == "" {
			next.Pattern = "*"
		}
		if err := permissionprofile.Validate(next.Action); err != nil {
			return false, err
		}
		if r.sessions == nil {
			return false, fmt.Errorf("session registry is required")
		}
		owner, err := r.sessions.Load(ctx, session.ID)
		if err != nil {
			return false, err
		}
		session, err = owner.UpdateSession(ctx, func(session *domain.Session) {
			session.PermissionRules = sessionpkg.AppendPermissionRule(session.PermissionRules, next)
		})
		if err != nil {
			return false, err
		}
		rt.SetSession(session)
		if out != nil {
			out <- domain.Event{
				Kind: domain.EventKindStatus,
				Text: fmt.Sprintf("approved all %s requests matching %s for this session", next.Tool, next.Pattern),
				Meta: map[string]string{
					"permission_tool":    next.Tool,
					"permission_pattern": next.Pattern,
				},
			}
		}
	}
	chat := rt.Snapshot().Chat
	req, err := r.requestForToolCall(ctx, chat.ID, toolCallID)
	if err != nil {
		return false, err
	}
	rt.MarkApprovedOnce(req.ToolCallID)
	needsApproval, execErr := rt.RunToolCalls(ctx, []tools.Request{req}, out)
	if execErr != nil {
		return false, execErr
	}
	if needsApproval {
		return false, nil
	}
	// Other calls from the same reply may still wait for approval; the
	// model continues only once each one is answered.
	if rt.HasPendingApprovals() {
		if out != nil {
			out <- domain.Event{Kind: domain.EventKindApprovalAsk, Text: "Waiting for approval"}
		}
		return false, nil
	}
	if chatpkg.ShouldStop(ctx) {
		return false, context.Canceled
	}
	return true, nil
}

func (r *Runtime) DenyToolForTurn(ctx context.Context, rt *chatpkg.Chat, toolCallID string, out chan<- domain.Event) error {
	if rt == nil {
		return fmt.Errorf("chat runtime is required")
	}
	chat := rt.Snapshot().Chat
	req, err := r.requestForToolCall(ctx, chat.ID, toolCallID)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("%s denied", req.Tool)
	evt, err := rt.RecordToolDenied(ctx, req, text)
	if err != nil {
		return err
	}
	if out != nil {
		out <- evt
	}
	return nil
}

func (r *Runtime) ResumePendingToolsForTurn(ctx context.Context, rt *chatpkg.Chat, out chan<- domain.Event) (bool, error) {
	if rt == nil {
		return false, fmt.Errorf("chat runtime is required")
	}
	calls, err := pendingExecutableToolCallsForTurn(ctx, rt)
	if err != nil || len(calls) == 0 {
		return false, err
	}
	needsApproval, err := rt.RunToolCalls(ctx, calls, out)
	if err != nil {
		return false, err
	}
	if needsApproval || chatpkg.ShouldStop(ctx) {
		return false, nil
	}
	return true, nil
}

func (r *Runtime) PendingExecutableToolCalls(ctx context.Context, chatID id.ID) ([]tools.Request, error) {
	if chatID == "" {
		return nil, nil
	}
	chatRecord, err := r.chatByID(ctx, chatID)
	if err != nil {
		return nil, err
	}
	rt, err := r.chatOwner(ctx, chatRecord.SessionID, chatID)
	if err != nil {
		return nil, err
	}
	return pendingExecutableToolCallsForTurn(ctx, rt)
}

func (r *Runtime) requestForToolCall(ctx context.Context, chatID id.ID, toolCallID string) (tools.Request, error) {
	toolCallID = strings.TrimSpace(toolCallID)
	if chatID == "" {
		return tools.Request{}, fmt.Errorf("chat id is required")
	}
	if toolCallID == "" {
		return tools.Request{}, fmt.Errorf("tool call id is required")
	}
	chatRecord, err := r.chatByID(ctx, chatID)
	if err != nil {
		return tools.Request{}, err
	}
	rt, err := r.chatOwner(ctx, chatRecord.SessionID, chatID)
	if err != nil {
		return tools.Request{}, err
	}
	call, err := rt.RequestForToolCall(ctx, toolCallID)
	if err != nil {
		return tools.Request{}, err
	}
	return requestFromPersistedToolCall(call)
}

// requestFromPersistedToolCall upgrades queued calls created before descriptions
// became required. New provider calls still use the strict tool normalizer.
func requestFromPersistedToolCall(call domain.ToolCall) (tools.Request, error) {
	args := maps.Clone(call.Args)
	if call.Tool == tools.ExecCommand && strings.TrimSpace(args["description"]) == "" {
		if args == nil {
			args = make(map[string]string)
		}
		args["description"] = strings.TrimSpace(args["comment"])
		if args["description"] == "" {
			args["description"] = "Run previously queued command"
		}
		delete(args, "comment")
	}
	return tools.Normalize(tools.Request{
		Tool:       call.Tool,
		ToolCallID: string(call.ToolCallID),
		Args:       args,
	})
}

func pendingExecutableToolCallsForTurn(ctx context.Context, rt *chatpkg.Chat) ([]tools.Request, error) {
	calls, err := rt.PendingExecutableToolCalls(ctx)
	if err != nil {
		return nil, err
	}
	requests := make([]tools.Request, 0, len(calls))
	for _, call := range calls {
		req, err := requestFromPersistedToolCall(call)
		if err != nil {
			return nil, err
		}
		requests = append(requests, req)
	}
	return requests, nil
}

func (r *Runtime) chatOwner(ctx context.Context, sessionID, chatID id.ID) (*chatpkg.Chat, error) {
	if r == nil || r.sessions == nil {
		return nil, fmt.Errorf("session registry is required")
	}
	return r.sessions.Chat(ctx, sessionID, chatID)
}

func (r *Runtime) chatByID(ctx context.Context, chatID id.ID) (domain.Chat, error) {
	if r == nil || r.sessions == nil {
		return domain.Chat{}, fmt.Errorf("session registry is required")
	}
	return r.sessions.ChatByID(ctx, chatID)
}

func (r *Runtime) loadedSession(sessionID id.ID) *sessionpkg.Session {
	if r == nil || r.sessions == nil || sessionID == "" {
		return nil
	}
	for _, owner := range r.sessions.Loaded() {
		if owner != nil && owner.Snapshot().Session.ID == sessionID {
			return owner
		}
	}
	return nil
}

func (r *Runtime) recordLifecycle(sessionID id.ID, kind, text string, meta map[string]string) {
	if r == nil || r.debug == nil {
		return
	}
	r.debug.RecordLifecycle(sessionID, kind, text, meta)
}

type codeIntelFileTracker struct {
	root string
}

func (t codeIntelFileTracker) TouchFile(ctx context.Context, path, content string) {
	if strings.TrimSpace(t.root) == "" || strings.TrimSpace(path) == "" {
		return
	}
	_ = codesearchtool.TouchFile(ctx, t.root, path, content)
}

func sessionProjectRoot(session domain.Session) string {
	return strings.TrimSpace(session.ProjectRoot)
}

func (r *Runtime) accessSettings(session domain.Session) accesssettings.Settings {
	if r == nil || r.settings == nil {
		return accesssettings.Normalize(session.AccessSettings)
	}
	return r.settings.Access(session)
}

func (r *Runtime) toolEnabled(session domain.Session, kind domain.ToolKind) bool {
	if r == nil || r.settings == nil {
		return true
	}
	enabled, ok := r.settings.Tools(session).Enabled[kind]
	if !ok {
		return true
	}
	return enabled
}

func (r *Runtime) toolStates(session domain.Session) map[domain.ToolKind]bool {
	registered := tools.RegisteredIDs()
	out := make(map[domain.ToolKind]bool, len(registered))
	global := settings.ToolSettings{}
	if r != nil && r.settings != nil {
		global = r.settings.Tools(session)
	}
	for _, kind := range registered {
		enabled, ok := global.Enabled[kind]
		if !ok {
			enabled = true
		}
		out[kind] = enabled
	}
	return out
}
