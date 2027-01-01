package app

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/agent"
	"github.com/lkarlslund/koder/internal/attachment"
	"github.com/lkarlslund/koder/internal/browserapi"
	"github.com/lkarlslund/koder/internal/browserext"
	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/cron"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/execruntime"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/modeloverlay"
	"github.com/lkarlslund/koder/internal/offeredfile"
	"github.com/lkarlslund/koder/internal/permissionprofile"
	"github.com/lkarlslund/koder/internal/phonedevice"
	"github.com/lkarlslund/koder/internal/planning"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/reference"
	sessionpkg "github.com/lkarlslund/koder/internal/session"
	"github.com/lkarlslund/koder/internal/skills"
	"github.com/lkarlslund/koder/internal/tools"
	"github.com/lkarlslund/koder/internal/tools/chattool"
	"github.com/lkarlslund/koder/internal/version"
	workspacepkg "github.com/lkarlslund/koder/internal/workspace"
)

// StartupMode selects the initial session behavior for browser app UI.
type StartupMode int

const (
	StartupModeNew StartupMode = iota
)

const defaultWorkspaceRefreshMinInterval = 10 * time.Second

// Event is a browser app pushed UI update.
type Event struct {
	Seq     uint64 `json:"seq"`
	Type    string `json:"type"`
	Payload any    `json:"payload"`
}

// State is the browser app UI snapshot consumed by browser clients.
type State struct {
	Session        domain.Session             `json:"session"`
	Sessions       []domain.Session           `json:"sessions"`
	QuickChats     []domain.Session           `json:"quick_chats"`
	Chats          []domain.Chat              `json:"chats"`
	ChatStatuses   []ChatSidebarStatus        `json:"chat_statuses"`
	ActiveChatID   id.ID                      `json:"active_chat_id"`
	Access         AccessState                `json:"access"`
	Snapshot       chat.Snapshot              `json:"snapshot"`
	Snapshots      map[id.ID]chat.Snapshot    `json:"snapshots"`
	Milestones     planning.Plan              `json:"milestones"`
	Tasks          []planning.Task            `json:"tasks"`
	TasksByKey     map[string][]planning.Task `json:"tasks_by_milestone"`
	Workspace      workspacepkg.Status        `json:"workspace_status"`
	ContextWindow  int                        `json:"context_window"`
	ModelInfo      ModelInfo                  `json:"model_info"`
	Theme          string                     `json:"theme"`
	TTS            TTSPreferences             `json:"tts"`
	ProjectRoot    string                     `json:"project_root"`
	Build          version.Info               `json:"build"`
	RestartNeeded  bool                       `json:"restart_needed"`
	RestartBuild   RestartBuildInfo           `json:"restart_build,omitempty"`
	SettingsHealth SettingsHealth             `json:"settings_health"`
	// ScheduledJobs counts cron jobs per session and chat, so the session
	// and chat lists can show which ones will run on their own.
	ScheduledJobs cron.Counts `json:"scheduled_jobs"`
	// RunningProcesses counts running exec processes per session and chat.
	RunningProcesses execruntime.Counts `json:"running_processes"`
	Error            string             `json:"error,omitempty"`
}

// Selection identifies the browser client's selected session/chat.
type Selection struct {
	SessionID id.ID
	ChatID    id.ID
}

// ModelUnavailableError tells interactive clients that the selected chat can
// be recovered by choosing another model. It is intentionally transport-neutral.
type ModelUnavailableError struct {
	ProviderID string
	ModelID    string
}

func (e *ModelUnavailableError) Error() string {
	return fmt.Sprintf("The model %s/%s used by this chat is no longer available. Choose another model to continue.", e.ProviderID, e.ModelID)
}

func (e *ModelUnavailableError) ClientErrorCode() string { return "model_unavailable" }

// RestartBuildInfo describes the already-built binary waiting for a process restart.
type RestartBuildInfo struct {
	Version   string `json:"version,omitempty"`
	Commit    string `json:"commit,omitempty"`
	Dirty     string `json:"dirty,omitempty"`
	BuildTime string `json:"build_time,omitempty"`
	BuildID   string `json:"build_id,omitempty"`
}

// ChatSidebarStatus is the browser app run state for one chat in the sidebar.
type ChatSidebarStatus struct {
	ChatID           id.ID  `json:"chat_id"`
	Status           string `json:"status"`
	Busy             bool   `json:"busy"`
	QueuedInputs     int    `json:"queued_inputs,omitempty"`
	PendingApprovals int    `json:"pending_approvals,omitempty"`
	PendingUserInput int    `json:"pending_user_input,omitempty"`
	StatusText       string `json:"status_text,omitempty"`
	LastError        string `json:"last_error,omitempty"`
}

// ModelOption is a selectable provider/model pair exposed to web clients.
type ModelOption struct {
	ProviderID             string        `json:"provider_id"`
	ProviderLabel          string        `json:"provider_label"`
	ModelID                string        `json:"model_id"`
	SourceProviderID       string        `json:"source_provider_id,omitempty"`
	SourceModelID          string        `json:"source_model_id,omitempty"`
	OwnedBy                string        `json:"owned_by,omitempty"`
	ContextWindow          int           `json:"context_window,omitempty"`
	MaxContextWindow       int           `json:"max_context_window,omitempty"`
	MaxOutputTokens        int           `json:"max_output_tokens,omitempty"`
	MetadataSource         string        `json:"metadata_source,omitempty"`
	SupportsChat           bool          `json:"supports_chat"`
	SupportsSTT            bool          `json:"supports_stt"`
	SupportsTTS            bool          `json:"supports_tts"`
	SupportsDecisions      bool          `json:"supports_decisions"`
	SupportsTools          bool          `json:"supports_tools"`
	SupportsImages         bool          `json:"supports_images"`
	SupportsPDFs           bool          `json:"supports_pdfs"`
	SupportsJSON           bool          `json:"supports_json"`
	SupportsReasoning      bool          `json:"supports_reasoning"`
	ReasoningEfforts       []string      `json:"reasoning_efforts,omitempty"`
	DefaultReasoningEffort string        `json:"default_reasoning_effort,omitempty"`
	CapabilitiesKnown      bool          `json:"capabilities_known"`
	CapabilitySource       string        `json:"capability_source,omitempty"`
	Detected               bool          `json:"detected"`
	Custom                 bool          `json:"custom"`
	BackingDetected        bool          `json:"backing_detected"`
	Editable               bool          `json:"editable"`
	Current                bool          `json:"current"`
	Default                bool          `json:"default"`
	Health                 RuntimeHealth `json:"health"`
}

// RuntimeHealth is provider-owned ephemeral process state.
type RuntimeHealth = provider.RuntimeHealth

// ModelInfo describes the active model capabilities shown by web clients.
type ModelInfo struct {
	ProviderID string `json:"provider_id"`
	// ProviderLabel is the provider's name. ShowProvider says whether to
	// show it next to the model: only when several providers are enabled.
	ProviderLabel     string `json:"provider_label,omitempty"`
	ShowProvider      bool   `json:"show_provider,omitempty"`
	ModelID           string `json:"model_id"`
	FollowsDefault    bool   `json:"follows_default,omitempty"`
	SourceProviderID  string `json:"source_provider_id,omitempty"`
	SourceModelID     string `json:"source_model_id,omitempty"`
	BackingDetected   bool   `json:"backing_detected"`
	ContextWindow     int    `json:"context_window"`
	MaxContextWindow  int    `json:"max_context_window,omitempty"`
	MaxOutputTokens   int    `json:"max_output_tokens,omitempty"`
	MetadataSource    string `json:"metadata_source,omitempty"`
	SupportsChat      bool   `json:"supports_chat"`
	SupportsSTT       bool   `json:"supports_stt"`
	SupportsTTS       bool   `json:"supports_tts"`
	SupportsDecisions bool   `json:"supports_decisions"`
	SupportsTools     bool   `json:"supports_tools"`
	SupportsImages    bool   `json:"supports_images"`
	SupportsPDFs      bool   `json:"supports_pdfs"`
	CapabilitiesKnown bool   `json:"capabilities_known"`
	CapabilitySource  string `json:"capability_source,omitempty"`
}

// TTSSpeech is synthesized audio returned for browser playback.
type TTSSpeech struct {
	ProviderID  string `json:"provider_id"`
	ModelID     string `json:"model_id"`
	ContentType string `json:"content_type"`
	Audio       []byte `json:"audio"`
}

// AccessState describes the active session sandbox access settings.
type AccessState struct {
	Settings     accesssettings.Settings `json:"settings"`
	Presets      []accesssettings.Preset `json:"presets"`
	GlobalMounts []accesssettings.Mount  `json:"global_mounts"`
}

// ProviderState describes the configured providers.
type ProviderState struct {
	DefaultProvider string                   `json:"default_provider"`
	DefaultModel    string                   `json:"default_model"`
	Providers       []ProviderConfigItem     `json:"providers"`
	Drafts          map[string]ProviderDraft `json:"drafts"`
}

// ProviderConfigItem is one configured provider row.
type ProviderConfigItem struct {
	ID                      string        `json:"id"`
	Name                    string        `json:"name"`
	BaseURL                 string        `json:"base_url"`
	Disabled                bool          `json:"disabled"`
	Default                 bool          `json:"default"`
	PromptProgressMode      string        `json:"prompt_progress_mode"`
	PromptProgressProbed    bool          `json:"prompt_progress_probed"`
	PromptProgressSupported bool          `json:"prompt_progress_supported"`
	PromptProgressCheckedAt *time.Time    `json:"prompt_progress_checked_at,omitempty"`
	Health                  RuntimeHealth `json:"health"`
}

// ProviderDraft is the JSON-friendly provider edit shape used by web clients.
type ProviderDraft struct {
	OriginalProviderID      string            `json:"original_provider_id"`
	ProviderID              string            `json:"provider_id"`
	Name                    string            `json:"name"`
	BaseURL                 string            `json:"base_url"`
	Transport               string            `json:"transport"`
	APIKey                  string            `json:"api_key"`
	APIKeyEnv               string            `json:"api_key_env"`
	Model                   string            `json:"model"`
	Stream                  bool              `json:"stream"`
	Timeout                 string            `json:"timeout"`
	Disabled                bool              `json:"disabled"`
	Headers                 map[string]string `json:"headers"`
	PromptProgressMode      string            `json:"prompt_progress_mode"`
	PromptProgressProbed    bool              `json:"prompt_progress_probed"`
	PromptProgressSupported bool              `json:"prompt_progress_supported"`
	PromptProgressCheckedAt *time.Time        `json:"prompt_progress_checked_at,omitempty"`
}

// ProviderProbeResult reports a provider test outcome.
type ProviderProbeResult struct {
	// AuthRequired reports that the server rejected the request for missing
	// or invalid credentials; Error carries the server's message.
	AuthRequired bool   `json:"auth_required,omitempty"`
	Error        string `json:"error,omitempty"`
	BaseURL      string `json:"base_url,omitempty"`
	// SuggestedID and SuggestedName name a new custom provider after what
	// detection found.
	SuggestedID             string               `json:"suggested_id,omitempty"`
	SuggestedName           string               `json:"suggested_name,omitempty"`
	Features                []string             `json:"features,omitempty"`
	ModelDetails            []ProviderProbeModel `json:"model_details,omitempty"`
	ModelCount              int                  `json:"model_count"`
	Models                  []string             `json:"models"`
	Capabilities            []string             `json:"capabilities"`
	MaxContextWindow        int                  `json:"max_context_window,omitempty"`
	SelectedModel           string               `json:"selected_model"`
	PromptProgressProbed    bool                 `json:"prompt_progress_probed"`
	PromptProgressSupported bool                 `json:"prompt_progress_supported"`
	PromptProgressCheckedAt *time.Time           `json:"prompt_progress_checked_at,omitempty"`
}

// ProviderProbeModel is one model a provider test found, with its kinds.
type ProviderProbeModel struct {
	ID            string   `json:"id"`
	Kinds         []string `json:"kinds"`
	ContextWindow int      `json:"context_window,omitempty"`
}

type ModelConfigPreference struct {
	OriginalProviderID string                `json:"original_provider_id"`
	OriginalModelID    string                `json:"original_model_id"`
	ProviderID         string                `json:"provider_id"`
	ModelID            string                `json:"model_id"`
	SourceProviderID   string                `json:"source_provider_id,omitempty"`
	SourceModelID      string                `json:"source_model_id,omitempty"`
	Custom             bool                  `json:"custom"`
	Editable           bool                  `json:"editable"`
	BackingDetected    bool                  `json:"backing_detected"`
	ContextWindow      int                   `json:"context_window"`
	ModelPreset        string                `json:"model_preset"`
	Options            map[string]any        `json:"model_options,omitempty"`
	ResolvedOverlay    modeloverlay.Resolved `json:"resolved_overlay"`
	ModelOverlays      *modeloverlay.Catalog `json:"model_overlays,omitempty"`
	ExtraBody          map[string]any        `json:"extra_body,omitempty"`
	Temperature        *float64              `json:"temperature,omitempty"`
	TopP               *float64              `json:"top_p,omitempty"`
	MinP               *float64              `json:"min_p,omitempty"`
	TopK               int                   `json:"top_k,omitempty"`
	RepeatPenalty      *float64              `json:"repeat_penalty,omitempty"`
	ThinkingMode       string                `json:"thinking_mode"`
	ThinkingBudget     int                   `json:"thinking_budget,omitempty"`
	ReasoningEffort    string                `json:"reasoning_effort,omitempty"`
}

// PreferencesState is the complete settings payload exposed to browser clients.
type PreferencesState struct {
	General        GeneralPreferences       `json:"general"`
	UI             BrowserPreferences       `json:"ui"`
	Compaction     CompactionPreferences    `json:"compaction"`
	Thinking       ThinkingPreferences      `json:"thinking"`
	Prompts        []PromptPreference       `json:"prompts"`
	Providers      ProviderState            `json:"providers"`
	Models         []ModelOption            `json:"models"`
	ModelConfigs   []ModelConfigPreference  `json:"model_configs"`
	ModelOverlays  modeloverlay.Catalog     `json:"model_overlays"`
	MCPServers     []MCPServerPreference    `json:"mcp_servers"`
	MCPRuntime     []MCPRuntimeState        `json:"mcp_runtime"`
	Access         AccessPreferences        `json:"access"`
	ToolDefaults   []ToolDefaultPreference  `json:"tool_defaults"`
	Skills         SkillsPreferences        `json:"skills"`
	Browser        NativeBrowserPreferences `json:"browser"`
	BrowserRuntime browserapi.Status        `json:"browser_runtime"`
	Codex          CodexPreferences         `json:"codex"`
	Claude         ClaudePreferences        `json:"claude"`
	Search         SearchPreferences        `json:"search"`
	Health         SettingsHealth           `json:"health"`
	RestartKeys    []string                 `json:"restart_keys,omitempty"`

	// ToolPermissions is nil from clients that predate it; saving then keeps
	// the configured permissions.
	ToolPermissions *ToolPermissionPreferences `json:"tool_permissions,omitempty"`
}

type SkillsPreferences struct {
	Items           []SkillPreference     `json:"items"`
	Roots           []SkillRootPreference `json:"roots"`
	DisabledPaths   []string              `json:"disabled_paths"`
	CatalogMaxChars int                   `json:"catalog_max_chars"`
}

type SkillPreference struct {
	Name               string            `json:"name"`
	DisplayName        string            `json:"display_name"`
	Description        string            `json:"description"`
	ShortDescription   string            `json:"short_description"`
	License            string            `json:"license,omitempty"`
	Compatibility      string            `json:"compatibility,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	Path               string            `json:"path"`
	CanonicalPath      string            `json:"canonical_path"`
	Directory          string            `json:"directory"`
	CanonicalDirectory string            `json:"canonical_directory"`
	Scope              string            `json:"scope"`
	Enabled            bool              `json:"enabled"`
	Valid              bool              `json:"valid"`
	Effective          bool              `json:"effective"`
	ShadowedBy         string            `json:"shadowed_by,omitempty"`
	Error              string            `json:"error,omitempty"`
	Warnings           []string          `json:"warnings,omitempty"`
	Logo               string            `json:"logo,omitempty"`
	LogoDataURL        string            `json:"logo_data_url,omitempty"`
	BrandColor         string            `json:"brand_color,omitempty"`
}

type SkillRootPreference struct {
	Path   string `json:"path"`
	Scope  string `json:"scope"`
	Exists bool   `json:"exists"`
}

type SkillInspection struct {
	Skill   SkillPreference `json:"skill"`
	Content string          `json:"content"`
	Files   []SkillFile     `json:"files"`
}

type SkillFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// SettingsHealth summarizes configuration and runtime problems that need a
// user's attention. Area identifies the settings page; Target identifies the
// capability within a combined page such as Models or Tools.
type SettingsHealth struct {
	IssueCount int             `json:"issue_count"`
	NeedsSetup bool            `json:"needs_setup"`
	Issues     []SettingsIssue `json:"issues"`
}

type SettingsIssue struct {
	Area     string `json:"area"`
	Target   string `json:"target,omitempty"`
	Source   string `json:"source,omitempty"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// NativeBrowserChrome configures Koder's own sandboxed Chrome.
type NativeBrowserChrome struct {
	Enabled    bool   `json:"enabled"`
	Executable string `json:"executable"`
	Headed     bool   `json:"headed"`
}

// NativeBrowserUserChrome configures attaching to the user's running Chrome.
type NativeBrowserUserChrome struct {
	Enabled bool   `json:"enabled"`
	Attach  string `json:"attach"`
}

// NativeBrowserObscura configures the Obscura engine Koder starts.
type NativeBrowserObscura struct {
	Enabled    bool   `json:"enabled"`
	Executable string `json:"executable"`
	Stealth    bool   `json:"stealth"`
}

type NativeBrowserPreferences struct {
	// Chrome, UserChrome and Obscura each turn one browser engine on or off.
	// When Engines is set they replace the single-Chrome fields below.
	Engines    bool                    `json:"engines"`
	Chrome     NativeBrowserChrome     `json:"chrome"`
	UserChrome NativeBrowserUserChrome `json:"user_chrome"`
	Obscura    NativeBrowserObscura    `json:"obscura"`

	Enabled    bool   `json:"enabled"`
	Executable string `json:"executable"`
	// Attach is "" for Koder's own Chrome, "auto" to find the user's running
	// Chrome, or the DevTools address of a running Chrome.
	Attach                 string `json:"attach"`
	Headed                 bool   `json:"headed"`
	OperationTimeout       int    `json:"operation_timeout_seconds"`
	MaxTabsPerChat         int    `json:"max_tabs_per_chat"`
	MaxTabsGlobal          int    `json:"max_tabs_global"`
	TaskEngine             string `json:"task_engine"`
	TaskDecisionProviderID string `json:"task_decision_provider_id"`
	TaskDecisionModelID    string `json:"task_decision_model_id"`
	TaskMaxSteps           int    `json:"task_max_steps"`
}

type CodexPreferences struct {
	Configured bool   `json:"configured"`
	Enabled    bool   `json:"enabled"`
	Executable string `json:"executable"`
	Home       string `json:"home"`
}

type ClaudePreferences struct {
	Configured bool   `json:"configured"`
	Enabled    bool   `json:"enabled"`
	Executable string `json:"executable"`
	ConfigDir  string `json:"config_dir"`
}

// GeneralPreferences contains global non-provider settings.
type GeneralPreferences struct {
	DefaultProvider      string `json:"default_provider"`
	DefaultModel         string `json:"default_model"`
	FollowForNewSessions bool   `json:"follow_default_for_new_sessions"`
	FollowForNewChats    bool   `json:"follow_default_for_new_chats"`
	MaxToolLoopSteps     int    `json:"max_tool_loop_steps"`
	MaxChildChats        int    `json:"max_child_chats"`
}

// BrowserPreferences contains browser behavior settings persisted in config.
type BrowserPreferences struct {
	Theme        string         `json:"theme"`
	AutoContinue bool           `json:"auto_continue"`
	TTS          TTSPreferences `json:"tts"`
}

type TTSPreferences struct {
	Enabled        bool    `json:"enabled"`
	ProviderID     string  `json:"provider_id"`
	ModelID        string  `json:"model_id"`
	Voice          string  `json:"voice"`
	ResponseFormat string  `json:"response_format"`
	Speed          float64 `json:"speed"`
	PCMSampleRate  int     `json:"pcm_sample_rate"`
}

// CompactionPreferences contains global compaction controls.
type CompactionPreferences struct {
	AutoCompactAt        int    `json:"auto_compact_at"`
	KeepToolCalls        int    `json:"keep_tool_calls"`
	ProviderID           string `json:"provider_id"`
	ModelID              string `json:"model_id"`
	UseChatModel         bool   `json:"use_chat_model"`
	CurrentSelectionText string `json:"current_selection_text"`
}

type ThinkingPreferences struct {
	CavemanEnabled       bool   `json:"caveman_enabled"`
	ProviderID           string `json:"provider_id"`
	ModelID              string `json:"model_id"`
	UseChatModel         bool   `json:"use_chat_model"`
	CavemanPrompt        string `json:"caveman_prompt"`
	CavemanMinTokens     int    `json:"caveman_min_tokens"`
	CurrentSelectionText string `json:"current_selection_text"`
}

// PromptPreference is one editable managed prompt file.
type PromptPreference struct {
	Name    string `json:"name"`
	Target  string `json:"target"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

// MCPServerPreference is one editable MCP server config row.
type MCPServerPreference struct {
	ID                   string            `json:"id"`
	Name                 string            `json:"name"`
	URL                  string            `json:"url"`
	Headers              map[string]string `json:"headers"`
	Disabled             bool              `json:"disabled"`
	StartupTimeout       string            `json:"startup_timeout"`
	RequestTimeout       string            `json:"request_timeout"`
	DisableStandaloneSSE bool              `json:"disable_standalone_sse"`
	BearerToken          string            `json:"bearer_token"`
	BearerTokenEnv       string            `json:"bearer_token_env"`
	AlwaysLoad           bool              `json:"always_load"`
}

// MCPServerDraft is the editable MCP server shape used by test and save RPCs.
type MCPServerDraft struct {
	OriginalID           string            `json:"original_id"`
	ID                   string            `json:"id"`
	Name                 string            `json:"name"`
	URL                  string            `json:"url"`
	Headers              map[string]string `json:"headers"`
	Disabled             bool              `json:"disabled"`
	StartupTimeout       string            `json:"startup_timeout"`
	RequestTimeout       string            `json:"request_timeout"`
	DisableStandaloneSSE bool              `json:"disable_standalone_sse"`
	BearerToken          string            `json:"bearer_token"`
	BearerTokenEnv       string            `json:"bearer_token_env"`
	AlwaysLoad           bool              `json:"always_load"`
}

// MCPRuntimeState is read-only process state from the MCP manager.
type MCPRuntimeState struct {
	ID                    string `json:"id"`
	Status                string `json:"status"`
	LastError             string `json:"last_error,omitempty"`
	SessionID             string `json:"session_id,omitempty"`
	ToolCount             int    `json:"tool_count"`
	ResourceCount         int    `json:"resource_count"`
	ResourceTemplateCount int    `json:"resource_template_count"`
	PromptCount           int    `json:"prompt_count"`
}

// ToolPermissionPreferences is the tool permission tree, with the MCP
// functions the editor offers as rule targets.
type ToolPermissionPreferences struct {
	Policy       permissionprofile.ToolPolicy `json:"policy"`
	MCPFunctions []MCPFunctionOption          `json:"mcp_functions"`
	// ActionTools lists the native tools with actions, such as browser, so a
	// rule can name one action: the rule's pattern is matched against it.
	ActionTools []ActionToolOption `json:"action_tools"`
}

// ActionToolOption is a native tool and the actions it offers.
type ActionToolOption struct {
	Tool    domain.ToolKind `json:"tool"`
	Label   string          `json:"label"`
	Actions []string        `json:"actions"`
}

// MCPFunctionOption is one function a connected MCP server offers.
type MCPFunctionOption struct {
	Server   string `json:"server"`
	Name     string `json:"name"`
	Title    string `json:"title,omitempty"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// AccessPreferences is the default sandbox access settings for new sessions.
type AccessPreferences struct {
	Settings     accesssettings.Settings `json:"settings"`
	Presets      []accesssettings.Preset `json:"presets"`
	GlobalMounts []accesssettings.Mount  `json:"global_mounts"`
}

// ToolDefaultPreference is one default per-session tool enabled toggle.
type ToolDefaultPreference struct {
	Tool       domain.ToolKind `json:"tool"`
	Enabled    bool            `json:"enabled"`
	Label      string          `json:"label,omitempty"`
	Group      string          `json:"group,omitempty"`
	GroupLabel string          `json:"group_label,omitempty"`
}

// ComposerCompletions describes completion candidates for composer trigger tokens.
type ComposerCompletions struct {
	Kind  string                   `json:"kind"`
	Query string                   `json:"query"`
	Start int                      `json:"start"`
	End   int                      `json:"end"`
	Items []ComposerCompletionItem `json:"items"`
}

// ComposerCompletionItem is one insertable composer completion.
type ComposerCompletionItem struct {
	Label       string `json:"label"`
	InsertText  string `json:"insert_text"`
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Path        string `json:"path,omitempty"`
}

// SessionState describes workspace-scoped sessions.
type SessionState struct {
	ProjectRoot   string           `json:"project_root"`
	Sessions      []domain.Session `json:"sessions"`
	QuickChats    []domain.Session `json:"quick_chats"`
	ScheduledJobs cron.Counts      `json:"scheduled_jobs"`
	// RunningProcesses counts running exec processes per session and chat.
	RunningProcesses execruntime.Counts `json:"running_processes"`
}

type ChatBackendState struct {
	ID                 domain.ChatBackend       `json:"id"`
	Label              string                   `json:"label"`
	Available          bool                     `json:"available"`
	Detail             string                   `json:"detail,omitempty"`
	Models             []ChatBackendModelOption `json:"models,omitempty"`
	PermissionProfiles []ChatPermissionOption   `json:"permission_profiles,omitempty"`
	AdditionalTools    []ChatCreationToolOption `json:"additional_tools,omitempty"`
}

type ChatPermissionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type ChatCreationToolOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type ChatBackendModelOption struct {
	ProviderID             string   `json:"provider_id,omitempty"`
	ID                     string   `json:"id"`
	Name                   string   `json:"name"`
	Description            string   `json:"description,omitempty"`
	DefaultReasoningEffort string   `json:"default_reasoning_effort,omitempty"`
	ReasoningEfforts       []string `json:"reasoning_efforts,omitempty"`
	InputModalities        []string `json:"input_modalities,omitempty"`
	Default                bool     `json:"default,omitempty"`
}

// Controller owns process-wide configuration and session runtimes.
type Controller struct {
	cfg   config.Config
	agent *agent.Engine

	shutdownMu                  sync.Mutex
	mu                          sync.RWMutex
	projectRoot                 string
	workspaceSnapshot           func(context.Context, string) (workspacepkg.SnapshotResult, error)
	workspaceRefreshMinInterval time.Duration
	theme                       string
	lastErr                     string
	restartNeeded               bool
	restartBuild                RestartBuildInfo
	providerHealth              *provider.HealthTracker

	subMu   sync.Mutex
	nextSub int
	nextSeq uint64
	subs    map[int]chan Event
	phone   *phonedevice.Hub
}

// New constructs a browser app controller.
func New(cfg config.Config, engine *agent.Engine) *Controller {
	phone := &phonedevice.Hub{}
	health := provider.NewHealthTracker()
	if engine != nil && engine.ProviderHealthTracker() != nil {
		health = engine.ProviderHealthTracker()
	}
	controller := &Controller{
		cfg:                         cfg,
		agent:                       engine,
		theme:                       normalizeTheme(cfg.UI.Theme),
		subs:                        map[int]chan Event{},
		workspaceSnapshot:           workspacepkg.Snapshot,
		workspaceRefreshMinInterval: defaultWorkspaceRefreshMinInterval,
		phone:                       phone,
		providerHealth:              health,
	}
	if engine != nil {
		engine.SetVoiceSessionControl(controller)
		engine.SetPhoneDeviceControl(phone)
	}
	return controller
}

// PhoneDeviceHub returns the process-owned provider used by the authenticated
// Android sidecar and voice-only phone tool.
func (c *Controller) PhoneDeviceHub() *phonedevice.Hub {
	if c == nil {
		return nil
	}
	return c.phone
}

// ChatBackends reports runtime availability and models for chat creation.
func (c *Controller) ChatBackends(ctx context.Context) []ChatBackendState {
	permissions := c.chatPermissionOptions()
	koder := ChatBackendState{ID: domain.ChatBackendKoder, Label: "Koder", Available: c != nil && c.agent != nil, PermissionProfiles: permissions}
	if c != nil {
		c.mu.RLock()
		cfg := c.cfg
		c.mu.RUnlock()
		if models, err := c.discoverModelOptions(ctx, cfg, "", ""); err != nil {
			koder.Detail = "Model discovery: " + err.Error()
		} else {
			for _, model := range selectableChatModelOptions(models) {
				inputModalities := []string{"text"}
				if model.SupportsImages {
					inputModalities = append(inputModalities, "image")
				}
				koder.Models = append(koder.Models, ChatBackendModelOption{
					ProviderID: model.ProviderID, ID: model.ModelID,
					Name: modelOptionName(cfg, model.ProviderLabel, model.ModelID), Default: model.Default,
					DefaultReasoningEffort: model.DefaultReasoningEffort,
					ReasoningEfforts:       append([]string(nil), model.ReasoningEfforts...),
					InputModalities:        inputModalities,
				})
			}
			slices.SortStableFunc(koder.Models, func(a, b ChatBackendModelOption) int {
				if a.Default != b.Default {
					if a.Default {
						return -1
					}
					return 1
				}
				return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
			})
		}
	}
	// Each external backend starts a discovery process; probe them together.
	var codex, claude ChatBackendState
	var probes sync.WaitGroup
	probes.Go(func() { codex = c.codexBackendState(ctx, permissions) })
	probes.Go(func() { claude = c.claudeBackendState(ctx, permissions) })
	probes.Wait()
	return []ChatBackendState{koder, codex, claude}
}

func (c *Controller) codexBackendState(ctx context.Context, permissions []ChatPermissionOption) ChatBackendState {
	codex := ChatBackendState{ID: domain.ChatBackendCodex, Label: "Codex", PermissionProfiles: permissions}
	for _, toolID := range agent.ExternalAgentToolIDs() {
		spec := tools.Info(toolID)
		codex.AdditionalTools = append(codex.AdditionalTools, ChatCreationToolOption{ID: string(toolID), Label: spec.Title, Description: spec.Description})
	}
	if c == nil || !c.cfg.Codex.Enabled {
		codex.Detail = "Disabled in Koder configuration"
		return codex
	}
	if c.agent == nil {
		codex.Detail = "Koder agent is unavailable"
		return codex
	}
	models, err := c.agent.CodexModels(ctx)
	if err != nil {
		codex.Detail = err.Error()
		return codex
	}
	codex.Available = true
	for _, model := range models {
		if model.Hidden {
			continue
		}
		option := ChatBackendModelOption{
			ID:                     model.ID,
			Name:                   model.DisplayName,
			Description:            model.Description,
			DefaultReasoningEffort: model.DefaultReasoningEffort,
			InputModalities:        append([]string(nil), model.InputModalities...),
			Default:                model.IsDefault,
		}
		for _, effort := range model.SupportedReasoningEffort {
			option.ReasoningEfforts = append(option.ReasoningEfforts, effort.ReasoningEffort)
		}
		codex.Models = append(codex.Models, option)
	}
	if len(codex.Models) == 0 {
		codex.Available = false
		codex.Detail = "Codex returned no usable models"
	}
	return codex
}

func (c *Controller) claudeBackendState(ctx context.Context, permissions []ChatPermissionOption) ChatBackendState {
	claude := ChatBackendState{ID: domain.ChatBackendClaude, Label: "Claude Code", PermissionProfiles: permissions}
	for _, toolID := range agent.ExternalAgentToolIDs() {
		spec := tools.Info(toolID)
		claude.AdditionalTools = append(claude.AdditionalTools, ChatCreationToolOption{ID: string(toolID), Label: spec.Title, Description: spec.Description})
	}
	if c == nil || !c.cfg.Claude.Enabled {
		claude.Detail = "Disabled in Koder configuration"
		return claude
	}
	if c.agent == nil {
		claude.Detail = "Koder agent is unavailable"
		return claude
	}
	models, err := c.agent.ClaudeModels(ctx)
	if err != nil {
		claude.Detail = err.Error()
		return claude
	}
	for _, model := range models {
		if strings.TrimSpace(model.Value) == "" {
			continue
		}
		claude.Models = append(claude.Models, ChatBackendModelOption{
			ID:               model.Value,
			Name:             model.DisplayName,
			Description:      model.Description,
			ReasoningEfforts: append([]string(nil), model.SupportedEffortLevels...),
			Default:          model.Value == "default",
		})
	}
	claude.Available = len(claude.Models) > 0
	if !claude.Available {
		claude.Detail = "Claude Code returned no models"
	}
	return claude
}

func (c *Controller) validateChatModelAvailable(ctx context.Context, chatRecord domain.Chat) error {
	if !chatRecord.Backend.UsesKoderModels() {
		return nil
	}
	providerID := strings.TrimSpace(chatRecord.ProviderID)
	modelID := strings.TrimSpace(chatRecord.ModelID)
	if providerID == "" || modelID == "" {
		return &ModelUnavailableError{ProviderID: providerID, ModelID: modelID}
	}
	c.mu.RLock()
	cfg := c.cfg
	c.mu.RUnlock()
	if chatRecord.UsesDefaultModel() {
		providerID = strings.TrimSpace(cfg.Defaults.ProviderID)
		modelID = strings.TrimSpace(cfg.Defaults.ModelID)
	}
	// Tests and embedded callers may intentionally supply a turn runner without
	// configuring provider discovery. There is no catalog against which to
	// declare a historical model removed in that mode.
	if len(cfg.Providers) == 0 {
		return nil
	}
	options, err := c.discoverModelOptions(ctx, cfg, providerID, modelID)
	if err != nil {
		// Discovery itself failing means the provider may be temporarily down;
		// preserve the provider's real error instead of mislabelling the model as removed.
		return nil
	}
	for _, option := range options {
		if option.ProviderID == providerID && option.ModelID == modelID && selectableChatModel(option) {
			return nil
		}
	}
	return &ModelUnavailableError{ProviderID: providerID, ModelID: modelID}
}

func (c *Controller) prepareKoderCreateSpec(ctx context.Context, spec domain.ChatCreateSpec, template domain.Chat) (domain.ChatCreateSpec, error) {
	spec = spec.Normalized()
	if !spec.Backend.UsesKoderModels() {
		return spec, nil
	}
	if spec.ProviderID == "" && spec.ModelID == "" {
		c.mu.RLock()
		followDefault := c.cfg.Defaults.FollowForNewChats
		c.mu.RUnlock()
		if followDefault {
			spec.ProviderID = domain.DefaultModelReference
			spec.ModelID = domain.DefaultModelReference
		}
	}
	if spec.ProviderID == "" && template.Backend.UsesKoderModels() {
		spec.ProviderID = strings.TrimSpace(template.ProviderID)
	}
	if spec.ModelID == "" && template.Backend.UsesKoderModels() {
		spec.ModelID = strings.TrimSpace(template.ModelID)
	}
	if spec.ProviderID == "" || spec.ModelID == "" {
		c.mu.RLock()
		if spec.ProviderID == "" {
			spec.ProviderID = strings.TrimSpace(c.cfg.Defaults.ProviderID)
		}
		if spec.ModelID == "" {
			spec.ModelID = strings.TrimSpace(c.cfg.Defaults.ModelID)
		}
		c.mu.RUnlock()
	}
	return spec, c.validateChatModelAvailable(ctx, domain.Chat{Backend: domain.ChatBackendKoder, ProviderID: spec.ProviderID, ModelID: spec.ModelID})
}

func (c *Controller) chatPermissionOptions() []ChatPermissionOption {
	if c == nil {
		return nil
	}
	names := permissionprofile.ProfileNames(c.cfg.Permissions)
	options := make([]ChatPermissionOption, 0, len(names))
	for _, name := range names {
		options = append(options, ChatPermissionOption{
			ID: name, Label: permissionprofile.DisplayName(name), Description: permissionprofile.Description(name, c.cfg.Permissions),
		})
	}
	return options
}

// StateDir returns the process state directory for server-owned durable data.
func (c *Controller) StateDir() string {
	if c == nil {
		return ""
	}
	return c.cfg.StateDir()
}

// Start initializes global browser state. Sessions are activated by explicit
// client selection or creation, not by process startup.
func (c *Controller) Start(ctx context.Context, mode StartupMode, projectRoot string) error {
	_ = mode
	if c == nil {
		return fmt.Errorf("controller is nil")
	}
	if c.agent == nil {
		return fmt.Errorf("no chat agent")
	}
	c.mu.Lock()
	c.projectRoot = strings.TrimSpace(projectRoot)
	c.lastErr = ""
	c.mu.Unlock()
	c.warmConfiguredModelDetection(ctx)
	if err := c.resumeRestartInterruptedChats(ctx); err != nil {
		slog.Warn("resume restart-interrupted chats failed", "error", err)
	}
	c.agent.OnCronChange(func() {
		c.broadcast("scheduled_jobs", c.scheduledJobCounts(context.Background()))
	})
	c.agent.OnRunningProcessChange(func() {
		c.broadcast("running_processes", c.runningProcessCounts())
	})
	// Pages refetch their chat's tabs on this, so a tab shows while it loads.
	c.agent.OnBrowserTabsChange(func() {
		c.broadcast("browser_tabs", struct{}{})
	})
	c.agent.StartCron()
	c.agent.StartMemoryWatch()
	return nil
}

// scheduledJobCounts is how many cron jobs each session and chat has, or
// empty counts when they cannot be read.
func (c *Controller) scheduledJobCounts(ctx context.Context) cron.Counts {
	if c == nil || c.agent == nil {
		return cron.Counts{Sessions: map[id.ID]int{}, Chats: map[id.ID]int{}}
	}
	counts, err := c.agent.CronJobCounts(ctx)
	if err != nil {
		return cron.Counts{Sessions: map[id.ID]int{}, Chats: map[id.ID]int{}}
	}
	return counts
}

// runningProcessCounts is how many exec processes run in each session and chat.
func (c *Controller) runningProcessCounts() execruntime.Counts {
	if c == nil || c.agent == nil {
		return execruntime.Counts{Sessions: map[id.ID]int{}, Chats: map[id.ID]int{}}
	}
	return c.agent.RunningProcessCounts()
}

// State returns process-wide browser app metadata. It never includes a selected
// session or chat; callers that render a session must use StateForSelection.
func (c *Controller) State() State {
	c.mu.RLock()
	base := State{
		Theme:          c.theme,
		Build:          version.Current(),
		RestartNeeded:  c.restartNeeded,
		RestartBuild:   c.restartBuild,
		SettingsHealth: c.settingsHealthLocked(),
		Error:          c.lastErr,
		TTS:            ttsPreferencesFromConfig(c.cfg.UI.TTS),
		ProjectRoot:    c.projectRoot,
	}
	c.mu.RUnlock()
	ctx := context.Background()
	if sessionState, err := c.Sessions(ctx); err == nil {
		base.Sessions = sessionState.Sessions
		base.QuickChats = sessionState.QuickChats
		base.ScheduledJobs = sessionState.ScheduledJobs
		base.RunningProcesses = sessionState.RunningProcesses
	}
	return base
}

// StateForSelection returns a detached browser state for a single client selection.
func (c *Controller) StateForSelection(ctx context.Context, selection Selection) (State, error) {
	return c.stateForSelection(ctx, selection)
}

// SessionByID returns a session snapshot without changing controller selection.
func (c *Controller) SessionByID(ctx context.Context, sessionID id.ID) (domain.Session, error) {
	if sessionID == "" {
		return domain.Session{}, fmt.Errorf("session id is required")
	}
	_, session, _, _, err := c.resolveStateRuntime(ctx, Selection{SessionID: sessionID})
	if err != nil {
		return domain.Session{}, err
	}
	return session, nil
}

// BrowserExtension returns the relay to Koder's Chrome extension, or nil.
func (c *Controller) BrowserExtension() *browserext.Relay {
	if c == nil || c.agent == nil {
		return nil
	}
	return c.agent.BrowserExtension()
}

func (c *Controller) BrowserAction(ctx context.Context, selection Selection, action string) (browserapi.Status, error) {
	if c == nil || c.agent == nil {
		return browserapi.Status{}, fmt.Errorf("browser service is unavailable")
	}
	return c.agent.BrowserAction(ctx, action, browserapi.Chat{SessionID: selection.SessionID, ChatID: selection.ChatID})
}

func (c *Controller) BrowserTabs(ctx context.Context, selection Selection) (browserapi.Status, []browserapi.Tab, error) {
	if c == nil || c.agent == nil {
		return browserapi.Status{}, nil, fmt.Errorf("browser service is unavailable")
	}
	chat := browserapi.Chat{SessionID: selection.SessionID, ChatID: selection.ChatID}
	status := c.agent.BrowserStatus(chat)
	if status.State != "running" {
		return status, []browserapi.Tab{}, nil
	}
	tabs, err := c.agent.BrowserTabs(ctx, chat)
	return status, tabs, err
}

func (c *Controller) BrowserTabScreenshot(ctx context.Context, selection Selection, tabID string) (browserapi.Binary, error) {
	if c == nil || c.agent == nil {
		return browserapi.Binary{}, fmt.Errorf("browser service is unavailable")
	}
	if strings.TrimSpace(tabID) == "" {
		return browserapi.Binary{}, fmt.Errorf("browser tab id is required")
	}
	return c.agent.BrowserTabScreenshot(ctx, browserapi.Chat{SessionID: selection.SessionID, ChatID: selection.ChatID}, tabID)
}

func (c *Controller) stateForSelection(ctx context.Context, selection Selection) (State, error) {
	c.mu.RLock()
	base := State{
		Theme:          c.theme,
		Build:          version.Current(),
		RestartNeeded:  c.restartNeeded,
		RestartBuild:   c.restartBuild,
		SettingsHealth: c.settingsHealthLocked(),
		Error:          c.lastErr,
		TTS:            ttsPreferencesFromConfig(c.cfg.UI.TTS),
	}
	c.mu.RUnlock()
	if sessions, err := c.workspaceSessions(ctx); err == nil {
		base.Sessions, base.QuickChats = splitSessions(sessions, false)
		base.ScheduledJobs = c.scheduledJobCounts(ctx)
		base.RunningProcesses = c.runningProcessCounts()
	} else if len(base.Sessions) == 0 {
		return State{}, err
	}
	if selection.SessionID == "" {
		return base, nil
	}
	owner, session, chatRecord, rt, err := c.resolveStateRuntime(ctx, selection)
	if err != nil {
		return State{}, err
	}
	ownerSnapshot := owner.Snapshot()
	snapshot := chat.Snapshot{}
	if rt != nil {
		snapshot = rt.Snapshot()
	} else if existing, ok := ownerSnapshot.Snapshots[chatRecord.ID]; ok {
		snapshot = existing
	}
	if snapshot.Chat.ID == "" {
		snapshot.Chat = chatRecord
	}
	if snapshot.Session.ID == "" {
		snapshot.Session = session
	}
	snapshot = c.snapshotWithExecProcessesForSession(session, snapshot)
	statuses := idleStatusesForChats(ownerSnapshot.Chats)
	snapshots := make(map[id.ID]chat.Snapshot, len(ownerSnapshot.Snapshots)+1)
	for chatID, item := range ownerSnapshot.Snapshots {
		item = c.snapshotWithExecProcessesForSession(session, item)
		snapshots[chatID] = item
		if _, ok := statuses[chatID]; ok {
			statuses[chatID] = sidebarStatusFromSnapshot(item)
		}
	}
	if chatRecord.ID != "" {
		snapshots[chatRecord.ID] = snapshot
		statuses[chatRecord.ID] = sidebarStatusFromSnapshot(snapshot)
	}
	workspaceStatus := owner.WorkspaceStatus()
	if chatRecord.Worktree != nil {
		workspaceSnapshot, err := workspacepkg.Snapshot(ctx, chatRecord.WorkingDirectory(session))
		if err != nil {
			return State{}, err
		}
		workspaceStatus = workspaceSnapshot.Status
	}
	return State{
		Session:          session,
		Sessions:         base.Sessions,
		QuickChats:       base.QuickChats,
		Chats:            slices.Clone(ownerSnapshot.Chats),
		ChatStatuses:     chatStatusesForChats(ownerSnapshot.Chats, statuses),
		ActiveChatID:     chatRecord.ID,
		Access:           c.accessStateForSession(session),
		Snapshot:         snapshot,
		Snapshots:        snapshots,
		Milestones:       ownerSnapshot.Plan,
		Tasks:            slices.Clone(ownerSnapshot.Tasks),
		TasksByKey:       cloneTasksByKey(ownerSnapshot.TasksByKey),
		Workspace:        workspaceStatus,
		ContextWindow:    c.contextWindowForChat(chatRecord),
		ModelInfo:        c.modelInfoForChat(chatRecord),
		Theme:            base.Theme,
		TTS:              base.TTS,
		ProjectRoot:      chatRecord.WorkingDirectory(session),
		Build:            base.Build,
		RestartNeeded:    base.RestartNeeded,
		RestartBuild:     base.RestartBuild,
		SettingsHealth:   base.SettingsHealth,
		ScheduledJobs:    base.ScheduledJobs,
		RunningProcesses: base.RunningProcesses,
		Error:            base.Error,
	}, nil
}

func (c *Controller) resolveStateRuntime(ctx context.Context, selection Selection) (*sessionpkg.Session, domain.Session, domain.Chat, *chat.Chat, error) {
	if selection.SessionID == "" {
		return nil, domain.Session{}, domain.Chat{}, nil, fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return nil, domain.Session{}, domain.Chat{}, nil, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		return nil, domain.Session{}, domain.Chat{}, nil, err
	}
	ownerSnapshot := owner.Snapshot()
	session := ownerSnapshot.Session
	if session.ID == "" {
		return nil, domain.Session{}, domain.Chat{}, nil, fmt.Errorf("session %s not found", selection.SessionID)
	}
	if !c.sessionInWorkspace(session) {
		return nil, domain.Session{}, domain.Chat{}, nil, fmt.Errorf("session %s does not belong to this workspace", selection.SessionID)
	}
	chatRecord := domain.Chat{}
	if selection.ChatID != "" {
		var ok bool
		chatRecord, ok = chatByID(ownerSnapshot.Chats, selection.ChatID)
		if !ok {
			return nil, domain.Session{}, domain.Chat{}, nil, fmt.Errorf("chat %s not found", selection.ChatID)
		}
	} else {
		chatRecord = newestOpenChat(ownerSnapshot.Chats)
	}
	if chatRecord.ID == "" {
		return owner, session, domain.Chat{}, nil, nil
	}
	rt, err := owner.Chat(ctx, chatRecord.ID)
	if err != nil {
		return nil, domain.Session{}, domain.Chat{}, nil, err
	}
	rt.Kick()
	return owner, session, chatRecord, rt, nil
}

// TimelinePage returns a transcript page for a chat in an explicitly selected session.
func (c *Controller) TimelinePage(ctx context.Context, sessionID, chatID, before id.ID, limit int, all bool) (chat.TimelinePage, error) {
	if sessionID == "" {
		return chat.TimelinePage{}, fmt.Errorf("session id is required")
	}
	if chatID == "" {
		return chat.TimelinePage{}, fmt.Errorf("chat id is required")
	}
	if c.agent == nil {
		return chat.TimelinePage{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return chat.TimelinePage{}, err
	}
	return owner.TimelinePage(ctx, chatID, before, limit, all)
}

// TimelineItem returns one transcript item in full.
func (c *Controller) TimelineItem(ctx context.Context, sessionID, chatID, itemID id.ID) (domain.TimelineItem, error) {
	if sessionID == "" {
		return domain.TimelineItem{}, fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return domain.TimelineItem{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return domain.TimelineItem{}, err
	}
	return owner.TimelineItem(ctx, chatID, itemID)
}

// TimelinePageAfter returns transcript items immediately newer than after.
func (c *Controller) TimelinePageAfter(ctx context.Context, sessionID, chatID, after id.ID, limit int) (chat.TimelinePage, error) {
	if sessionID == "" {
		return chat.TimelinePage{}, fmt.Errorf("session id is required")
	}
	if chatID == "" {
		return chat.TimelinePage{}, fmt.Errorf("chat id is required")
	}
	if c.agent == nil {
		return chat.TimelinePage{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return chat.TimelinePage{}, err
	}
	return owner.TimelinePageAfter(ctx, chatID, after, limit)
}

func (c *Controller) RewindLiveChat(ctx context.Context, sessionID, chatID, anchorItemID id.ID) (any, error) {
	if c == nil {
		return nil, fmt.Errorf("controller is nil")
	}
	if c.agent == nil {
		return nil, fmt.Errorf("no chat agent")
	}
	if sessionID == "" {
		return nil, fmt.Errorf("session id is required")
	}
	if chatID == "" {
		return nil, fmt.Errorf("chat id is required")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	rt, err := owner.Chat(ctx, chatID)
	if err != nil {
		return nil, err
	}
	result, err := rt.RewindLiveTimelineFrom(ctx, anchorItemID)
	if err != nil {
		return nil, err
	}
	snapshot := rt.Snapshot()
	c.broadcast("chat_delta", chat.Update{
		Snapshot:        snapshot,
		Status:          snapshot.Status,
		StatusText:      snapshot.StatusText,
		Active:          snapshot.Active,
		ReplaceTimeline: true,
	})
	return result, nil
}

// RollbackChatForSelection removes transcript items from anchorItemID through
// the end of the selected chat.
func (c *Controller) RollbackChatForSelection(ctx context.Context, selection Selection, chatID, anchorItemID id.ID) (any, error) {
	if selection.SessionID == "" {
		return nil, fmt.Errorf("session id is required")
	}
	if chatID == "" {
		return nil, fmt.Errorf("chat id is required")
	}
	if anchorItemID == "" {
		return nil, fmt.Errorf("anchor item id is required")
	}
	return c.RewindLiveChat(ctx, selection.SessionID, chatID, anchorItemID)
}

// ForkChatForSelection creates a new chat from the selected chat transcript
// start through anchorItemID, inclusive.
func (c *Controller) ForkChatForSelection(ctx context.Context, selection Selection, chatID, anchorItemID id.ID, title string) (domain.Chat, error) {
	if c == nil {
		return domain.Chat{}, fmt.Errorf("controller is nil")
	}
	if c.agent == nil {
		return domain.Chat{}, fmt.Errorf("no chat agent")
	}
	if selection.SessionID == "" {
		return domain.Chat{}, fmt.Errorf("session id is required")
	}
	if chatID == "" {
		return domain.Chat{}, fmt.Errorf("chat id is required")
	}
	if anchorItemID == "" {
		return domain.Chat{}, fmt.Errorf("anchor item id is required")
	}
	owner, err := c.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		return domain.Chat{}, err
	}
	rt, err := owner.ForkChatAt(ctx, chatID, anchorItemID, title)
	if err != nil {
		return domain.Chat{}, err
	}
	snapshot := rt.Snapshot()
	return snapshot.Chat, nil
}

// MarkRestartNeeded tells web clients that a newer binary is ready but not running.
func (c *Controller) MarkRestartNeeded(build RestartBuildInfo) {
	if c == nil {
		return
	}
	slog.Info("restart needed received",
		"build_id", build.BuildID,
		"commit", build.Commit,
		"dirty", build.Dirty,
		"build_time", build.BuildTime,
	)
	c.mu.Lock()
	c.restartNeeded = true
	c.restartBuild = build
	c.mu.Unlock()
	c.broadcast("restart_delta", map[string]any{"restart_needed": true, "restart_build": build})
}

// Subscribe registers for pushed UI updates.
func (c *Controller) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 64)
	c.subMu.Lock()
	id := c.nextSub
	c.nextSub++
	c.subs[id] = ch
	c.subMu.Unlock()
	return ch, func() {
		c.subMu.Lock()
		if existing, ok := c.subs[id]; ok {
			delete(c.subs, id)
			close(existing)
		}
		c.subMu.Unlock()
	}
}

// SubscribeSelection subscribes to events from the selected session owner.
func (c *Controller) SubscribeSelection(ctx context.Context, selection Selection) (<-chan Event, func(), error) {
	if c == nil || c.agent == nil {
		return nil, nil, fmt.Errorf("no chat agent")
	}
	if selection.SessionID == "" {
		return nil, nil, fmt.Errorf("session id is required")
	}
	owner, err := c.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		return nil, nil, err
	}
	sessionEvents, sessionUnsub := owner.Subscribe()
	var execEvents <-chan execruntime.Event
	var execUnsub func()
	if selection.ChatID != "" {
		c.mu.RLock()
		manager := c.execManagerLocked()
		c.mu.RUnlock()
		if manager != nil {
			execEvents, execUnsub = manager.Subscribe(selection.ChatID)
		}
	}
	queue := newSelectionQueue()
	out := make(chan Event)
	done := make(chan struct{})
	var unsubOnce sync.Once
	// The session's events go into the queue without waiting on the reader,
	// and from there to the reader as fast as it takes them.
	go func() {
		defer queue.close()
		for {
			select {
			case event, ok := <-sessionEvents:
				if !ok {
					return
				}
				if converted, ok := c.eventForSelectedSession(event, selection.ChatID); ok {
					queue.put(converted)
				}
			case _, ok := <-execEvents:
				if !ok {
					execEvents = nil
					continue
				}
				queue.put(Event{Type: execProcessesChanged})
			case <-done:
				return
			}
		}
	}()
	go func() {
		defer close(out)
		for {
			event, ok := queue.next(done)
			if !ok {
				return
			}
			if event.Type == execProcessesChanged {
				if event, ok = c.eventForSelectedExec(ctx, owner, selection); !ok {
					continue
				}
			}
			select {
			case out <- event:
			case <-done:
				return
			}
		}
	}()
	unsub := func() {
		unsubOnce.Do(func() {
			close(done)
			sessionUnsub()
			if execUnsub != nil {
				execUnsub()
			}
		})
	}
	return out, unsub, nil
}

func (c *Controller) eventForSelectedSession(event sessionpkg.Event, selectedChatID id.ID) (Event, bool) {
	switch event.Kind {
	case sessionpkg.EventChatAdded, sessionpkg.EventChatChanged, sessionpkg.EventChatArchived, sessionpkg.EventChatDeleted:
		update := event.Update
		if update.Snapshot.Chat.ID == "" {
			update.Snapshot = event.Snapshot
		}
		if update.Snapshot.Chat.ID == "" {
			update.Snapshot.Chat = event.Chat
		}
		if update.Snapshot.Chat.ID == "" {
			return Event{}, false
		}
		session := event.Session
		if session.ID == "" {
			session = update.Snapshot.Session
		}
		if session.ID == "" {
			session.ID = event.SessionID
		}
		// Streamed text and reasoning deltas are sent as item appends, which
		// never carry exec processes, so skip the per-token process listing.
		if !isStreamTextEvent(update.Event) {
			update.Snapshot = c.snapshotWithExecProcessesForSession(session, update.Snapshot)
		}
		if update.Status == "" {
			update.Status = update.Snapshot.Status
		}
		if update.StatusText == "" {
			update.StatusText = update.Snapshot.StatusText
		}
		update.Active = update.Active || update.Snapshot.Active
		if selectedChatID != "" && update.Snapshot.Chat.ID != selectedChatID {
			update.Event = nil
			update.TranscriptChanged = false
			update.ContextChanged = false
		}
		return Event{Type: "chat_delta", Payload: update}, true
	case sessionpkg.EventPlanningChanged:
		return Event{Type: "planning_delta", Payload: map[string]any{
			"milestones":         event.Plan,
			"tasks":              slices.Clone(event.Tasks),
			"tasks_by_milestone": cloneTasksByKey(event.TasksByKey),
		}}, true
	case sessionpkg.EventTasksChanged:
		return Event{Type: "legacy_tasks_delta", Payload: map[string]any{"legacy_tasks": slices.Clone(event.LegacyTasks)}}, true
	case sessionpkg.EventSessionChanged:
		return Event{Type: "session_delta", Payload: map[string]any{"session": event.Session}}, true
	default:
		return Event{}, false
	}
}

func (c *Controller) eventForSelectedExec(ctx context.Context, owner *sessionpkg.Session, selection Selection) (Event, bool) {
	if owner == nil || selection.SessionID == "" || selection.ChatID == "" {
		return Event{}, false
	}
	sessionSnapshot := owner.Snapshot()
	snapshot := sessionSnapshot.Snapshots[selection.ChatID]
	if snapshot.Chat.ID == "" {
		if rt, err := owner.Chat(ctx, selection.ChatID); err == nil && rt != nil {
			snapshot = rt.Snapshot()
		}
	}
	if snapshot.Chat.ID == "" {
		for _, item := range sessionSnapshot.Chats {
			if item.ID == selection.ChatID {
				snapshot.Chat = item
				break
			}
		}
	}
	if snapshot.Chat.ID == "" {
		return Event{}, false
	}
	session := sessionSnapshot.Session
	if session.ID == "" {
		session.ID = selection.SessionID
	}
	if snapshot.Session.ID == "" {
		snapshot.Session = session
	}
	snapshot = c.snapshotWithExecProcessesForSession(session, snapshot)
	return Event{Type: "chat_delta", Payload: chat.Update{
		Snapshot:   snapshot,
		Status:     snapshot.Status,
		StatusText: snapshot.StatusText,
		Active:     snapshot.Active,
	}}, true
}

// SendPromptWithKindSelection enqueues a prompt with the given delivery kind for the selected chat.
func (c *Controller) SendPromptWithKindSelection(ctx context.Context, selection Selection, kind chat.QueueKind, text string, drafts []attachment.Draft) error {
	owner, _, chatRecord, rt, err := c.resolveSelectedRuntimeWithoutTouch(ctx, selection, true)
	if err != nil {
		return err
	}
	if err := c.validateChatModelAvailable(ctx, chatRecord); err != nil {
		return err
	}
	if err := c.enqueuePrompt(rt, text, kind, drafts); err != nil {
		return err
	}
	markSessionUsed(ctx, owner)
	return nil
}

// markSessionUsed records that the user just gave the session work, so the
// session picker, which lists sessions by when they were last used, moves it
// up. Opening a chat records this too (TouchSelection).
func markSessionUsed(ctx context.Context, owner *sessionpkg.Session) {
	if owner == nil {
		return
	}
	if _, err := owner.UpdateSession(ctx, func(*domain.Session) {}); err != nil {
		slog.Warn("record session use", "session_id", owner.Snapshot().Session.ID, "error", err)
	}
}

func (c *Controller) enqueuePrompt(rt *chat.Chat, text string, kind chat.QueueKind, drafts []attachment.Draft) error {
	text = strings.TrimSpace(text)
	validated, err := c.validateAttachmentDrafts(drafts)
	if err != nil {
		return err
	}
	if text == "" && len(validated) == 0 {
		return fmt.Errorf("prompt is empty")
	}
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	source := domain.UserMessageSourceUser
	rt.Enqueue(chat.QueueItem{Kind: kind, Source: source, Text: text, Attachments: validated})
	return nil
}

func (c *Controller) validateAttachmentDrafts(drafts []attachment.Draft) ([]attachment.Draft, error) {
	validated := make([]attachment.Draft, 0, len(drafts))
	manager := attachment.NewManager(c.cfg.StateDir())
	for _, draft := range drafts {
		next, err := manager.ValidateDraft(draft)
		if err != nil {
			return nil, err
		}
		validated = append(validated, next)
	}
	return validated, nil
}

// ReorderQueueForSelection reorders the selected chat queued inputs by ID.
func (c *Controller) ReorderQueueForSelection(ctx context.Context, selection Selection, ids []id.ID) error {
	_, _, _, rt, err := c.resolveSelectedRuntimeWithoutTouch(ctx, selection, true)
	if err != nil {
		return err
	}
	return reorderRuntimeQueue(rt, ids)
}

func reorderRuntimeQueue(rt *chat.Chat, ids []id.ID) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	rt.ReorderQueue(ids)
	return nil
}

// DeleteQueueItemForSelection removes a queued input from the selected chat.
func (c *Controller) DeleteQueueItemForSelection(ctx context.Context, selection Selection, id id.ID) error {
	_, _, _, rt, err := c.resolveSelectedRuntimeWithoutTouch(ctx, selection, true)
	if err != nil {
		return err
	}
	return deleteRuntimeQueueItem(rt, id)
}

func deleteRuntimeQueueItem(rt *chat.Chat, id id.ID) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	rt.DeleteQueueItem(id)
	return nil
}

// ToggleQueueItemKindForSelection switches a selected queued input between normal and steer delivery.
func (c *Controller) ToggleQueueItemKindForSelection(ctx context.Context, selection Selection, id id.ID) error {
	_, _, _, rt, err := c.resolveSelectedRuntimeWithoutTouch(ctx, selection, true)
	if err != nil {
		return err
	}
	return toggleRuntimeQueueItemKind(rt, id)
}

func toggleRuntimeQueueItemKind(rt *chat.Chat, id id.ID) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	rt.ToggleQueueItemKind(id)
	return nil
}

// SendQueueItemNowForSelection promotes a held queued input for the selected chat.
func (c *Controller) SendQueueItemNowForSelection(ctx context.Context, selection Selection, id id.ID) error {
	_, _, _, rt, err := c.resolveSelectedRuntimeWithoutTouch(ctx, selection, true)
	if err != nil {
		return err
	}
	return sendRuntimeQueueItemNow(rt, id)
}

func sendRuntimeQueueItemNow(rt *chat.Chat, id id.ID) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	rt.SendQueueItemNow(id)
	return nil
}

// AbortAndSendQueueItemNowForSelection cancels the active turn and dispatches the selected queued input.
func (c *Controller) AbortAndSendQueueItemNowForSelection(ctx context.Context, selection Selection, id id.ID) error {
	_, _, _, rt, err := c.resolveSelectedRuntimeWithoutTouch(ctx, selection, true)
	if err != nil {
		return err
	}
	return abortAndSendRuntimeQueueItemNow(rt, id)
}

func abortAndSendRuntimeQueueItemNow(rt *chat.Chat, id id.ID) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	rt.AbortAndSendQueueItemNow(id)
	return nil
}

// ImportImageAttachment stores an uploaded image as a draft for a later chat turn.
func (c *Controller) ImportImageAttachment(data []byte, name, mimeType, source string) (attachment.Draft, error) {
	return attachment.NewManager(c.cfg.StateDir()).ImportImageData(data, name, mimeType, source)
}

func (c *Controller) SessionAttachmentPath(sessionID id.ID, attachmentID string) (string, error) {
	return attachment.NewManager(c.cfg.StateDir()).SessionFile(sessionID, attachmentID)
}

// ResolveOfferedFile loads a live-file download capability.
func (c *Controller) ResolveOfferedFile(ctx context.Context, token string) (offeredfile.Record, error) {
	if c == nil || c.agent == nil {
		return offeredfile.Record{}, fmt.Errorf("offered file service is unavailable")
	}
	return c.agent.ResolveOfferedFile(ctx, token)
}

// ContinueForSelection asks the selected chat to continue.
func (c *Controller) ContinueForSelection(ctx context.Context, selection Selection, note string) error {
	owner, _, _, rt, err := c.resolveSelectedRuntimeWithoutTouch(ctx, selection, true)
	if err != nil {
		return err
	}
	if err := continueRuntime(rt, note); err != nil {
		return err
	}
	markSessionUsed(ctx, owner)
	return nil
}

func continueRuntime(rt *chat.Chat, note string) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	rt.Enqueue(chat.QueueItem{Kind: chat.QueueKindContinue, Note: note})
	return nil
}

// StopForSelection cancels the selected chat turn.
func (c *Controller) StopForSelection(ctx context.Context, selection Selection) error {
	_, session, chatRecord, rt, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return err
	}
	if c.agent != nil {
		c.agent.CancelActiveProviderRequests(session.ID, chatRecord.ID)
	}
	return stopRuntime(rt, chat.CancelReasonUserInterruptHard)
}

// RetryNowForSelection retries the selected chat's failed model request at
// once instead of waiting out the backoff.
func (c *Controller) RetryNowForSelection(ctx context.Context, selection Selection) error {
	_, _, _, rt, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return err
	}
	if rt == nil || !rt.RetryNow() {
		return fmt.Errorf("the chat is not waiting to retry")
	}
	return nil
}

// GiveUpRetryForSelection stops the selected chat from retrying its failed
// model request, so the turn ends with the error.
func (c *Controller) GiveUpRetryForSelection(ctx context.Context, selection Selection) error {
	_, _, _, rt, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return err
	}
	if rt == nil || !rt.GiveUpRetry() {
		return fmt.Errorf("the chat is not waiting to retry")
	}
	return nil
}

func stopRuntime(rt *chat.Chat, reason chat.CancelReason) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	rt.Cancel(reason)
	return nil
}

// StopAfterCurrentTurnForSelection asks the selected chat to stop at the next turn boundary.
func (c *Controller) StopAfterCurrentTurnForSelection(ctx context.Context, selection Selection) error {
	_, _, _, rt, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return err
	}
	return stopRuntime(rt, chat.CancelReasonUserInterrupt)
}

// CompactForSelection starts compaction on the selected chat.
func (c *Controller) CompactForSelection(ctx context.Context, selection Selection, instructions string) error {
	_, _, _, rt, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return err
	}
	return compactRuntime(rt, instructions)
}

func compactRuntime(rt *chat.Chat, instructions string) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	return rt.Compact(instructions)
}

// Shutdown gracefully drains the active runtime and releases subscriptions.
func (c *Controller) Shutdown(ctx context.Context) error {
	return c.ShutdownWithCancelReason(ctx, "")
}

// ShutdownWithInterruptReason closes runtimes and records an interrupt reason for active chats.
func (c *Controller) ShutdownWithInterruptReason(ctx context.Context, reason string) error {
	switch strings.TrimSpace(reason) {
	case domain.NoticeReasonProcessRestart:
		return c.ShutdownWithCancelReason(ctx, chat.CancelReasonRestartInterrupt)
	case domain.NoticeReasonProcessTerminating:
		return c.ShutdownWithCancelReason(ctx, chat.CancelReasonShutdownInterrupt)
	case domain.NoticeReasonUserInterrupted:
		return c.ShutdownWithCancelReason(ctx, chat.CancelReasonUserInterrupt)
	default:
		return c.ShutdownWithCancelReason(ctx, "")
	}
}

func (c *Controller) ShutdownWithCancelReason(ctx context.Context, reason chat.CancelReason) error {
	started := time.Now()
	c.shutdownMu.Lock()
	defer c.shutdownMu.Unlock()

	c.mu.Lock()
	agent := c.agent
	c.mu.Unlock()
	if agent == nil {
		slog.Info("controller shutdown complete", "reason", reason, "agent", false, "elapsed_ms", time.Since(started).Milliseconds())
		return nil
	}
	slog.Info("controller shutdown requested", "reason", reason, "agent", true)
	if err := agent.Shutdown(ctx, reason); err != nil {
		slog.Error("controller shutdown failed", "reason", reason, "error", err, "elapsed_ms", time.Since(started).Milliseconds())
		return err
	}
	slog.Info("controller shutdown complete", "reason", reason, "agent", true, "elapsed_ms", time.Since(started).Milliseconds())
	return nil
}

// ApprovalScope says how far an answer to an approval prompt reaches.
type ApprovalScope string

const (
	// ApprovalOnce answers this call only.
	ApprovalOnce ApprovalScope = "once"
	// ApprovalSession allows the same call for the rest of the session.
	ApprovalSession ApprovalScope = "session"
	// ApprovalAlways saves the answer to the tool permissions.
	ApprovalAlways ApprovalScope = "always"
)

// ParseApprovalScope reads a scope from a client; empty means once.
func ParseApprovalScope(raw string) (ApprovalScope, error) {
	switch scope := ApprovalScope(strings.TrimSpace(raw)); scope {
	case "", ApprovalOnce:
		return ApprovalOnce, nil
	case ApprovalSession, ApprovalAlways:
		return scope, nil
	default:
		return "", fmt.Errorf("unknown approval scope %q", raw)
	}
}

// ApproveForSelection approves a pending tool call in the selected chat.
// A wider scope also allows the same call for the session, or saves an
// allow rule for it to the tool permissions.
func (c *Controller) ApproveForSelection(ctx context.Context, selection Selection, toolCallID string, scope ApprovalScope) error {
	_, _, _, rt, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return err
	}
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	if scope == ApprovalOnce {
		return approveRuntimeTool(rt, toolCallID)
	}
	rule, err := approvalRule(ctx, rt, toolCallID, accesssettings.PermissionModeAllow)
	if err != nil {
		return err
	}
	if scope == ApprovalSession {
		rt.ApproveToolWithRule(toolCallID, accesssettings.PermissionOverride{Tool: rule.Tool, Pattern: rule.Pattern, Action: rule.Action})
		return nil
	}
	if err := c.AddToolPermissionRule(rule); err != nil {
		return err
	}
	return approveRuntimeTool(rt, toolCallID)
}

// approvalRule is a rule matching exactly the pending call toolCallID.
func approvalRule(ctx context.Context, rt *chat.Chat, toolCallID string, action accesssettings.PermissionMode) (permissionprofile.ToolRule, error) {
	call, err := rt.RequestForToolCall(ctx, toolCallID)
	if err != nil {
		return permissionprofile.ToolRule{}, err
	}
	pattern := "*"
	if target := tools.PermissionTarget(tools.Request{Tool: call.Tool, Args: call.Args}); target != "" {
		pattern = permissionprofile.EscapePattern(target)
	}
	return permissionprofile.ToolRule{Tool: call.Tool.String(), Pattern: pattern, Action: action}, nil
}

// AddToolPermissionRule saves rule to the tool permissions, replacing any
// rule for the same tool and pattern.
func (c *Controller) AddToolPermissionRule(rule permissionprofile.ToolRule) error {
	if err := permissionprofile.Validate(rule.Action); err != nil {
		return err
	}
	c.mu.Lock()
	policy := c.cfg.ToolPermissions
	policy.Rules = slices.DeleteFunc(slices.Clone(policy.Rules), func(existing permissionprofile.ToolRule) bool {
		return existing.Tool == rule.Tool && existing.Pattern == rule.Pattern
	})
	policy.Rules = append(policy.Rules, rule)
	c.cfg.ToolPermissions = policy.Normalize()
	if err := c.cfg.Save(); err != nil {
		c.mu.Unlock()
		return err
	}
	if c.agent != nil {
		c.agent.UpdateConfig(c.cfg)
	}
	c.mu.Unlock()
	c.broadcast("snapshot", c.State())
	return nil
}

func approveRuntimeTool(rt *chat.Chat, toolCallID string) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	rt.ApproveTool(toolCallID)
	return nil
}

// DenyForSelection denies a pending tool call in the selected chat. With
// ApprovalAlways it also saves a deny rule for the same call.
func (c *Controller) DenyForSelection(ctx context.Context, selection Selection, toolCallID string, scope ApprovalScope) error {
	_, _, _, rt, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return err
	}
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	switch scope {
	case ApprovalOnce:
	case ApprovalAlways:
		rule, err := approvalRule(ctx, rt, toolCallID, accesssettings.PermissionModeDeny)
		if err != nil {
			return err
		}
		if err := c.AddToolPermissionRule(rule); err != nil {
			return err
		}
	default:
		return fmt.Errorf("a denial applies once or always, not %q", scope)
	}
	return denyRuntimeTool(rt, toolCallID)
}

func denyRuntimeTool(rt *chat.Chat, toolCallID string) error {
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	rt.DenyTool(toolCallID)
	return nil
}

// SubmitUserInputForSelection answers every pending request_user_input question in the selected chat.
func (c *Controller) SubmitUserInputForSelection(ctx context.Context, selection Selection, answers []tools.UserInputAnswer) error {
	_, _, _, rt, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return err
	}
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	return rt.SubmitUserInput(ctx, answers)
}

// CancelToolForSelection cancels one running tool call in the selected chat.
func (c *Controller) CancelToolForSelection(ctx context.Context, selection Selection, toolCallID string) error {
	_, _, _, rt, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return err
	}
	if rt == nil {
		return fmt.Errorf("no active chat")
	}
	return rt.CancelTool(toolCallID)
}

// NewChatForSelection creates a normal child chat in the selected session
// without changing controller selection.
func (c *Controller) NewChatForSelection(ctx context.Context, selection Selection, title string) (domain.Chat, error) {
	return c.NewTypedChatForSelection(ctx, selection, title, domain.WorkflowRoleOrchestrator)
}

// NewTypedChatForSelection creates a supported user-facing chat type in the
// selected session without changing controller selection.
func (c *Controller) NewTypedChatForSelection(ctx context.Context, selection Selection, title string, role domain.WorkflowRole) (domain.Chat, error) {
	spec := domain.ChatCreateSpec{Title: title, WorkflowRole: role}
	if role == domain.WorkflowRoleVoice {
		spec.WorkflowRole = domain.WorkflowRoleOrchestrator
		spec.InteractionMode = domain.InteractionModeVoice
	}
	return c.CreateChatForSelection(ctx, selection, spec)
}

// CreateChatForSelection applies the shared backend/role/interaction contract
// without changing controller selection.
func (c *Controller) CreateChatForSelection(ctx context.Context, selection Selection, spec domain.ChatCreateSpec) (domain.Chat, error) {
	owner, session, parent, _, err := c.resolveSelectedRuntime(ctx, selection, true)
	if err != nil {
		return domain.Chat{}, err
	}
	spec = spec.Normalized()
	spec, err = c.prepareKoderCreateSpec(ctx, spec, parent)
	if err != nil {
		return domain.Chat{}, err
	}
	var parentID *id.ID
	if spec.InteractionMode != domain.InteractionModeVoice && spec.WorkflowRole != domain.WorkflowRoleStandalone {
		parentID = &parent.ID
	}
	rt, err := owner.NewChatWithSpec(ctx, parentID, spec)
	if err != nil {
		return domain.Chat{}, err
	}
	snapshot := rt.Snapshot()
	if snapshot.Chat.ID == "" {
		return domain.Chat{}, fmt.Errorf("created chat has no id")
	}
	c.broadcast("chats_delta", map[string]any{"session_id": session.ID, "chat": snapshot.Chat})
	return snapshot.Chat, nil
}

// ListChats returns the owning session's live chat list.
func (c *Controller) ListChats(ctx context.Context, sessionID id.ID) ([]chattool.Status, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return nil, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return owner.ChatToolControl("").ListChats(ctx, sessionID)
}

// StartChat creates a child chat and adds it to the live session before broadcasting.
func (c *Controller) StartChat(ctx context.Context, sessionID, parentChatID id.ID, req chattool.StartRequest) (chattool.Status, error) {
	if c.agent == nil {
		return chattool.Status{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return chattool.Status{}, err
	}
	return owner.ChatToolControl(parentChatID).StartChat(ctx, sessionID, parentChatID, req)
}

func (c *Controller) GetMilestonePlan(ctx context.Context, sessionID id.ID) (planning.Plan, error) {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			return owner.GetMilestonePlan(ctx, sessionID)
		}
	}
	return planning.Plan{}, fmt.Errorf("no live session owner")
}

func (c *Controller) SetMilestonePlan(ctx context.Context, sessionID id.ID, summary string, milestones []planning.Milestone) (planning.Plan, error) {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			plan, err := owner.SetMilestonePlan(ctx, sessionID, summary, milestones)
			if err != nil {
				return planning.Plan{}, err
			}
			return plan, nil
		}
	}
	return planning.Plan{}, fmt.Errorf("no live session owner")
}

func (c *Controller) ArchiveMilestone(ctx context.Context, sessionID id.ID, milestoneKey string, archived bool) (planning.Milestone, error) {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			return owner.ArchiveMilestone(ctx, sessionID, milestoneKey, archived)
		}
	}
	return planning.Milestone{}, fmt.Errorf("no live session owner")
}

func (c *Controller) DeleteMilestone(ctx context.Context, sessionID id.ID, milestoneKey string) error {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			return owner.DeleteMilestone(ctx, sessionID, milestoneKey)
		}
	}
	return fmt.Errorf("no live session owner")
}

func (c *Controller) AddTasks(ctx context.Context, sessionID id.ID, milestoneKey string, contents []string) ([]planning.Task, error) {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			created, err := owner.AddTasks(ctx, sessionID, milestoneKey, contents)
			if err != nil {
				return nil, err
			}
			return created, nil
		}
	}
	return nil, fmt.Errorf("no live session owner")
}

func (c *Controller) UpdateTask(ctx context.Context, sessionID, taskID id.ID, status planning.TaskStatus, content, note string) (planning.Task, error) {
	if c.agent != nil && sessionID != "" {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			updated, err := owner.UpdateTask(ctx, taskID, status, content, note)
			if err != nil {
				return planning.Task{}, err
			}
			return updated, nil
		}
	}
	return planning.Task{}, fmt.Errorf("no live session owner")
}

func (c *Controller) ArchiveTask(ctx context.Context, sessionID id.ID, taskKey string, archived bool) (planning.Task, error) {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			return owner.ArchiveTask(ctx, taskKey, archived)
		}
	}
	return planning.Task{}, fmt.Errorf("no live session owner")
}

func (c *Controller) DeleteTask(ctx context.Context, sessionID id.ID, taskKey string) error {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			return owner.DeleteTask(ctx, taskKey)
		}
	}
	return fmt.Errorf("no live session owner")
}

func (c *Controller) MoveTask(ctx context.Context, sessionID id.ID, taskKey, milestoneKey string, status planning.TaskStatus, position int, note string) (planning.Task, error) {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			updated, err := owner.MoveTask(ctx, sessionID, taskKey, milestoneKey, status, position, note)
			if err != nil {
				return planning.Task{}, err
			}
			return updated, nil
		}
	}
	return planning.Task{}, fmt.Errorf("no live session owner")
}

func (c *Controller) ListTasks(ctx context.Context, sessionID id.ID, milestoneKey string) ([]planning.Task, error) {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			return owner.ListTasks(ctx, sessionID, milestoneKey)
		}
	}
	return nil, fmt.Errorf("no live session owner")
}

func (c *Controller) AddTask(ctx context.Context, sessionID id.ID, body string, status planning.LegacyTaskStatus) (planning.LegacyTask, error) {
	if c.agent != nil {
		if owner, err := c.agent.LoadSession(ctx, sessionID); err == nil {
			task, err := owner.AddTask(ctx, sessionID, body, status)
			if err != nil {
				return planning.LegacyTask{}, err
			}
			return task, nil
		}
	}
	return planning.LegacyTask{}, fmt.Errorf("no live session owner")
}

func (c *Controller) snapshotWithExecProcessesForSession(session domain.Session, snapshot chat.Snapshot) chat.Snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if snapshot.Session.ID == "" {
		snapshot.Session = session
	}
	return c.snapshotWithExecProcessesLocked(snapshot)
}

// ArchiveChatForSelection archives a chat in the selected session.
func (c *Controller) ArchiveChatForSelection(ctx context.Context, selection Selection, chatID id.ID) error {
	archived := true
	_, err := c.UpdateChat(ctx, selection.SessionID, selection.ChatID, chatID, chattool.UpdateRequest{Archived: &archived})
	return err
}

// UpdateChat updates chat metadata through the owning session.
func (c *Controller) UpdateChat(ctx context.Context, sessionID id.ID, ownerChatID id.ID, chatID id.ID, update chattool.UpdateRequest) (chattool.Status, error) {
	if chatID == "" {
		return chattool.Status{}, fmt.Errorf("chat id is required")
	}
	if sessionID == "" {
		return chattool.Status{}, fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return chattool.Status{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return chattool.Status{}, err
	}
	if strings.TrimSpace(update.Message) != "" || update.Interrupt {
		return owner.ChatToolControl(ownerChatID).UpdateChat(ctx, sessionID, ownerChatID, chatID, update)
	}
	status, nextChatID, err := owner.UpdateChat(ctx, chatID, update)
	if err != nil {
		return chattool.Status{}, err
	}
	if nextChatID != "" {
		_, _, _, touchErr := owner.TouchSelection(ctx, nextChatID)
		if touchErr != nil {
			return chattool.Status{}, touchErr
		}
	}
	return status, nil
}

// ReorderChatsForSelection persists sidebar chat order for the selected session.
func (c *Controller) ReorderChatsForSelection(ctx context.Context, selection Selection, chatIDs []id.ID) error {
	if selection.SessionID == "" {
		return fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		return err
	}
	ordered, err := owner.ReorderChats(ctx, chatIDs)
	if err != nil {
		return err
	}
	c.broadcast("chats_delta", map[string]any{"session_id": selection.SessionID, "chats": ordered})
	return nil
}

// Sessions returns sessions for the current workspace.
func (c *Controller) Sessions(ctx context.Context) (SessionState, error) {
	sessions, err := c.workspaceSessions(ctx)
	if err != nil {
		return SessionState{}, err
	}
	c.mu.RLock()
	projectRoot := c.projectRoot
	c.mu.RUnlock()
	regular, quick := splitSessions(sessions, false)
	return SessionState{ProjectRoot: projectRoot, Sessions: regular, QuickChats: quick, ScheduledJobs: c.scheduledJobCounts(ctx), RunningProcesses: c.runningProcessCounts()}, nil
}

// ManageableSessions returns workspace sessions including archived entries so
// management UIs can restore or delete them. Deleted sessions remain omitted.
func (c *Controller) ManageableSessions(ctx context.Context) (SessionState, error) {
	sessions, err := c.workspaceSessions(ctx)
	if err != nil {
		return SessionState{}, err
	}
	c.mu.RLock()
	projectRoot := c.projectRoot
	c.mu.RUnlock()
	regular, quick := splitSessions(sessions, true)
	return SessionState{ProjectRoot: projectRoot, Sessions: regular, QuickChats: quick, ScheduledJobs: c.scheduledJobCounts(ctx), RunningProcesses: c.runningProcessCounts()}, nil
}

// CreateSession creates a new session without changing controller selection.
func (c *Controller) CreateSession(ctx context.Context, title string, projectRoot string, createProjectRoot bool) (domain.Session, error) {
	if strings.TrimSpace(projectRoot) == "" {
		c.mu.RLock()
		projectRoot = c.projectRoot
		c.mu.RUnlock()
	}
	if c.agent == nil {
		return domain.Session{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.CreateSession(ctx, title, projectRoot, createProjectRoot)
	if err != nil {
		return domain.Session{}, err
	}
	session := owner.Snapshot().Session
	sessionState, err := c.Sessions(ctx)
	if err != nil {
		return domain.Session{}, err
	}
	c.broadcast("sessions_delta", sessionListPayload(sessionState, ""))
	return session, nil
}

// CreateQuickChat creates a standalone one-chat session without selecting it.
func (c *Controller) CreateQuickChat(ctx context.Context) (domain.Session, domain.Chat, error) {
	if c.agent == nil {
		return domain.Session{}, domain.Chat{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.CreateQuickSession(ctx)
	if err != nil {
		return domain.Session{}, domain.Chat{}, err
	}
	snapshot := owner.Snapshot()
	if len(snapshot.Chats) != 1 {
		return domain.Session{}, domain.Chat{}, fmt.Errorf("quick session must contain exactly one chat")
	}
	sessionState, err := c.Sessions(ctx)
	if err != nil {
		return domain.Session{}, domain.Chat{}, err
	}
	c.broadcast("sessions_delta", sessionListPayload(sessionState, ""))
	return snapshot.Session, snapshot.Chats[0], nil
}

// CreateVoiceChat creates a durable voice coordination session without selecting it.
func (c *Controller) CreateVoiceChat(ctx context.Context, title string) (domain.Session, domain.Chat, error) {
	if c.agent == nil {
		return domain.Session{}, domain.Chat{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.CreateVoiceSession(ctx, title)
	if err != nil {
		return domain.Session{}, domain.Chat{}, err
	}
	snapshot := owner.Snapshot()
	if len(snapshot.Chats) != 1 {
		return domain.Session{}, domain.Chat{}, fmt.Errorf("voice session must contain exactly one chat")
	}
	sessionState, err := c.Sessions(ctx)
	if err != nil {
		return domain.Session{}, domain.Chat{}, err
	}
	c.broadcast("sessions_delta", sessionListPayload(sessionState, ""))
	return snapshot.Session, snapshot.Chats[0], nil
}

// RenameSession updates a session title.
func (c *Controller) RenameSession(ctx context.Context, sessionID id.ID, title string) error {
	if sessionID == "" {
		return fmt.Errorf("session id is required")
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("session title is required")
	}
	if c.agent == nil {
		return fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	session := owner.Snapshot().Session
	if !c.sessionInWorkspace(session) {
		return fmt.Errorf("session %s does not belong to this workspace", sessionID)
	}
	updated, err := owner.Rename(ctx, title)
	if err != nil {
		return err
	}
	c.broadcast("sessions_delta", map[string]any{"session": updated})
	return nil
}

// DeleteSession deletes an idle session and switches away when it is selected.
func (c *Controller) DeleteSession(ctx context.Context, sessionID id.ID) error {
	if sessionID == "" {
		return fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	snapshot := owner.Snapshot()
	session := snapshot.Session
	if !c.sessionInWorkspace(session) {
		return fmt.Errorf("session %s does not belong to this workspace", sessionID)
	}
	chats := snapshot.Chats
	if err := c.ensureSessionIdle(ctx, owner, chats); err != nil {
		return err
	}
	if err := c.agent.DeleteSession(ctx, sessionID); err != nil {
		return err
	}
	sessionState, err := c.Sessions(ctx)
	if err != nil {
		return err
	}
	c.broadcast("sessions_delta", sessionListPayload(sessionState, sessionID))
	return nil
}

// CloseQuickChat deletes a quick chat, optionally cancelling active work first.
func (c *Controller) CloseQuickChat(ctx context.Context, sessionID id.ID, cancelActive bool) error {
	if sessionID == "" {
		return fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	snapshot := owner.Snapshot()
	if snapshot.Session.Kind != domain.SessionKindQuick {
		return fmt.Errorf("session %s is not a quick session", sessionID)
	}
	idleErr := c.ensureSessionIdle(ctx, owner, snapshot.Chats)
	switch {
	case idleErr == nil:
		err = c.agent.DeleteSession(ctx, sessionID)
	case !cancelActive:
		return fmt.Errorf("quick chat is active; cancellation confirmation is required")
	default:
		err = c.agent.DisposeQuickSession(ctx, sessionID)
	}
	if err != nil {
		return err
	}
	sessionState, err := c.Sessions(ctx)
	if err != nil {
		return err
	}
	c.broadcast("sessions_delta", sessionListPayload(sessionState, sessionID))
	return nil
}

// PromoteQuickChat converts an idle quick chat into a regular session.
func (c *Controller) PromoteQuickChat(ctx context.Context, sessionID id.ID, req agent.PromoteQuickRequest) (domain.Session, error) {
	if sessionID == "" {
		return domain.Session{}, fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return domain.Session{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return domain.Session{}, err
	}
	snapshot := owner.Snapshot()
	if snapshot.Session.Kind != domain.SessionKindQuick {
		return domain.Session{}, fmt.Errorf("session %s is not a quick session", sessionID)
	}
	if err := c.ensureSessionIdle(ctx, owner, snapshot.Chats); err != nil {
		return domain.Session{}, fmt.Errorf("quick chat must be idle before promotion: %w", err)
	}
	updated, err := c.agent.PromoteQuickSession(ctx, sessionID, req)
	if err != nil {
		return domain.Session{}, err
	}
	c.ensureSessionWorkspace(owner)
	sessionState, err := c.Sessions(ctx)
	if err != nil {
		return domain.Session{}, err
	}
	c.broadcast("sessions_delta", sessionListPayload(sessionState, ""))
	return updated, nil
}

func splitSessions(items []domain.Session, includeArchived bool) ([]domain.Session, []domain.Session) {
	regular := make([]domain.Session, 0, len(items))
	quick := make([]domain.Session, 0)
	for _, item := range items {
		if (!includeArchived && item.Archived) || !item.DeletedAt.IsZero() {
			continue
		}
		if item.Kind == domain.SessionKindQuick {
			quick = append(quick, item)
		} else {
			regular = append(regular, item)
		}
	}
	return regular, quick
}

func sessionListPayload(state SessionState, deleted id.ID) map[string]any {
	payload := map[string]any{"sessions": state.Sessions, "quick_chats": state.QuickChats}
	if deleted != "" {
		payload["deleted_session_id"] = deleted
	}
	return payload
}

func (c *Controller) ensureSessionIdle(ctx context.Context, owner *sessionpkg.Session, chats []domain.Chat) error {
	if owner == nil {
		return fmt.Errorf("session owner is required")
	}
	for _, chatRecord := range chats {
		if len(chatRecord.QueuedInputs) > 0 {
			return fmt.Errorf("session has active chats and cannot be deleted")
		}
		status, err := owner.ChatStatus(ctx, chatRecord.ID)
		if err != nil {
			return err
		}
		if status.Busy || status.QueuedInputs > 0 || status.PendingApprovals > 0 {
			return fmt.Errorf("session has active chats and cannot be deleted")
		}
	}
	return nil
}

type workspaceRefreshTrigger uint8

const (
	workspaceRefreshInitial workspaceRefreshTrigger = iota
	workspaceRefreshUser
	workspaceRefreshWatcher
	workspaceRefreshTimer
)

// RefreshWorkspaceForSelection requests a workspace scan for the selected session.
func (c *Controller) RefreshWorkspaceForSelection(ctx context.Context, selection Selection) (workspacepkg.SnapshotResult, error) {
	if selection.SessionID == "" {
		return workspacepkg.SnapshotResult{}, fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return workspacepkg.SnapshotResult{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		return workspacepkg.SnapshotResult{}, err
	}
	session := owner.Snapshot().Session
	if !c.sessionInWorkspace(session) {
		return workspacepkg.SnapshotResult{}, fmt.Errorf("session %s does not belong to this workspace", selection.SessionID)
	}
	if selected, ok := chatByID(owner.Snapshot().Chats, selection.ChatID); ok && selected.Worktree != nil {
		return workspacepkg.Snapshot(ctx, selected.WorkingDirectory(session))
	}
	if err := c.refreshSessionWorkspace(ctx, owner, workspaceRefreshUser); err != nil {
		return workspacepkg.SnapshotResult{}, err
	}
	return workspacepkg.SnapshotResult{Status: owner.WorkspaceStatus(), Diff: owner.WorkspaceDiff()}, nil
}

// PollWorkspaceForSelection refreshes the selected session's git status if
// the last scan is older than the refresh interval. Clients viewing a session
// poll it, which covers what the file watcher misses: trees too large to
// watch and changes it does not see. A change reaches clients as a delta.
func (c *Controller) PollWorkspaceForSelection(ctx context.Context, selection Selection) error {
	if selection.SessionID == "" || c.agent == nil {
		return nil
	}
	owner, err := c.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		return err
	}
	if !c.sessionInWorkspace(owner.Snapshot().Session) {
		return nil
	}
	minInterval := c.workspaceRefreshMinInterval
	if minInterval <= 0 {
		minInterval = defaultWorkspaceRefreshMinInterval
	}
	if refreshed := owner.WorkspaceStatus().RefreshedAt; !refreshed.IsZero() && time.Since(refreshed) < minInterval {
		return nil
	}
	return c.refreshSessionWorkspace(ctx, owner, workspaceRefreshTimer)
}

func (c *Controller) WorkspaceDiffForSelection(ctx context.Context, selection Selection) (workspacepkg.Diff, error) {
	if selection.SessionID == "" {
		return workspacepkg.Diff{}, fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return workspacepkg.Diff{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		return workspacepkg.Diff{}, err
	}
	session := owner.Snapshot().Session
	if !c.sessionInWorkspace(session) {
		return workspacepkg.Diff{}, fmt.Errorf("session %s does not belong to this workspace", selection.SessionID)
	}
	if selected, ok := chatByID(owner.Snapshot().Chats, selection.ChatID); ok && selected.Worktree != nil {
		snapshot, err := workspacepkg.Snapshot(ctx, selected.WorkingDirectory(session))
		return snapshot.Diff, err
	}
	return owner.WorkspaceDiff(), nil
}

// EnsureSessionWorkspace starts workspace monitoring for a selected session.
func (c *Controller) EnsureSessionWorkspace(ctx context.Context, sessionID id.ID) error {
	if sessionID == "" {
		return fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	session := owner.Snapshot().Session
	if !c.sessionInWorkspace(session) {
		return fmt.Errorf("session %s does not belong to this workspace", sessionID)
	}
	c.ensureSessionWorkspace(owner)
	return nil
}

func (c *Controller) refreshSessionWorkspace(ctx context.Context, owner *sessionpkg.Session, trigger workspaceRefreshTrigger) error {
	if owner == nil {
		return fmt.Errorf("session is required")
	}
	sessionID := owner.Snapshot().Session.ID
	minInterval := c.workspaceRefreshMinInterval
	if minInterval <= 0 {
		minInterval = defaultWorkspaceRefreshMinInterval
	}
	snapshot := c.workspaceSnapshot
	if snapshot == nil {
		snapshot = workspacepkg.Snapshot
	}
	force := trigger == workspaceRefreshInitial || trigger == workspaceRefreshUser || trigger == workspaceRefreshTimer
	return owner.RefreshWorkspace(ctx, snapshot, minInterval, force, func(result workspacepkg.SnapshotResult) {
		c.broadcastWorkspace(sessionID, result)
	})
}

func (c *Controller) ensureSessionWorkspace(owner *sessionpkg.Session) {
	if owner == nil {
		return
	}
	status := owner.WorkspaceStatus()
	c.replaceWorkspaceWatcher(owner)
	if status.RefreshedAt.IsZero() {
		go func() {
			if err := c.refreshSessionWorkspace(context.Background(), owner, workspaceRefreshInitial); err != nil {
				snapshot := owner.Snapshot()
				slog.Warn("initial workspace refresh failed", "session_id", snapshot.Session.ID, "project_root", snapshot.Session.ProjectRoot, "error", err)
			}
		}()
	}
}

func (c *Controller) broadcastWorkspace(sessionID id.ID, result workspacepkg.SnapshotResult) {
	c.broadcast("workspace_delta", map[string]any{"session_id": sessionID, "workspace_status": result.Status})
	if result.Status.Stale {
		return
	}
	c.broadcast("git_delta", map[string]any{"session_id": sessionID, "git_diff": result.Diff})
}

func (c *Controller) replaceWorkspaceWatcher(owner *sessionpkg.Session) {
	if owner == nil {
		return
	}
	sessionID := owner.Snapshot().Session.ID
	minInterval := c.workspaceRefreshMinInterval
	if minInterval <= 0 {
		minInterval = defaultWorkspaceRefreshMinInterval
	}
	snapshot := c.workspaceSnapshot
	if snapshot == nil {
		snapshot = workspacepkg.Snapshot
	}
	owner.ReplaceWorkspaceWatcher(snapshot, minInterval, func(result workspacepkg.SnapshotResult) {
		c.broadcastWorkspace(sessionID, result)
	})
}

// CompleteComposerForSelection returns command, skill, and reference completions
// for a composer token in an explicitly selected session.
func (c *Controller) CompleteComposerForSelection(ctx context.Context, selection Selection, text string, cursor int) (ComposerCompletions, error) {
	if cursor < 0 || cursor > len(text) {
		cursor = len(text)
	}
	if query, start, end, ok := composerCommandQuery(text, cursor); ok {
		items := matchingComposerCommands(query)
		if len(items) == 1 && items[0].Command == strings.TrimSpace(text[start:end]) {
			items = nil
		}
		out := ComposerCompletions{Kind: "command", Query: query, Start: start, End: end}
		for _, item := range items {
			out.Items = append(out.Items, ComposerCompletionItem{
				Label:       item.Command,
				InsertText:  item.Command,
				Description: item.Description,
				Kind:        "command",
			})
		}
		return out, nil
	}
	projectRoot := ""
	if selection.SessionID != "" {
		root, err := c.CheckoutRootForSelection(ctx, selection)
		if err != nil {
			return ComposerCompletions{}, err
		}
		projectRoot = root
	}
	if query, start, ok := composerSkillQuery(text, cursor); ok {
		if projectRoot == "" {
			return ComposerCompletions{}, fmt.Errorf("session id is required for skill completions")
		}
		items := c.matchingComposerSkills(projectRoot, query)
		if len(items) == 1 && strings.EqualFold(items[0].Name, query) {
			items = nil
		}
		out := ComposerCompletions{Kind: "skill", Query: query, Start: start, End: cursor}
		for _, item := range items {
			out.Items = append(out.Items, ComposerCompletionItem{
				Label:       "$" + item.Name,
				InsertText:  "$" + item.Name,
				Description: blankAsDash(item.Description),
				Kind:        string(item.Scope),
				Path:        item.Path,
			})
		}
		return out, nil
	}
	if query, start, end, pathMode, ok := composerMentionQuery(text, cursor); ok {
		if projectRoot == "" {
			return ComposerCompletions{}, fmt.Errorf("session id is required for file completions")
		}
		var matches []reference.Entry
		var err error
		if pathMode {
			matches, err = reference.PathCompletions(projectRoot, query, 50)
		} else {
			var catalog []reference.Entry
			catalog, err = reference.Entries(projectRoot)
			matches = reference.Search(catalog, query, 50)
		}
		if err != nil {
			return ComposerCompletions{}, err
		}
		out := ComposerCompletions{Kind: "reference", Query: query, Start: start, End: end}
		for _, item := range matches {
			out.Items = append(out.Items, ComposerCompletionItem{
				Label:       reference.DisplayToken(item.Path),
				InsertText:  reference.DisplayToken(item.Path),
				Description: item.Description,
				Kind:        string(item.Kind),
				Path:        item.Path,
			})
		}
		return out, nil
	}
	return ComposerCompletions{}, nil
}

// Providers returns the configured providers and catalog templates.
type composerCommand struct {
	Command     string
	Description string
}

var composerCommands = []composerCommand{
	{Command: "/chat new", Description: "Start a new chat"},
	{Command: "/compact", Description: "Compact the active chat; append instructions to guide the summary"},
	{Command: "/model", Description: "Select the chat model"},
	{Command: "/permissions", Description: "Change access settings"},
	{Command: "/providers", Description: "Configure providers"},
	{Command: "/sessions", Description: "Switch sessions"},
	{Command: "/settings", Description: "Open settings"},
}

func composerCommandQuery(value string, cursor int) (query string, start int, end int, ok bool) {
	if cursor < 0 || cursor > len(value) {
		cursor = len(value)
	}
	if cursor == 0 {
		return "", 0, 0, false
	}
	prefix := value[:cursor]
	start = 0
	for start < len(prefix) && isComposerWhitespace(rune(prefix[start])) {
		start++
	}
	if start >= cursor || value[start] != '/' {
		return "", 0, 0, false
	}
	if strings.ContainsAny(prefix[start:cursor], "\n\t") {
		return "", 0, 0, false
	}
	end = cursor
	query = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(value[start:cursor], "/")))
	return query, start, end, true
}

func matchingComposerCommands(query string) []composerCommand {
	query = strings.ToLower(strings.TrimSpace(query))
	out := make([]composerCommand, 0, len(composerCommands))
	for _, item := range composerCommands {
		command := strings.ToLower(strings.TrimPrefix(item.Command, "/"))
		if query == "" || strings.HasPrefix(command, query) {
			out = append(out, item)
		}
	}
	return out
}

func composerSkillQuery(value string, cursor int) (query string, start int, ok bool) {
	if cursor < 0 || cursor > len(value) {
		cursor = len(value)
	}
	if cursor == 0 || strings.TrimSpace(value) == "" {
		return "", 0, false
	}
	start, _ = composerTokenBounds(value, cursor)
	if start >= cursor || value[start] != '$' {
		return "", 0, false
	}
	for _, r := range value[start+1 : cursor] {
		if isComposerWhitespace(r) {
			return "", 0, false
		}
	}
	return strings.ToLower(strings.TrimSpace(strings.TrimPrefix(value[start:cursor], "$"))), start, true
}

func composerMentionQuery(value string, cursor int) (query string, start int, end int, pathMode bool, ok bool) {
	if cursor < 0 || cursor > len(value) {
		cursor = len(value)
	}
	if cursor == 0 || strings.TrimSpace(value) == "" {
		return "", 0, 0, false, false
	}
	start, end = composerTokenBounds(value, cursor)
	if start >= cursor || value[start] != '@' {
		return "", 0, 0, false, false
	}
	token := value[start:cursor]
	if strings.HasPrefix(token, `@"`) {
		query = strings.TrimSuffix(strings.TrimPrefix(token, `@"`), `"`)
	} else {
		query = strings.TrimPrefix(token, "@")
	}
	query = strings.TrimSpace(query)
	pathMode = strings.HasPrefix(query, "./") || strings.HasPrefix(query, "../") || strings.HasPrefix(query, "/")
	if pathMode {
		return query, start, end, pathMode, true
	}
	return strings.ToLower(query), start, end, pathMode, true
}

func composerTokenBounds(value string, cursor int) (start, end int) {
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(value) {
		cursor = len(value)
	}
	start = cursor
	for start > 0 && !isComposerTokenBoundary(rune(value[start-1])) {
		start--
	}
	end = cursor
	for end < len(value) && !isComposerTokenBoundary(rune(value[end])) {
		end++
	}
	return start, end
}

func isComposerWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n':
		return true
	default:
		return false
	}
}

func isComposerTokenBoundary(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '(', '[', '{':
		return true
	default:
		return false
	}
}

func (c *Controller) matchingComposerSkills(workdir string, query string) []skills.Skill {
	var matches []skills.Skill
	opts := skills.OptionsFromConfig(c.cfg)
	for _, item := range skills.DiscoverWithOptions(workdir, opts) {
		name := strings.ToLower(strings.TrimSpace(item.Name))
		if query == "" || strings.HasPrefix(name, query) {
			matches = append(matches, item)
		}
	}
	return matches
}

func blankAsDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}

func (c *Controller) workspaceSessions(ctx context.Context) ([]domain.Session, error) {
	if c.agent == nil {
		return nil, fmt.Errorf("no chat agent")
	}
	return c.agent.Sessions(ctx)
}

func (c *Controller) sessionInWorkspace(session domain.Session) bool {
	return session.ID != ""
}

func cloneTasksByKey(in map[string][]planning.Task) map[string][]planning.Task {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]planning.Task, len(in))
	for ref, tasks := range in {
		out[ref] = slices.Clone(tasks)
	}
	return out
}

func idleStatusesForChats(chats []domain.Chat) map[id.ID]ChatSidebarStatus {
	out := make(map[id.ID]ChatSidebarStatus, len(chats))
	for _, item := range chats {
		if item.ID == "" {
			continue
		}
		out[item.ID] = idleChatSidebarStatus(item.ID)
	}
	return out
}

func chatStatusesForChats(chats []domain.Chat, statuses map[id.ID]ChatSidebarStatus) []ChatSidebarStatus {
	out := make([]ChatSidebarStatus, 0, len(chats))
	for _, item := range chats {
		status, ok := statuses[item.ID]
		if !ok {
			status = idleChatSidebarStatus(item.ID)
		}
		out = append(out, status)
	}
	return out
}

func idleChatSidebarStatus(chatID id.ID) ChatSidebarStatus {
	return ChatSidebarStatus{ChatID: chatID, Status: string(chat.StatusIdle), StatusText: "Idle"}
}

func sidebarStatusFromSnapshot(snapshot chat.Snapshot) ChatSidebarStatus {
	value := string(snapshot.Status)
	if value == "" {
		value = string(chat.StatusIdle)
	}
	text := strings.TrimSpace(snapshot.StatusText)
	if text == "" {
		text = chatSidebarStatusText(value)
	}
	return ChatSidebarStatus{
		ChatID:           snapshot.Chat.ID,
		Status:           value,
		Busy:             snapshot.Active || value == string(chat.StatusRunningTools) || value == string(chat.StatusWaitingLLM) || value == string(chat.StatusStreamingResponse) || value == string(chat.StatusStreamingThoughts) || value == string(chat.StatusWaitingApproval) || value == string(chat.StatusWaitingInput),
		QueuedInputs:     len(snapshot.QueuedInputs),
		PendingApprovals: len(snapshot.Approvals),
		PendingUserInput: snapshot.PendingUserInput,
		StatusText:       text,
	}
}

func chatSidebarStatusText(status string) string {
	switch status {
	case string(chat.StatusWaitingLLM):
		return "Waiting for LLM"
	case string(chat.StatusStreamingThoughts):
		return "Streaming reasoning"
	case string(chat.StatusStreamingResponse):
		return "Streaming response"
	case string(chat.StatusRunningTools):
		return "Running tools"
	case string(chat.StatusWaitingApproval):
		return "Waiting for approval"
	case string(chat.StatusWaitingInput):
		return "Waiting for input"
	case string(chat.StatusErrored):
		return "Error"
	case string(chattool.RunStateFailed):
		return "Failed"
	case string(chattool.RunStateRunning):
		return "Running"
	case string(chattool.RunStateCompleted):
		return "Completed"
	case string(chattool.RunStateCancelled):
		return "Cancelled"
	default:
		return "Idle"
	}
}

func (c *Controller) resolveSelectedRuntime(ctx context.Context, selection Selection, allowDefaultChat bool) (*sessionpkg.Session, domain.Session, domain.Chat, *chat.Chat, error) {
	return c.resolveSelectedRuntimeWithTouch(ctx, selection, allowDefaultChat, true)
}

// resolveSelectedRuntimeWithoutTouch resolves an interactive command against the
// already-selected chat without synchronously rewriting selection metadata. The
// queue persistence path updates chat recency when it stores the command.
func (c *Controller) resolveSelectedRuntimeWithoutTouch(ctx context.Context, selection Selection, allowDefaultChat bool) (*sessionpkg.Session, domain.Session, domain.Chat, *chat.Chat, error) {
	return c.resolveSelectedRuntimeWithTouch(ctx, selection, allowDefaultChat, false)
}

func (c *Controller) resolveSelectedRuntimeWithTouch(ctx context.Context, selection Selection, allowDefaultChat, touch bool) (*sessionpkg.Session, domain.Session, domain.Chat, *chat.Chat, error) {
	owner, session, chatRecord, err := c.resolveSelectedChatWithTouch(ctx, selection, allowDefaultChat, touch)
	if err != nil {
		return nil, domain.Session{}, domain.Chat{}, nil, err
	}
	rt, err := owner.Chat(ctx, chatRecord.ID)
	if err != nil {
		return nil, domain.Session{}, domain.Chat{}, nil, err
	}
	return owner, session, chatRecord, rt, nil
}

func (c *Controller) resolveSelectedChatWithTouch(ctx context.Context, selection Selection, allowDefaultChat, touch bool) (*sessionpkg.Session, domain.Session, domain.Chat, error) {
	if selection.SessionID == "" {
		return nil, domain.Session{}, domain.Chat{}, fmt.Errorf("session id is required")
	}
	if c.agent == nil {
		return nil, domain.Session{}, domain.Chat{}, fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, selection.SessionID)
	if err != nil {
		return nil, domain.Session{}, domain.Chat{}, err
	}
	ownerSnapshot := owner.Snapshot()
	session := ownerSnapshot.Session
	if session.ID == "" {
		return nil, domain.Session{}, domain.Chat{}, fmt.Errorf("session %s not found", selection.SessionID)
	}
	if !c.sessionInWorkspace(session) {
		return nil, domain.Session{}, domain.Chat{}, fmt.Errorf("session %s does not belong to this workspace", selection.SessionID)
	}
	chatID := selection.ChatID
	if chatID == "" {
		if !allowDefaultChat {
			return nil, domain.Session{}, domain.Chat{}, fmt.Errorf("chat id is required")
		}
		chatRecord := newestOpenChat(ownerSnapshot.Chats)
		if chatRecord.ID == "" {
			chatRecord, err = owner.EnsureDefaultChat(ctx)
			if err != nil {
				return nil, domain.Session{}, domain.Chat{}, err
			}
		}
		chatID = chatRecord.ID
	}
	chatRecord, err := owner.EnsureChatModel(ctx, chatID, c.cfg.Defaults.ProviderID, c.cfg.Defaults.ModelID)
	if err != nil {
		return nil, domain.Session{}, domain.Chat{}, err
	}
	if touch {
		session, chatRecord, _, err = owner.TouchSelection(ctx, chatRecord.ID)
		if err != nil {
			return nil, domain.Session{}, domain.Chat{}, err
		}
	}
	chatRecord.PermissionProfile = ""
	c.ensureModelConfig(ctx, chatRecord.ProviderID, chatRecord.ModelID)
	return owner, session, chatRecord, nil
}

func (c *Controller) accessStateForSession(session domain.Session) AccessState {
	settings := session.AccessSettings
	c.mu.RLock()
	if accesssettings.IsZero(settings) {
		settings = c.cfg.Access
	}
	globalMounts := accesssettings.NormalizeMounts(c.cfg.GlobalMounts)
	c.mu.RUnlock()
	return AccessState{
		Settings:     accesssettings.Normalize(settings),
		Presets:      accesssettings.Presets(),
		GlobalMounts: globalMounts,
	}
}

func (c *Controller) broadcast(typ string, payload any) {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	c.nextSeq++
	evt := Event{Seq: c.nextSeq, Type: typ, Payload: payload}
	for _, ch := range c.subs {
		select {
		case ch <- evt:
		default:
		}
	}
}

func (c *Controller) contextWindowForChat(chatRecord domain.Chat) int {
	providerID := strings.TrimSpace(chatRecord.ProviderID)
	modelID := strings.TrimSpace(chatRecord.ModelID)
	c.mu.RLock()
	cfg := c.cfg
	c.mu.RUnlock()
	if chatRecord.UsesDefaultModel() {
		providerID = strings.TrimSpace(cfg.Defaults.ProviderID)
		modelID = strings.TrimSpace(cfg.Defaults.ModelID)
	}
	if providerID == "" || modelID == "" {
		if strings.TrimSpace(cfg.Defaults.ProviderID) != "" && strings.TrimSpace(cfg.Defaults.ModelID) != "" {
			return cfg.ContextWindow(cfg.Defaults.ProviderID, cfg.Defaults.ModelID)
		}
		return 32768
	}
	return cfg.ContextWindow(providerID, modelID)
}

func (c *Controller) modelInfoForChat(chatRecord domain.Chat) ModelInfo {
	providerID := strings.TrimSpace(chatRecord.ProviderID)
	modelID := strings.TrimSpace(chatRecord.ModelID)
	c.mu.RLock()
	cfg := c.cfg
	c.mu.RUnlock()
	followsDefault := chatRecord.UsesDefaultModel()
	if followsDefault {
		providerID = strings.TrimSpace(cfg.Defaults.ProviderID)
		modelID = strings.TrimSpace(cfg.Defaults.ModelID)
	}
	sourceProviderID, sourceModelID := cfg.ResolveModel(providerID, modelID)
	providerCfg, ok := cfg.Provider(sourceProviderID)
	if !ok {
		providerCfg = config.Provider{}
	}
	info := ModelInfo{
		ProviderID:       providerID,
		ProviderLabel:    providerEntryLabel(providerID, cfg.Providers[providerID]),
		ShowProvider:     enabledProviderCount(cfg) > 1,
		ModelID:          modelID,
		SourceProviderID: sourceProviderID,
		SourceModelID:    sourceModelID,
		ContextWindow:    c.contextWindowForChat(chatRecord),
		SupportsChat:     true,
		SupportsTools:    true,
		FollowsDefault:   followsDefault,
	}
	if sourceModelID == "" {
		return info
	}
	enriched, err := provider.NewCapabilityStore(cfg.StateDir()).EnrichModel(sourceProviderID, providerCfg, domain.Model{ID: sourceModelID})
	if err != nil {
		return info
	}
	info.SupportsChat = enriched.SupportsChat
	info.SupportsSTT = enriched.SupportsSTT
	info.MaxContextWindow = enriched.MaxContextWindow
	info.MaxOutputTokens = enriched.MaxOutputTokens
	info.MetadataSource = strings.TrimSpace(enriched.MetadataSource)
	info.SupportsTTS = enriched.SupportsTTS
	info.SupportsDecisions = enriched.SupportsDecisions
	info.SupportsTools = enriched.SupportsTools || (!enriched.ToolsKnown && enriched.SupportsChat)
	info.SupportsImages = enriched.SupportsImages
	info.SupportsPDFs = enriched.SupportsPDFs
	info.CapabilitiesKnown = enriched.CapabilitiesKnown
	info.CapabilitySource = strings.TrimSpace(enriched.CapabilitySource)
	return info
}

// enabledProviderCount counts the providers chats can use.
func enabledProviderCount(cfg config.Config) int {
	count := 0
	for _, item := range cfg.Providers {
		if !item.Disabled {
			count++
		}
	}
	return count
}

// modelOptionName names a model by itself, and adds its provider only when
// there is more than one to choose from.
func modelOptionName(cfg config.Config, providerLabel, modelID string) string {
	if enabledProviderCount(cfg) > 1 && providerLabel != "" {
		return modelID + " · " + providerLabel
	}
	return modelID
}

func newestOpenChat(chats []domain.Chat) domain.Chat {
	var best domain.Chat
	for _, item := range chats {
		if item.Archived || item.ID == "" {
			continue
		}
		if best.ID == "" || item.UpdatedAt.After(best.UpdatedAt) || (item.UpdatedAt.Equal(best.UpdatedAt) && item.ID > best.ID) {
			best = item
		}
	}
	return best
}

func chatByID(chats []domain.Chat, chatID id.ID) (domain.Chat, bool) {
	for _, item := range chats {
		if item.ID == chatID {
			return item, true
		}
	}
	return domain.Chat{}, false
}

// Touch avoids stale-session ordering when a renderer action changes state.
func Touch(now time.Time, chat *domain.Chat) {
	if chat != nil {
		chat.UpdatedAt = now
	}
}

func isStreamTextEvent(event *domain.Event) bool {
	return event != nil && (event.Kind == domain.EventKindMessageDelta || event.Kind == domain.EventKindReasoning)
}

// WorktreesForSelection inspects or safely cleans up a session's managed checkouts.
func (c *Controller) WorktreesForSelection(ctx context.Context, selection Selection, operation, chatID string) ([]chattool.WorktreeStatus, error) {
	owner, session, selected, _, err := c.resolveSelectedRuntimeWithoutTouch(ctx, selection, true)
	if err != nil {
		return nil, err
	}
	control := owner.ChatToolControl(selected.ID).(chattool.WorktreeControl)
	return control.ManageWorktrees(ctx, session.ID, selected.ID, operation, chatID)
}

// CheckoutRootForSelection resolves file browsing and completions against the
// same checkout used by the selected chat's tools.
func (c *Controller) CheckoutRootForSelection(ctx context.Context, selection Selection) (string, error) {
	session, err := c.SessionByID(ctx, selection.SessionID)
	if err != nil {
		return "", err
	}
	if selection.ChatID == "" {
		return session.ProjectRoot, nil
	}
	if c.agent == nil {
		return "", fmt.Errorf("no chat agent")
	}
	owner, err := c.agent.LoadSession(ctx, session.ID)
	if err != nil {
		return "", err
	}
	selected, ok := chatByID(owner.Snapshot().Chats, selection.ChatID)
	if !ok {
		return "", fmt.Errorf("chat %s does not belong to session %s", selection.ChatID, selection.SessionID)
	}
	return selected.WorkingDirectory(session), nil
}
