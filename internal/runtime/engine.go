package runtime

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gosolu/clapbot/internal/agents"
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
	"github.com/gosolu/clapbot/internal/tools/web"
	builtin_skills "github.com/gosolu/clapbot/skills/builtin"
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
}

// AgentInfo summarizes a loaded agent or sub-agent for inspection commands and APIs.
type AgentInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Profile     string `json:"profile"`
	Subagent    bool   `json:"subagent"`
	IsDefault   bool   `json:"is_default"`
	MemoryScope string `json:"memory_scope"`
	Dir         string `json:"dir"`
	ToolCount   int    `json:"tool_count"`
	SkillCount  int    `json:"skill_count"`
}

// Engine is the central Clapbot runtime wrapping gosolu/react.Agent, SQLiteStore, Memory, Scheduler, and Bus.
type Engine struct {
	cfg         *config.Config
	specs       map[string]*agents.Spec
	defaultSpec *agents.Spec
	agentInfos  []AgentInfo
	store       *store.SQLiteStore
	router      *provider.Router
	memory      *memory.Manager
	scheduler   *cron.Scheduler
	bus         *Bus
	agent       *react.Agent
	summarizer  *react.ContextSummarizer

	saEngine *superagent.Engine
	saPolicy *superagent.DynamicPolicyProvider
	saPasses *superagent.Passes

	turnMetaMu sync.RWMutex
	turnMeta   map[string]TurnRequest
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
		cfg:         cfg,
		specs:       specs,
		defaultSpec: defaultSpec,
		store:       st,
		router:      router,
		memory:      memoryFor(defaultSpec),
		bus:         bus,
		turnMeta:    map[string]TurnRequest{},
	}

	eng.scheduler = cron.NewScheduler(st, eng.onScheduledTrigger)

	sumModel := cfg.DefaultProfile
	if router.HasProfile("fast") {
		sumModel = "fast"
	}
	eng.summarizer = &react.ContextSummarizer{
		Provider:    router,
		Model:       sumModel,
		RecentRatio: 0.5,
		MaxTokens:   1024,
	}

	baseSkillSources := []react.SkillSource{
		builtin_skills.SkillSource(),
		react.SkillDir(cfg.Layout.SkillsDir()),
	}
	for _, dir := range cfg.Layout.ExtraSkillsDirs() {
		baseSkillSources = append(baseSkillSources, react.SkillDir(dir))
	}
	baseSkillSources = append(baseSkillSources, react.SkillDir(filepath.Join(cfg.Workspace(), ".clapbot", "skills")))
	for _, dir := range react.StandardSkillDirs(cfg.Workspace()) {
		baseSkillSources = append(baseSkillSources, react.SkillDir(dir))
	}

	specNames := make([]string, 0, len(specs))
	for name := range specs {
		specNames = append(specNames, name)
	}
	sort.Strings(specNames)

	var subagentTools []react.Tool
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

		subTools := filterTools(buildToolsForSpec(cfg, saSpec, saMem, nil, nil, false), saSpec.Tools)
		subSkillSources := filterSkillSources(baseSkillSources, saSpec.Skills)

		specCopy := saSpec
		wsCopy := saWS
		memCopy := saMem
		subHooks := react.Hooks{
			BeforeModel: func(ctx context.Context, rc *react.RunContext, req *react.Request) error {
				dyn := memCopy.ComposeSystemContext(specCopy.Prompt, specCopy.Soul, cfg.Layout.UserFile(), wsCopy, "subagent", rc.SessionID, specCopy.Name, saFallback)
				if strings.TrimSpace(req.System) != "" {
					req.System = dyn + "\n\n---\n\n" + req.System
				} else {
					req.System = dyn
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

		subAgent, err := react.New(
			react.WithName(saSpec.Name),
			react.WithProvider(router),
			react.WithModel(saProfile),
			react.WithTools(subTools...),
			react.WithSkillSources(subSkillSources...),
			react.WithPermission(saPolicy, react.AlwaysApprove()),
			react.WithHooks(subHooks),
			react.WithMaxTurns(saSpec.MaxTurns),
		)
		if err != nil {
			return nil, fmt.Errorf("create subagent %q: %w", saSpec.Name, err)
		}
		subagentTools = append(subagentTools, subAgent.AsTool("subagent_"+saSpec.Name, saSpec.Description))
		infoByName[saSpec.Name] = AgentInfo{
			Name:        saSpec.Name,
			Description: saSpec.Description,
			Profile:     saProfile,
			Subagent:    true,
			MemoryScope: saSpec.Memory.Scope,
			Dir:         saSpec.Dir,
			ToolCount:   len(subAgent.Tools()),
			SkillCount:  len(subAgent.Skills()),
		}
	}

	mainTools := buildToolsForSpec(cfg, defaultSpec, eng.memory, eng.scheduler, bus, true)
	mainTools = append(mainTools, subagentTools...)
	mainTools = filterTools(mainTools, defaultSpec.Tools)
	mainSkillSources := filterSkillSources(baseSkillSources, defaultSpec.Skills)
	mainPolicy := permissionPolicyFor(cfg.Permissions, defaultSpec.Permissions)
	mainProfile := defaultSpec.EffectiveProfile(cfg.DefaultProfile)
	mainFallback := fmt.Sprintf("You are %s, a personal AI assistant powered by gosolu/react. %s", defaultSpec.Name, defaultSpec.Description)

	hooks := react.Hooks{
		OnRunStart: func(ctx context.Context, rc *react.RunContext) error {
			meta := eng.getTurnMeta(rc.SessionID)
			ws := meta.DefaultWorkspace
			if sess, _ := eng.store.GetSession(ctx, rc.SessionID); sess != nil && sess.WorkspaceDir != "" {
				ws = sess.WorkspaceDir
			}
			if ws == "" {
				ws = eng.defaultWorkspace()
			}
			rc.Set(cron.ContextKeyWorkspace, ws)
			rc.Set(cron.ContextKeyChannel, meta.Channel)
			rc.Set(cron.ContextKeyChatID, meta.ChatID)
			slog.InfoContext(ctx, "run start", "agent", defaultSpec.Name, "session_id", rc.SessionID, "channel", meta.Channel, "workspace", ws)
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
			ws, _ := rc.Get(cron.ContextKeyWorkspace)
			ch, _ := rc.Get(cron.ContextKeyChannel)
			wsStr, _ := ws.(string)
			chStr, _ := ch.(string)
			if wsStr == "" {
				wsStr = eng.defaultWorkspace()
			}
			if chStr == "" {
				chStr = "cli"
			}
			dyn := eng.memory.ComposeSystemContext(defaultSpec.Prompt, defaultSpec.Soul, cfg.Layout.UserFile(), wsStr, chStr, rc.SessionID, defaultSpec.Name, mainFallback)
			if strings.TrimSpace(req.System) != "" {
				req.System = dyn + "\n\n---\n\n" + req.System
			} else {
				req.System = dyn
			}
			slog.InfoContext(ctx, "model request", "agent", defaultSpec.Name, "session_id", rc.SessionID, "model", req.Model, "messages", len(req.Messages), "tools", len(req.Tools))
			return nil
		},
		AfterModel: func(ctx context.Context, rc *react.RunContext, resp *react.Response) error {
			if resp != nil {
				slog.InfoContext(ctx, "model response", "session_id", rc.SessionID, "stop_reason", string(resp.StopReason), "input_tokens", resp.Usage.InputTokens, "output_tokens", resp.Usage.OutputTokens, "tool_calls", len(resp.Message.ToolCalls))
			}
			return nil
		},
		BeforeTool: func(ctx context.Context, rc *react.RunContext, call *react.ToolCall) (react.HookDecision, error) {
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
		},
	}

	agentOpts := []react.Option{
		react.WithName(defaultSpec.Name),
		react.WithProvider(router),
		react.WithModel(mainProfile),
		react.WithStore(st),
		react.WithContextManager(eng.summarizer, cfg.ContextBudget),
		react.WithPersistCompaction(),
		react.WithPermission(mainPolicy, react.AlwaysApprove()),
		react.WithTools(mainTools...),
		react.WithSkillSources(mainSkillSources...),
		react.WithHooks(hooks),
		react.WithMaxTurns(defaultSpec.MaxTurns),
	}
	if len(cfg.MCPServers) > 0 {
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
		SkillCount:  len(ag.Skills()),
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

		workerRunner := executor.NewWorkerRunner(executor.Config{
			Engine:     saEng,
			Repos:      st,
			Provider:   router,
			Model:      mainProfile,
			Store:      st,
			WorkRoot:   cfg.Layout.WorkDir(),
			PrepareCmd: cfg.SuperAgent.PrepareCommand,
			MaxSlots:   cfg.SuperAgent.MaxSlots,
		})

		orch, err := orchestrator.New(orchestrator.Config{
			Engine:   saEng,
			Provider: router,
			Model:    mainProfile,
			Store:    st,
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

func buildToolsForSpec(cfg *config.Config, spec *agents.Spec, mem *memory.Manager, sched *cron.Scheduler, bus *Bus, isMain bool) []react.Tool {
	ws := spec.Workspace
	if ws == "" {
		ws = cfg.Workspace()
	}
	var out []react.Tool
	out = append(out, builtin.NewFilesystem(ws)...)
	out = append(out, builtin.Shell(builtin.WithWorkDir(ws)))
	if mem != nil {
		out = append(out, mem.Tools()...)
	}
	out = append(out, web.Tools(web.WithConfig(cfg.Web))...)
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

func filterSkillSources(sources []react.SkillSource, filter agents.Filter) []react.SkillSource {
	if len(filter.Allow) == 0 && len(filter.Deny) == 0 {
		return sources
	}
	out := make([]react.SkillSource, 0, len(sources))
	for _, src := range sources {
		s := src
		out = append(out, react.SkillSourceFunc(func() ([]*react.Skill, error) {
			skills, err := s.Skills()
			if err != nil {
				return nil, err
			}
			var kept []*react.Skill
			for _, sk := range skills {
				if filter.Permits(sk.Name) {
					kept = append(kept, sk)
				}
			}
			return kept, nil
		}))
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
	return out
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

func (e *Engine) setTurnMeta(sessionID string, req TurnRequest) {
	e.turnMetaMu.Lock()
	defer e.turnMetaMu.Unlock()
	e.turnMeta[sessionID] = req
}

func (e *Engine) getTurnMeta(sessionID string) TurnRequest {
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
		e.setTurnMeta(sess.ID, req)

		wsTools := append([]react.Tool{}, builtin.NewFilesystem(sess.WorkspaceDir)...)
		wsTools = append(wsTools, builtin.Shell(builtin.WithWorkDir(sess.WorkspaceDir)))
		wsTools = filterTools(wsTools, e.defaultSpec.Tools)

		runOpts := []react.RunOption{
			react.WithRunModel(sess.Profile),
			react.WithRunTools(wsTools...),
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

	e.setTurnMeta(sess.ID, req)
	wsTools := append([]react.Tool{}, builtin.NewFilesystem(sess.WorkspaceDir)...)
	wsTools = append(wsTools, builtin.Shell(builtin.WithWorkDir(sess.WorkspaceDir)))
	wsTools = filterTools(wsTools, e.defaultSpec.Tools)

	runOpts := []react.RunOption{
		react.WithRunModel(sess.Profile),
		react.WithRunTools(wsTools...),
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

// CompactSession forces an immediate LLM-based compaction of a session's message history.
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
	compacted, err := e.summarizer.Fit(ctx, "", msgs, 1)
	if err != nil {
		slog.ErrorContext(ctx, "summarizer error during compaction", "session_id", sessionID, "error", err)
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
