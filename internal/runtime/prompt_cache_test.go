package runtime

import (
	"context"
	"encoding/json"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/provider"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/clapbot/internal/superagent"
	"github.com/gosolu/clapbot/internal/superagent/executor"
	"github.com/gosolu/react"
)

type recordedReq struct {
	Model    string
	System   string
	Tools    []react.ToolSpec
	Messages []react.Message
}

type scriptProvider struct {
	mu     sync.Mutex
	resps  []*react.Response
	idx    int
	reqs   []recordedReq
	name   string
	onCall func(callNum int, req *react.Request)
}

func (s *scriptProvider) Name() string {
	if s.name != "" {
		return s.name
	}
	return "script"
}

func (s *scriptProvider) Generate(_ context.Context, req *react.Request) (*react.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	callNum := len(s.reqs)
	rec := recordedReq{
		Model:    req.Model,
		System:   req.System,
		Tools:    slices.Clone(req.Tools),
		Messages: react.CloneMessages(req.Messages),
	}
	s.reqs = append(s.reqs, rec)
	if s.onCall != nil {
		s.onCall(callNum, req)
	}
	if s.idx < len(s.resps) {
		r := s.resps[s.idx]
		s.idx++
		return r, nil
	}
	return &react.Response{Message: react.AssistantText("done"), StopReason: react.StopEnd}, nil
}

func (s *scriptProvider) Stream(ctx context.Context, req *react.Request) iter.Seq2[react.StreamEvent, error] {
	return func(yield func(react.StreamEvent, error) bool) {
		resp, err := s.Generate(ctx, req)
		if err != nil {
			yield(react.StreamEvent{}, err)
			return
		}
		if t := resp.Message.Text(); t != "" {
			if !yield(react.StreamEvent{Type: react.StreamTextDelta, Text: t}, nil) {
				return
			}
		}
		u := resp.Usage
		if !yield(react.StreamEvent{Type: react.StreamUsage, Usage: &u}, nil) {
			return
		}
		yield(react.StreamEvent{Type: react.StreamDone, StopReason: resp.StopReason}, nil)
	}
}

func assertMessagesPrefixEqual(t *testing.T, prev, next []react.Message) {
	t.Helper()
	if len(next) < len(prev) {
		t.Fatalf("message list shrank from %d to %d", len(prev), len(next))
	}
	bPrev, err := json.Marshal(prev)
	if err != nil {
		t.Fatalf("marshal prev messages: %v", err)
	}
	bNext, err := json.Marshal(next[:len(prev)])
	if err != nil {
		t.Fatalf("marshal next prefix messages: %v", err)
	}
	if string(bPrev) != string(bNext) {
		t.Fatalf("message prefix mutated!\nprev: %s\nnext: %s", string(bPrev), string(bNext))
	}
}

func assertToolsIdenticalAndSorted(t *testing.T, prev, next []react.ToolSpec) {
	t.Helper()
	bPrev, _ := json.Marshal(prev)
	bNext, _ := json.Marshal(next)
	if string(bPrev) != string(bNext) {
		t.Fatalf("tool catalog mutated between steps!\nprev: %s\nnext: %s", string(bPrev), string(bNext))
	}
	for i := 1; i < len(next); i++ {
		if next[i-1].Name > next[i].Name {
			t.Fatalf("tools not sorted deterministically at index %d: %q > %q", i, next[i-1].Name, next[i].Name)
		}
	}
}

func TestPrefixStabilityAcrossMultiStepToolTurn(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()

	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Workspace(), "a.txt"), []byte("hello-a"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Workspace(), "b.txt"), []byte("hello-b"), 0644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	spy := &scriptProvider{
		resps: []*react.Response{
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "c1",
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"a.txt"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "c2",
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"b.txt"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{
				Message:    react.AssistantText("Read both files!"),
				StopReason: react.StopEnd,
			},
		},
		onCall: func(_ int, _ *react.Request) {
			// Advance wall clock by 5 seconds on every model call.
			now = now.Add(5 * time.Second)
		},
	}

	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	router.RegisterProfile("default", config.ProfileConfig{Provider: "deepseek", Model: "deepseek-chat"}, spy)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()
	eng.SetClock(func() time.Time { return now })

	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "multi_step", Channel: "cli", Input: "read a.txt and b.txt"}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	if len(spy.reqs) != 3 {
		t.Fatalf("expected 3 model calls, got %d", len(spy.reqs))
	}
	for i := 1; i < len(spy.reqs); i++ {
		if spy.reqs[i].System != spy.reqs[0].System {
			t.Fatalf("step %d mutated req.System!\nstep0: %s\nstep%d: %s", i, spy.reqs[0].System, i, spy.reqs[i].System)
		}
		assertToolsIdenticalAndSorted(t, spy.reqs[0].Tools, spy.reqs[i].Tools)
		assertMessagesPrefixEqual(t, spy.reqs[i-1].Messages, spy.reqs[i].Messages)
	}
	if strings.Contains(spy.reqs[0].System, "Current time") || strings.Contains(spy.reqs[0].System, "Runtime Context") {
		t.Fatalf("req.System must not contain volatile runtime/time fields:\n%s", spy.reqs[0].System)
	}
}

func TestMidSessionMemoryAndPromptEditsPreserveNode0(t *testing.T) {
	ctx := t.Context()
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

	fixedNow := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	spy := &scriptProvider{
		resps: []*react.Response{
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "c_mem",
						Name:      "memory_save",
						Arguments: json.RawMessage(`{"target":"USER","content":"- Prefers pure Go","mode":"append"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{Message: react.AssistantText("Saved!"), StopReason: react.StopEnd},
			{Message: react.AssistantText("Got updates!"), StopReason: react.StopEnd},
			{Message: react.AssistantText("No changes!"), StopReason: react.StopEnd},
		},
	}

	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	router.RegisterProfile("default", config.ProfileConfig{Provider: "deepseek", Model: "deepseek-chat"}, spy)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()
	eng.SetClock(func() time.Time { return fixedNow })

	// Turn 1: agent calls memory_save -> step 2 within Turn 1 must keep node-0 identical.
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_delta", Channel: "cli", Input: "remember pure Go"}); err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	if len(spy.reqs) != 2 {
		t.Fatalf("expected 2 model calls in Turn 1, got %d", len(spy.reqs))
	}
	if spy.reqs[1].System != spy.reqs[0].System {
		t.Fatalf("memory_save mid-turn mutated req.System")
	}

	// Edit AGENTS.md on disk before Turn 2.
	if err := os.WriteFile(filepath.Join(cfg.Workspace(), "AGENTS.md"), []byte("WORKSPACE_RULE_ALPHA"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_delta", Channel: "cli", Input: "turn 2"}); err != nil {
		t.Fatalf("Turn 2: %v", err)
	}
	if spy.reqs[2].System != spy.reqs[0].System {
		t.Fatalf("Turn 2 mutated pinned node-0 req.System")
	}
	assertMessagesPrefixEqual(t, spy.reqs[1].Messages, spy.reqs[2].Messages)
	turn2Last := spy.reqs[2].Messages[len(spy.reqs[2].Messages)-1].Text()
	if !strings.Contains(turn2Last, "Prefers pure Go") || !strings.Contains(turn2Last, "WORKSPACE_RULE_ALPHA") {
		t.Fatalf("expected USER.md and AGENTS.md deltas in Turn 2 message tail:\n%s", turn2Last)
	}

	// Turn 3 with NO changes -> must append ZERO <system-reminder> tags.
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_delta", Channel: "cli", Input: "turn 3"}); err != nil {
		t.Fatalf("Turn 3: %v", err)
	}
	turn3Last := spy.reqs[3].Messages[len(spy.reqs[3].Messages)-1].Text()
	if strings.Contains(turn3Last, "<system-reminder>") {
		t.Fatalf("expected 0 reminders on unchanged Turn 3, got:\n%s", turn3Last)
	}
	if turn3Last != "turn 3" {
		t.Fatalf("expected raw user text 'turn 3' with no reminder prefix, got %q", turn3Last)
	}
}

func TestTimeContextThrottling(t *testing.T) {
	ctx := t.Context()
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

	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	spy := &scriptProvider{
		resps: []*react.Response{
			{Message: react.AssistantText("r1"), StopReason: react.StopEnd},
			{Message: react.AssistantText("r2"), StopReason: react.StopEnd},
			{Message: react.AssistantText("r3"), StopReason: react.StopEnd},
		},
	}
	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	router.RegisterProfile("default", config.ProfileConfig{Provider: "deepseek", Model: "deepseek-chat"}, spy)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()
	eng.SetClock(func() time.Time { return now })

	// Turn 1 at T+0 -> includes initial time reminder.
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_clock", Channel: "cli", Input: "t1"}); err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	if !strings.Contains(spy.reqs[0].Messages[0].Text(), "Current time:") {
		t.Fatalf("expected initial time reminder on Turn 1, got: %s", spy.reqs[0].Messages[0].Text())
	}

	// Turn 2 at T+5m (< 10m throttle) -> must NOT inject time reminder.
	now = now.Add(5 * time.Minute)
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_clock", Channel: "cli", Input: "t2"}); err != nil {
		t.Fatalf("Turn 2: %v", err)
	}
	if last := spy.reqs[1].Messages[len(spy.reqs[1].Messages)-1].Text(); strings.Contains(last, "Current time:") {
		t.Fatalf("unexpected time reminder within 10-minute throttle window: %s", last)
	}

	// Turn 3 at T+11m (>= 10m throttle) -> MUST inject updated time reminder without mutating req.System.
	now = now.Add(6 * time.Minute)
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_clock", Channel: "cli", Input: "t3"}); err != nil {
		t.Fatalf("Turn 3: %v", err)
	}
	if spy.reqs[2].System != spy.reqs[0].System {
		t.Fatalf("clock refresh mutated req.System")
	}
	if last := spy.reqs[2].Messages[len(spy.reqs[2].Messages)-1].Text(); !strings.Contains(last, "Current time:") {
		t.Fatalf("expected throttled time reminder after 11 minutes, got: %s", last)
	}
}

func TestPrefixStabilityAcrossRestart(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()

	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	dbPath := cfg.DBPath()
	fixedNow := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)

	// Engine #1 runs Turn 1 and shuts down.
	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open 1: %v", err)
	}
	spy1 := &scriptProvider{resps: []*react.Response{{Message: react.AssistantText("reply-1"), StopReason: react.StopEnd}}}
	router1, _ := provider.NewRouter(cfg)
	router1.RegisterProfile("default", config.ProfileConfig{Provider: "deepseek", Model: "deepseek-chat"}, spy1)
	eng1, err := NewEngine(cfg, nil, st1, router1)
	if err != nil {
		t.Fatalf("NewEngine 1: %v", err)
	}
	eng1.SetClock(func() time.Time { return fixedNow })
	if _, _, err := eng1.RunTurn(ctx, TurnRequest{SessionID: "s_persist", Channel: "cli", Input: "first"}); err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	_ = eng1.Close()
	_ = st1.Close()

	// Engine #2 restarts against the same SQLite DB 2 minutes later and runs Turn 2.
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open 2: %v", err)
	}
	defer func() { _ = st2.Close() }()
	spy2 := &scriptProvider{resps: []*react.Response{{Message: react.AssistantText("reply-2"), StopReason: react.StopEnd}}}
	router2, _ := provider.NewRouter(cfg)
	router2.RegisterProfile("default", config.ProfileConfig{Provider: "deepseek", Model: "deepseek-chat"}, spy2)
	eng2, err := NewEngine(cfg, nil, st2, router2)
	if err != nil {
		t.Fatalf("NewEngine 2: %v", err)
	}
	defer func() { _ = eng2.Close() }()
	eng2.SetClock(func() time.Time { return fixedNow.Add(2 * time.Minute) })

	if _, _, err := eng2.RunTurn(ctx, TurnRequest{SessionID: "s_persist", Channel: "cli", Input: "second"}); err != nil {
		t.Fatalf("Turn 2: %v", err)
	}
	if spy2.reqs[0].System != spy1.reqs[0].System {
		t.Fatalf("req.System drifted across restart!\neng1: %s\neng2: %s", spy1.reqs[0].System, spy2.reqs[0].System)
	}
	assertToolsIdenticalAndSorted(t, spy1.reqs[0].Tools, spy2.reqs[0].Tools)
	assertMessagesPrefixEqual(t, spy1.reqs[0].Messages, spy2.reqs[0].Messages)
}

func TestCacheAwareCompactionReplaysPrefixAndRebuildsNode0(t *testing.T) {
	ctx := t.Context()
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

	fixedNow := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	spy := &scriptProvider{
		resps: []*react.Response{
			{Message: react.AssistantText("ans-1"), StopReason: react.StopEnd},
			{Message: react.AssistantText("ans-2"), StopReason: react.StopEnd},
			{Message: react.AssistantText("ans-3"), StopReason: react.StopEnd},
			// Call #3: /compact prefix-reusing summarization call
			{Message: react.AssistantText("Structured summary of turns 1-2."), StopReason: react.StopEnd},
			// Call #4: post-compaction turn (should rebuild node-0 req.System!)
			{Message: react.AssistantText("ans-4"), StopReason: react.StopEnd},
		},
	}

	router, err := provider.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	router.RegisterProfile("default", config.ProfileConfig{Provider: "deepseek", Model: "deepseek-chat"}, spy)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()
	eng.SetClock(func() time.Time { return fixedNow })

	for _, in := range []string{"q1", "q2", "q3"} {
		if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_cmp", Channel: "cli", Input: in}); err != nil {
			t.Fatalf("RunTurn(%s): %v", in, err)
		}
	}

	// Edit prompt.md on disk BEFORE compaction.
	if err := os.WriteFile(cfg.Layout.AgentPrompt("main"), []byte("CONSOLIDATED_PROMPT_V2"), 0600); err != nil {
		t.Fatal(err)
	}

	compacted, before, after, err := eng.CompactSession(ctx, "s_cmp")
	if err != nil || !compacted || after >= before {
		t.Fatalf("CompactSession failed: compacted=%v before=%d after=%d err=%v", compacted, before, after, err)
	}

	// Verify compaction call (index 3) replayed EXACT active model, pinned node-0 System,
	// sorted Tools, and shadowed prefix messages verbatim + appended compaction directive.
	cmpReq := spy.reqs[3]
	if cmpReq.Model != "deepseek-chat" {
		t.Fatalf("compaction used model %q, want active model deepseek-chat", cmpReq.Model)
	}
	if cmpReq.System != spy.reqs[0].System {
		t.Fatalf("compaction did not replay exact pinned System prompt")
	}
	assertToolsIdenticalAndSorted(t, spy.reqs[0].Tools, cmpReq.Tools)
	// Shadowed prefix is turns 1 & 2 (messages [0..3]: user1, ans1, user2, ans2) followed by directive.
	assertMessagesPrefixEqual(t, spy.reqs[1].Messages, cmpReq.Messages)
	if !strings.Contains(cmpReq.Messages[len(cmpReq.Messages)-1].Text(), "Context compaction required") {
		t.Fatalf("expected compaction directive as final user message, got: %s", cmpReq.Messages[len(cmpReq.Messages)-1].Text())
	}

	// Next turn after compaction MUST consolidate edited prompt.md into a fresh node-0 req.System.
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_cmp", Channel: "cli", Input: "q4"}); err != nil {
		t.Fatalf("RunTurn(q4): %v", err)
	}
	if !strings.Contains(spy.reqs[4].System, "CONSOLIDATED_PROMPT_V2") {
		t.Fatalf("expected post-compaction turn to rebuild node-0 req.System with CONSOLIDATED_PROMPT_V2:\n%s", spy.reqs[4].System)
	}
}

func TestOutputSpillMiddleware(t *testing.T) {
	spillsDir := filepath.Join(t.TempDir(), "spills")
	mw := SpillMiddleware(spillsDir, 1000, "read_file")

	bigOutput := strings.Repeat("0123456789abcdef\n", 200) // 3400 bytes > 1000
	ctx := react.WithRunContext(t.Context(), &react.RunContext{SessionID: "sess_spill"})

	// Non-exempt tool (shell) should spill to disk and return head+tail excerpt with file path.
	handler := mw(func(_ context.Context, _ react.ToolCall) (react.ToolResult, error) {
		return react.TextResult(bigOutput), nil
	})
	res, err := handler(ctx, react.ToolCall{ID: "call_1", Name: "shell"})
	if err != nil {
		t.Fatalf("shell spill error: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("expected res.Truncated=true for oversized output")
	}
	if len(res.Text()) > 1200 {
		t.Fatalf("expected bounded excerpt, got %d bytes", len(res.Text()))
	}
	if !strings.Contains(res.Text(), "Output spilled:") {
		t.Fatalf("expected spill footer, got: %s", res.Text())
	}
	expectedFile := filepath.Join(spillsDir, "sess_spill", "call_1.txt")
	saved, err := os.ReadFile(expectedFile)
	if err != nil {
		t.Fatalf("expected spill file at %s: %v", expectedFile, err)
	}
	if string(saved) != bigOutput {
		t.Fatalf("spill file content mismatch: got %d bytes, want %d bytes", len(saved), len(bigOutput))
	}

	// Exempt tool (read_file) must pass through untouched.
	exemptRes, err := handler(ctx, react.ToolCall{ID: "call_2", Name: "read_file"})
	if err != nil {
		t.Fatalf("read_file error: %v", err)
	}
	if exemptRes.Truncated || exemptRes.Text() != bigOutput {
		t.Fatalf("expected read_file to bypass spill middleware")
	}
}

func TestSubagentAndWorkerPrefixStability(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()

	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Workspace(), "code.go"), []byte("package main"), 0644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Main calls subagent_coder -> coder calls read_file -> coder replies -> main replies.
	spy := &scriptProvider{
		resps: []*react.Response{
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "main_c1",
						Name:      "subagent_coder",
						Arguments: json.RawMessage(`{"task":"inspect code.go"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "sub_c1",
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"code.go"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{Message: react.AssistantText("code.go is package main"), StopReason: react.StopEnd},
			{Message: react.AssistantText("All set!"), StopReason: react.StopEnd},
		},
	}

	router, _ := provider.NewRouter(cfg)
	router.RegisterProfile("default", config.ProfileConfig{Provider: "deepseek", Model: "deepseek-chat"}, spy)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_sub", Channel: "cli", Input: "delegate code inspection"}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(spy.reqs) != 4 {
		t.Fatalf("expected 4 model calls (main1, sub1, sub2, main2), got %d", len(spy.reqs))
	}
	sub1, sub2 := spy.reqs[1], spy.reqs[2]
	if sub1.System != sub2.System {
		t.Fatalf("subagent req.System mutated between steps 1 and 2")
	}
	if strings.Contains(sub1.System, "Current time") || strings.Contains(sub1.System, "Runtime Context") {
		t.Fatalf("subagent req.System must stay static without volatile fields:\n%s", sub1.System)
	}
	assertToolsIdenticalAndSorted(t, sub1.Tools, sub2.Tools)
	assertMessagesPrefixEqual(t, sub1.Messages, sub2.Messages)

	// Verify SuperAgent workers share static DefaultWorkerPrompt with sorted tools across two different tickets.
	workerSpy := &scriptProvider{
		resps: []*react.Response{
			{Message: react.AssistantText("done-t1"), StopReason: react.StopEnd},
			{Message: react.AssistantText("done-t2"), StopReason: react.StopEnd},
		},
	}
	pol := superagent.NewDynamicPolicyProvider(superagent.Policy{
		AcceptMode: superagent.AcceptAuto,
		Sources: map[string]superagent.SourcePolicy{
			"telegram": {Allowed: []string{"alice"}},
		},
	})
	saEng := superagent.NewEngine(st, pol)
	runner := executor.NewWorkerRunner(executor.Config{
		Engine:   saEng,
		Repos:    st,
		Provider: workerSpy,
		Model:    "deepseek-chat",
		Store:    st,
		WorkRoot: filepath.Join(tmp, "work"),
	})

	for i, tid := range []string{"t1", "t2"} {
		trID := "tg:1:" + tid
		if _, err := saEng.Receive(ctx, superagent.Trigger{
			ID:        trID,
			Source:    "telegram",
			Scope:     "c" + tid,
			Thread:    "tg:" + tid,
			Actor:     superagent.Actor{ID: "alice"},
			Addressed: superagent.AddressDirect,
			Text:      "work on " + tid,
			Channel:   superagent.ChannelAddress{Source: "telegram", ChatID: "c" + tid},
			At:        time.Now(),
		}); err != nil {
			t.Fatalf("Receive %s: %v", tid, err)
		}
		dec, err := saEng.Decide(ctx, trID, superagent.OutcomeAccept, "ok", nil)
		if err != nil {
			t.Fatalf("Decide %s: %v", tid, err)
		}
		tk, _ := saEng.GetTicket(ctx, dec.TicketID)
		if err := runner.HandleLaunch(ctx, superagent.LaunchPayload{TicketID: tk.ID, AssignmentID: tk.AssignmentID}); err != nil {
			t.Fatalf("HandleLaunch %d: %v", i, err)
		}
	}
	if len(workerSpy.reqs) != 2 {
		t.Fatalf("expected 2 worker requests, got %d", len(workerSpy.reqs))
	}
	if workerSpy.reqs[0].System != workerSpy.reqs[1].System || workerSpy.reqs[0].System != executor.DefaultWorkerPrompt {
		t.Fatalf("expected identical static DefaultWorkerPrompt across distinct tickets:\nw0=%q\nw1=%q", workerSpy.reqs[0].System, workerSpy.reqs[1].System)
	}
	assertToolsIdenticalAndSorted(t, workerSpy.reqs[0].Tools, workerSpy.reqs[1].Tools)
}

func TestCacheTelemetryAndFormatPercent(t *testing.T) {
	// Verify high-precision FormatCacheHitPercent (never rounding partial hits to 100%).
	cases := []struct {
		read, total int
		want        string
	}{
		{0, 0, "0%"},
		{0, 1000, "0%"},
		{1000, 1000, "100%"},
		{974, 1000, "97.4%"},
		{995, 1000, "99.5%"},
		{9995, 10000, "99.95%"},
		{99995, 100000, "99.995%"},
		{999999, 1000000, "99.9999%"},
	}
	for _, tc := range cases {
		if got := FormatCacheHitPercent(tc.read, tc.total); got != tc.want {
			t.Errorf("FormatCacheHitPercent(%d, %d) = %q, want %q", tc.read, tc.total, got, tc.want)
		}
	}

	// Verify provider-aware denominator.
	u := react.Usage{InputTokens: 100, CacheReadTokens: 900, CacheWriteTokens: 50}
	if got := CacheHitDenominator("anthropic", u); got != 1050 {
		t.Fatalf("anthropic denominator = %d, want 1050", got)
	}
	if got := CacheHitDenominator("deepseek", react.Usage{InputTokens: 1000, CacheReadTokens: 980, CacheWriteTokens: 20}); got != 1000 {
		t.Fatalf("deepseek denominator = %d, want 1000", got)
	}

	// Verify End-to-End SQLite persistence + /status display.
	ctx := t.Context()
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

	spy := &scriptProvider{
		resps: []*react.Response{{
			Message:    react.AssistantText("hello"),
			StopReason: react.StopEnd,
			Usage:      react.Usage{InputTokens: 10000, OutputTokens: 200, CacheReadTokens: 9750, CacheWriteTokens: 250},
		}},
	}
	router, _ := provider.NewRouter(cfg)
	router.RegisterProfile("default", config.ProfileConfig{Provider: "deepseek", Model: "deepseek-chat"}, spy)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_stats", Channel: "cli", Input: "hi"}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_, statusCmd, err := eng.RunTurn(ctx, TurnRequest{SessionID: "s_stats", Channel: "cli", Input: "/status"})
	if err != nil || !statusCmd.Handled {
		t.Fatalf("/status failed: %v", err)
	}
	if !strings.Contains(statusCmd.Output, "Cache Hit: 97.5%") || !strings.Contains(statusCmd.Output, "9,750 read") {
		t.Fatalf("expected /status to display cache hit telemetry, got:\n%s", statusCmd.Output)
	}
}
