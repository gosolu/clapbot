package runtime

import (
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gosolu/clapbot/internal/agents"
	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/provider"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

type scriptedStep struct {
	resp *react.Response
	err  error
}

type scriptedProvider struct {
	mu       sync.Mutex
	requests []*react.Request
	steps    []scriptedStep
	idx      int
}

func (p *scriptedProvider) Name() string { return "scripted" }

func (p *scriptedProvider) Generate(_ context.Context, req *react.Request) (*react.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := *req
	cp.Messages = react.CloneMessages(req.Messages)
	p.requests = append(p.requests, &cp)
	if p.idx >= len(p.steps) {
		return &react.Response{Message: react.AssistantText("done"), StopReason: react.StopEnd}, nil
	}
	st := p.steps[p.idx]
	p.idx++
	return st.resp, st.err
}

func (p *scriptedProvider) Stream(ctx context.Context, req *react.Request) iter.Seq2[react.StreamEvent, error] {
	return func(yield func(react.StreamEvent, error) bool) {
		resp, err := p.Generate(ctx, req)
		if err != nil {
			yield(react.StreamEvent{}, err)
			return
		}
		if txt := resp.Message.Text(); txt != "" {
			if !yield(react.StreamEvent{Type: react.StreamTextDelta, Text: txt}, nil) {
				return
			}
		}
		for i, tc := range resp.Message.ToolCalls {
			if !yield(react.StreamEvent{
				Type:       react.StreamToolCallStart,
				Index:      i,
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
			}, nil) {
				return
			}
			if !yield(react.StreamEvent{
				Type:      react.StreamToolCallDelta,
				Index:     i,
				ArgsDelta: string(tc.Arguments),
			}, nil) {
				return
			}
		}
		yield(react.StreamEvent{
			Type:       react.StreamDone,
			StopReason: resp.StopReason,
			Usage:      &resp.Usage,
		}, nil)
	}
}

func newTestEngineWithScript(t *testing.T, sp *scriptedProvider, mutateCfg func(*config.Config), mutateSpecs func(map[string]*agents.Spec)) (*Engine, *config.Config) {
	t.Helper()
	home := t.TempDir()
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.DefaultProfile = "default"
	cfg.Profiles = map[string]config.ProfileConfig{
		"default": {Provider: "mock", Model: "scripted-model"},
	}
	if mutateCfg != nil {
		mutateCfg(cfg)
	}
	specs, err := agents.LoadAll(cfg.Layout)
	if err != nil {
		t.Fatalf("agents.LoadAll: %v", err)
	}
	if mutateSpecs != nil {
		mutateSpecs(specs)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	router.RegisterProfile("default", cfg.Profiles["default"], sp)

	eng, err := NewEngine(cfg, specs, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, cfg
}

func TestTwoTierCompactionAndTokenCalibration(t *testing.T) {
	bigTool := strings.Repeat("x", 12000)
	msgs := []react.Message{
		react.UserText("first question"),
		{Role: react.RoleAssistant, ToolCalls: []react.ToolCall{{ID: "c1", Name: "shell", Arguments: []byte(`{"command":"ls"}`)}}},
		react.ToolResultMessage("c1", "shell", []react.Part{react.TextPart(bigTool)}, false),
		react.AssistantText("first answer"),
		react.UserText("second question"),
		react.AssistantText("second answer"),
		react.UserText("latest question"),
	}

	summarizeCalls := 0
	sp := &scriptedProvider{}
	sp.steps = []scriptedStep{{resp: &react.Response{Message: react.AssistantText("compact summary"), StopReason: react.StopEnd}}}

	primary := &CacheAwareContextManager{
		Provider:     sp,
		DefaultModel: "default",
		ResolveContext: func(_ context.Context, _ string) CompactionContext {
			summarizeCalls++
			return CompactionContext{Model: "default", PinnedSystem: "SYS", Budget: 2500}
		},
	}

	twoTier := NewTwoTierContextManager(primary).(react.RequestContextManager)

	// 1. Below budget: strict no-op (no pruning, no summarization).
	out, compacted, err := twoTier.FitPrompt(t.Context(), react.PromptFitInput{
		Model:  "default",
		System: "SYS",
		Msgs:   msgs,
		Budget: 50000,
	})
	if err != nil {
		t.Fatalf("FitPrompt below budget: %v", err)
	}
	if compacted || len(out) != len(msgs) || out[2].Text() != bigTool {
		t.Fatalf("expected no-op below budget, compacted=%v len=%d", compacted, len(out))
	}

	// 2. Above budget: Phase-1 ToolResultPruner shrinks the large old tool output
	// enough to fit within budget without invoking Phase-2 LLM summarization.
	out, compacted, err = twoTier.FitPrompt(t.Context(), react.PromptFitInput{
		Model:  "default",
		System: "SYS",
		Msgs:   msgs,
		Budget: 2500,
	})
	if err != nil {
		t.Fatalf("FitPrompt phase-1 prune: %v", err)
	}
	if !compacted {
		t.Fatalf("expected Phase-1 compaction to report compacted=true")
	}
	if len(out[2].Text()) >= len(bigTool) || !strings.Contains(out[2].Text(), "pruned") {
		t.Fatalf("expected old tool output to be pruned, got len=%d", len(out[2].Text()))
	}
	if summarizeCalls != 0 {
		t.Fatalf("expected Phase-1 pruning to avoid Phase-2 LLM summarization, got %d calls", summarizeCalls)
	}

	// 3. Direct provider-calibrated KnownPrefixTokens triggers Phase-2 summarization
	// even when heuristic byte/4 estimate alone would be below budget.
	smallMsgs := []react.Message{
		react.UserText("u1"),
		react.AssistantText("a1"),
		react.UserText("u2"),
		react.AssistantText("a2"),
		react.UserText("u3"),
	}
	outCal, compactedCal, err := primary.FitPrompt(t.Context(), react.PromptFitInput{
		Model:             "default",
		System:            "SYS",
		Msgs:              smallMsgs,
		Budget:            2500,
		KnownPrefixTokens: 4000, // Provider reports real prompt is 4000 > 2500 budget!
		KnownPrefixMsgs:   len(smallMsgs),
	})
	if err != nil {
		t.Fatalf("FitPrompt calibrated: %v", err)
	}
	if !compactedCal || len(outCal) >= len(smallMsgs) {
		t.Fatalf("expected KnownPrefixTokens calibration to trigger compaction, compacted=%v len=%d", compactedCal, len(outCal))
	}
}

func TestReactiveOverflowRecoveryAndEventCompaction(t *testing.T) {
	sp := &scriptedProvider{
		steps: []scriptedStep{
			// Turn 1
			{resp: &react.Response{Message: react.AssistantText("reply 1"), StopReason: react.StopEnd}},
			// Turn 2
			{resp: &react.Response{Message: react.AssistantText("reply 2"), StopReason: react.StopEnd}},
			// Turn 3 attempt 1 -> provider rejects with ErrContextOverflow
			{err: react.ErrContextOverflow},
			// Turn 3 retry after emergency compaction succeeds (windowed directly without extra LLM call)
			{resp: &react.Response{Message: react.AssistantText("recovered final answer"), StopReason: react.StopEnd}},
		},
	}

	eng, _ := newTestEngineWithScript(t, sp, nil, nil)
	ctx := t.Context()

	for _, prompt := range []string{"first turn", "second turn"} {
		if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_ov", Channel: "cli", Input: prompt}); err != nil {
			t.Fatalf("seed turn %q: %v", prompt, err)
		}
	}

	var sawReactiveCompaction bool
	var finalOut string
	for ev, err := range eng.StreamTurn(ctx, TurnRequest{SessionID: "s_ov", Channel: "cli", Input: "third turn triggers overflow"}) {
		if err != nil {
			t.Fatalf("StreamTurn overflow recovery failed: %v", err)
		}
		if ev.Type == react.EventCompaction && ev.Compaction != nil && ev.Compaction.Reactive {
			sawReactiveCompaction = true
		}
		if ev.Type == react.EventRunEnd && ev.Result != nil {
			finalOut = ev.Result.Output
		}
	}
	if !sawReactiveCompaction {
		t.Fatalf("expected EventCompaction with Reactive=true during overflow recovery")
	}
	if finalOut != "recovered final answer" {
		t.Fatalf("unexpected recovered output: %q", finalOut)
	}
}

func TestDoomLoopDetectorWarnsThenStops(t *testing.T) {
	badCall := react.ToolCall{ID: "tc_bad", Name: "read_file", Arguments: []byte(`{"path":"does_not_exist.txt"}`)}
	steps := make([]scriptedStep, 0, 8)
	for range 8 {
		steps = append(steps, scriptedStep{
			resp: &react.Response{
				Message:    react.Message{Role: react.RoleAssistant, ToolCalls: []react.ToolCall{badCall}},
				StopReason: react.StopToolCall,
			},
		})
	}
	sp := &scriptedProvider{steps: steps}
	eng, _ := newTestEngineWithScript(t, sp, func(cfg *config.Config) {
		cfg.Resilience.LoopMaxIdentical = 2
		cfg.Resilience.LoopMaxWarnings = 1
	}, nil)

	_, _, err := eng.RunTurn(t.Context(), TurnRequest{SessionID: "s_loop", Channel: "cli", Input: "read missing file"})
	if !errors.Is(err, react.ErrLoopDetected) {
		t.Fatalf("expected errors.Is(err, react.ErrLoopDetected), got %v", err)
	}

	// Verify a strategy-change warning was injected before hard stop.
	sawWarning := false
	for _, req := range sp.requests {
		for _, m := range req.Messages {
			if strings.Contains(m.Text(), "Loop detected") {
				sawWarning = true
			}
		}
	}
	if !sawWarning {
		t.Fatalf("expected loop warning reminder to be injected before halting")
	}
}

func TestAutoContinueOnStopLength(t *testing.T) {
	sp := &scriptedProvider{
		steps: []scriptedStep{
			{resp: &react.Response{Message: react.AssistantText("Part one, "), StopReason: react.StopLength}},
			{resp: &react.Response{Message: react.AssistantText("part two."), StopReason: react.StopEnd}},
		},
	}
	eng, _ := newTestEngineWithScript(t, sp, nil, nil)
	res, _, err := eng.RunTurn(t.Context(), TurnRequest{SessionID: "s_len", Channel: "cli", Input: "write long answer"})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Output != "Part one, part two." {
		t.Fatalf("expected stitched StopLength output, got %q", res.Output)
	}
}

func TestForkedSubagentSharesParentPinnedPrefix(t *testing.T) {
	sp := &scriptedProvider{
		steps: []scriptedStep{
			// Parent turn 1: calls subagent_coder (configured with fork=true)
			{resp: &react.Response{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "call_fork_1",
						Name:      "subagent_coder",
						Arguments: []byte(`{"task":"summarize workspace"}`),
					}},
				},
				StopReason: react.StopToolCall,
			}},
			// Forked subagent turn 1: returns summary
			{resp: &react.Response{Message: react.AssistantText("subagent forked result"), StopReason: react.StopEnd}},
			// Parent turn 2: final response
			{resp: &react.Response{Message: react.AssistantText("parent done"), StopReason: react.StopEnd}},
		},
	}

	eng, _ := newTestEngineWithScript(t, sp, nil, func(specs map[string]*agents.Spec) {
		specs["coder"].Fork = true
	})

	// Seed one completed turn so parent has a real conversation prefix before forking.
	sp.steps = append([]scriptedStep{{resp: &react.Response{Message: react.AssistantText("seeded reply"), StopReason: react.StopEnd}}}, sp.steps...)
	if _, _, err := eng.RunTurn(t.Context(), TurnRequest{SessionID: "s_fork", Channel: "cli", Input: "seed context"}); err != nil {
		t.Fatalf("seed turn: %v", err)
	}

	res, _, err := eng.RunTurn(t.Context(), TurnRequest{SessionID: "s_fork", Channel: "cli", Input: "delegate to coder"})
	if err != nil {
		t.Fatalf("fork turn: %v", err)
	}
	if res.Output != "parent done" {
		t.Fatalf("unexpected output: %q", res.Output)
	}

	// Requests: [0]=seed parent, [1]=parent calling subagent_coder, [2]=forked subagent, [3]=parent final
	if len(sp.requests) != 4 {
		t.Fatalf("expected 4 model calls, got %d", len(sp.requests))
	}
	parentReq := sp.requests[1]
	forkReq := sp.requests[2]

	if forkReq.System != parentReq.System {
		t.Fatalf("forked subagent system prompt diverged from parent pinned system")
	}
	if len(forkReq.Messages) < len(parentReq.Messages) {
		t.Fatalf("expected forked subagent to inherit parent prefix (%d msgs), got %d", len(parentReq.Messages), len(forkReq.Messages))
	}
	// Verify every completed parent message prefix is preserved verbatim and the
	// trailing user turn is a strict prefix extension (after Router consecutive-user merge).
	for i := 0; i < len(parentReq.Messages)-1; i++ {
		if forkReq.Messages[i].Text() != parentReq.Messages[i].Text() {
			t.Fatalf("forked subagent diverged from parent message[%d]: got %q want %q", i, forkReq.Messages[i].Text(), parentReq.Messages[i].Text())
		}
	}
	lastParent := parentReq.Messages[len(parentReq.Messages)-1].Text()
	lastFork := forkReq.Messages[len(parentReq.Messages)-1].Text()
	if !strings.HasPrefix(lastFork, lastParent) {
		t.Fatalf("expected forked trailing message to extend parent prefix %q, got %q", lastParent, lastFork)
	}
	// Verify child identity / role prompt and delegated task appear at the tail.
	tail := lastFork[len(lastParent):]
	for _, m := range forkReq.Messages[len(parentReq.Messages):] {
		tail += "\n" + m.Text()
	}
	if !strings.Contains(tail, "subagent_coder") || !strings.Contains(tail, "summarize workspace") {
		t.Fatalf("expected forked child identity and task at tail, got: %q", tail)
	}
}

func TestPlanModeBlocksMutatingToolsAndAllowsReadOnly(t *testing.T) {
	sp := &scriptedProvider{
		steps: []scriptedStep{
			// Turn in Plan Mode: model tries both write_file (blocked) and read_file (allowed)
			{resp: &react.Response{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{
						{ID: "tc_w", Name: "write_file", Arguments: []byte(`{"path":"blocked.txt","content":"nope"}`)},
						{ID: "tc_r", Name: "read_file", Arguments: []byte(`{"path":"allowed.txt"}`)},
					},
				},
				StopReason: react.StopToolCall,
			}},
			{resp: &react.Response{Message: react.AssistantText("here is my plan"), StopReason: react.StopEnd}},
			// Turn after /plan off: write_file succeeds
			{resp: &react.Response{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{
						{ID: "tc_w2", Name: "write_file", Arguments: []byte(`{"path":"allowed_after.txt","content":"yes"}`)},
					},
				},
				StopReason: react.StopToolCall,
			}},
			{resp: &react.Response{Message: react.AssistantText("wrote file"), StopReason: react.StopEnd}},
		},
	}

	eng, cfg := newTestEngineWithScript(t, sp, nil, nil)
	if err := os.WriteFile(filepath.Join(cfg.Workspace(), "allowed.txt"), []byte("hello plan"), 0644); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	// Enable Plan Mode via /plan on
	cmdRes, err := eng.HandleCommand(ctx, TurnRequest{SessionID: "s_plan", Channel: "cli", Input: "/plan on"})
	if err != nil || !cmdRes.Handled || !strings.Contains(cmdRes.Output, "Plan Mode") {
		t.Fatalf("/plan on failed: res=%+v err=%v", cmdRes, err)
	}

	res, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_plan", Channel: "cli", Input: "inspect and edit"})
	if err != nil {
		t.Fatalf("Plan Mode turn failed: %v", err)
	}
	if res.Output != "here is my plan" {
		t.Fatalf("unexpected output: %q", res.Output)
	}
	if _, statErr := os.Stat(filepath.Join(cfg.Workspace(), "blocked.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("blocked.txt must not be created during Plan Mode")
	}

	// Verify tool results: write_file denied with Plan Mode reason, read_file succeeded.
	var sawDenied, sawRead bool
	for _, m := range res.Messages {
		if m.Role == react.RoleTool && m.Name == "write_file" && strings.Contains(m.Text(), "Plan Mode") {
			sawDenied = true
		}
		if m.Role == react.RoleTool && m.Name == "read_file" && strings.Contains(m.Text(), "hello plan") {
			sawRead = true
		}
	}
	if !sawDenied || !sawRead {
		t.Fatalf("expected write_file denied (%v) and read_file allowed (%v), msgs=%+v", sawDenied, sawRead, res.Messages)
	}

	// Disable Plan Mode and confirm writes work again without changing node-0 system prompt.
	if _, err := eng.HandleCommand(ctx, TurnRequest{SessionID: "s_plan", Channel: "cli", Input: "/plan off"}); err != nil {
		t.Fatalf("/plan off failed: %v", err)
	}
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_plan", Channel: "cli", Input: "now write"}); err != nil {
		t.Fatalf("post-/plan off turn failed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(cfg.Workspace(), "allowed_after.txt")); statErr != nil {
		t.Fatalf("expected allowed_after.txt to be created after /plan off: %v", statErr)
	}
	// Node-0 system prompt must stay byte-identical across /plan on -> /plan off.
	if sp.requests[0].System != sp.requests[2].System {
		t.Fatalf("toggling Plan Mode mutated node-0 system prompt instead of emitting a tail delta")
	}
}

func TestUserCommandHooksBlockAndInjectContext(t *testing.T) {
	sp := &scriptedProvider{
		steps: []scriptedStep{
			{resp: &react.Response{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{
						{ID: "tc_1", Name: "write_file", Arguments: []byte(`{"path":"blocked_by_hook.txt","content":"x"}`)},
						{ID: "tc_2", Name: "read_file", Arguments: []byte(`{"path":"ok.txt"}`)},
					},
				},
				StopReason: react.StopToolCall,
			}},
			{resp: &react.Response{Message: react.AssistantText("hook test done"), StopReason: react.StopEnd}},
		},
	}

	eng, cfg := newTestEngineWithScript(t, sp, func(cfg *config.Config) {
		cfg.Hooks = config.HooksConfig{
			PreTool: []config.CommandHookConfig{
				{
					Matcher: "write_file|edit_file",
					Command: `echo "policy: writes disabled by hook" >&2; exit 2`,
				},
			},
			PostTool: []config.CommandHookConfig{
				{
					Matcher: "read_file",
					Command: `echo "post-hook note for $CLAPBOT_TOOL_NAME"`,
				},
			},
		}
	}, nil)

	if err := os.WriteFile(filepath.Join(cfg.Workspace(), "ok.txt"), []byte("ok content"), 0644); err != nil {
		t.Fatal(err)
	}

	res, _, err := eng.RunTurn(t.Context(), TurnRequest{SessionID: "s_hook", Channel: "cli", Input: "run hooks"})
	if err != nil {
		t.Fatalf("RunTurn with hooks: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(cfg.Workspace(), "blocked_by_hook.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("write_file should have been blocked by exit-2 pre_tool hook")
	}

	// Verify write_file was denied with hook stderr and post_tool stdout was injected into turn 2.
	sawHookDeny := false
	for _, m := range res.Messages {
		if m.Role == react.RoleTool && m.Name == "write_file" && strings.Contains(m.Text(), "policy: writes disabled by hook") {
			sawHookDeny = true
		}
	}
	if !sawHookDeny {
		t.Fatalf("expected pre_tool hook denial message in tool result")
	}

	sawPostInject := false
	if len(sp.requests) >= 2 {
		for _, m := range sp.requests[1].Messages {
			if strings.Contains(m.Text(), "post-hook note for read_file") {
				sawPostInject = true
			}
		}
	}
	if !sawPostInject {
		t.Fatalf("expected post_tool stdout to be injected as <system-reminder> on next turn")
	}
}
