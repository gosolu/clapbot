package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Config represents the top-level ~/.clapbot/config.toml structure.
type Config struct {
	Layout         Layout                     `toml:"-"`
	DefaultAgent   string                     `toml:"default_agent"`
	DefaultProfile string                     `toml:"default_profile"`
	Paths          PathsConfig                `toml:"paths,omitempty"`
	ContextBudget  int                        `toml:"context_budget"`
	GatewayAddr    string                     `toml:"gateway_addr"`
	GatewayToken   string                     `toml:"gateway_token,omitempty"`
	Logging        LoggingConfig              `toml:"logging,omitempty"`
	Profiles       map[string]ProfileConfig   `toml:"profiles"`
	Permissions    PermissionsConfig          `toml:"permissions"`
	Channels       ChannelsConfig             `toml:"channels"`
	Web            WebConfig                  `toml:"web"`
	FxEmbed        FxEmbedConfig              `toml:"fxembed,omitempty"`
	Mode           string                     `toml:"mode,omitempty"` // chat | superagent (default: chat)
	SuperAgent     SuperAgentConfig           `toml:"superagent,omitempty"`
	PromptCache    PromptCacheConfig          `toml:"prompt_cache,omitempty"`
	Resilience     ResilienceConfig           `toml:"resilience,omitempty"`
	Hooks          HooksConfig                `toml:"hooks,omitempty"`
	CodeMode       CodeModeConfig             `toml:"codemode,omitempty"`
	MCPServers     map[string]MCPServerConfig `toml:"mcp_servers"`
}

// CodeModeConfig configures Clapbot's in-process JavaScript Code Mode runtime.
// When enabled, the agent can discover tools via BM25 search and compose them in
// sandboxed JavaScript through the code_execute tool.
type CodeModeConfig struct {
	Enabled        bool     `toml:"enabled,omitempty"`
	Mode           string   `toml:"mode,omitempty"`             // "hybrid" (default) | "only"
	Pinned         []string `toml:"pinned,omitempty"`           // tool names/globs to keep directly exposed
	TimeoutSeconds int      `toml:"timeout_seconds,omitempty"`  // default: 60, max: 300
	MaxToolCalls   int      `toml:"max_tool_calls,omitempty"`   // default: 50
	MaxConcurrency int      `toml:"max_concurrency,omitempty"`  // default: 4
	MaxResultBytes int      `toml:"max_result_bytes,omitempty"` // default: 262144
	EnableLLM      *bool    `toml:"enable_llm,omitempty"`       // default: true
	MaxExecutions  int      `toml:"max_executions,omitempty"`   // default: 50
}

// EffectiveMode returns the normalized Code Mode operating mode ("hybrid" or "only").
func (c CodeModeConfig) EffectiveMode() string {
	if strings.EqualFold(strings.TrimSpace(c.Mode), "only") {
		return "only"
	}
	return "hybrid"
}

// EffectiveTimeoutSeconds returns the per-execution timeout in seconds (default 60, max 300).
func (c CodeModeConfig) EffectiveTimeoutSeconds() int {
	if c.TimeoutSeconds <= 0 {
		return 60
	}
	if c.TimeoutSeconds > 300 {
		return 300
	}
	return c.TimeoutSeconds
}

// EffectiveMaxToolCalls returns the max nested tool calls per execution (default 50).
func (c CodeModeConfig) EffectiveMaxToolCalls() int {
	if c.MaxToolCalls <= 0 {
		return 50
	}
	return c.MaxToolCalls
}

// EffectiveMaxConcurrency returns the max concurrent nested tool calls (default 4).
func (c CodeModeConfig) EffectiveMaxConcurrency() int {
	if c.MaxConcurrency <= 0 {
		return 4
	}
	return c.MaxConcurrency
}

// EffectiveMaxResultBytes returns the max serialized result size in bytes (default 262144).
func (c CodeModeConfig) EffectiveMaxResultBytes() int {
	if c.MaxResultBytes <= 0 {
		return 262144
	}
	return c.MaxResultBytes
}

// EffectiveMaxExecutions returns how many terminal execution audit rows to retain (default 50).
func (c CodeModeConfig) EffectiveMaxExecutions() int {
	if c.MaxExecutions <= 0 {
		return 50
	}
	return c.MaxExecutions
}

// LLMEnabled reports whether the one-shot llm() helper is exposed inside scripts (default true).
func (c CodeModeConfig) LLMEnabled() bool {
	if c.EnableLLM == nil {
		return true
	}
	return *c.EnableLLM
}

// ResilienceConfig configures gosolu/react v0.2.3 runtime resilience primitives
// (reactive overflow recovery, doom-loop detection, length continuation, and budgets).
type ResilienceConfig struct {
	OverflowRecovery     *bool `toml:"overflow_recovery,omitempty"`       // default: true
	OverflowMaxRetries   int   `toml:"overflow_max_retries,omitempty"`    // default: 2
	LoopDetector         *bool `toml:"loop_detector,omitempty"`           // default: true
	LoopMaxIdentical     int   `toml:"loop_max_identical,omitempty"`      // default: 3
	LoopMaxCycles        int   `toml:"loop_max_cycles,omitempty"`         // default: 3
	LoopMaxWarnings      int   `toml:"loop_max_warnings,omitempty"`       // default: 1
	AutoContinueOnLength *int  `toml:"auto_continue_on_length,omitempty"` // default: 2 (0 disables)
	ModelTimeoutSeconds  *int  `toml:"model_timeout_seconds,omitempty"`   // default: 120 (0 disables)
	MaxToolCalls         int   `toml:"max_tool_calls,omitempty"`          // 0 = unlimited
	MaxWallSeconds       int   `toml:"max_wall_seconds,omitempty"`        // 0 = unlimited
}

// OverflowRecoveryEnabled reports whether reactive context-overflow recovery is enabled.
func (r ResilienceConfig) OverflowRecoveryEnabled() bool {
	if r.OverflowRecovery == nil {
		return true
	}
	return *r.OverflowRecovery
}

// EffectiveOverflowMaxRetries returns the configured emergency compaction retry bound.
func (r ResilienceConfig) EffectiveOverflowMaxRetries() int {
	if r.OverflowMaxRetries <= 0 {
		return 2
	}
	return r.OverflowMaxRetries
}

// LoopDetectorEnabled reports whether doom-loop detection is enabled.
func (r ResilienceConfig) LoopDetectorEnabled() bool {
	if r.LoopDetector == nil {
		return true
	}
	return *r.LoopDetector
}

// EffectiveLoopMaxIdentical returns the threshold for repeated identical tool calls.
func (r ResilienceConfig) EffectiveLoopMaxIdentical() int {
	if r.LoopMaxIdentical <= 0 {
		return 3
	}
	return r.LoopMaxIdentical
}

// EffectiveLoopMaxCycles returns the threshold for period-2 alternating tool call cycles.
func (r ResilienceConfig) EffectiveLoopMaxCycles() int {
	if r.LoopMaxCycles <= 0 {
		return 3
	}
	return r.LoopMaxCycles
}

// EffectiveLoopMaxWarnings returns how many warnings are injected before stopping on a loop.
func (r ResilienceConfig) EffectiveLoopMaxWarnings() int {
	if r.LoopMaxWarnings == 0 {
		return 1
	}
	return r.LoopMaxWarnings
}

// EffectiveAutoContinueOnLength returns max StopLength auto-continuations (default 2; 0 disables).
func (r ResilienceConfig) EffectiveAutoContinueOnLength() int {
	if r.AutoContinueOnLength == nil {
		return 2
	}
	if *r.AutoContinueOnLength < 0 {
		return 0
	}
	return *r.AutoContinueOnLength
}

// EffectiveModelTimeoutSeconds returns per-model-call timeout in seconds (default 120; 0 disables).
func (r ResilienceConfig) EffectiveModelTimeoutSeconds() int {
	if r.ModelTimeoutSeconds == nil {
		return 120
	}
	if *r.ModelTimeoutSeconds < 0 {
		return 0
	}
	return *r.ModelTimeoutSeconds
}

// HooksConfig configures deterministic user lifecycle shell command hooks.
type HooksConfig struct {
	BeforePrompt []CommandHookConfig `toml:"before_prompt,omitempty"`
	PreTool      []CommandHookConfig `toml:"pre_tool,omitempty"`
	PostTool     []CommandHookConfig `toml:"post_tool,omitempty"`
	OnRunEnd     []CommandHookConfig `toml:"on_run_end,omitempty"`
}

// CommandHookConfig defines a single shell command hook triggered on a lifecycle event.
// Exit 0 permits execution (and optionally injects stdout as context on before_prompt/post_tool);
// Exit 2 deterministically blocks the action (with stderr/stdout as reason).
type CommandHookConfig struct {
	Matcher        string `toml:"matcher,omitempty"`         // glob or pipe-separated tool patterns, e.g. "edit_file|write_file"
	Command        string `toml:"command"`                   // shell command; receives JSON event payload on stdin
	TimeoutSeconds int    `toml:"timeout_seconds,omitempty"` // default: 10
}

// PromptCacheConfig tunes prompt prefix stability, clock throttling, output spilling, and compaction.
type PromptCacheConfig struct {
	TimeRefreshMinutes int    `toml:"time_refresh_minutes,omitempty"` // default: 10 (<=0 uses 10)
	SpillMaxBytes      int    `toml:"spill_max_bytes,omitempty"`      // default: 50000 (~12.5K tokens); <0 disables
	CompactionProfile  string `toml:"compaction_profile,omitempty"`   // empty = reuse active session profile for KV cache hit
}

// SuperAgentConfig configures Clapbot's proactive super-agent mode.
type SuperAgentConfig struct {
	AcceptMode     string           `toml:"accept_mode,omitempty"` // off | observe | auto
	MaxSlots       int              `toml:"max_slots,omitempty"`   // concurrency limit (default: 3)
	PrepareCommand string           `toml:"prepare_command,omitempty"`
	Rules          []SuperAgentRule `toml:"rules,omitempty"`
}

// SuperAgentRule defines a proactive rule for autonomous work assessment.
type SuperAgentRule struct {
	Name         string `toml:"name"`
	Instructions string `toml:"instructions"`
	Enabled      bool   `toml:"enabled"`
}

// IsSuperAgent reports whether superagent mode is active.
func (c *Config) IsSuperAgent() bool {
	return strings.EqualFold(strings.TrimSpace(c.Mode), "superagent")
}

// ProfileConfig defines a named LLM provider and model profile.
type ProfileConfig struct {
	Provider        string   `toml:"provider"` // openai | anthropic | deepseek | gemini | opencode | openrouter | mock
	Model           string   `toml:"model"`
	APIKey          string   `toml:"api_key"`
	BaseURL         string   `toml:"base_url,omitempty"`
	WireAPI         string   `toml:"wire_api,omitempty"`         // chat | responses
	ContextBudget   int      `toml:"context_budget,omitempty"`   // optional per-profile compaction budget override
	ReasoningEffort string   `toml:"reasoning_effort,omitempty"` // low | medium | high | xhigh
	CacheTTL        string   `toml:"cache_ttl,omitempty"`        // anthropic prompt cache TTL: "5m" | "1h"
	SessionHeader   string   `toml:"session_header,omitempty"`   // optional DeepSeek session affinity HTTP header override
	Referer         string   `toml:"referer,omitempty"`          // OpenRouter HTTP-Referer attribution header
	Title           string   `toml:"title,omitempty"`            // OpenRouter X-OpenRouter-Title attribution header
	Categories      []string `toml:"categories,omitempty"`       // OpenRouter X-OpenRouter-Categories attribution header
}

// PermissionsConfig defines tool permission policies.
type PermissionsConfig struct {
	Mode  string   `toml:"mode"` // allow_all | rules
	Allow []string `toml:"allow,omitempty"`
	Ask   []string `toml:"ask,omitempty"`
	Deny  []string `toml:"deny,omitempty"`
}

// LoggingConfig configures structured logging with xslog.
type LoggingConfig struct {
	Level  string `toml:"level,omitempty"`  // debug | info | warn | error
	Format string `toml:"format,omitempty"` // text | json
	Source bool   `toml:"source,omitempty"` // include source file & line (shortened)
	File   string `toml:"file,omitempty"`   // log file path (e.g. ~/.clapbot/logs/clapbot.log)
}

// ChannelsConfig configures chat app and source integrations.
type ChannelsConfig struct {
	Telegram TelegramConfig `toml:"telegram"`
	Feishu   FeishuConfig   `toml:"feishu"`
	Wechat   WechatConfig   `toml:"wechat"`
	GitHub   GitHubConfig   `toml:"github,omitempty"`
}

// WechatConfig configures the WeChat (Weixin iLink Bot) channel.
type WechatConfig struct {
	Enabled      bool     `toml:"enabled"`
	BotToken     string   `toml:"bot_token"`
	BaseURL      string   `toml:"base_url,omitempty"`     // default: https://ilinkai.weixin.qq.com
	CDNBaseURL   string   `toml:"cdn_base_url,omitempty"` // default: https://novac2c.cdn.weixin.qq.com/c2c
	AccountID    string   `toml:"account_id,omitempty"`   // ilink_bot_id from QR login
	UserID       string   `toml:"user_id,omitempty"`      // owner ilink_user_id from QR login
	AllowedUsers []string `toml:"allowed_users"`
	RouteTag     string   `toml:"route_tag,omitempty"` // optional SKRouteTag / _cradle_hostname
}

// GitHubConfig configures the GitHub repository watcher channel / event source.
type GitHubConfig struct {
	Enabled         bool     `toml:"enabled"`
	Repository      string   `toml:"repository"` // "owner/repo"
	AgentAccount    string   `toml:"agent_account"`
	Token           string   `toml:"token,omitempty"`
	CLI             string   `toml:"cli,omitempty"`          // "gh" or custom wrapper
	PollSeconds     int      `toml:"poll_seconds,omitempty"` // default: 60
	ObserveIssues   bool     `toml:"observe_issues,omitempty"`
	ObservePulls    bool     `toml:"observe_pulls,omitempty"`
	ObserveComments bool     `toml:"observe_comments,omitempty"`
	AllowedUsers    []string `toml:"allowed_users,omitempty"`
	Bots            []string `toml:"bots,omitempty"`
}

// TelegramConfig configures the Telegram bot channel.
type TelegramConfig struct {
	Enabled      bool     `toml:"enabled"`
	BotToken     string   `toml:"bot_token"`
	AllowedUsers []string `toml:"allowed_users"`
	StreamMode   string   `toml:"stream_mode"` // edit | final
}

// FeishuConfig configures the Feishu / Lark bot channel.
type FeishuConfig struct {
	Enabled      bool     `toml:"enabled"`
	AppID        string   `toml:"app_id"`
	AppSecret    string   `toml:"app_secret"`
	Domain       string   `toml:"domain,omitempty"` // https://open.feishu.cn or https://open.larksuite.com
	AllowedUsers []string `toml:"allowed_users"`
	StreamMode   string   `toml:"stream_mode"` // edit | final
}

// WebConfig configures web fetch and web search tools.
type WebConfig struct {
	SearchProvider string `toml:"search_provider"` // duckduckgo | brave | tavily | deepseek
	SearchAPIKey   string `toml:"search_api_key,omitempty"`
	FetchProvider  string `toml:"fetch_provider,omitempty"` // direct | deepseek
	FetchAPIKey    string `toml:"fetch_api_key,omitempty"`
}

const (
	// DefaultFxTwitterBaseURL is the public FxEmbed API v2 host for X/Twitter.
	DefaultFxTwitterBaseURL = "https://api.fxtwitter.com"
	// DefaultFxBlueskyBaseURL is the public FxEmbed API v2 host for Bluesky.
	DefaultFxBlueskyBaseURL = "https://api.fxbsky.app"
)

// FxEmbedConfig configures the FxTwitter and FxBluesky social tools (https://docs.fxembed.com/).
// Tools are opt-in and disabled by default; set enabled = true to register twitter_* and bluesky_* tools.
type FxEmbedConfig struct {
	Enabled        bool   `toml:"enabled,omitempty"`          // default: false (opt-in)
	TwitterBaseURL string `toml:"twitter_base_url,omitempty"` // default: https://api.fxtwitter.com
	BlueskyBaseURL string `toml:"bluesky_base_url,omitempty"` // default: https://api.fxbsky.app
}

// IsEnabled reports whether FxEmbed social tools (twitter_* and bluesky_*) are enabled.
func (f FxEmbedConfig) IsEnabled() bool {
	return f.Enabled
}

// EffectiveTwitterBaseURL returns the configured FxTwitter API base URL without trailing slash.
func (f FxEmbedConfig) EffectiveTwitterBaseURL() string {
	if u := strings.TrimSpace(f.TwitterBaseURL); u != "" {
		return strings.TrimRight(u, "/")
	}
	return DefaultFxTwitterBaseURL
}

// EffectiveBlueskyBaseURL returns the configured FxBluesky API base URL without trailing slash.
func (f FxEmbedConfig) EffectiveBlueskyBaseURL() string {
	if u := strings.TrimSpace(f.BlueskyBaseURL); u != "" {
		return strings.TrimRight(u, "/")
	}
	return DefaultFxBlueskyBaseURL
}

// MCPServerConfig configures an external MCP server over stdio or HTTP/SSE.
type MCPServerConfig struct {
	Command string            `toml:"command,omitempty"`
	Args    []string          `toml:"args,omitempty"`
	Env     map[string]string `toml:"env,omitempty"`
	URL     string            `toml:"url,omitempty"`
	Headers map[string]string `toml:"headers,omitempty"`
}

// DefaultHomeDir resolves ~/.clapbot (or $CLAPBOT_HOME if set).
func DefaultHomeDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("CLAPBOT_HOME")); env != "" {
		return ExpandPath(env), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir: %w", err)
	}
	return filepath.Join(home, ".clapbot"), nil
}

// ExpandPath expands leading ~/ to the user's home directory.
func ExpandPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
	}
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// EnsureLayout creates ~/.clapbot subdirectories and seeds default config, memory, and agents if missing.
// It fails fast if legacy v1 home files are detected.
func EnsureLayout(homeDir string) error {
	if homeDir == "" {
		var err error
		homeDir, err = DefaultHomeDir()
		if err != nil {
			return err
		}
	}
	l := NewLayout(homeDir, PathsConfig{})
	if err := l.DetectLegacy(); err != nil {
		return err
	}

	dirs := []string{
		l.Home,
		l.AgentsDir(),
		l.SkillsDir(),
		l.PluginsDir(),
		l.MemoryDir(),
		l.MemoryTopicsDir(),
		l.MemoryDailyDir(),
		l.StateDir(),
		l.WorkspaceDir(),
		l.WorkDir(),
		l.UploadsDir(),
		l.LogsDir(),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0755); err != nil {
			return fmt.Errorf("create dir %s: %w", d, err)
		}
	}

	files := map[string]string{
		l.PluginsReadme(): DefaultPluginsReadme,
		l.UserFile():      DefaultUserMD,
		l.MemoryFile():    DefaultMemoryMD,
		l.ConfigFile():    DefaultConfigTOML,
	}
	for path, content := range files {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				return fmt.Errorf("write default %s: %w", path, err)
			}
		}
	}

	if err := seedDefaultAgents(l); err != nil {
		return err
	}
	return nil
}

func seedDefaultAgents(l Layout) error {
	entries, err := os.ReadDir(l.AgentsDir())
	if err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				return nil // Agents already exist; never overwrite or re-seed deleted defaults.
			}
		}
	}

	defaults := []struct {
		name   string
		toml   string
		prompt string
	}{
		{name: "main", toml: DefaultMainAgentTOML, prompt: DefaultMainPromptMD},
		{name: "researcher", toml: DefaultResearcherAgentTOML, prompt: DefaultResearcherPromptMD},
		{name: "coder", toml: DefaultCoderAgentTOML, prompt: DefaultCoderPromptMD},
	}

	for _, d := range defaults {
		if err := os.MkdirAll(l.AgentDir(d.name), 0755); err != nil {
			return fmt.Errorf("create agent dir %s: %w", d.name, err)
		}
		if err := os.WriteFile(l.AgentTOML(d.name), []byte(d.toml), 0600); err != nil {
			return fmt.Errorf("write default agent.toml for %s: %w", d.name, err)
		}
		if err := os.WriteFile(l.AgentPrompt(d.name), []byte(d.prompt), 0600); err != nil {
			return fmt.Errorf("write default prompt.md for %s: %w", d.name, err)
		}
	}
	return nil
}

// Load reads and parses config.toml from homeDir, expanding ${ENV} placeholders.
func Load(homeDir string) (*Config, error) {
	if homeDir == "" {
		var err error
		homeDir, err = DefaultHomeDir()
		if err != nil {
			return nil, err
		}
	}
	homeDir = ExpandPath(homeDir)
	if err := EnsureLayout(homeDir); err != nil {
		return nil, err
	}

	cfgPath := NewLayout(homeDir, PathsConfig{}).ConfigFile()
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", cfgPath, err)
	}

	expanded := expandEnvPlaceholders(string(raw))
	cfg := &Config{
		DefaultAgent:   "main",
		DefaultProfile: "default",
		ContextBudget:  64000,
		GatewayAddr:    "127.0.0.1:8765",
		Profiles:       map[string]ProfileConfig{},
		MCPServers:     map[string]MCPServerConfig{},
	}

	if err := toml.Unmarshal([]byte(expanded), cfg); err != nil {
		return nil, fmt.Errorf("parse toml config %s: %w", cfgPath, err)
	}

	if cfg.DefaultAgent == "" {
		cfg.DefaultAgent = "main"
	}
	if cfg.DefaultProfile == "" {
		cfg.DefaultProfile = "default"
	}
	if cfg.ContextBudget <= 0 {
		cfg.ContextBudget = 64000
	}
	if cfg.GatewayAddr == "" {
		cfg.GatewayAddr = "127.0.0.1:8765"
	}
	if cfg.Permissions.Mode == "" {
		cfg.Permissions.Mode = "allow_all"
	}
	if cfg.Channels.Telegram.StreamMode == "" {
		cfg.Channels.Telegram.StreamMode = "edit"
	}
	if cfg.Channels.Feishu.StreamMode == "" {
		cfg.Channels.Feishu.StreamMode = "edit"
	}
	if cfg.Web.SearchProvider == "" {
		cfg.Web.SearchProvider = "duckduckgo"
	}
	if cfg.Mode == "" {
		cfg.Mode = "chat"
	}
	if cfg.SuperAgent.AcceptMode == "" {
		cfg.SuperAgent.AcceptMode = "observe"
	}
	if cfg.SuperAgent.MaxSlots <= 0 {
		cfg.SuperAgent.MaxSlots = 3
	}
	if cfg.Channels.GitHub.PollSeconds <= 0 {
		cfg.Channels.GitHub.PollSeconds = 60
	}
	if cfg.PromptCache.TimeRefreshMinutes <= 0 {
		cfg.PromptCache.TimeRefreshMinutes = 10
	}
	if cfg.PromptCache.SpillMaxBytes == 0 {
		cfg.PromptCache.SpillMaxBytes = 50000
	}

	if cfg.Paths.Workspace != "" {
		cfg.Paths.Workspace = ExpandPath(cfg.Paths.Workspace)
	}
	if cfg.Paths.Work != "" {
		cfg.Paths.Work = ExpandPath(cfg.Paths.Work)
	}
	if cfg.Paths.Uploads != "" {
		cfg.Paths.Uploads = ExpandPath(cfg.Paths.Uploads)
	}
	for i, s := range cfg.Paths.ExtraSkills {
		cfg.Paths.ExtraSkills[i] = ExpandPath(s)
	}

	cfg.Layout = NewLayout(homeDir, cfg.Paths)
	for _, d := range []string{cfg.Layout.WorkspaceDir(), cfg.Layout.WorkDir(), cfg.Layout.UploadsDir()} {
		if err := os.MkdirAll(d, 0755); err != nil {
			return nil, fmt.Errorf("create configured dir %s: %w", d, err)
		}
	}
	return cfg, nil
}

// Save writes the configuration back to homeDir/config.toml.
func Save(cfg *Config) error {
	if cfg.Layout.Home == "" {
		homeDir, err := DefaultHomeDir()
		if err != nil {
			return err
		}
		cfg.Layout = NewLayout(homeDir, cfg.Paths)
	} else {
		cfg.Layout.Paths = cfg.Paths
	}
	data, err := toml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal toml config: %w", err)
	}
	return os.WriteFile(cfg.Layout.ConfigFile(), data, 0600)
}

// Home returns the resolved Clapbot home directory (~/.clapbot or $CLAPBOT_HOME).
func (c *Config) Home() string { return c.Layout.Home }

// Workspace returns the active default workspace directory.
func (c *Config) Workspace() string { return c.Layout.WorkspaceDir() }

// ConfigPath returns the primary configuration file path.
func (c *Config) ConfigPath() string { return c.Layout.ConfigFile() }

// DBPath returns the SQLite database path (~/.clapbot/state/clapbot.db).
func (c *Config) DBPath() string { return c.Layout.DBPath() }

// LogFile returns ~/.clapbot/logs/clapbot.log (or configured logging.file).
func (c *Config) LogFile() string {
	if c.Logging.File != "" {
		return ExpandPath(c.Logging.File)
	}
	return c.Layout.LogFile()
}

// expandEnvPlaceholders replaces ${VAR} with os.Getenv("VAR") while leaving $VAR untouched.
func expandEnvPlaceholders(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end >= 0 {
				varName := s[i+2 : i+2+end]
				if before, after, ok := strings.Cut(varName, ":-"); ok {
					key := before
					defVal := after
					if val := os.Getenv(key); val != "" {
						out.WriteString(val)
					} else {
						out.WriteString(defVal)
					}
				} else {
					out.WriteString(os.Getenv(varName))
				}
				i += 2 + end + 1
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}
