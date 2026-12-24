package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gosolu/clapbot/internal/codemode"
	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/provider"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react/provider/mock"
)

func TestMCPCodeModeHelper(t *testing.T) {
	if os.Getenv("GO_WANT_CODEMODE_MCP") != "1" {
		return
	}
	defer os.Exit(0)

	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			b, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "mock-mcp", "version": "1.0"},
				},
			})
			fmt.Println(string(b))
		case "tools/list":
			b, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "greet",
							"description": "Greet someone by name",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"name": map[string]any{"type": "string"},
								},
								"required": []string{"name"},
							},
						},
					},
				},
			})
			fmt.Println(string(b))
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			name, _ := p.Arguments["name"].(string)
			b, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{},
					"structuredContent": map[string]any{
						"greeting": "Hello, " + name + "!",
						"ok":       true,
					},
					"isError": false,
				},
			})
			fmt.Println(string(b))
		}
	}
}

func newTestCodeModeEngine(t *testing.T, configure func(*config.Config), mockProv *mock.Provider) (*Engine, string) {
	t.Helper()
	tmp := t.TempDir()
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if configure != nil {
		configure(cfg)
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
	router.RegisterProfile("default", config.ProfileConfig{Provider: "mock", Model: "mock-1"}, mockProv)

	eng, err := NewEngine(cfg, nil, st, router)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, cfg.Workspace()
}

func TestCodeModeDisabledByDefault(t *testing.T) {
	eng, _ := newTestCodeModeEngine(t, nil, mock.New(mock.Text("hi")))
	if eng.CodeMode() != nil {
		t.Fatalf("expected CodeMode runtime to be nil by default")
	}
	for _, sp := range eng.Agent().Tools() {
		if sp.Name == codemode.ToolExecuteName {
			t.Fatalf("code_execute should not be registered when disabled")
		}
	}
}

func TestCodeModeOnlyMode_AndCommands(t *testing.T) {
	ctx := context.Background()
	eng, ws := newTestCodeModeEngine(t, func(cfg *config.Config) {
		cfg.CodeMode = config.CodeModeConfig{
			Enabled: true,
			Mode:    "only",
		}
	}, mock.New(
		mock.ToolCalls("", mock.Call(codemode.ToolExecuteName, map[string]any{
			"code": `
				const found = search("memory save");
				const desc = describe("memory_save");
				await tools.memory_save({ target: "USER", content: "- Likes Code Mode", mode: "append" });
				const content = await tools.read_file({ path: "hello.txt" });
				store("last_note", content.trim());
				return { found: found.total > 0, hasDesc: desc.types.includes("memory_save"), content: content.trim() };
			`,
		})),
		mock.Text("done"),
		mock.ToolCalls("", mock.Call(codemode.ToolExecuteName, map[string]any{
			"code": `return load("last_note");`,
		})),
		mock.Text("recalled"),
	))

	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("world\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Only code_execute should be exposed to the model.
	tools := eng.Agent().Tools()
	if len(tools) != 1 || tools[0].Name != codemode.ToolExecuteName {
		names := make([]string, len(tools))
		for i, sp := range tools {
			names[i] = sp.Name
		}
		t.Fatalf("expected only [code_execute] in only mode, got %v", names)
	}

	// Turn 1: discover, call memory_save + read_file, store stash.
	res1, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "cm1", Channel: "cli", Input: "do it"})
	if err != nil || res1.Output != "done" {
		t.Fatalf("turn 1 failed: res=%+v err=%v", res1, err)
	}
	userMD, err := eng.Memory().Read("USER")
	if err != nil || !strings.Contains(userMD, "Likes Code Mode") {
		t.Fatalf("expected USER.md updated, got %q err=%v", userMD, err)
	}

	// Turn 2: recall stash.
	res2, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "cm1", Channel: "cli", Input: "recall"})
	if err != nil || res2.Output != "recalled" {
		t.Fatalf("turn 2 failed: res=%+v err=%v", res2, err)
	}

	// Slash commands: status, executions, save, snippets, stash, delete.
	_, stCmd, err := eng.RunTurn(ctx, TurnRequest{SessionID: "cm1", Channel: "cli", Input: "/codemode status"})
	if err != nil || !stCmd.Handled || !strings.Contains(stCmd.Output, "only") {
		t.Fatalf("/codemode status failed: %+v err=%v", stCmd, err)
	}
	_, exCmd, err := eng.RunTurn(ctx, TurnRequest{SessionID: "cm1", Channel: "cli", Input: "/codemode executions"})
	if err != nil || !exCmd.Handled || !strings.Contains(exCmd.Output, "cm_") {
		t.Fatalf("/codemode executions failed: %+v err=%v", exCmd, err)
	}

	execs, err := eng.CodeMode().ListExecutions(ctx, "cm1", 5)
	if err != nil || len(execs) < 2 {
		t.Fatalf("expected >=2 executions, got %+v err=%v", execs, err)
	}
	// Save the most recent execution (load("last_note")) as a snippet.
	_, saveCmd, err := eng.RunTurn(ctx, TurnRequest{
		SessionID: "cm1",
		Channel:   "cli",
		Input:     "/codemode save get-last " + execs[0].ID + " Read last note from stash",
	})
	if err != nil || !saveCmd.Handled || !strings.Contains(saveCmd.Output, "get-last") {
		t.Fatalf("/codemode save failed: %+v err=%v", saveCmd, err)
	}

	// Run saved snippet via CodeMode runtime directly.
	snipRes := eng.CodeMode().Execute(ctx, `return await codemode.run("get-last");`, nil)
	if snipRes.Status != "completed" {
		t.Fatalf("snippet execution failed: %+v", snipRes)
	}

	_, listCmd, err := eng.RunTurn(ctx, TurnRequest{SessionID: "cm1", Channel: "cli", Input: "/codemode snippets"})
	if err != nil || !strings.Contains(listCmd.Output, "get-last") {
		t.Fatalf("/codemode snippets failed: %+v err=%v", listCmd, err)
	}
	_, delCmd, err := eng.RunTurn(ctx, TurnRequest{SessionID: "cm1", Channel: "cli", Input: "/codemode delete get-last"})
	if err != nil || !strings.Contains(delCmd.Output, "Deleted snippet") {
		t.Fatalf("/codemode delete failed: %+v err=%v", delCmd, err)
	}

	// /reset clears stash
	_, _, err = eng.RunTurn(ctx, TurnRequest{SessionID: "cm1", Channel: "cli", Input: "/reset"})
	if err != nil {
		t.Fatalf("/reset failed: %v", err)
	}
	keys, err := eng.CodeMode().ListStashKeys(ctx, "cm1")
	if err != nil || len(keys) != 0 {
		t.Fatalf("expected stash cleared after /reset, got %v err=%v", keys, err)
	}
}

func TestCodeModeHybrid_HidesMCPToolsAndReturnsStructured(t *testing.T) {
	ctx := context.Background()
	eng, _ := newTestCodeModeEngine(t, func(cfg *config.Config) {
		cfg.CodeMode = config.CodeModeConfig{
			Enabled: true,
			Mode:    "hybrid",
		}
		cfg.MCPServers = map[string]config.MCPServerConfig{
			"hello": {
				Command: os.Args[0],
				Args:    []string{"-test.run=TestMCPCodeModeHelper", "--"},
				Env:     map[string]string{"GO_WANT_CODEMODE_MCP": "1"},
			},
		}
	}, mock.New(mock.Text("ok")))

	// Non-MCP tools + code_execute are exposed directly; MCP tools are hidden from top-level specs.
	names := make([]string, 0)
	for _, sp := range eng.Agent().Tools() {
		names = append(names, sp.Name)
		if strings.HasPrefix(sp.Name, "mcp__") {
			t.Fatalf("MCP tool %q must stay catalog-only in hybrid mode", sp.Name)
		}
	}
	if !slices.Contains(names, codemode.ToolExecuteName) || !slices.Contains(names, "read_file") {
		t.Fatalf("expected code_execute and read_file in hybrid mode, got %v", names)
	}

	// Call MCP tool through Code Mode and verify structured content.
	res := eng.CodeMode().Execute(ctx, `
		const hits = search("greet");
		const out = await tools.hello.greet({ name: "Clapbot" });
		return { hits: hits.total, greeting: out.greeting, ok: out.ok };
	`, nil)
	if res.Status != "completed" {
		t.Fatalf("hybrid execute failed: %+v", res)
	}
	if !strings.Contains(res.ResultJSON, "Hello, Clapbot!") || !strings.Contains(res.ResultJSON, `"ok": true`) {
		t.Fatalf("unexpected MCP structured result: %s", res.ResultJSON)
	}
}

func TestCodeMode_PlanModeAndPolicyEnforcement(t *testing.T) {
	ctx := context.Background()
	eng, ws := newTestCodeModeEngine(t, func(cfg *config.Config) {
		cfg.CodeMode = config.CodeModeConfig{
			Enabled: true,
			Mode:    "only",
		}
		cfg.Permissions = config.PermissionsConfig{
			Mode: "rules",
			Deny: []string{"shell"},
		}
		cfg.Hooks = config.HooksConfig{
			PreTool: []config.CommandHookConfig{
				{Matcher: "list_dir", Command: "echo blocked by hook >&2; exit 2"},
			},
		}
	}, mock.New(
		mock.ToolCalls("", mock.Call(codemode.ToolExecuteName, map[string]any{
			"code": `
				const content = await tools.read_file({ path: "a.txt" });
				let writeErr = "";
				try { await tools.write_file({ path: "b.txt", content: "nope" }); } catch (e) { writeErr = e.message; }
				let shellErr = "";
				try { await tools.shell({ command: "echo hi" }); } catch (e) { shellErr = e.message; }
				let hookErr = "";
				try { await tools.list_dir({ path: "." }); } catch (e) { hookErr = e.message; }
				return { content: content.trim(), writeErr, shellErr, hookErr };
			`,
		})),
		mock.Text("checked"),
	))

	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("safe"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "pm1", Channel: "cli", Input: "/plan on"}); err != nil {
		t.Fatalf("/plan on failed: %v", err)
	}
	res, _, err := eng.RunTurn(ctx, TurnRequest{SessionID: "pm1", Channel: "cli", Input: "test guards"})
	if err != nil || res.Output != "checked" {
		t.Fatalf("turn failed: res=%+v err=%v", res, err)
	}

	if _, err := os.Stat(filepath.Join(ws, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("write_file should have been blocked by Plan Mode")
	}

	execs, err := eng.CodeMode().ListExecutions(ctx, "pm1", 1)
	if err != nil || len(execs) != 1 {
		t.Fatalf("expected 1 execution, got %+v err=%v", execs, err)
	}
	if !strings.Contains(execs[0].ResultJSON, "Plan Mode") {
		t.Fatalf("expected Plan Mode block message, got %s", execs[0].ResultJSON)
	}
	if !strings.Contains(execs[0].ResultJSON, "permission denied") && !strings.Contains(execs[0].ResultJSON, "Plan Mode") {
		t.Fatalf("expected shell denial message, got %s", execs[0].ResultJSON)
	}
	if !strings.Contains(execs[0].ResultJSON, "blocked by hook") {
		t.Fatalf("expected pre_tool hook denial message, got %s", execs[0].ResultJSON)
	}
}
