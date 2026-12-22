package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/provider"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

func writeSkillFile(t *testing.T, skillsRoot, name, description, body string) string {
	t.Helper()
	dir := filepath.Join(skillsRoot, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir skill %s: %v", name, err)
	}
	content := "---\nname: " + name + "\ndescription: " + description + "\n---\n\n" + body + "\n"
	p := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write skill %s: %v", name, err)
	}
	return dir
}

func TestDynamicSkillLoadingAcrossConversations(t *testing.T) {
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

	fixedNow := time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)
	spy := &scriptProvider{
		resps: []*react.Response{
			// 0: conv1 turn 1 (before new skill exists)
			{Message: react.AssistantText("conv1-r1"), StopReason: react.StopEnd},
			// 1-3: conv2 turn 1 (after new skill added -> activate_skill -> read_skill_file -> reply)
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "act_1",
						Name:      react.ActivateToolName,
						Arguments: json.RawMessage(`{"name":"deploy-helper"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "rf_1",
						Name:      react.ReadFileToolName,
						Arguments: json.RawMessage(`{"name":"deploy-helper","path":"references/checklist.md"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{Message: react.AssistantText("conv2-r1"), StopReason: react.StopEnd},
			// 4-5: conv3 turn 1 (after skill description & body updated -> activate_skill -> reply)
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "act_2",
						Name:      react.ActivateToolName,
						Arguments: json.RawMessage(`{"name":"deploy-helper"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{Message: react.AssistantText("conv3-r1"), StopReason: react.StopEnd},
			// 6: conv1 turn 2 (existing conversation keeps node-0 system prompt identical & gets delta reminder)
			{Message: react.AssistantText("conv1-r2"), StopReason: react.StopEnd},
			// 7: conv4 turn 1 (after skill removed)
			{Message: react.AssistantText("conv4-r1"), StopReason: react.StopEnd},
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

	initialCount := len(eng.Skills())

	// Conversation 1 starts before deploy-helper exists.
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "conv1", Channel: "cli", Input: "hi"}); err != nil {
		t.Fatalf("conv1 turn 1: %v", err)
	}
	if strings.Contains(spy.reqs[0].System, "deploy-helper") {
		t.Fatalf("did not expect deploy-helper before it was added:\n%s", spy.reqs[0].System)
	}

	// Add a brand-new skill + bundled reference file + an invalid skill (which should be skipped gracefully).
	skillDir := writeSkillFile(t, cfg.Layout.SkillsDir(), "deploy-helper", "Deploy services safely v1", "DEPLOY_INSTRUCTIONS_V1")
	refDir := filepath.Join(skillDir, "references")
	if err := os.MkdirAll(refDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refDir, "checklist.md"), []byte("CHECKLIST_STEP_1"), 0o644); err != nil {
		t.Fatal(err)
	}
	badDir := filepath.Join(cfg.Layout.SkillsDir(), "broken-skill")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "SKILL.md"), []byte("missing frontmatter"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify /skills, /status, and /agents immediately see the new skill without restart.
	if len(eng.Skills()) != initialCount+1 {
		t.Fatalf("expected %d skills after adding deploy-helper, got %d", initialCount+1, len(eng.Skills()))
	}
	skillsCmd, err := eng.HandleCommand(ctx, TurnRequest{SessionID: "conv2", Input: "/skills"})
	if err != nil || !skillsCmd.Handled || !strings.Contains(skillsCmd.Output, "deploy-helper") {
		t.Fatalf("expected /skills to list deploy-helper, got err=%v out=%q", err, skillsCmd.Output)
	}
	agentsCmd, err := eng.HandleCommand(ctx, TurnRequest{SessionID: "conv2", Input: "/agents"})
	if err != nil || !agentsCmd.Handled {
		t.Fatalf("/agents failed: %v", err)
	}
	for _, info := range eng.Agents() {
		if info.IsDefault && info.SkillCount != initialCount+1 {
			t.Fatalf("expected default agent SkillCount=%d, got %d", initialCount+1, info.SkillCount)
		}
	}

	// Conversation 2 (new conversation) must load deploy-helper in req.System and execute activate_skill + read_skill_file.
	res2, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "conv2", Channel: "cli", Input: "deploy now"})
	if err != nil {
		t.Fatalf("conv2 turn 1: %v", err)
	}
	if !strings.Contains(spy.reqs[1].System, "deploy-helper: Deploy services safely v1") {
		t.Fatalf("expected conv2 req.System to contain new skill catalog entry:\n%s", spy.reqs[1].System)
	}
	var sawBodyV1, sawRef bool
	for _, m := range res2.Messages {
		if m.Role == react.RoleTool && m.Name == react.ActivateToolName && strings.Contains(m.Text(), "DEPLOY_INSTRUCTIONS_V1") {
			sawBodyV1 = true
		}
		if m.Role == react.RoleTool && m.Name == react.ReadFileToolName && strings.Contains(m.Text(), "CHECKLIST_STEP_1") {
			sawRef = true
		}
	}
	if !sawBodyV1 || !sawRef {
		t.Fatalf("expected activate_skill and read_skill_file to read newly added skill (body=%v ref=%v), messages=%+v", sawBodyV1, sawRef, res2.Messages)
	}

	// Update deploy-helper frontmatter description and body -> Conversation 3 gets latest version.
	writeSkillFile(t, cfg.Layout.SkillsDir(), "deploy-helper", "Deploy services safely v2", "DEPLOY_INSTRUCTIONS_V2")
	res3, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "conv3", Channel: "cli", Input: "deploy v2"})
	if err != nil {
		t.Fatalf("conv3 turn 1: %v", err)
	}
	if !strings.Contains(spy.reqs[4].System, "deploy-helper: Deploy services safely v2") {
		t.Fatalf("expected conv3 req.System to contain updated skill description v2:\n%s", spy.reqs[4].System)
	}
	var sawBodyV2 bool
	for _, m := range res3.Messages {
		if m.Role == react.RoleTool && m.Name == react.ActivateToolName && strings.Contains(m.Text(), "DEPLOY_INSTRUCTIONS_V2") {
			sawBodyV2 = true
		}
	}
	if !sawBodyV2 {
		t.Fatalf("expected activate_skill in conv3 to load DEPLOY_INSTRUCTIONS_V2, messages=%+v", res3.Messages)
	}

	// Conversation 1 turn 2: pinned node-0 req.System must stay byte-identical (KV cache preserved),
	// while the updated Skills Catalog is delivered via an appended <system-reminder>.
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "conv1", Channel: "cli", Input: "follow up"}); err != nil {
		t.Fatalf("conv1 turn 2: %v", err)
	}
	if spy.reqs[6].System != spy.reqs[0].System {
		t.Fatalf("existing conversation mutated pinned node-0 req.System after skill update")
	}
	lastConv1Msg := spy.reqs[6].Messages[len(spy.reqs[6].Messages)-1].Text()
	if !strings.Contains(lastConv1Msg, "Skills Catalog") || !strings.Contains(lastConv1Msg, "deploy-helper: Deploy services safely v2") {
		t.Fatalf("expected existing conversation to receive updated Skills Catalog reminder:\n%s", lastConv1Msg)
	}

	// Remove deploy-helper -> Conversation 4 must no longer see it.
	if err := os.RemoveAll(skillDir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "conv4", Channel: "cli", Input: "hello"}); err != nil {
		t.Fatalf("conv4 turn 1: %v", err)
	}
	if strings.Contains(spy.reqs[7].System, "deploy-helper") {
		t.Fatalf("expected removed skill deploy-helper to disappear in new conversation:\n%s", spy.reqs[7].System)
	}
}

func TestDynamicWorkspaceScopedSkillsAndSubagent(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	wsA := t.TempDir()
	wsB := t.TempDir()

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
		resps: []*react.Response{
			// 0-1: wsA conversation activates workspace-local skill
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "ws_act",
						Name:      react.ActivateToolName,
						Arguments: json.RawMessage(`{"name":"repo-a-skill"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{Message: react.AssistantText("wsA-done"), StopReason: react.StopEnd},
			// 2: wsB conversation does not see repo-a-skill
			{Message: react.AssistantText("wsB-done"), StopReason: react.StopEnd},
			// 3-5: main delegates to subagent_coder after global skill is added
			{
				Message: react.Message{
					Role: react.RoleAssistant,
					ToolCalls: []react.ToolCall{{
						ID:        "sub_call",
						Name:      "subagent_coder",
						Arguments: json.RawMessage(`{"task":"check subagent skill"}`),
					}},
				},
				StopReason: react.StopToolCall,
			},
			{Message: react.AssistantText("sub-done"), StopReason: react.StopEnd},
			{Message: react.AssistantText("main-done"), StopReason: react.StopEnd},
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

	// Add a workspace-local skill inside wsA AFTER Engine startup.
	writeSkillFile(t, filepath.Join(wsA, ".agents", "skills"), "repo-a-skill", "Only for repo A", "REPO_A_BODY")

	resA, _, err := eng.RunTurn(ctx, TurnRequest{
		SessionID:        "sess_a",
		Channel:          "cli",
		Input:            "use repo a skill",
		DefaultWorkspace: wsA,
	})
	if err != nil {
		t.Fatalf("sess_a RunTurn: %v", err)
	}
	if !strings.Contains(spy.reqs[0].System, "repo-a-skill: Only for repo A") {
		t.Fatalf("expected sess_a system prompt to include repo-a-skill:\n%s", spy.reqs[0].System)
	}
	var activatedRepoA bool
	for _, m := range resA.Messages {
		if m.Role == react.RoleTool && m.Name == react.ActivateToolName && strings.Contains(m.Text(), "REPO_A_BODY") {
			activatedRepoA = true
		}
	}
	if !activatedRepoA {
		t.Fatalf("expected sess_a activate_skill to load workspace-local REPO_A_BODY, messages=%+v", resA.Messages)
	}

	// /skills for sess_a lists repo-a-skill; /skills for wsB does not.
	cmdA, err := eng.HandleCommand(ctx, TurnRequest{SessionID: "sess_a", Input: "/skills"})
	if err != nil || !strings.Contains(cmdA.Output, "repo-a-skill") {
		t.Fatalf("expected /skills for sess_a to include repo-a-skill, got err=%v out=%q", err, cmdA.Output)
	}

	if _, _, err := eng.RunTurn(ctx, TurnRequest{
		SessionID:        "sess_b",
		Channel:          "cli",
		Input:            "hello from wsB",
		DefaultWorkspace: wsB,
	}); err != nil {
		t.Fatalf("sess_b RunTurn: %v", err)
	}
	if strings.Contains(spy.reqs[2].System, "repo-a-skill") {
		t.Fatalf("expected wsB conversation not to see wsA skill:\n%s", spy.reqs[2].System)
	}

	// Add a new global skill after startup and verify subagent_coder sees it in its req.System.
	writeSkillFile(t, cfg.Layout.SkillsDir(), "go-review", "Review Go code dynamically", "GO_REVIEW_BODY")
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "sess_sub", Channel: "cli", Input: "delegate"}); err != nil {
		t.Fatalf("sess_sub RunTurn: %v", err)
	}
	// spy.reqs[4] is subagent_coder's request.
	if !strings.Contains(spy.reqs[4].System, "go-review: Review Go code dynamically") {
		t.Fatalf("expected subagent_coder req.System to dynamically load go-review:\n%s", spy.reqs[4].System)
	}
}
