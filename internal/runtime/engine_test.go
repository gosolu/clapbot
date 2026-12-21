package runtime

import (
	"context"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/provider"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/clapbot/internal/superagent"
	"github.com/gosolu/react"
	"github.com/gosolu/react/provider/mock"
)

func TestEngineTurnAndCommands(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	mockProv := mock.New(
		mock.ToolCalls("", mock.Call("memory_save", map[string]any{
			"target":  "USER",
			"content": "- Favorite language: Go",
			"mode":    "append",
		})),
		mock.Text("Saved your preference!"),
	)
	router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock-1"}, mockProv)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	res, cmdRes, err := eng.RunTurn(ctx, TurnRequest{
		SessionID: "test_s1",
		Channel:   "cli",
		Input:     "Remember I love Go",
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if cmdRes.Handled {
		t.Fatalf("expected non-command turn")
	}
	if res.Output != "Saved your preference!" {
		t.Fatalf("unexpected output: %q", res.Output)
	}

	userMD, err := eng.Memory().Read("USER")
	if err != nil {
		t.Fatalf("Memory.Read(USER): %v", err)
	}
	if !strings.Contains(userMD, "Favorite language: Go") {
		t.Fatalf("expected USER.md to contain saved preference, got: %s", userMD)
	}

	// Test slash command /status
	_, statusCmd, err := eng.RunTurn(ctx, TurnRequest{
		SessionID: "test_s1",
		Channel:   "cli",
		Input:     "/status",
	})
	if err != nil || !statusCmd.Handled {
		t.Fatalf("/status command failed: %v", err)
	}
	if !strings.Contains(statusCmd.Output, "test_s1") {
		t.Fatalf("expected /status output to mention test_s1, got: %s", statusCmd.Output)
	}
}

func TestEngineSuperAgentPolicyCommands(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Mode = "superagent"
	cfg.SuperAgent = config.SuperAgentConfig{
		AcceptMode: "observe",
		Rules: []config.SuperAgentRule{
			{Name: "bug_hunter", Instructions: "identify and report bugs", Enabled: true},
		},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	mockProv := mock.New(mock.Text("ok"))
	router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock-1"}, mockProv)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if !eng.IsSuperAgent() {
		t.Fatalf("expected IsSuperAgent to be true")
	}

	// 1. Test /policy
	cmdRes, err := eng.HandleCommand(ctx, TurnRequest{
		SessionID: "s1",
		Channel:   "cli",
		Input:     "/policy",
	})
	if err != nil || !cmdRes.Handled {
		t.Fatalf("/policy command failed: %v", err)
	}
	if !strings.Contains(cmdRes.Output, "observe") || !strings.Contains(cmdRes.Output, "bug_hunter") {
		t.Fatalf("unexpected /policy output: %s", cmdRes.Output)
	}

	// 2. Test /policy mode auto
	cmdRes, err = eng.HandleCommand(ctx, TurnRequest{
		SessionID: "s1",
		Channel:   "cli",
		Input:     "/policy mode auto",
	})
	if err != nil || !cmdRes.Handled {
		t.Fatalf("/policy mode command failed: %v", err)
	}
	if !strings.Contains(cmdRes.Output, "accept mode is now `auto`") {
		t.Fatalf("unexpected /policy mode output: %s", cmdRes.Output)
	}
	if eng.SuperAgent().Policy().Mode() != "auto" {
		t.Fatalf("expected policy mode to be auto, got %s", eng.SuperAgent().Policy().Mode())
	}

	// 3. Test /policy rule bug_hunter disable
	cmdRes, err = eng.HandleCommand(ctx, TurnRequest{
		SessionID: "s1",
		Channel:   "cli",
		Input:     "/policy rule bug_hunter disable",
	})
	if err != nil || !cmdRes.Handled {
		t.Fatalf("/policy rule command failed: %v", err)
	}
	if !strings.Contains(cmdRes.Output, "rule `bug_hunter` is now disabled") {
		t.Fatalf("unexpected /policy rule output: %s", cmdRes.Output)
	}
	if _, found := eng.SuperAgent().Policy().Rule("bug_hunter"); found {
		t.Fatalf("expected bug_hunter rule to be disabled")
	}
}

func TestEngineSuperAgentTicketAndAttentionCommands(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Mode = "superagent"
	cfg.SuperAgent = config.SuperAgentConfig{
		AcceptMode: "auto",
		Rules: []config.SuperAgentRule{
			{Name: "code_fix", Instructions: "fix bugs", Enabled: true},
		},
	}
	cfg.Channels.Telegram.AllowedUsers = []string{"alice"}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock-1"}, mock.New(mock.Text("ok")))

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	sa := eng.SuperAgent()

	// 1. Ingest trigger and accept to create ticket
	_, err = sa.Receive(ctx, superagent.Trigger{
		ID:        "telegram:1:200",
		Source:    "telegram",
		Scope:     "chat1",
		Thread:    "telegram:chat1",
		Actor:     superagent.Actor{ID: "alice"},
		Addressed: superagent.AddressDirect,
		Text:      "Fix race condition in store",
		Channel:   superagent.ChannelAddress{Source: "telegram", ChatID: "chat1"},
		At:        time.Now(),
	})
	if err != nil {
		t.Fatalf("Receive failed: %v", err)
	}
	dec, err := sa.Decide(ctx, "telegram:1:200", superagent.OutcomeAccept, "valid bug", []string{"code_fix"})
	if err != nil {
		t.Fatalf("Decide failed: %v", err)
	}
	tID := dec.TicketID

	// 2. Test /tickets
	cmdRes, err := eng.HandleCommand(ctx, TurnRequest{
		SessionID: "s1",
		Channel:   "cli",
		Input:     "/tickets",
	})
	if err != nil || !cmdRes.Handled {
		t.Fatalf("/tickets command failed: %v", err)
	}
	if !strings.Contains(cmdRes.Output, "Fix race condition in store") || !strings.Contains(cmdRes.Output, tID) {
		t.Fatalf("unexpected /tickets output: %s", cmdRes.Output)
	}

	// 3. Test /ticket <id>
	cmdRes, err = eng.HandleCommand(ctx, TurnRequest{
		SessionID: "s1",
		Channel:   "cli",
		Input:     "/ticket " + tID,
	})
	if err != nil || !cmdRes.Handled {
		t.Fatalf("/ticket command failed: %v", err)
	}
	if !strings.Contains(cmdRes.Output, "Fix race condition in store") || !strings.Contains(cmdRes.Output, "**Requester**: alice") {
		t.Fatalf("unexpected /ticket output: %s", cmdRes.Output)
	}

	// 4. Update ticket to blocked report -> test /attention
	ticket, _ := sa.GetTicket(ctx, tID)
	err = sa.Report(ctx, tID, ticket.AssignmentID, superagent.ReportBlocked, "Blocked on lock refactor", "Can we change the mutex interface?")
	if err != nil {
		t.Fatalf("Report failed: %v", err)
	}

	cmdRes, err = eng.HandleCommand(ctx, TurnRequest{
		SessionID: "s1",
		Channel:   "cli",
		Input:     "/attention",
	})
	if err != nil || !cmdRes.Handled {
		t.Fatalf("/attention command failed: %v", err)
	}
	if !strings.Contains(cmdRes.Output, "Can we change the mutex interface?") || !strings.Contains(cmdRes.Output, "person/answer") {
		t.Fatalf("unexpected /attention output: %s", cmdRes.Output)
	}

	// 5. Test /retry <id>
	cmdRes, err = eng.HandleCommand(ctx, TurnRequest{
		SessionID: "s1",
		Channel:   "cli",
		Input:     "/retry " + tID,
	})
	if err != nil || !cmdRes.Handled {
		t.Fatalf("/retry command failed: %v", err)
	}
	if !strings.Contains(cmdRes.Output, "restarted for retry") {
		t.Fatalf("unexpected /retry output: %s", cmdRes.Output)
	}

	// 6. Test /stop <id>
	cmdRes, err = eng.HandleCommand(ctx, TurnRequest{
		SessionID: "s1",
		Channel:   "cli",
		Input:     "/stop " + tID + " no longer needed",
	})
	if err != nil || !cmdRes.Handled {
		t.Fatalf("/stop command failed: %v", err)
	}
	if !strings.Contains(cmdRes.Output, "stopped. Mandate withdrawn") {
		t.Fatalf("unexpected /stop output: %s", cmdRes.Output)
	}

	// 7. Test /dismiss <decision_id>
	_, err = sa.Receive(ctx, superagent.Trigger{
		ID:        "telegram:1:201",
		Source:    "telegram",
		Scope:     "chat1",
		Thread:    "telegram:chat1_unavail",
		Actor:     superagent.Actor{ID: "alice"},
		Addressed: superagent.AddressDirect,
		Text:      "Test unavail trigger",
		Channel:   superagent.ChannelAddress{Source: "telegram", ChatID: "chat1"},
		At:        time.Now(),
	})
	if err != nil {
		t.Fatalf("Receive unavail failed: %v", err)
	}
	decUnavail, err := sa.Decide(ctx, "telegram:1:201", superagent.OutcomeUnavailable, "needs human guidance", nil)
	if err != nil {
		t.Fatalf("Decide unavailable failed: %v", err)
	}

	cmdRes, err = eng.HandleCommand(ctx, TurnRequest{
		SessionID: "s1",
		Channel:   "cli",
		Input:     "/dismiss " + decUnavail.ID,
	})
	if err != nil || !cmdRes.Handled {
		t.Fatalf("/dismiss command failed: %v", err)
	}
	if !strings.Contains(cmdRes.Output, "dismissed") {
		t.Fatalf("unexpected /dismiss output: %s", cmdRes.Output)
	}
}

type capturingProvider struct {
	inner    react.Provider
	systems  []string
	toolSets [][]string
	messages [][]react.Message
}

func (c *capturingProvider) Name() string { return c.inner.Name() }

func (c *capturingProvider) record(req *react.Request) {
	c.systems = append(c.systems, req.System)
	var names []string
	for _, t := range req.Tools {
		names = append(names, t.Name)
	}
	c.toolSets = append(c.toolSets, names)
	c.messages = append(c.messages, react.CloneMessages(req.Messages))
}

func (c *capturingProvider) Generate(ctx context.Context, req *react.Request) (*react.Response, error) {
	c.record(req)
	return c.inner.Generate(ctx, req)
}

func (c *capturingProvider) Stream(ctx context.Context, req *react.Request) iter.Seq2[react.StreamEvent, error] {
	c.record(req)
	return c.inner.Stream(ctx, req)
}

func TestEngineAgentSpecsFiltersAndLivePrompt(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	// Add a custom non-subagent default agent with strict tool/skill filters
	customDir := cfg.Layout.AgentDir("analyst")
	if err := os.MkdirAll(customDir, 0755); err != nil {
		t.Fatal(err)
	}
	agentTOML := `name = "analyst"
description = "Read-only analyst agent"
subagent = false

[tools]
allow = ["read_file", "list_dir", "memory_*", "subagent_*"]
deny  = ["memory_save"]

[skills]
allow = ["memory-organization"]

[memory]
scope = "shared"
`
	if err := os.WriteFile(cfg.Layout.AgentTOML("analyst"), []byte(agentTOML), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Layout.AgentPrompt("analyst"), []byte("ANALYST_PROMPT_V1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Layout.AgentSoul("analyst"), []byte("ANALYST_SOUL_V1"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.DefaultAgent = "analyst"

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	capProv := &capturingProvider{
		inner: mock.New(mock.Text("first reply"), mock.Text("second reply")),
	}
	router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock-1"}, capProv)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Verify skill filtering
	skills := eng.Agent().Skills()
	if len(skills) != 1 || skills[0].Name != "memory-organization" {
		t.Fatalf("expected only memory-organization skill, got %+v", skills)
	}

	// Verify /agents command lists active agents (analyst, coder, researcher)
	agentsCmd, err := eng.HandleCommand(ctx, TurnRequest{SessionID: "s1", Input: "/agents"})
	if err != nil || !agentsCmd.Handled {
		t.Fatalf("/agents failed: %v", err)
	}
	for _, name := range []string{"analyst", "researcher", "coder"} {
		if !strings.Contains(agentsCmd.Output, name) {
			t.Fatalf("expected /agents output to list %q:\n%s", name, agentsCmd.Output)
		}
	}

	// First turn: verify prompt.md + SOUL.md arrived in req.System and filtered tools were enforced (no shell, no memory_save, has subagent_researcher)
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s1", Channel: "cli", Input: "hello"}); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if len(capProv.systems) != 1 {
		t.Fatalf("expected 1 model call, got %d", len(capProv.systems))
	}
	sys1 := capProv.systems[0]
	pIdx := strings.Index(sys1, "ANALYST_PROMPT_V1")
	sIdx := strings.Index(sys1, "ANALYST_SOUL_V1")
	if pIdx < 0 || sIdx <= pIdx {
		t.Fatalf("expected ANALYST_PROMPT_V1 before ANALYST_SOUL_V1 in req.System:\n%s", sys1)
	}

	toolSet := make(map[string]bool)
	for _, tn := range capProv.toolSets[0] {
		toolSet[tn] = true
	}
	if toolSet["shell"] || toolSet["write_file"] || toolSet["memory_save"] {
		t.Fatalf("filtered-out tools leaked into request: %v", capProv.toolSets[0])
	}
	if !toolSet["read_file"] || !toolSet["memory_read"] || !toolSet["subagent_researcher"] {
		t.Fatalf("expected allowed tools including subagent_researcher, got: %v", capProv.toolSets[0])
	}

	// Edit prompt.md and SOUL.md on disk -> verify next turn preserves pinned node-0 req.System
	// for KV cache stability and delivers updated sections via an appended <system-reminder> delta.
	if err := os.WriteFile(cfg.Layout.AgentPrompt("analyst"), []byte("ANALYST_PROMPT_V2"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Layout.AgentSoul("analyst"), []byte("ANALYST_SOUL_V2"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s1", Channel: "cli", Input: "hello again"}); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	sys2 := capProv.systems[1]
	if sys2 != sys1 {
		t.Fatalf("expected pinned node-0 req.System to stay byte-identical on turn 2:\n--- sys1 ---\n%s\n--- sys2 ---\n%s", sys1, sys2)
	}
	msgs2 := capProv.messages[1]
	lastMsgText := msgs2[len(msgs2)-1].Text()
	if !strings.Contains(lastMsgText, "ANALYST_PROMPT_V2") || !strings.Contains(lastMsgText, "ANALYST_SOUL_V2") {
		t.Fatalf("expected live prompt/soul delta in second turn message tail:\n%s", lastMsgText)
	}
}

func TestEnginePerSessionWorkspaceScoping(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	sessionWS := t.TempDir()

	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Workspace(), "target.txt"), []byte("default-ws"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionWS, "target.txt"), []byte("session-ws"), 0644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	mockProv := mock.New(
		mock.ToolCalls("", mock.Call("read_file", map[string]any{"path": "target.txt"})),
		mock.Text("done run"),
		mock.ToolCalls("", mock.Call("read_file", map[string]any{"path": "target.txt"})),
		mock.Text("done stream"),
	)
	router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock-1"}, mockProv)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Verify RunTurn reads from sessionWS (not default workspace) and does not hit duplicate tool errors.
	res, _, err := eng.RunTurn(ctx, TurnRequest{
		SessionID:        "ws_session",
		Channel:          "cli",
		Input:            "read target.txt",
		DefaultWorkspace: sessionWS,
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.Output != "done run" {
		t.Fatalf("RunTurn output = %q, want %q", res.Output, "done run")
	}

	var sawSessionContent bool
	for _, m := range res.Messages {
		if m.Role == react.RoleTool && m.Name == "read_file" && strings.Contains(m.Text(), "session-ws") {
			sawSessionContent = true
		}
	}
	if !sawSessionContent {
		t.Fatalf("expected read_file to read from session workspace, got messages: %+v", res.Messages)
	}

	// Verify StreamTurn also succeeds cleanly with sessionWS.
	var streamOut string
	for ev, err := range eng.StreamTurn(ctx, TurnRequest{
		SessionID: "ws_session",
		Channel:   "cli",
		Input:     "read target.txt again",
	}) {
		if err != nil {
			t.Fatalf("StreamTurn error: %v", err)
		}
		if ev.Type == react.EventRunEnd && ev.Result != nil {
			streamOut = ev.Result.Output
		}
	}
	if streamOut != "done stream" {
		t.Fatalf("StreamTurn output = %q, want %q", streamOut, "done stream")
	}
}

func TestEngineFxEmbedToolsRegistrationAndToggle(t *testing.T) {
	expectedTools := []string{
		"twitter_search",
		"twitter_status",
		"twitter_profile",
		"twitter_timeline",
		"twitter_trends",
		"bluesky_search",
		"bluesky_status",
		"bluesky_profile",
		"bluesky_timeline",
		"bluesky_trends",
	}

	t.Run("disabled by default (opt-in)", func(t *testing.T) {
		tmp := t.TempDir()
		cfg, err := config.Load(tmp)
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}

		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		router, err := provider.NewRouter(cfg)
		if err != nil {
			t.Fatalf("NewRouter: %v", err)
		}
		router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock-1"}, mock.New(mock.Text("ok")))

		eng, err := NewEngine(cfg, nil, st, router)
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		for _, sp := range eng.Agent().Tools() {
			if strings.HasPrefix(sp.Name, "twitter_") || strings.HasPrefix(sp.Name, "bluesky_") {
				t.Errorf("expected %q to be omitted by default when fxembed.enabled is false", sp.Name)
			}
		}
	})

	t.Run("enabled via fxembed.enabled=true and ReadOnly", func(t *testing.T) {
		tmp := t.TempDir()
		cfg, err := config.Load(tmp)
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		cfg.FxEmbed.Enabled = true

		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		router, err := provider.NewRouter(cfg)
		if err != nil {
			t.Fatalf("NewRouter: %v", err)
		}
		router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock-1"}, mock.New(mock.Text("ok")))

		eng, err := NewEngine(cfg, nil, st, router)
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		specByName := make(map[string]react.ToolSpec)
		for _, sp := range eng.Agent().Tools() {
			specByName[sp.Name] = sp
		}
		for _, name := range expectedTools {
			sp, ok := specByName[name]
			if !ok {
				t.Errorf("expected tool %q to be registered when fxembed.enabled=true", name)
				continue
			}
			if !sp.Annotations.ReadOnly || sp.Annotations.Destructive {
				t.Errorf("expected %q to be ReadOnly and non-destructive, got %+v", name, sp.Annotations)
			}
		}

		// Researcher sub-agent should receive twitter_* and bluesky_* and remain read-only.
		var foundResearcher bool
		for _, info := range eng.Agents() {
			if info.Name == "researcher" {
				foundResearcher = true
				if info.ToolCount < 16 {
					t.Errorf("expected researcher to include web_*, twitter_*, bluesky_*, memory_*, read tools; got tool_count=%d", info.ToolCount)
				}
			}
		}
		if !foundResearcher {
			t.Fatalf("expected researcher agent info")
		}
	})
}
