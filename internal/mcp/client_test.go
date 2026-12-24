package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/react"
)

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	defer os.Exit(0)

	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req rpcRequest
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]any{},
					"serverInfo": map[string]any{
						"name":    "test-server",
						"version": "1.0",
					},
				},
			}
			b, _ := json.Marshal(resp)
			fmt.Println(string(b))
		case "tools/list":
			tools := []ToolDef{
				{Name: "echo", Description: "echo tool"},
			}
			if os.Getenv("MCP_MULTI_TOOLS") == "1" {
				// Deliberately unsorted order to verify Plugin.Init sorts deterministically.
				tools = []ToolDef{
					{Name: "zebra", Description: "z tool"},
					{Name: "alpha", Description: "a tool"},
					{Name: "middle", Description: "m tool"},
				}
			}
			if os.Getenv("MCP_STRUCTURED") == "1" {
				tools = []ToolDef{
					{
						Name:         "info",
						Description:  "returns structured JSON",
						InputSchema:  json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`),
						OutputSchema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
					},
				}
			}
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": tools,
				},
			}
			b, _ := json.Marshal(resp)
			fmt.Println(string(b))
		case "tools/call":
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if b, err := json.Marshal(req.Params); err == nil {
				_ = json.Unmarshal(b, &params)
			}
			resp := map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{},
					"structuredContent": map[string]any{
						"tool": params.Name,
						"args": params.Arguments,
						"ok":   true,
					},
					"isError": false,
				},
			}
			b, _ := json.Marshal(resp)
			fmt.Println(string(b))
		}
	}
}

func TestClient_SubprocessLifetime(t *testing.T) {
	initCtx, cancelInit := context.WithCancel(context.Background())

	cfg := config.MCPServerConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperProcess", "--"},
		Env:     map[string]string{"GO_WANT_HELPER_PROCESS": "1"},
	}

	client, err := Connect(initCtx, "test", cfg)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	// Cancel the initialization context. The subprocess must remain alive.
	cancelInit()

	time.Sleep(50 * time.Millisecond)

	callCtx, cancelCall := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelCall()

	tools, err := client.ListTools(callCtx)
	if err != nil {
		t.Fatalf("ListTools failed after initCtx cancelled: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	if err := client.Close(); err != nil {
		t.Errorf("Close failed: %v", err)
	}
}

type recordingRegistrar struct {
	names []string
}

func (r *recordingRegistrar) AddTool(t react.Tool) error {
	r.names = append(r.names, t.Spec().Name)
	return nil
}
func (r *recordingRegistrar) AddToolMiddleware(react.ToolMiddleware) {}
func (r *recordingRegistrar) AddSkillSource(react.SkillSource)       {}
func (r *recordingRegistrar) AddHooks(react.Hooks)                   {}
func (r *recordingRegistrar) AddSystemPrompt(string)                 {}
func (r *recordingRegistrar) Config(string) (any, bool)              { return nil, false }

func TestPlugin_DeterministicToolRegistrationOrder(t *testing.T) {
	srvCfg := config.MCPServerConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperProcess", "--"},
		Env: map[string]string{
			"GO_WANT_HELPER_PROCESS": "1",
			"MCP_MULTI_TOOLS":        "1",
		},
	}
	servers := map[string]config.MCPServerConfig{
		"zeta":  srvCfg,
		"alpha": srvCfg,
		"beta":  srvCfg,
	}

	want := []string{
		"mcp__alpha__alpha", "mcp__alpha__middle", "mcp__alpha__zebra",
		"mcp__beta__alpha", "mcp__beta__middle", "mcp__beta__zebra",
		"mcp__zeta__alpha", "mcp__zeta__middle", "mcp__zeta__zebra",
	}

	for iter := 0; iter < 3; iter++ {
		p := NewPlugin(servers)
		reg := &recordingRegistrar{}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err := p.Init(ctx, reg)
		cancel()
		_ = p.Close()
		if err != nil {
			t.Fatalf("Init iter %d failed: %v", iter, err)
		}
		if !slices.Equal(reg.names, want) {
			t.Fatalf("iter %d registered tools in non-deterministic order:\n got: %v\nwant: %v", iter, reg.names, want)
		}
	}
}

func TestConnectTools_StructuredContent(t *testing.T) {
	srvCfg := config.MCPServerConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestHelperProcess", "--"},
		Env: map[string]string{
			"GO_WANT_HELPER_PROCESS": "1",
			"MCP_STRUCTURED":         "1",
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	connected, clients, err := ConnectTools(ctx, map[string]config.MCPServerConfig{"demo": srvCfg})
	if err != nil {
		t.Fatalf("ConnectTools failed: %v", err)
	}
	defer func() {
		for _, c := range clients {
			_ = c.Close()
		}
	}()
	if len(connected) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(connected))
	}
	ct := connected[0]
	if ct.Server != "demo" || ct.OriginalName != "info" {
		t.Fatalf("unexpected metadata: %+v", ct)
	}
	if len(ct.OutputSchema) == 0 {
		t.Fatalf("expected OutputSchema to be populated")
	}

	res, err := ct.Tool.Call(ctx, json.RawMessage(`{"id":"42"}`))
	if err != nil {
		t.Fatalf("tool call failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", res.Text())
	}
	val, ok := res.Meta["codemode_value"].(map[string]any)
	if !ok {
		t.Fatalf("expected Meta[codemode_value] map, got %#v", res.Meta["codemode_value"])
	}
	if val["ok"] != true || val["tool"] != "info" {
		t.Fatalf("unexpected structured content: %#v", val)
	}
	if res.Text() == "" {
		t.Fatalf("expected fallback JSON text when content blocks are empty")
	}
}
