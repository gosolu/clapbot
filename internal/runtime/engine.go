package runtime

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gosolu/clapbot/internal/agents"
	"github.com/gosolu/clapbot/internal/codemode"
	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/mcp"
	"github.com/gosolu/clapbot/internal/memory"
	"github.com/gosolu/clapbot/internal/provider"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/clapbot/internal/superagent"
	"github.com/gosolu/clapbot/internal/superagent/executor"
	"github.com/gosolu/clapbot/internal/superagent/orchestrator"
	"github.com/gosolu/clapbot/internal/tools/builtin"
	"github.com/gosolu/clapbot/internal/tools/channel"
	"github.com/gosolu/clapbot/internal/tools/cron"
	"github.com/gosolu/clapbot/internal/tools/fxembed"
	"github.com/gosolu/clapbot/internal/tools/web"
	"github.com/gosolu/react"
	"github.com/gosolu/xslog"
)

// TurnRequest describes an inbound user turn from any channel (CLI, Telegram, Feishu, Cron, Gateway).
type TurnRequest struct {
	SessionID        string
	Channel          string
	ChatID           string
	Input            string
	Parts            []react.Part
	DefaultWorkspace string
	Mode             string // Optional session mode override: "normal" | "plan"
}

// AgentInfo summarizes a loaded agent or sub-agent for inspection commands and APIs.
type AgentInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Profile     string `json:"profile"`
	Subagent    bool   `json:"subagent"`
	Fork        bool   `json:"fork,omitempty"`
	IsDefault   bool   `json:"is_default"`
	MemoryScope string `json:"memory_scope"`
	Dir         string `json:"dir"`
	ToolCount   int    `json:"tool_count"`
	SkillCount  int    `json:"skill_count"`
}

const (
	contextKeyPinnedSystem     = "clapbot.pinned_system"
	contextKeySubagentReminder = "clapbot.subagent_reminder"
	contextKeyProfile          = "clapbot.profile"
	contextKeySessionMode      = "clapbot.session_mode"
)

type forkParentPinnedSystemKey struct{}

type turnState struct {
	req          TurnRequest
	pinnedSystem string
	profile      string
	mode         string
}

// Engine is the central Clapbot runtime wrapping gosolu/react.Agent, SQLiteStore, Memory, Scheduler, and Bus.
type Engine struct {
	cfg          *config.Config
	specs        map[string]*agents.Spec
	defaultSpec  *agents.Spec
	agentInfos   []AgentInfo
	store        *store.SQLiteStore
	router       *provider.Router
	memory       *memory.Manager
	scheduler    *cron.Scheduler
	bus          *Bus
	agent        *react.Agent
	skills       *skillLoader
	skillLoaders map[string]*skillLoader
	compactor    *CacheAwareContextManager
	promptCoord  *PromptCoordinator
	codemodeRT   *codemode.Runtime
	mcpClients   []*mcp.Client

	saEngine *superagent.Engine
	saPolicy *superagent.DynamicPolicyProvider
	saPasses *superagent.Passes

	turnMetaMu sync.RWMutex
	turnMeta   map[string]turnState
}

// NewEngine constructs and initializes the Clapbot runtime Engine.
// If specs is nil, agent definitions are loaded from cfg.Layout.AgentsDir().
func NewEngine(cfg *config.Config, specs map[string]*agents.Spec, st *store.SQLiteStore, router *provider.Router) (*Engine, error) {
	if specs == nil {
		var err error
		specs, err = agents.LoadAll(cfg.Layout)
		if err != nil {
			return nil, fmt.Errorf("load agents: %w", err)
		}
	}
	if err := agents.Validate(specs, cfg); err != nil {
		return nil, fmt.Errorf("validate agents: %w", err)
	}

	if router == nil {
		var err error
		router, err = provider.NewRouter(cfg)
		if err != nil {
			return nil, err
		}
	}

	defaultName := cfg.DefaultAgent
	if defaultName == "" {
		defaultName = "main"
	}
	defaultSpec := specs[defaultName]

	bus := NewBus()
	sharedMem := memory.New(cfg.Layout.MemoryDir(), cfg.Layout.UserFile(), "", "memory/", st)

	memoryFor := func(spec *agents.Spec) *memory.Manager {
		switch spec.Memory.Scope {
		case agents.MemoryScopeNone:
			return nil
		case agents.MemoryScopePrivate:
			privDir := cfg.Layout.AgentMemoryDir(spec.Name)
			_ = os.MkdirAll(filepath.Join(privDir, "topics"), 0755)
			_ = os.MkdirAll(filepath.Join(privDir, "daily"), 0755)
			return memory.New(privDir, cfg.Layout.UserFile(), spec.Soul, "agents/"+spec.Name+"/memory/", st)
		default:
			return sharedMem.ForAgent(spec.Soul)
		}
	}

	eng := &Engine{
		cfg:          cfg,
		specs:        specs,
		defaultSpec:  defaultSpec,
		store:        st,
		router:       router,
		memory:       memoryFor(defaultSpec),
		bus:          bus,
		skillLoaders: map[string]*skillLoader{},
		turnMeta:     map[string]turnState{},
	}
	eng.skills = newSkillLoader(cfg, eng.defaultWorkspace(), defaultSpec.Skills)
	eng.skillLoaders[defaultSpec.Name] = eng.skills

	eng.scheduler = cron.NewScheduler(st, eng.onScheduledTrigger)

	mainProfile := defaultSpec.EffectiveProfile(cfg.DefaultProfile)
	mainFallback := fmt.Sprintf("You are %s, a personal AI assistant powered by gosolu/react. %s", defaultSpec.Name, defaultSpec.Description)

	timeRefresh := time.Duration(cfg.PromptCache.TimeRefreshMinutes) * time.Minute
	eng.promptCoord = NewPromptCoordinator(PromptCoordinatorConfig{
		Store:                st,
		Memory:               eng.memory,
		PromptFile:           defaultSpec.Prompt,
		SoulFile:             defaultSpec.Soul,
		UserFile:             cfg.Layout.UserFile(),
		AgentName:            defaultSpec.Name,
		FallbackPrompt:       mainFallback,
		SkillsCatalogForFunc: eng.skills.Catalog,
		TimeRefreshInterval:  timeRefresh,
	})

	eng.compactor = &CacheAwareContextManager{
		Provider:          router,
		DefaultModel:      mainProfile,
		CompactionProfile: cfg.PromptCache.CompactionProfile,
		RecentRatio:       0.5,
		MaxSummaryTokens:  1024,
		ResolveContext: func(ctx context.Context, sessionID string) CompactionContext {
			profile := eng.defaultProfile()
			ws := eng.defaultWorkspace()
			if sessionID != "" && eng.store != nil {
				if sess, err := eng.store.GetSession(ctx, sessionID); err == nil && sess != nil {
					if sess.Profile != "" {
						profile = sess.Profile
					}
					if sess.WorkspaceDir != "" {
						ws = sess.WorkspaceDir
					}
				}
			}
			budget := eng.cfg.ContextBudget
			if pcfg, ok := eng.router.Describe(profile); ok && pcfg.ContextBudget > 0 {
				budget = pcfg.ContextBudget
			}
			var tools []react.ToolSpec
			if eng.agent != nil {
				tools = SortToolSpecs(eng.agent.Tools())
			}
			return CompactionContext{
				Model:        profile,
				PinnedSystem: eng.promptCoord.PinnedSystem(ctx, sessionID, ws),
				Tools:        tools,
				Budget:       budget,
			}
		},
		OnCompacted: func(ctx context.Context, sessionID string) {
			if eng.store != nil && sessionID != "" {
				_ = eng.store.MarkPromptNeedsRebuild(ctx, sessionID)
			}
		},
	}

	var spillMW react.ToolMiddleware
	if cfg.PromptCache.SpillMaxBytes > 0 {
		spillMW = SpillMiddleware(cfg.Layout.SpillsDir(), cfg.PromptCache.SpillMaxBytes, "read_file")
	}

	specNames := make([]string, 0, len(specs))
	for name := range specs {
		specNames = append(specNames, name)
	}
	sort.Strings(specNames)

	resilienceOpts := ResilienceOptions(cfg)
	userHooks := UserCommandHooks(cfg.Hooks)
	var subagentTools []react.Tool
	readOnlySubagents := make(map[string]bool)
	infoByName := make(map[string]AgentInfo, len(specs))

	for _, name := range specNames {
		saSpec := specs[name]
		if !saSpec.Subagent || saSpec.Name == defaultSpec.Name {
			continue
		}
		saMem := memoryFor(saSpec)
		saProfile := saSpec.EffectiveProfile(cfg.DefaultProfile)
		saPolicy := permissionPolicyFor(cfg.Permissions, saSpec.Permissions)
		saWS := saSpec.Workspace
		if saWS == "" {
			saWS = cfg.Workspace()
		}
		saFallback := fmt.Sprintf("You are %s, a specialized sub-agent of Clapbot. %s", saSpec.Name, saSpec.Description)

		saSkills := newSkillLoader(cfg, saWS, saSpec.Skills)
		eng.skillLoaders[saSpec.Name] = saSkills

		subTools := filterTools(buildToolsForSpec(cfg, saSpec, saMem, nil, nil, false), saSpec.Tools)
		subTools = append(subTools, saSkills.Tools(workspaceFromRunContext)...)
		subTools = SortTools(subTools)

		subIsReadOnly := allToolsReadOnly(subTools)
		if saSpec.CodeMode != nil {
			saCM := effectiveCodeModeConfig(cfg.CodeMode, saSpec.CodeMode)
			if saCM.Enabled {
				var saCatalogItems []codemode.ToolOption
				pinnedMap := map[string]bool{}
				var exposed []react.Tool
				for _, t := range subTools {
					tName := t.Spec().Name
					isPinned := isToolPinned(tName, false, saCM)
					if isPinned {
						pinnedMap[tName] = true
						exposed = append(exposed, t)
					}
					saCatalogItems = append(saCatalogItems, codemode.ToolOption{Tool: t, Pinned: isPinned})
				}
				saCat := codemode.NewCatalogFromOptions(saCatalogItems)
				saRT := buildCodeModeRuntime(saSpec.Name, saCM, saCat, st, router, saProfile, saPolicy, react.Hooks{}, nil)
				exposed = append(exposed, saRT.Tool())
				subTools = SortTools(exposed)
			}
		}

		useFork := saSpec.Fork && (strings.TrimSpace(saSpec.Profile) == "" || saProfile == mainProfile)
		subRolePrompt := readPromptFileOrFallback(saSpec.Prompt, saFallback)

		specCopy := saSpec
		wsCopy := saWS
		memCopy := saMem
		skillsCopy := saSkills
		subHooks := react.Hooks{
			OnRunStart: func(ctx context.Context, rc *react.RunContext) error {
				if parentPinned, ok := ctx.Value(forkParentPinnedSystemKey{}).(string); ok && parentPinned != "" {
					// Forked run: preserve the parent's byte-identical node-0 system prompt
					// and conversation prefix for Turn-1 KV cache hits.
					rc.Set(contextKeyPinnedSystem, parentPinned)
					return nil
				}
				skillsCat := skillsCopy.Catalog(wsCopy)
				sections := memCopy.SnapshotSystemSections(specCopy.Prompt, specCopy.Soul, cfg.Layout.UserFile(), wsCopy, saFallback, skillsCat)
				rc.Set(contextKeyPinnedSystem, memory.RenderSections(sections))
				rtText, _ := memory.RenderRuntimeContext(specCopy.Name, wsCopy, "subagent", rc.RunID)
				rc.Set(contextKeySubagentReminder, wrapSystemReminder(rtText, memory.RenderTimeContext(time.Now())))
				return nil
			},
			BeforeModel: func(ctx context.Context, rc *react.RunContext, req *react.Request) error {
				if pinned, ok := rc.Get(contextKeyPinnedSystem); ok {
					if s, ok := pinned.(string); ok {
						req.System = s
					}
				}
				req.Tools = SortToolSpecs(req.Tools)
				// For isolated (non-forked) runs, deterministically prepend the run's frozen
				// runtime/time reminder to Messages[0] so req.System stays globally static
				// across subagent runs while turns 1..N remain exact append-extensions.
				if rem, ok := rc.Get(contextKeySubagentReminder); ok {
					if remStr, ok := rem.(string); ok && remStr != "" && len(req.Messages) > 0 && req.Messages[0].Role == react.RoleUser {
						msgs := slices.Clone(req.Messages)
						first := msgs[0].Clone()
						first.Content = append([]react.Part{react.TextPart(remStr + "\n\n")}, first.Content...)
						msgs[0] = first
						req.Messages = msgs
					}
				}
				return nil
			},
			BeforeTool: func(ctx context.Context, rc *react.RunContext, call *react.ToolCall) (react.HookDecision, error) {
				slog.InfoContext(ctx, "invoke tool", "subagent", specCopy.Name, "session_id", rc.SessionID, "tool", call.Name, "args", string(call.Arguments))
				return react.HookDecision{Action: react.HookContinue}, nil
			},
			AfterTool: func(ctx context.Context, rc *react.RunContext, call react.ToolCall, res *react.ToolResult) error {
				if res != nil && res.IsError {
					slog.ErrorContext(ctx, "tool error", "subagent", specCopy.Name, "session_id", rc.SessionID, "tool", call.Name, "error", res.Text())
				}
				return nil
			},
			OnToolFailure: func(ctx context.Context, rc *react.RunContext, call react.ToolCall, err error) error {
				slog.ErrorContext(ctx, "tool failure", "subagent", specCopy.Name, "session_id", rc.SessionID, "tool", call.Name, "error", err)
				return nil
			},
		}

		subOpts := []react.Option{
			react.WithName(saSpec.Name),
			react.WithProvider(router),
			react.WithModel(saProfile),
			react.WithTools(subTools...),
			react.WithPermission(saPolicy, react.AlwaysApprove()),
			react.WithHooks(subHooks),
			react.WithMaxTurns(saSpec.MaxTurns),
		}
		if useFork && subRolePrompt != "" {
			subOpts = append(subOpts, react.WithSystemPrompt(subRolePrompt))
		}
		if spillMW != nil {
			subOpts = append(subOpts, react.WithToolMiddleware(spillMW))
		}
		subOpts = append(subOpts, resilienceOpts...)
		subAgent, err := react.New(subOpts...)
		if err != nil {
			return nil, fmt.Errorf("create subagent %q: %w", saSpec.Name, err)
		}
		toolName := "subagent_" + saSpec.Name
		var exposedTool react.Tool
		if useFork {
			exposedTool = wrapForkToolWithParentSystem(subAgent.AsForkTool(toolName, saSpec.Description))
		} else {
			exposedTool = subAgent.AsTool(toolName, saSpec.Description)
		}
		if subIsReadOnly {
			readOnlySubagents[toolName] = true
		}
		subagentTools = append(subagentTools, exposedTool)
		infoByName[saSpec.Name] = AgentInfo{
			Name:        saSpec.Name,
			Description: saSpec.Description,
			Profile:     saProfile,
			Subagent:    true,
			Fork:        useFork,
			MemoryScope: saSpec.Memory.Scope,
			Dir:         saSpec.Dir,
			ToolCount:   len(subAgent.Tools()),
			SkillCount:  len(saSkills.List(saWS)),
		}
	}

	mainTools := buildToolsForSpec(cfg, defaultSpec, eng.memory, eng.scheduler, bus, true)
	mainTools = append(mainTools, subagentTools...)
	mainTools = filterTools(mainTools, defaultSpec.Tools)
	mainTools = append(mainTools, eng.skills.Tools(workspaceFromRunContext)...)
	mainTools = SortTools(mainTools)
	mainToolSpecs := make(map[string]react.ToolSpec, len(mainTools))
	for _, t := range mainTools {
		sp := t.Spec()
		mainToolSpecs[sp.Name] = sp
	}
	mainPolicy := wrapPlanModePermissionPolicy(permissionPolicyFor(cfg.Permissions, defaultSpec.Permissions), readOnlySubagents)

	mainCM := effectiveCodeModeConfig(cfg.CodeMode, defaultSpec.CodeMode)
	if mainCM.Enabled {
		var mcpTools []mcp.ConnectedTool
		if len(cfg.MCPServers) > 0 {
			connected, clients, err := mcp.ConnectTools(context.Background(), cfg.MCPServers)
			if err != nil {
				return nil, fmt.Errorf("connect MCP tools for codemode: %w", err)
			}
			eng.mcpClients = clients
			mcpTools = connected
		}

		catalogItems := make([]codemode.ToolOption, 0, len(mainTools)+len(mcpTools))
		var exposed []react.Tool
		for _, t := range mainTools {
			tName := t.Spec().Name
			isPinned := isToolPinned(tName, false, mainCM)
			if isPinned {
				exposed = append(exposed, t)
			}
			catalogItems = append(catalogItems, codemode.ToolOption{
				Tool:   t,
				Pinned: isPinned,
			})
		}
		for _, ct := range mcpTools {
			tName := ct.Tool.Spec().Name
			if !defaultSpec.Tools.Permits(tName) {
				continue
			}
			sp := ct.Tool.Spec()
			mainToolSpecs[sp.Name] = sp
			isPinned := isToolPinned(tName, true, mainCM)
			if isPinned {
				exposed = append(exposed, ct.Tool)
			}
			catalogItems = append(catalogItems, codemode.ToolOption{
				Tool:         ct.Tool,
				OutputSchema: ct.OutputSchema,
				Pinned:       isPinned,
			})
		}
		cat := codemode.NewCatalogFromOptions(catalogItems)
		eng.codemodeRT = buildCodeModeRuntime(defaultSpec.Name, mainCM, cat, st, router, mainProfile, mainPolicy, userHooks, readOnlySubagents)
		exposed = append(exposed, eng.codemodeRT.Tool())
		mainTools = SortTools(exposed)
	}

	hooks := react.Hooks{
		OnRunStart: func(ctx context.Context, rc *react.RunContext) error {
			ts := eng.getTurnState(rc.SessionID)
			meta := ts.req
			ws := meta.DefaultWorkspace
			profile := ts.profile
			mode := ts.mode
			if sess, _ := eng.store.GetSession(ctx, rc.SessionID); sess != nil {
				if sess.WorkspaceDir != "" {
					ws = sess.WorkspaceDir
				}
				if profile == "" && sess.Profile != "" {
					profile = sess.Profile
				}
				if mode == "" && sess.Mode != "" {
					mode = sess.Mode
				}
			}
			if ws == "" {
				ws = eng.defaultWorkspace()
			}
			if profile == "" {
				profile = eng.defaultProfile()
			}
			if mode == "" {
				mode = store.SessionModeNormal
			}
			rc.Set(cron.ContextKeyWorkspace, ws)
			rc.Set(cron.ContextKeyChannel, meta.Channel)
			rc.Set(cron.ContextKeyChatID, meta.ChatID)
			rc.Set(contextKeyProfile, profile)
			rc.Set(contextKeySessionMode, mode)
			if ts.pinnedSystem != "" {
				rc.Set(contextKeyPinnedSystem, ts.pinnedSystem)
			}
			slog.InfoContext(ctx, "run start", "agent", defaultSpec.Name, "session_id", rc.SessionID, "channel", meta.Channel, "workspace", ws, "mode", mode)
			return nil
		},
		OnRunEnd: func(ctx context.Context, rc *react.RunContext, err error) {
			if err != nil {
				slog.ErrorContext(ctx, "run error", "session_id", rc.SessionID, "error", err)
			} else {
				slog.InfoContext(ctx, "run completed", "session_id", rc.SessionID)
			}
		},
		BeforeModel: func(ctx context.Context, rc *react.RunContext, req *react.Request) error {
			// Use the session's byte-identical pinned node-0 system prompt (zero disk I/O, zero wall clock).
			if pinned, ok := rc.Get(contextKeyPinnedSystem); ok {
				if s, ok := pinned.(string); ok && s != "" {
					req.System = s
				}
			} else {
				ws, _ := rc.Get(cron.ContextKeyWorkspace)
				wsStr, _ := ws.(string)
				if wsStr == "" {
					wsStr = eng.defaultWorkspace()
				}
				req.System = eng.promptCoord.PinnedSystem(ctx, rc.SessionID, wsStr)
			}
			req.Tools = SortToolSpecs(req.Tools)
			slog.InfoContext(ctx, "model request", "agent", defaultSpec.Name, "session_id", rc.SessionID, "model", req.Model, "messages", len(req.Messages), "tools", len(req.Tools))
			return nil
		},
		AfterModel: func(ctx context.Context, rc *react.RunContext, resp *react.Response) error {
			if resp != nil {
				profile := eng.defaultProfile()
				if p, ok := rc.Get(contextKeyProfile); ok {
					if ps, ok := p.(string); ok && ps != "" {
						profile = ps
					}
				}
				provName := ""
				if pcfg, ok := eng.router.Describe(profile); ok {
					provName = pcfg.Provider
				}
				if eng.store != nil && rc.SessionID != "" {
					if err := eng.store.AddSessionUsage(ctx, rc.SessionID, provName, resp.Usage); err != nil {
						slog.WarnContext(ctx, "failed to record session usage", "session_id", rc.SessionID, "error", err)
					}
				}
				denom := CacheHitDenominator(provName, resp.Usage)
				hitPct := FormatCacheHitPercent(resp.Usage.CacheReadTokens, denom)
				slog.InfoContext(ctx, "model response",
					"session_id", rc.SessionID,
					"stop_reason", string(resp.StopReason),
					"input_tokens", resp.Usage.InputTokens,
					"output_tokens", resp.Usage.OutputTokens,
					"cache_read_tokens", resp.Usage.CacheReadTokens,
					"cache_write_tokens", resp.Usage.CacheWriteTokens,
					"cache_hit_pct", hitPct,
					"tool_calls", len(resp.Message.ToolCalls),
				)
			}
			return nil
		},
		BeforeTool: func(ctx context.Context, rc *react.RunContext, call *react.ToolCall) (react.HookDecision, error) {
			if isPlanModeActive(ctx, rc) {
				sp, known := mainToolSpecs[call.Name]
				if !isToolAllowedInPlanMode(call.Name, sp, known, readOnlySubagents) {
					slog.InfoContext(ctx, "tool blocked by plan mode", "session_id", rc.SessionID, "tool", call.Name)
					return react.HookDecision{
						Action: react.HookDeny,
						Reason: fmt.Sprintf("tool %q is blocked by Plan Mode (read-only). Use read-only exploration tools (read_file, list_dir, glob, grep, web_search, web_fetch, twitter_*, bluesky_*, memory_read, memory_search), present your plan, or ask the user to run /plan off.", call.Name),
					}, nil
				}
			}
			slog.InfoContext(ctx, "invoke tool", "session_id", rc.SessionID, "tool", call.Name, "args", string(call.Arguments))
			return react.HookDecision{Action: react.HookContinue}, nil
		},
		AfterTool: func(ctx context.Context, rc *react.RunContext, call react.ToolCall, res *react.ToolResult) error {
			if res != nil && res.IsError {
				slog.ErrorContext(ctx, "tool error", "session_id", rc.SessionID, "tool", call.Name, "error", res.Text())
			} else if res != nil {
				slog.DebugContext(ctx, "tool completed", "session_id", rc.SessionID, "tool", call.Name, "bytes", len(res.Text()))
			}
			return nil
		},
		OnToolFailure: func(ctx context.Context, rc *react.RunContext, call react.ToolCall, err error) error {
			slog.ErrorContext(ctx, "tool failure", "session_id", rc.SessionID, "tool", call.Name, "error", err)
			return nil
		},
		OnPermissionDenied: func(ctx context.Context, rc *react.RunContext, call react.ToolCall, reason string) {
			slog.WarnContext(ctx, "tool permission denied", "session_id", rc.SessionID, "tool", call.Name, "reason", reason)
		},
		SubagentStart: func(ctx context.Context, rc *react.RunContext, agentName string, task string) {
			slog.InfoContext(ctx, "subagent started", "agent", agentName, "session_id", rc.SessionID, "task", task)
		},
		SubagentStop: func(ctx context.Context, rc *react.RunContext, agentName string, task string, output string, err error) {
			if err != nil {
				slog.ErrorContext(ctx, "subagent failed", "agent", agentName, "session_id", rc.SessionID, "error", err)
			} else {
				slog.InfoContext(ctx, "subagent completed", "agent", agentName, "session_id", rc.SessionID)
			}
		},
		PreCompact: func(ctx context.Context, rc *react.RunContext, messageCount int) {
			slog.InfoContext(ctx, "compaction started", "session_id", rc.SessionID, "messages", messageCount)
		},
		PostCompact: func(ctx context.Context, rc *react.RunContext, beforeCount, afterCount int) {
			slog.InfoContext(ctx, "compaction completed", "session_id", rc.SessionID, "before", beforeCount, "after", afterCount)
			if afterCount < beforeCount && eng.store != nil && rc.SessionID != "" {
				_ = eng.store.MarkPromptNeedsRebuild(ctx, rc.SessionID)
			}
		},
	}

	agentOpts := []react.Option{
		react.WithName(defaultSpec.Name),
		react.WithProvider(router),
		react.WithModel(mainProfile),
		react.WithStore(st),
		react.WithContextManager(NewTwoTierContextManager(eng.compactor), cfg.ContextBudget),
		react.WithPersistCompaction(),
		react.WithPermission(mainPolicy, react.AlwaysApprove()),
		react.WithTools(mainTools...),
		react.WithHooks(hooks, userHooks),
		react.WithMaxTurns(defaultSpec.MaxTurns),
	}
	if spillMW != nil {
		agentOpts = append(agentOpts, react.WithToolMiddleware(spillMW))
	}
	agentOpts = append(agentOpts, resilienceOpts...)
	if !mainCM.Enabled && len(cfg.MCPServers) > 0 {
		agentOpts = append(agentOpts, react.WithPlugins(mcp.NewPlugin(cfg.MCPServers)))
	}

	ag, err := react.New(agentOpts...)
	if err != nil {
		return nil, fmt.Errorf("create react agent: %w", err)
	}
	eng.agent = ag

	infoByName[defaultSpec.Name] = AgentInfo{
		Name:        defaultSpec.Name,
		Description: defaultSpec.Description,
		Profile:     mainProfile,
		Subagent:    false,
		IsDefault:   true,
		MemoryScope: defaultSpec.Memory.Scope,
		Dir:         defaultSpec.Dir,
		ToolCount:   len(ag.Tools()),
		SkillCount:  len(eng.skills.List("")),
	}
	for _, name := range specNames {
		if info, ok := infoByName[name]; ok {
			eng.agentInfos = append(eng.agentInfos, info)
		}
	}

	if cfg.IsSuperAgent() {
		sourcesPolicy := map[string]superagent.SourcePolicy{
			"telegram": {
				Allowed: cfg.Channels.Telegram.AllowedUsers,
				Default: superagent.Admission{
					ListedUnaddressed:   superagent.CellInferred,
					UnlistedAddressed:   superagent.CellIgnore,
					UnlistedUnaddressed: superagent.CellIgnore,
				},
			},
			"feishu": {
				Allowed: cfg.Channels.Feishu.AllowedUsers,
				Default: superagent.Admission{
					ListedUnaddressed:   superagent.CellInferred,
					UnlistedAddressed:   superagent.CellIgnore,
					UnlistedUnaddressed: superagent.CellIgnore,
				},
			},
			"wechat": {
				Allowed: cfg.Channels.Wechat.AllowedUsers,
				Default: superagent.Admission{
					ListedUnaddressed:   superagent.CellInferred,
					UnlistedAddressed:   superagent.CellIgnore,
					UnlistedUnaddressed: superagent.CellIgnore,
				},
			},
			"github": {
				Allowed: cfg.Channels.GitHub.AllowedUsers,
				Bots:    cfg.Channels.GitHub.Bots,
				Default: superagent.Admission{
					ListedUnaddressed:   superagent.CellInferred,
					UnlistedAddressed:   superagent.CellIgnore,
					UnlistedUnaddressed: superagent.CellIgnore,
				},
			},
		}

		var rules []superagent.Rule
		for _, r := range cfg.SuperAgent.Rules {
			rules = append(rules, superagent.Rule{
				Name:         r.Name,
				Instructions: r.Instructions,
				Enabled:      r.Enabled,
			})
		}

		pol := superagent.Policy{
			AcceptMode: superagent.AcceptMode(cfg.SuperAgent.AcceptMode),
			Sources:    sourcesPolicy,
			Rules:      rules,
		}

		outbox := superagent.NewTransactionalOutbox(time.Now)
		saExec := executor.NewTransactionalExecutor(time.Now)
		saPolicy := superagent.NewDynamicPolicyProvider(pol)

		saEng := superagent.NewEngine(st, saPolicy,
			superagent.WithOutbox(outbox),
			superagent.WithExecutor(saExec),
		)
		eng.saEngine = saEng
		eng.saPolicy = saPolicy

		var workerMW []react.ToolMiddleware
		if spillMW != nil {
			workerMW = append(workerMW, spillMW)
		}
		workerRunner := executor.NewWorkerRunner(executor.Config{
			Engine:        saEng,
			Repos:         st,
			Provider:      router,
			Model:         mainProfile,
			Store:         st,
			WorkRoot:      cfg.Layout.WorkDir(),
			PrepareCmd:    cfg.SuperAgent.PrepareCommand,
			MaxSlots:      cfg.SuperAgent.MaxSlots,
			ContextBudget: cfg.ContextBudget,
			Middleware:    workerMW,
			ExtraOptions:  resilienceOpts,
		})

		orch, err := orchestrator.New(orchestrator.Config{
			Engine:        saEng,
			Provider:      router,
			Model:         mainProfile,
			Store:         st,
			ContextBudget: cfg.ContextBudget,
			ExtraOptions:  resilienceOpts,
		})
		if err != nil {
			return nil, fmt.Errorf("create orchestrator: %w", err)
		}
		saEng.SetAssessor(orch)

		effectRunner := superagent.NewEffectRunner(st, superagent.EffectHandlers{
			Relay:   orch.HandleRelay,
			Launch:  workerRunner.HandleLaunch,
			Deliver: workerRunner.HandleDeliver,
			End:     workerRunner.HandleEnd,
			Reply: func(ctx context.Context, p superagent.ReplyPayload) error {
				return bus.SendText(ctx, p.Channel.Source, p.Channel.ChatID, p.Text)
			},
		}, time.Now)

		eng.saPasses = superagent.NewPasses(effectRunner, saEng)
	}

	return eng, nil
}

func workspaceFromRunContext(ctx context.Context) string {
	if rc := react.RunContextFrom(ctx); rc != nil {
		if ws, ok := rc.Get(cron.ContextKeyWorkspace); ok {
			if wsStr, ok := ws.(string); ok {
				return wsStr
			}
		}
	}
	return ""
}

func buildToolsForSpec(cfg *config.Config, spec *agents.Spec, mem *memory.Manager, sched *cron.Scheduler, bus *Bus, isMain bool) []react.Tool {
	ws := spec.Workspace
	if ws == "" {
		ws = cfg.Workspace()
	}
	extraRead := builtin.WithExtraReadDirs(cfg.Layout.SpillsDir())
	var out []react.Tool
	if isMain {
		out = append(out, builtin.NewFilesystem(ws, builtin.WithBaseDirFunc(workspaceFromRunContext), extraRead)...)
		out = append(out, builtin.Shell(builtin.WithWorkDir(ws), builtin.WithWorkDirFunc(workspaceFromRunContext)))
	} else {
		out = append(out, builtin.NewFilesystem(ws, extraRead)...)
		out = append(out, builtin.Shell(builtin.WithWorkDir(ws)))
	}
	if mem != nil {
		out = append(out, mem.Tools()...)
	}
	out = append(out, web.Tools(web.WithConfig(cfg.Web))...)
	if cfg.FxEmbed.IsEnabled() {
		out = append(out, fxembed.Tools(fxembed.WithConfig(cfg.FxEmbed))...)
	}
	if isMain {
		if sched != nil {
			out = append(out, sched.Tools()...)
		}
		if bus != nil {
			out = append(out, channel.Tools(bus)...)
		}
	}
	return out
}

func filterTools(tools []react.Tool, filter agents.Filter) []react.Tool {
	if len(filter.Allow) == 0 && len(filter.Deny) == 0 {
		return tools
	}
	var out []react.Tool
	for _, t := range tools {
		if filter.Permits(t.Spec().Name) {
			out = append(out, t)
		}
	}
	return out
}

func permissionPolicyFor(cfgPerm config.PermissionsConfig, specPerm *config.PermissionsConfig) react.PermissionPolicy {
	p := cfgPerm
	if specPerm != nil {
		p = *specPerm
	}
	if strings.EqualFold(p.Mode, "rules") || len(p.Deny) > 0 {
		return react.PermissionRules{
			Allow:    p.Allow,
			Ask:      p.Ask,
			Deny:     p.Deny,
			Fallback: react.AllowAllPermissionPolicy(),
		}
	}
	return react.AllowAllPermissionPolicy()
}

func (e *Engine) defaultWorkspace() string {
	if e.defaultSpec != nil && e.defaultSpec.Workspace != "" {
		return e.defaultSpec.Workspace
	}
	return e.cfg.Workspace()
}

func (e *Engine) defaultProfile() string {
	if e.defaultSpec != nil {
		return e.defaultSpec.EffectiveProfile(e.cfg.DefaultProfile)
	}
	return e.cfg.DefaultProfile
}

// Agents returns metadata for all loaded agents and sub-agents.
func (e *Engine) Agents() []AgentInfo {
	out := make([]AgentInfo, len(e.agentInfos))
	copy(out, e.agentInfos)
	for i := range out {
		if loader, ok := e.skillLoaders[out[i].Name]; ok && loader != nil {
			out[i].SkillCount = len(loader.List(""))
		}
	}
	return out
}

// Skills returns the latest dynamically discovered skills for the default agent
// and default workspace.
func (e *Engine) Skills() []*react.Skill {
	return e.SkillsForWorkspace("")
}

// SkillsForWorkspace returns the latest dynamically discovered skills for the
// default agent within workspaceDir (falling back to the default workspace).
func (e *Engine) SkillsForWorkspace(workspaceDir string) []*react.Skill {
	if e.skills == nil {
		return nil
	}
	return e.skills.List(workspaceDir)
}

// DefaultAgent returns the active default agent Spec.
func (e *Engine) DefaultAgent() *agents.Spec {
	return e.defaultSpec
}

// SuperAgentPolicy returns the dynamic policy provider (or nil if in chat mode).
func (e *Engine) SuperAgentPolicy() *superagent.DynamicPolicyProvider {
	return e.saPolicy
}

// UpdateSuperAgentPolicy updates the active Policy and notifies affected components.
func (e *Engine) UpdateSuperAgentPolicy(ctx context.Context, newPol superagent.Policy) error {
	if e.saEngine == nil {
		return fmt.Errorf("superagent mode is not active")
	}
	return e.saEngine.UpdatePolicy(ctx, newPol)
}

// Config returns the active Config.
func (e *Engine) Config() *config.Config { return e.cfg }

// Store returns the SQLiteStore.
func (e *Engine) Store() *store.SQLiteStore { return e.store }

// Router returns the model profile Router.
func (e *Engine) Router() *provider.Router { return e.router }

// Memory returns the Markdown + FTS5 memory Manager for the default agent (may be nil if scope=none).
func (e *Engine) Memory() *memory.Manager { return e.memory }

// Scheduler returns the cron/timer Scheduler.
func (e *Engine) Scheduler() *cron.Scheduler { return e.scheduler }

// Bus returns the message and event Bus.
func (e *Engine) Bus() *Bus { return e.bus }

// Agent returns the underlying gosolu/react Agent.
func (e *Engine) Agent() *react.Agent { return e.agent }

// CodeMode returns the active Code Mode runtime (nil if Code Mode is disabled).
func (e *Engine) CodeMode() *codemode.Runtime { return e.codemodeRT }

// Start starts the background scheduler and all registered channel adapters.
func (e *Engine) Start(ctx context.Context) error {
	if err := e.scheduler.Start(ctx); err != nil {
		return err
	}
	if e.saPasses != nil {
		if err := e.saPasses.Start(ctx, 2*time.Second); err != nil {
			return fmt.Errorf("start superagent passes: %w", err)
		}
	}
	for _, ch := range e.bus.Channels() {
		if err := ch.Start(ctx); err != nil {
			return fmt.Errorf("start channel %s: %w", ch.Name(), err)
		}
	}
	return nil
}

// Close shuts down channels, scheduler, agent plugins, and store.
func (e *Engine) Close() error {
	if e.saPasses != nil {
		e.saPasses.Stop()
	}
	for _, ch := range e.bus.Channels() {
		_ = ch.Stop()
	}
	if e.scheduler != nil {
		e.scheduler.Stop()
	}
	if e.agent != nil {
		_ = e.agent.Close()
	}
	for _, c := range e.mcpClients {
		_ = c.Close()
	}
	e.mcpClients = nil
	return nil
}

// IsSuperAgent reports whether Clapbot is running in proactive super-agent mode.
func (e *Engine) IsSuperAgent() bool {
	return e.cfg.IsSuperAgent() && e.saEngine != nil
}

// SuperAgent returns the super-agent domain Engine (or nil if in chat mode).
func (e *Engine) SuperAgent() *superagent.Engine {
	return e.saEngine
}

// SetClock overrides the prompt coordinator's clock (primarily for deterministic testing).
func (e *Engine) SetClock(fn func() time.Time) {
	if e.promptCoord != nil {
		e.promptCoord.SetClock(fn)
	}
}

func (e *Engine) setTurnState(sessionID string, req TurnRequest, pinnedSystem, profile, mode string) {
	e.turnMetaMu.Lock()
	defer e.turnMetaMu.Unlock()
	e.turnMeta[sessionID] = turnState{
		req:          req,
		pinnedSystem: pinnedSystem,
		profile:      profile,
		mode:         mode,
	}
}

func (e *Engine) getTurnState(sessionID string) turnState {
	e.turnMetaMu.RLock()
	defer e.turnMetaMu.RUnlock()
	return e.turnMeta[sessionID]
}

// ResolveChannelSession looks up or creates the bound sessionID for a (channel, chatID) pair.
func (e *Engine) ResolveChannelSession(ctx context.Context, channelName, chatID string) (string, error) {
	sid, err := e.store.GetBoundSession(ctx, channelName, chatID)
	if err != nil {
		return "", err
	}
	if sid == "" {
		sid = fmt.Sprintf("%s_%s", channelName, chatID)
		if _, err := e.store.EnsureSession(ctx, sid, e.defaultWorkspace(), e.defaultProfile()); err != nil {
			return "", err
		}
		if err := e.store.SetBoundSession(ctx, channelName, chatID, sid); err != nil {
			return "", err
		}
	}
	return sid, nil
}

func (e *Engine) ensureSessionForTurn(ctx context.Context, req TurnRequest) (*store.Session, error) {
	sid := req.SessionID
	if sid == "" && req.Channel != "" && req.ChatID != "" {
		var err error
		sid, err = e.ResolveChannelSession(ctx, req.Channel, req.ChatID)
		if err != nil {
			return nil, err
		}
	}
	if sid == "" {
		sid = "default"
	}
	ws := req.DefaultWorkspace
	if ws == "" {
		ws = e.defaultWorkspace()
	}
	return e.store.EnsureSession(ctx, sid, ws, e.defaultProfile())
}

// StreamTurn executes a turn (or slash command) and yields react.Events.
func (e *Engine) StreamTurn(ctx context.Context, req TurnRequest) iter.Seq2[react.Event, error] {
	return func(yield func(react.Event, error) bool) {
		sess, err := e.ensureSessionForTurn(ctx, req)
		if err != nil {
			slog.ErrorContext(ctx, "stream turn failed to resolve session", "error", err)
			yield(react.Event{Type: react.EventError, Err: err}, err)
			return
		}
		req.SessionID = sess.ID
		ctx = xslog.ContextAppendAttrs(ctx,
			slog.String("session_id", sess.ID),
			slog.String("channel", req.Channel),
		)
		ch := req.Channel
		if ch == "" {
			ch = "cli"
		}
		mode := effectiveTurnMode(sess.Mode, req.Mode)
		pinnedSystem, err := e.promptCoord.PrepareTurnWithMode(ctx, sess.ID, sess.WorkspaceDir, ch, mode)
		if err != nil {
			slog.ErrorContext(ctx, "stream turn failed to prepare prompt state", "error", err)
			yield(react.Event{Type: react.EventError, Err: err}, err)
			return
		}
		e.setTurnState(sess.ID, req, pinnedSystem, sess.Profile, mode)

		runOpts := []react.RunOption{
			react.WithRunModel(sess.Profile),
		}
		if len(req.Parts) > 0 {
			runOpts = append(runOpts, react.WithInputParts(req.Parts...))
		}

		for ev, err := range e.agent.Stream(ctx, sess.ID, req.Input, runOpts...) {
			if err != nil {
				slog.ErrorContext(ctx, "stream turn error", "error", err)
			}
			e.bus.Publish(TurnEvent{
				SessionID: sess.ID,
				Channel:   req.Channel,
				ChatID:    req.ChatID,
				Event:     ev,
			})
			if !yield(ev, err) {
				return
			}
		}
	}
}

// RunTurn executes a non-streaming turn (or slash command) to completion.
func (e *Engine) RunTurn(ctx context.Context, req TurnRequest) (*react.Result, CommandResult, error) {
	sess, err := e.ensureSessionForTurn(ctx, req)
	if err != nil {
		slog.ErrorContext(ctx, "run turn failed to resolve session", "error", err)
		return nil, CommandResult{}, err
	}
	req.SessionID = sess.ID
	ctx = xslog.ContextAppendAttrs(ctx,
		slog.String("session_id", sess.ID),
		slog.String("channel", req.Channel),
	)

	cmdRes, err := e.HandleCommand(ctx, req)
	if err != nil {
		slog.ErrorContext(ctx, "command error", "error", err)
		return nil, cmdRes, err
	}
	if cmdRes.Handled {
		return nil, cmdRes, nil
	}

	ch := req.Channel
	if ch == "" {
		ch = "cli"
	}
	mode := effectiveTurnMode(sess.Mode, req.Mode)
	pinnedSystem, err := e.promptCoord.PrepareTurnWithMode(ctx, sess.ID, sess.WorkspaceDir, ch, mode)
	if err != nil {
		slog.ErrorContext(ctx, "run turn failed to prepare prompt state", "error", err)
		return nil, CommandResult{}, err
	}
	e.setTurnState(sess.ID, req, pinnedSystem, sess.Profile, mode)

	runOpts := []react.RunOption{
		react.WithRunModel(sess.Profile),
		react.WithEventHandler(func(ev react.Event) {
			e.bus.Publish(TurnEvent{
				SessionID: sess.ID,
				Channel:   req.Channel,
				ChatID:    req.ChatID,
				Event:     ev,
			})
		}),
	}
	if len(req.Parts) > 0 {
		runOpts = append(runOpts, react.WithInputParts(req.Parts...))
	}

	res, err := e.agent.Run(ctx, sess.ID, req.Input, runOpts...)
	if err != nil {
		slog.ErrorContext(ctx, "run turn error", "error", err)
	}
	return res, CommandResult{}, err
}

// CompactSession forces an immediate prefix-reusing LLM compaction of a session's message history.
func (e *Engine) CompactSession(ctx context.Context, sessionID string) (bool, int, int, error) {
	msgs, err := e.store.Load(ctx, sessionID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to load session for compaction", "session_id", sessionID, "error", err)
		return false, 0, 0, err
	}
	before := len(msgs)
	if before <= 4 {
		return false, before, before, nil
	}
	compacted, err := e.compactor.ForceCompact(ctx, sessionID, msgs)
	if err != nil {
		slog.ErrorContext(ctx, "compaction summarizer error", "session_id", sessionID, "error", err)
		return false, before, before, err
	}
	if len(compacted) >= before {
		return false, before, len(compacted), nil
	}
	if err := e.store.Replace(ctx, sessionID, compacted); err != nil {
		slog.ErrorContext(ctx, "failed to persist compacted session", "session_id", sessionID, "error", err)
		return false, before, before, err
	}
	return true, before, len(compacted), nil
}

func (e *Engine) onScheduledTrigger(ctx context.Context, sch store.Schedule) {
	sid := sch.SessionID
	if sid == "" && sch.Channel != "" && sch.ChatID != "" {
		sid, _ = e.ResolveChannelSession(ctx, sch.Channel, sch.ChatID)
	}
	if sid == "" {
		sid = "schedule_" + sch.ID
	}
	prompt := fmt.Sprintf("[Scheduled Task %q (%s) triggered]\n%s", sch.Name, sch.ID, sch.Prompt)
	res, _, err := e.RunTurn(ctx, TurnRequest{
		SessionID: sid,
		Channel:   sch.Channel,
		ChatID:    sch.ChatID,
		Input:     prompt,
	})
	if err != nil {
		slog.ErrorContext(ctx, "scheduled task execution failed", "schedule_id", sch.ID, "name", sch.Name, "error", err)
		return
	}
	if res != nil && strings.TrimSpace(res.Output) != "" && sch.Channel != "" && sch.ChatID != "" {
		_ = e.bus.SendText(ctx, sch.Channel, sch.ChatID, fmt.Sprintf("⏰ **%s**\n\n%s", sch.Name, res.Output))
	}
}
