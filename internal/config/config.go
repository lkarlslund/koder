package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/permissionprofile"
	toml "github.com/pelletier/go-toml/v2"
)

type UI struct {
	Theme        string `toml:"theme"`
	AutoContinue bool   `toml:"auto_continue"`
	TTS          TTS    `toml:"tts"`
}

type TTS struct {
	Enabled        bool    `toml:"enabled"`
	ProviderID     string  `toml:"provider_id"`
	ModelID        string  `toml:"model_id"`
	Voice          string  `toml:"voice"`
	ResponseFormat string  `toml:"response_format"`
	Speed          float64 `toml:"speed,omitempty"`
	PCMSampleRate  int     `toml:"pcm_sample_rate,omitempty"`
}

// Voice configures the remote speech services and PCM wire formats used by
// native voice calls. Speech recognition receives a WAV-wrapped, mono PCM16
// utterance; speech synthesis streams raw mono PCM16 back to the caller.
type Voice struct {
	STTProviderID       string `toml:"stt_provider_id"`
	STTModelID          string `toml:"stt_model_id"`
	STTLanguage         string `toml:"stt_language"`
	TTSProviderID       string `toml:"tts_provider_id"`
	TTSModelID          string `toml:"tts_model_id"`
	TTSVoice            string `toml:"tts_voice"`
	TTSLanguage         string `toml:"tts_language"`
	InputSampleRate     int    `toml:"input_sample_rate"`
	OutputSampleRate    int    `toml:"output_sample_rate"`
	MaxUtteranceSeconds int    `toml:"max_utterance_seconds"`
}

type Store struct {
	Backend string `toml:"backend"`
}

type Thinking struct {
	CavemanEnabled     bool   `toml:"caveman_enabled"`
	CavemanProviderID  string `toml:"caveman_provider_id"`
	CavemanModelID     string `toml:"caveman_model_id"`
	CavemanPrompt      string `toml:"caveman_prompt"`
	CavemanParallelism int    `toml:"caveman_parallelism,omitempty"`
	CavemanMinTokens   int    `toml:"caveman_min_tokens,omitempty"`
}

type Defaults struct {
	ProviderID           string `toml:"provider_id"`
	ModelID              string `toml:"model_id"`
	FollowForNewSessions bool   `toml:"follow_for_new_sessions,omitempty"`
	FollowForNewChats    bool   `toml:"follow_for_new_chats,omitempty"`
}

type Compaction struct {
	ProviderID    string `toml:"provider_id"`
	ModelID       string `toml:"model_id"`
	AutoAtPercent int    `toml:"auto_at_percent"`
	KeepToolCalls int    `toml:"keep_tool_calls"`
}

type Tools struct {
	Enabled ToolDefaults `toml:"enabled"`
}

// Skills controls the portable Agent Skills catalog. Disabled entries are
// canonical SKILL.md paths or directories, so identically named skills at a
// lower precedence can still become active.
type Skills struct {
	Disabled        []string `toml:"disabled"`
	CatalogMaxChars int      `toml:"catalog_max_chars"`
}

// BrowserChrome configures Koder's own sandboxed Chrome engine, which Koder
// launches and owns.
type BrowserChrome struct {
	Enabled    bool   `toml:"enabled"`
	Executable string `toml:"executable,omitempty"`
	Headed     bool   `toml:"headed"`
}

// BrowserUserChrome configures attaching to a Chrome the user already runs,
// instead of Koder starting its own.
type BrowserUserChrome struct {
	Enabled bool `toml:"enabled"`
	// Attach names the running Chrome: "auto" finds it through the
	// DevToolsActivePort file that Chrome writes when remote debugging is on,
	// and an address such as http://127.0.0.1:9222 or a ws:// DevTools URL
	// names it directly.
	Attach string `toml:"attach,omitempty"`
}

// BrowserObscura configures Koder's bundled Obscura engine, which Koder starts
// as a CDP server on demand and attaches to.
type BrowserObscura struct {
	Enabled    bool   `toml:"enabled"`
	Executable string `toml:"executable,omitempty"`
	Stealth    bool   `toml:"stealth,omitempty"`
}

// BrowserTask configures the model that drives browser tasks. An empty model
// uses the chat's own model; set a provider and model to pin another.
type BrowserTask struct {
	ModelProviderID string `toml:"model_provider_id,omitempty"`
	ModelID         string `toml:"model_id,omitempty"`
	MaxSteps        int    `toml:"max_steps"`
}

// normalizeBrowser migrates the pre-engine flat browser settings into the
// engine sub-structs and fills task defaults. Migration runs only when no
// engine sub-struct is configured yet, so a config that already uses the
// sub-structs is left untouched.
func normalizeBrowser(b *Browser, def Browser) {
	noEngines := b.Chrome == (BrowserChrome{}) &&
		b.UserChrome == (BrowserUserChrome{}) &&
		b.Obscura == (BrowserObscura{})
	if noEngines && b.Enabled {
		if b.Attach != "" {
			b.UserChrome = BrowserUserChrome{Enabled: true, Attach: b.Attach}
		} else {
			b.Chrome = BrowserChrome{Enabled: true, Executable: b.Executable, Headed: b.Headed}
		}
		// The legacy task engine decided whether Obscura ran at all.
		if b.TaskEngine == "" || b.TaskEngine == "obscura" {
			b.Obscura.Enabled = true
		}
	}
	if b.Task == (BrowserTask{}) {
		b.Task = BrowserTask{
			ModelProviderID: b.TaskDecisionProviderID,
			ModelID:         b.TaskDecisionModelID,
			MaxSteps:        b.TaskMaxSteps,
		}
	}
	// The flat task fields mirror the task section, which wins, so settings
	// that still read them show the model the task really uses.
	b.TaskDecisionProviderID, b.TaskDecisionModelID = b.Task.ModelProviderID, b.Task.ModelID
	b.Chrome.Executable = strings.TrimSpace(b.Chrome.Executable)
	b.UserChrome.Attach = strings.TrimSpace(b.UserChrome.Attach)
	b.Obscura.Executable = strings.TrimSpace(b.Obscura.Executable)
	b.Task.ModelProviderID = strings.TrimSpace(b.Task.ModelProviderID)
	b.Task.ModelID = strings.TrimSpace(b.Task.ModelID)
	if b.Task.MaxSteps <= 0 {
		b.Task.MaxSteps = def.Task.MaxSteps
	}
	if b.Task.MaxSteps > 32 {
		b.Task.MaxSteps = 32
	}
	b.TaskMaxSteps = b.Task.MaxSteps
}

// hasTable reports whether TOML data declares the named table.
func hasTable(data []byte, name string) bool {
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) == "["+name+"]" {
			return true
		}
	}
	return false
}

type Browser struct {
	// Chrome, UserChrome and Obscura each configure one browser engine. A tab
	// is opened in one named engine and every later action follows that tab.
	Chrome     BrowserChrome     `toml:"chrome"`
	UserChrome BrowserUserChrome `toml:"user_chrome"`
	Obscura    BrowserObscura    `toml:"obscura"`
	// Task configures the model and step budget for browser tasks.
	Task BrowserTask `toml:"task"`

	OperationTimeout time.Duration `toml:"operation_timeout"`
	MaxTabsPerChat   int           `toml:"max_tabs_per_chat"`
	MaxTabsGlobal    int           `toml:"max_tabs_global"`

	// The fields below are the pre-engine flat settings. They are kept so old
	// configs load unchanged; normalizeBrowser migrates them into the engine
	// sub-structs above. New configuration should use the sub-structs.
	Enabled    bool   `toml:"enabled"`
	Executable string `toml:"executable"`
	Attach     string `toml:"attach,omitempty"`
	Headed     bool   `toml:"headed"`
	TaskEngine string `toml:"task_engine"`
	// TaskDecisionProviderID and TaskDecisionModelID pin the decision model
	// that ranks task links; empty uses the chat's own model.
	TaskDecisionProviderID string `toml:"task_decision_provider_id,omitempty"`
	TaskDecisionModelID    string `toml:"task_decision_model_id,omitempty"`
	TaskMaxSteps           int    `toml:"task_max_steps"`
	// LegacyTaskDecisionURL is the endpoint setting that decision providers
	// replaced. Startup detection migrates it into a provider.
	LegacyTaskDecisionURL string `toml:"task_decision_url,omitempty"`
}

// Codex configures the per-chat Codex app-server turn backend. Authentication
// and model configuration are seeded from the OS account running Koder unless
// Home explicitly selects another source CODEX_HOME directory.
type Codex struct {
	Enabled    bool   `toml:"enabled"`
	Executable string `toml:"executable"`
	Home       string `toml:"home"`
}

// Claude configures the per-chat Claude Code turn backend. Every chat shares
// the credentials in the OS account's Claude Code configuration unless
// ConfigDir selects another CLAUDE_CONFIG_DIR.
type Claude struct {
	Enabled    bool   `toml:"enabled"`
	Executable string `toml:"executable"`
	ConfigDir  string `toml:"config_dir"`
}

type Provider struct {
	TemplateID              string            `toml:"template_id,omitempty"` // no longer used; providers have no templates
	Kind                    string            `toml:"kind"`
	AuthMethod              string            `toml:"auth_method,omitempty"`
	Name                    string            `toml:"name"`
	BaseURL                 string            `toml:"base_url"`
	Transport               string            `toml:"transport,omitempty"`
	APIKey                  string            `toml:"api_key"`
	APIKeyEnv               string            `toml:"api_key_env"`
	Headers                 map[string]string `toml:"headers"`
	Stream                  bool              `toml:"stream"`
	Timeout                 time.Duration     `toml:"timeout"`
	Disabled                bool              `toml:"disabled"`
	PromptProgressMode      string            `toml:"prompt_progress_mode"`
	PromptProgressProbed    bool              `toml:"prompt_progress_probed"`
	PromptProgressSupported bool              `toml:"prompt_progress_supported"`
	// Not omitempty: go-toml leaves out every time.Time tagged so, set or not.
	PromptProgressCheckedAt time.Time         `toml:"prompt_progress_checked_at"`
	PromptProgressTarget    string            `toml:"prompt_progress_target,omitempty"`
	Features                *ProviderFeatures `toml:"features,omitempty"`
}

// ProviderFeatures records which endpoints detection found on a provider's
// server. Every provider uses the same client; features decide what it may
// call and which kinds its models are. Nil means the provider is undetected.
type ProviderFeatures struct {
	CheckedAt     time.Time `toml:"checked_at"`
	Chat          bool      `toml:"chat"`
	Decisions     bool      `toml:"decisions"`
	Speech        bool      `toml:"speech"`
	Transcription bool      `toml:"transcription"`
	LlamaProps    bool      `toml:"llama_props"`
	// TemplateKwargs reports that the server takes chat_template_kwargs.
	TemplateKwargs bool `toml:"chat_template_kwargs"`
}

// ModelConfig stores settings for one provider/model pair.
type ModelConfig struct {
	ProviderID       string         `toml:"provider_id"`
	ModelID          string         `toml:"model_id"`
	SourceProviderID string         `toml:"source_provider_id,omitempty"`
	SourceModelID    string         `toml:"source_model_id,omitempty"`
	ContextWindow    int            `toml:"context_window"`
	ModelPreset      string         `toml:"model_preset"`
	Options          map[string]any `toml:"options,omitempty"`
	ExtraBody        map[string]any `toml:"extra_body,omitempty"`
	Temperature      *float64       `toml:"temperature,omitempty"`
	TopP             *float64       `toml:"top_p,omitempty"`
	MinP             *float64       `toml:"min_p,omitempty"`
	TopK             int            `toml:"top_k,omitempty"`
	RepeatPenalty    *float64       `toml:"repeat_penalty,omitempty"`
	ThinkingMode     string         `toml:"thinking_mode,omitempty"`
	ThinkingBudget   int            `toml:"thinking_budget,omitempty"`
	ReasoningEffort  string         `toml:"reasoning_effort,omitempty"`
}

type MCPServer struct {
	Name                 string            `toml:"name"`
	URL                  string            `toml:"url"`
	Headers              map[string]string `toml:"headers"`
	Disabled             bool              `toml:"disabled"`
	StartupTimeout       time.Duration     `toml:"startup_timeout"`
	RequestTimeout       time.Duration     `toml:"request_timeout"`
	DisableStandaloneSSE bool              `toml:"disable_standalone_sse"`
	BearerToken          string            `toml:"bearer_token"`
	BearerTokenEnv       string            `toml:"bearer_token_env"`
	// AlwaysLoad sends this server's tool schemas with every model request.
	// Otherwise the model sees only their names and loads a schema with
	// tool_search when it needs one.
	AlwaysLoad bool `toml:"always_load"`
}

type PermissionRules = permissionprofile.Rules
type PermissionProfile = permissionprofile.Profile
type PermissionRule = permissionprofile.Rule
type ToolPolicy = permissionprofile.ToolPolicy

type ToolDefaults map[domain.ToolKind]bool

type Config struct {
	Defaults         Defaults                `toml:"defaults"`
	Compaction       Compaction              `toml:"compaction"`
	MaxToolLoopSteps int                     `toml:"max_tool_loop_steps"`
	MaxChildChats    int                     `toml:"max_child_chats"`
	Tools            Tools                   `toml:"tools"`
	Skills           Skills                  `toml:"skills"`
	Providers        map[string]Provider     `toml:"providers"`
	Models           []ModelConfig           `toml:"models"`
	MCPServers       map[string]MCPServer    `toml:"mcp_servers"`
	Permissions      PermissionRules         `toml:"permissions"`
	ToolPermissions  ToolPolicy              `toml:"tool_permissions"`
	Access           accesssettings.Settings `toml:"access"`
	GlobalMounts     []accesssettings.Mount  `toml:"global_mounts"`
	Store            Store                   `toml:"store"`
	UI               UI                      `toml:"ui"`
	Voice            Voice                   `toml:"voice"`
	Thinking         Thinking                `toml:"thinking"`
	Browser          Browser                 `toml:"browser"`
	Codex            Codex                   `toml:"codex"`
	Claude           Claude                  `toml:"claude"`
	Search           Search                  `toml:"search"`
	path             string
	configDir        string
	stateDir         string
	cacheDir         string
	managedAssetsDir string
}

// Search configures the web_search tool's providers.
type Search struct {
	// Order lists provider IDs, most preferred first. Providers it leaves
	// out follow in their default order.
	Order     []string                  `toml:"order,omitempty"`
	Providers map[string]SearchProvider `toml:"providers,omitempty"`
}

// SearchProvider configures one web search provider.
type SearchProvider struct {
	// Enabled overrides the provider's default; providers that work with no
	// settings are on by default.
	Enabled   *bool  `toml:"enabled,omitempty"`
	APIKey    string `toml:"api_key,omitempty"`
	APIKeyEnv string `toml:"api_key_env,omitempty"`
	BaseURL   string `toml:"base_url,omitempty"`
}

// EnabledOr reports whether the provider is on, given its default.
func (p SearchProvider) EnabledOr(def bool) bool {
	if p.Enabled == nil {
		return def
	}
	return *p.Enabled
}

// ResolvedAPIKey is the API key, read from APIKeyEnv when no key is set.
func (p SearchProvider) ResolvedAPIKey() string {
	if key := strings.TrimSpace(p.APIKey); key != "" {
		return key
	}
	if env := strings.TrimSpace(p.APIKeyEnv); env != "" {
		return strings.TrimSpace(os.Getenv(env))
	}
	return ""
}

type LoadOptions struct {
	DataDir string
}

func (d *ToolDefaults) UnmarshalTOML(data []byte) error {
	var raw map[string]bool
	if err := toml.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed := make(ToolDefaults, len(raw))
	for name, enabled := range raw {
		kind, err := parseToolDefaultKind(name)
		if err != nil {
			continue
		}
		parsed[kind] = enabled
	}
	*d = parsed
	return nil
}

const providerConfigurationHint = "configure at least one provider in config.toml and set defaults.provider_id"
const defaultMaxToolLoopSteps = 500
const defaultMaxChildChats = 1
const defaultAutoCompactAt = 80
const defaultCompactionKeepToolCalls = 2
const defaultCavemanParallelism = 1
const defaultBrowserTimeout = 30 * time.Second
const defaultBrowserTabsPerChat = 8
const defaultBrowserTabsGlobal = 32
const defaultBrowserTaskMaxSteps = 8
const DefaultCavemanMinTokens = 64
const maxCompactionKeepToolCalls = 10
const oldDefaultCavemanThinkingPrompt = "Rewrite the following model thinking as concise caveman talk. Remove unnecessary filler words. Keep only useful intent, constraints, and decisions. Return only the rewritten thinking.\n\nThinking:\n{{thinking}}"
const previousDefaultCavemanThinkingPrompt = `Rewrite MODEL_THINKING into concise caveman notes for later context.

Rules:
- Output only the rewritten notes.
- Do not explain the task.
- Do not analyze the request.
- Do not include "Thinking Process", numbered steps, markdown headings, or filler.
- Keep useful intent, constraints, decisions, and next action only.
- Use short blunt phrases. Max 6 lines.

MODEL_THINKING:
{{thinking}}`
const DefaultCavemanThinkingPrompt = `Compress hidden model thinking into terse notes for future context replay.

Rules:
- Output only notes; no headings, markdown, labels, preamble, or explanation.
- Use short blunt caveman-style phrases.
- Keep only durable facts, constraints, decisions, plan, blockers, and next action.
- Drop self-talk, uncertainty filler, restated instructions, apologies, and scaffolding.
- If nothing durable remains, output nothing.
- Be much shorter than input; prefer 1-6 short lines.`

func Load() (Config, error) {
	return LoadWithOptions(LoadOptions{})
}

func LoadWithOptions(opts LoadOptions) (Config, error) {
	cfg := Default()
	paths, err := resolvePaths(opts)
	if err != nil {
		return Config{}, err
	}
	cfg.configDir = paths.configDir
	cfg.stateDir = paths.stateDir
	cfg.cacheDir = paths.cacheDir
	cfg.managedAssetsDir = paths.managedAssetsDir
	cfg.path = paths.configPath

	if err := os.MkdirAll(cfg.configDir, 0o755); err != nil {
		return Config{}, fmt.Errorf("create config dir: %w", err)
	}
	if err := os.MkdirAll(cfg.stateDir, 0o755); err != nil {
		return Config{}, fmt.Errorf("create state dir: %w", err)
	}
	if err := os.MkdirAll(cfg.cacheDir, 0o755); err != nil {
		return Config{}, fmt.Errorf("create cache dir: %w", err)
	}

	data, err := os.ReadFile(cfg.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if err := cfg.Save(); err != nil {
				return Config{}, err
			}
			return cfg, nil
		}
		return Config{}, fmt.Errorf("read config: %w", err)
	}

	if err := toml.NewDecoder(bytes.NewReader(data)).EnableUnmarshalerInterface().Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if !strings.Contains(string(data), "auto_continue") {
		cfg.UI.AutoContinue = true
	}
	if !strings.Contains(string(data), "[browser]") {
		cfg.Browser = Default().Browser
	} else {
		// Decoding starts from the defaults, so an engine table the file does
		// not have arrives filled in. Clear the ones a pre-engine file lacks,
		// so normalizeBrowser migrates its flat settings instead.
		if !hasTable(data, "browser.chrome") && !hasTable(data, "browser.user_chrome") && !hasTable(data, "browser.obscura") {
			cfg.Browser.Chrome = BrowserChrome{}
			cfg.Browser.UserChrome = BrowserUserChrome{}
			cfg.Browser.Obscura = BrowserObscura{}
		}
		if !hasTable(data, "browser.task") {
			cfg.Browser.Task = BrowserTask{}
		}
	}
	if !strings.Contains(string(data), "[codex]") {
		cfg.Codex = Default().Codex
	}
	if !strings.Contains(string(data), "[claude]") {
		cfg.Claude = Default().Claude
	}
	cfg.configDir = paths.configDir
	cfg.stateDir = paths.stateDir
	cfg.cacheDir = paths.cacheDir
	cfg.managedAssetsDir = paths.managedAssetsDir
	cfg.path = paths.configPath
	cfg.applyDefaults()
	return cfg, nil
}

func Default() Config {
	builtinToolKinds := domain.BuiltinToolKinds()
	toolDefaults := make(ToolDefaults, len(builtinToolKinds))
	for _, kind := range builtinToolKinds {
		toolDefaults[kind] = true
	}
	toolDefaults[domain.ToolKindBash] = false
	return Config{
		MaxToolLoopSteps: defaultMaxToolLoopSteps,
		MaxChildChats:    defaultMaxChildChats,
		Compaction: Compaction{
			AutoAtPercent: defaultAutoCompactAt,
			KeepToolCalls: defaultCompactionKeepToolCalls,
		},
		Tools: Tools{Enabled: toolDefaults},
		Browser: Browser{
			Chrome:           BrowserChrome{Enabled: true, Headed: true},
			Obscura:          BrowserObscura{Enabled: true},
			Task:             BrowserTask{MaxSteps: defaultBrowserTaskMaxSteps},
			OperationTimeout: defaultBrowserTimeout,
			MaxTabsPerChat:   defaultBrowserTabsPerChat,
			MaxTabsGlobal:    defaultBrowserTabsGlobal,
			Enabled:          true,
			Headed:           true,
			TaskEngine:       "obscura",
			TaskMaxSteps:     defaultBrowserTaskMaxSteps,
		},
		Codex:           Codex{Enabled: true, Executable: "codex"},
		Claude:          Claude{Enabled: true, Executable: "claude"},
		Providers:       map[string]Provider{},
		Models:          []ModelConfig{},
		MCPServers:      map[string]MCPServer{},
		Access:          accesssettings.Default(),
		ToolPermissions: permissionprofile.DefaultToolPolicy(),
		Permissions: PermissionRules{
			Profile: "default",
			Profiles: map[string]PermissionProfile{
				"default": {
					Root:      string(permissionprofile.ModeReadOnly),
					Workspace: string(permissionprofile.ModeReadWrite),
				},
				"readonly": {
					Root:      string(permissionprofile.ModeReadOnly),
					Workspace: string(permissionprofile.ModeReadOnly),
				},
				"dev-network": {
					Network:   true,
					Root:      string(permissionprofile.ModeReadOnly),
					Workspace: string(permissionprofile.ModeReadWrite),
				},
				"full-access": {
					Network:   true,
					Root:      string(permissionprofile.ModeReadWrite),
					Workspace: string(permissionprofile.ModeReadWrite),
				},
			},
		},
		Store: Store{
			Backend: "pebble",
		},
		UI: UI{
			Theme:        "dark",
			AutoContinue: true,
			TTS: TTS{
				Voice:          "alloy",
				ResponseFormat: "wav",
				Speed:          1,
				PCMSampleRate:  24000,
			},
		},
		Voice: Voice{
			STTLanguage:         "auto",
			TTSVoice:            "alloy",
			TTSLanguage:         "en",
			InputSampleRate:     16000,
			OutputSampleRate:    24000,
			MaxUtteranceSeconds: 60,
		},
		Thinking: Thinking{
			CavemanPrompt:      DefaultCavemanThinkingPrompt,
			CavemanParallelism: defaultCavemanParallelism,
			CavemanMinTokens:   DefaultCavemanMinTokens,
		},
		Skills: Skills{CatalogMaxChars: 12_000},
	}
}

func (c *Config) applyDefaults() {
	def := Default()
	if c.Skills.CatalogMaxChars <= 0 {
		c.Skills.CatalogMaxChars = def.Skills.CatalogMaxChars
	}
	if c.Skills.CatalogMaxChars < 512 {
		c.Skills.CatalogMaxChars = 512
	}
	c.Skills.Disabled = normalizeSkillPaths(c.Skills.Disabled)
	c.Codex.Executable = strings.TrimSpace(c.Codex.Executable)
	if c.Codex.Executable == "" {
		c.Codex.Executable = def.Codex.Executable
	}
	c.Claude.Executable = strings.TrimSpace(c.Claude.Executable)
	if c.Claude.Executable == "" {
		c.Claude.Executable = def.Claude.Executable
	}
	if c.MaxToolLoopSteps <= 0 {
		c.MaxToolLoopSteps = def.MaxToolLoopSteps
	}
	if c.MaxChildChats <= 0 {
		c.MaxChildChats = def.MaxChildChats
	}
	c.Browser.Executable = strings.TrimSpace(c.Browser.Executable)
	c.Browser.Attach = strings.TrimSpace(c.Browser.Attach)
	c.Browser.TaskEngine = strings.TrimSpace(c.Browser.TaskEngine)
	if c.Browser.TaskEngine == "" {
		c.Browser.TaskEngine = def.Browser.TaskEngine
	}
	c.Browser.TaskDecisionProviderID = strings.TrimSpace(c.Browser.TaskDecisionProviderID)
	c.Browser.TaskDecisionModelID = strings.TrimSpace(c.Browser.TaskDecisionModelID)
	c.Browser.LegacyTaskDecisionURL = strings.TrimSpace(c.Browser.LegacyTaskDecisionURL)
	if c.Browser.TaskMaxSteps <= 0 {
		c.Browser.TaskMaxSteps = def.Browser.TaskMaxSteps
	}
	if c.Browser.TaskMaxSteps > 32 {
		c.Browser.TaskMaxSteps = 32
	}
	normalizeBrowser(&c.Browser, def.Browser)
	if c.Browser.OperationTimeout <= 0 {
		c.Browser.OperationTimeout = def.Browser.OperationTimeout
	}
	if c.Browser.OperationTimeout > 120*time.Second {
		c.Browser.OperationTimeout = 120 * time.Second
	}
	if c.Browser.MaxTabsPerChat <= 0 {
		c.Browser.MaxTabsPerChat = def.Browser.MaxTabsPerChat
	}
	if c.Browser.MaxTabsGlobal <= 0 {
		c.Browser.MaxTabsGlobal = def.Browser.MaxTabsGlobal
	}
	if c.Browser.MaxTabsGlobal < c.Browser.MaxTabsPerChat {
		c.Browser.MaxTabsGlobal = c.Browser.MaxTabsPerChat
	}
	if c.Compaction.AutoAtPercent <= 0 {
		c.Compaction.AutoAtPercent = def.Compaction.AutoAtPercent
	}
	c.Compaction.KeepToolCalls = NormalizeCompactionKeepToolCalls(c.Compaction.KeepToolCalls)
	if c.Providers == nil {
		c.Providers = def.Providers
	}
	if c.MCPServers == nil {
		c.MCPServers = def.MCPServers
	}
	if c.Tools.Enabled == nil {
		c.Tools.Enabled = cloneToolDefaults(def.Tools.Enabled)
	}
	pruneToolDefaults(c.Tools.Enabled)
	for _, kind := range domain.BuiltinToolKinds() {
		if _, ok := c.Tools.Enabled[kind]; !ok {
			c.Tools.Enabled[kind] = def.Tools.Enabled[kind]
		}
	}
	if c.Permissions.Profile == "" {
		c.Permissions.Profile = def.Permissions.Profile
	}
	if accesssettings.IsZero(c.Access) {
		c.Access = def.Access
	}
	c.Access = accesssettings.Normalize(c.Access)
	c.GlobalMounts = accesssettings.NormalizeMounts(c.GlobalMounts)
	if c.Store.Backend == "" {
		c.Store.Backend = def.Store.Backend
	}
	if c.Permissions.Profiles == nil {
		c.Permissions.Profiles = cloneProfiles(def.Permissions.Profiles)
	}
	mergeBuiltinPermissionProfileDefaults(c.Permissions.Profiles, def.Permissions.Profiles)
	for name, profile := range c.Permissions.Profiles {
		profile.Rules = nil
		c.Permissions.Profiles[name] = permissionprofile.Normalize(profile)
	}
	if _, ok := c.Permissions.Profiles[c.Permissions.Profile]; !ok {
		c.Permissions.Profile = def.Permissions.Profile
	}
	c.ToolPermissions = c.ToolPermissions.Normalize()
	if c.UI.Theme == "" {
		c.UI.Theme = def.UI.Theme
		c.UI.AutoContinue = def.UI.AutoContinue
	}
	c.UI.TTS.ProviderID = strings.TrimSpace(c.UI.TTS.ProviderID)
	c.UI.TTS.ModelID = strings.TrimSpace(c.UI.TTS.ModelID)
	c.UI.TTS.Voice = strings.TrimSpace(c.UI.TTS.Voice)
	if c.UI.TTS.Voice == "" {
		c.UI.TTS.Voice = def.UI.TTS.Voice
	}
	c.UI.TTS.ResponseFormat = strings.ToLower(strings.TrimSpace(c.UI.TTS.ResponseFormat))
	if c.UI.TTS.ResponseFormat == "" {
		c.UI.TTS.ResponseFormat = def.UI.TTS.ResponseFormat
	}
	if c.UI.TTS.Speed <= 0 {
		c.UI.TTS.Speed = def.UI.TTS.Speed
	}
	if c.UI.TTS.PCMSampleRate <= 0 {
		c.UI.TTS.PCMSampleRate = def.UI.TTS.PCMSampleRate
	}
	c.Voice.STTProviderID = strings.TrimSpace(c.Voice.STTProviderID)
	c.Voice.STTModelID = strings.TrimSpace(c.Voice.STTModelID)
	c.Voice.STTLanguage = strings.TrimSpace(c.Voice.STTLanguage)
	if c.Voice.STTLanguage == "" {
		c.Voice.STTLanguage = def.Voice.STTLanguage
	}
	c.Voice.TTSProviderID = strings.TrimSpace(c.Voice.TTSProviderID)
	c.Voice.TTSModelID = strings.TrimSpace(c.Voice.TTSModelID)
	c.Voice.TTSVoice = strings.TrimSpace(c.Voice.TTSVoice)
	if c.Voice.TTSVoice == "" {
		c.Voice.TTSVoice = def.Voice.TTSVoice
	}
	c.Voice.TTSLanguage = strings.TrimSpace(c.Voice.TTSLanguage)
	if c.Voice.TTSLanguage == "" {
		c.Voice.TTSLanguage = def.Voice.TTSLanguage
	}
	if c.Voice.InputSampleRate <= 0 {
		c.Voice.InputSampleRate = def.Voice.InputSampleRate
	}
	if c.Voice.OutputSampleRate <= 0 {
		c.Voice.OutputSampleRate = def.Voice.OutputSampleRate
	}
	if c.Voice.MaxUtteranceSeconds <= 0 {
		c.Voice.MaxUtteranceSeconds = def.Voice.MaxUtteranceSeconds
	}
	c.Thinking.CavemanProviderID = strings.TrimSpace(c.Thinking.CavemanProviderID)
	c.Thinking.CavemanModelID = strings.TrimSpace(c.Thinking.CavemanModelID)
	if c.Thinking.CavemanParallelism <= 0 {
		c.Thinking.CavemanParallelism = defaultCavemanParallelism
	}
	if c.Thinking.CavemanMinTokens <= 0 {
		c.Thinking.CavemanMinTokens = DefaultCavemanMinTokens
	}
	switch strings.TrimSpace(c.Thinking.CavemanPrompt) {
	case "":
		c.Thinking.CavemanPrompt = def.Thinking.CavemanPrompt
	case oldDefaultCavemanThinkingPrompt, previousDefaultCavemanThinkingPrompt:
		c.Thinking.CavemanPrompt = DefaultCavemanThinkingPrompt
	}
	fallbackProvider := providerDefaults()
	for id, provider := range c.Providers {
		if provider.Kind == "" {
			provider.Kind = "openai-compatible"
		}
		if provider.Timeout == 0 {
			provider.Timeout = fallbackProvider.Timeout
		}
		provider.PromptProgressMode = NormalizePromptProgressMode(provider.PromptProgressMode)
		if provider.Transport = NormalizeTransport(provider.Transport); provider.Transport == "" {
			provider.Transport = InferTransport(provider)
		}
		if provider.PromptProgressProbed && !PromptProgressObservationValid(provider) {
			provider.PromptProgressProbed = false
			provider.PromptProgressSupported = false
			provider.PromptProgressCheckedAt = time.Time{}
			provider.PromptProgressTarget = ""
		}
		if provider.Headers == nil {
			provider.Headers = map[string]string{}
		}
		c.Providers[id] = provider
	}
	c.Models = normalizeModelConfigs(c.Models)
	for id, server := range c.MCPServers {
		if server.Headers == nil {
			server.Headers = map[string]string{}
		}
		if server.StartupTimeout <= 0 {
			server.StartupTimeout = mcpServerDefaults().StartupTimeout
		}
		if server.RequestTimeout <= 0 {
			server.RequestTimeout = mcpServerDefaults().RequestTimeout
		}
		c.MCPServers[id] = server
	}
}

func (c Config) Save() error {
	data, err := toml.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(c.path, data, 0o644); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

func (c Config) Path() string {
	return c.path
}

func (c Config) StateDir() string {
	return c.stateDir
}

func (c Config) WithStateDir(path string) Config {
	c.stateDir = strings.TrimSpace(path)
	return c
}

func (c Config) CacheDir() string {
	return c.cacheDir
}

func (c Config) WithManagedAssetsDir(path string) Config {
	c.managedAssetsDir = strings.TrimSpace(path)
	return c
}

func (c Config) ManagedAssetsDir() string {
	if strings.TrimSpace(c.managedAssetsDir) != "" {
		return c.managedAssetsDir
	}
	return managedAssetsDir()
}

func (c Config) Provider(id string) (Provider, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Provider{}, false
	}
	p, ok := c.Providers[id]
	if !ok {
		return Provider{}, false
	}
	if p.APIKey == "" && p.APIKeyEnv != "" {
		p.APIKey = strings.TrimSpace(os.Getenv(p.APIKeyEnv))
	}
	return p, true
}

func (c Config) MCPServer(id string) (MCPServer, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return MCPServer{}, false
	}
	server, ok := c.MCPServers[id]
	if !ok {
		return MCPServer{}, false
	}
	if server.BearerToken == "" && server.BearerTokenEnv != "" {
		server.BearerToken = strings.TrimSpace(os.Getenv(server.BearerTokenEnv))
	}
	return server, true
}

func (c Config) RequireProvider() error {
	if len(c.Providers) == 0 {
		return fmt.Errorf("no providers configured; %s", providerConfigurationHint)
	}
	if strings.TrimSpace(c.Defaults.ProviderID) == "" {
		return fmt.Errorf("defaults.provider_id is not set; %s", providerConfigurationHint)
	}
	if _, ok := c.Provider(c.Defaults.ProviderID); !ok {
		return fmt.Errorf("default provider %q not configured; %s", c.Defaults.ProviderID, providerConfigurationHint)
	}
	return nil
}

func (c Config) HasUsableProvider(id string) bool {
	provider, ok := c.Provider(id)
	if !ok {
		return false
	}
	return !provider.Disabled
}

func (c Config) HasUsableDefaultProvider() bool {
	return c.HasUsableProvider(c.Defaults.ProviderID)
}

// ModelConfig returns the configured settings for a provider/model pair.
func (c Config) ModelConfig(providerID, modelID string) (ModelConfig, bool) {
	providerID = strings.TrimSpace(providerID)
	modelID = strings.TrimSpace(modelID)
	if providerID == "" || modelID == "" {
		return ModelConfig{}, false
	}
	for _, model := range c.Models {
		if strings.TrimSpace(model.ProviderID) == providerID && strings.TrimSpace(model.ModelID) == modelID {
			return normalizeModelConfig(model), true
		}
	}
	return ModelConfig{}, false
}

// ResolveModel returns the provider/model id that should be sent to the provider.
func (c Config) ResolveModel(providerID, modelID string) (string, string) {
	providerID = strings.TrimSpace(providerID)
	modelID = strings.TrimSpace(modelID)
	if providerID == domain.DefaultModelReference && modelID == domain.DefaultModelReference {
		providerID = strings.TrimSpace(c.Defaults.ProviderID)
		modelID = strings.TrimSpace(c.Defaults.ModelID)
	}
	if model, ok := c.ModelConfig(providerID, modelID); ok {
		sourceProviderID := strings.TrimSpace(model.SourceProviderID)
		sourceModelID := strings.TrimSpace(model.SourceModelID)
		if sourceProviderID == "" {
			sourceProviderID = providerID
		}
		if sourceModelID != "" {
			return sourceProviderID, sourceModelID
		}
	}
	return providerID, modelID
}

// SetModelConfig inserts or replaces settings for a provider/model pair.
func (c *Config) SetModelConfig(model ModelConfig) {
	model = normalizeModelConfig(model)
	if model.ProviderID == "" || model.ModelID == "" {
		return
	}
	for idx := range c.Models {
		if strings.TrimSpace(c.Models[idx].ProviderID) == model.ProviderID && strings.TrimSpace(c.Models[idx].ModelID) == model.ModelID {
			c.Models[idx] = model
			c.Models = normalizeModelConfigs(c.Models)
			return
		}
	}
	c.Models = append(c.Models, model)
	c.Models = normalizeModelConfigs(c.Models)
}

// ContextWindow returns the configured context window for a provider/model pair.
func (c Config) ContextWindow(providerID, modelID string) int {
	if model, ok := c.ModelConfig(providerID, modelID); ok && model.ContextWindow > 0 {
		return model.ContextWindow
	}
	return 32768
}

// ModelPreset returns the configured request preset for a provider/model pair.
func (c Config) ModelPreset(providerID, modelID string) string {
	if model, ok := c.ModelConfig(providerID, modelID); ok {
		return strings.TrimSpace(model.ModelPreset)
	}
	return "auto"
}

// ModelRequestOptions returns request-level settings for a provider/model pair.
func (c Config) ModelRequestOptions(providerID, modelID string) ModelConfig {
	model, _ := c.ModelConfig(providerID, modelID)
	sourceProviderID, sourceModelID := c.ResolveModel(providerID, modelID)
	if sourceProviderID != "" {
		model.ProviderID = sourceProviderID
	}
	if sourceModelID != "" {
		model.ModelID = sourceModelID
	}
	return model
}

func normalizeModelConfigs(src []ModelConfig) []ModelConfig {
	seen := map[string]int{}
	out := make([]ModelConfig, 0, len(src))
	for _, model := range src {
		model = normalizeModelConfig(model)
		if model.ProviderID == "" || model.ModelID == "" {
			continue
		}
		key := model.ProviderID + "\x00" + model.ModelID
		if idx, ok := seen[key]; ok {
			out[idx] = model
			continue
		}
		seen[key] = len(out)
		out = append(out, model)
	}
	slices.SortFunc(out, func(a, b ModelConfig) int {
		if cmp := strings.Compare(a.ProviderID, b.ProviderID); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ModelID, b.ModelID)
	})
	return out
}

func normalizeModelConfig(model ModelConfig) ModelConfig {
	model.ProviderID = strings.TrimSpace(model.ProviderID)
	model.ModelID = strings.TrimSpace(model.ModelID)
	model.SourceProviderID = strings.TrimSpace(model.SourceProviderID)
	model.SourceModelID = strings.TrimSpace(model.SourceModelID)
	if model.SourceProviderID == model.ProviderID {
		model.SourceProviderID = ""
	}
	if model.SourceModelID == model.ModelID && model.SourceProviderID == "" {
		model.SourceModelID = ""
	}
	model.ModelPreset = strings.TrimSpace(model.ModelPreset)
	if model.ModelPreset == "" {
		model.ModelPreset = "auto"
	}
	if len(model.ExtraBody) == 0 {
		model.ExtraBody = nil
	}
	if len(model.Options) == 0 {
		model.Options = nil
	}
	model.ThinkingMode = normalizeThinkingMode(model.ThinkingMode)
	if model.ThinkingBudget < 0 {
		model.ThinkingBudget = 0
	}
	model.ReasoningEffort = normalizeReasoningEffort(model.ReasoningEffort)
	return model
}

func normalizeThinkingMode(mode string) string {
	switch strings.TrimSpace(strings.ToLower(mode)) {
	case "enabled", "disabled":
		return strings.TrimSpace(strings.ToLower(mode))
	default:
		return "auto"
	}
}

func normalizeReasoningEffort(effort string) string {
	effort = strings.TrimSpace(strings.ToLower(effort))
	if effort == "auto" {
		return ""
	}
	return effort
}

func providerDefaults() Provider {
	return Provider{
		Headers:            map[string]string{},
		Stream:             true,
		Timeout:            10 * time.Minute,
		Disabled:           false,
		PromptProgressMode: "auto",
	}
}

func NormalizePromptProgressMode(value string) string {
	switch strings.TrimSpace(strings.ToLower(value)) {
	case "enabled", "disabled":
		return strings.TrimSpace(strings.ToLower(value))
	default:
		return "auto"
	}
}

// PromptProgressObservationTarget identifies the endpoint whose learned
// prompt-progress capability is cached. Credentials and cosmetic labels do not
// affect the capability and are intentionally excluded.
func PromptProgressObservationTarget(provider Provider) string {
	kind := strings.ToLower(strings.TrimSpace(provider.Kind))
	baseURL := strings.ToLower(strings.TrimRight(strings.TrimSpace(provider.BaseURL), "/"))
	return kind + "|" + baseURL
}

func PromptProgressObservationValid(provider Provider) bool {
	return provider.PromptProgressProbed &&
		!provider.PromptProgressCheckedAt.IsZero() &&
		provider.PromptProgressTarget == PromptProgressObservationTarget(provider)
}

// promptProgressRecheckAfter is how long a server's rejection of prompt
// progress stands before Koder asks again: servers gain support.
const promptProgressRecheckAfter = 7 * 24 * time.Hour

// PromptProgressRecheckDue reports whether a recorded rejection of prompt
// progress is old enough to ask the server again.
func PromptProgressRecheckDue(provider Provider, now time.Time) bool {
	return PromptProgressObservationValid(provider) && !provider.PromptProgressSupported &&
		now.Sub(provider.PromptProgressCheckedAt) >= promptProgressRecheckAfter
}

func WithPromptProgressObservation(provider Provider, supported bool, checkedAt time.Time) Provider {
	if checkedAt.IsZero() {
		checkedAt = time.Now()
	}
	provider.PromptProgressMode = NormalizePromptProgressMode(provider.PromptProgressMode)
	provider.PromptProgressProbed = true
	provider.PromptProgressSupported = supported
	provider.PromptProgressCheckedAt = checkedAt
	provider.PromptProgressTarget = PromptProgressObservationTarget(provider)
	return provider
}

func NormalizeCompactionKeepToolCalls(value int) int {
	if value <= 0 {
		return defaultCompactionKeepToolCalls
	}
	return min(value, maxCompactionKeepToolCalls)
}

func mcpServerDefaults() MCPServer {
	return MCPServer{
		Headers:        map[string]string{},
		StartupTimeout: 10 * time.Second,
		RequestTimeout: 30 * time.Second,
		Disabled:       false,
	}
}

func cloneProfiles(src map[string]PermissionProfile) map[string]PermissionProfile {
	dst := make(map[string]PermissionProfile, len(src))
	for name, profile := range src {
		rules := make([]PermissionRule, len(profile.Rules))
		copy(rules, profile.Rules)
		mounts := slices.Clone(profile.Mounts)
		dst[name] = PermissionProfile{
			Network:   profile.Network,
			Root:      profile.Root,
			Workspace: profile.Workspace,
			Mounts:    mounts,
			Rules:     rules,
		}
	}
	return dst
}

func cloneToolDefaults(src ToolDefaults) ToolDefaults {
	dst := make(ToolDefaults, len(src))
	for kind, enabled := range src {
		dst[kind] = enabled
	}
	return dst
}

func pruneToolDefaults(defaults ToolDefaults) {
	builtinToolKinds := domain.BuiltinToolKinds()
	known := make(map[domain.ToolKind]struct{}, len(builtinToolKinds))
	for _, kind := range builtinToolKinds {
		known[kind] = struct{}{}
	}
	for kind := range defaults {
		if _, ok := known[kind]; !ok {
			delete(defaults, kind)
		}
	}
}

var toolDefaultKindAliases = map[string]domain.ToolKind{
	"execcleanupbackground":     domain.ToolKindExecCleanup,
	"milestoneadditems":         domain.ToolKindMilestoneAdd,
	"milestoneplananddecompose": domain.ToolKindMilestonePlan,
	"milestoneupdateitem":       domain.ToolKindMilestoneUpdate,
}

var toolNameSeparators = strings.NewReplacer("_", "", "-", "")

// builtinToolKindsByCanonicalName maps each built-in tool kind's lowercase
// name, without separators, to the kind.
var builtinToolKindsByCanonicalName = sync.OnceValue(func() map[string]domain.ToolKind {
	kinds := domain.BuiltinToolKinds()
	out := make(map[string]domain.ToolKind, len(kinds))
	for _, kind := range kinds {
		canonical := toolNameSeparators.Replace(strings.ToLower(kind.String()))
		if _, exists := out[canonical]; !exists {
			out[canonical] = kind
		}
	}
	return out
})

func parseToolDefaultKind(name string) (domain.ToolKind, error) {
	trimmed := strings.TrimSpace(name)
	normalized := toolNameSeparators.Replace(strings.ToLower(trimmed))
	if kind, ok := toolDefaultKindAliases[normalized]; ok {
		return kind, nil
	}
	if kind := domain.ToolKind(trimmed); slices.Contains(domain.BuiltinToolKinds(), kind) {
		return kind, nil
	}
	if kind, ok := builtinToolKindsByCanonicalName()[normalized]; ok {
		return kind, nil
	}
	return "", fmt.Errorf("unknown tool default %q", name)
}

func mergeBuiltinPermissionProfileDefaults(dst map[string]PermissionProfile, defaults map[string]PermissionProfile) {
	for name, defProfile := range defaults {
		existing, ok := dst[name]
		if !ok {
			dst[name] = permissionprofile.Normalize(defProfile)
			continue
		}
		if existing.Root == "" {
			existing.Root = defProfile.Root
		}
		if existing.Workspace == "" {
			existing.Workspace = defProfile.Workspace
		}
		if name == "dev-network" || name == permissionprofile.ProfileFullAccess {
			existing.Network = defProfile.Network
		}
		dst[name] = permissionprofile.Normalize(existing)
	}
}

func configDir() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "koder")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "koder")
}

func stateDir() string {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "koder")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "koder")
}

func cacheDir() string {
	if dir := os.Getenv("XDG_CACHE_HOME"); dir != "" {
		return filepath.Join(dir, "koder")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "koder")
}

func managedAssetsDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".koder")
}

func normalizeSkillPaths(paths []string) []string {
	home, _ := os.UserHomeDir()
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if path == "~" && home != "" {
			path = home
		} else if strings.HasPrefix(path, "~/") && home != "" {
			path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
		if abs, err := filepath.Abs(path); err == nil {
			path = filepath.Clean(abs)
		} else {
			path = filepath.Clean(path)
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	return out
}

type resolvedPaths struct {
	configDir        string
	stateDir         string
	cacheDir         string
	managedAssetsDir string
	configPath       string
}

func resolvePaths(opts LoadOptions) (resolvedPaths, error) {
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = strings.TrimSpace(os.Getenv("KODER_DATA_DIR"))
	}
	if dataDir == "" {
		cfgDir := configDir()
		return resolvedPaths{
			configDir:        cfgDir,
			stateDir:         stateDir(),
			cacheDir:         cacheDir(),
			managedAssetsDir: managedAssetsDir(),
			configPath:       filepath.Join(cfgDir, "config.toml"),
		}, nil
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return resolvedPaths{}, fmt.Errorf("resolve data dir: %w", err)
	}
	return resolvedPaths{
		configDir:        abs,
		stateDir:         filepath.Join(abs, "state"),
		cacheDir:         filepath.Join(abs, "cache"),
		managedAssetsDir: filepath.Join(abs, "assets"),
		configPath:       filepath.Join(abs, "config.toml"),
	}, nil
}
