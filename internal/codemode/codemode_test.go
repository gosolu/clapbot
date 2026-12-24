package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

func makeTestTools() []react.Tool {
	type echoIn struct {
		Text string `json:"text" desc:"Text to echo"`
	}
	echo := react.NewTool("echo", "Echo back the input text", func(_ context.Context, in echoIn) (string, error) {
		return in.Text, nil
	}, react.ReadOnly())

	upper := react.NewTool("upper", "Convert text to uppercase", func(_ context.Context, in echoIn) (string, error) {
		return strings.ToUpper(in.Text), nil
	}, react.ReadOnly())

	readFile := react.NewTool("read_file", "Read file contents from disk", func(_ context.Context, in struct {
		Path   string `json:"path" desc:"Path to file"`
		Offset int    `json:"offset,omitempty" desc:"Optional line offset"`
	}) (string, error) {
		return `{"raw": true}`, nil
	}, react.ReadOnly())

	type failIn struct {
		Msg string `json:"msg"`
	}
	failTool := react.NewTool("always_fail", "Always returns an error", func(_ context.Context, in failIn) (string, error) {
		return "", errors.New("boom: " + in.Msg)
	})

	mcpList := react.NewRawTool(react.ToolSpec{
		Name:        "mcp__github__list_issues",
		Description: "List GitHub issues for a repository",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"owner":{"type":"string","description":"Repo owner"},"repo":{"type":"string","description":"Repo name"},"state":{"type":"string","enum":["open","closed"]}},"required":["owner","repo"]}`),
		Annotations: react.ToolAnnotations{ReadOnly: true},
	}, func(_ context.Context, args json.RawMessage) (react.ToolResult, error) {
		return react.TextResult(`[{"number":1,"title":"bug"},{"number":2,"title":"feat"}]`), nil
	})

	mcpMeta := react.NewRawTool(react.ToolSpec{
		Name:        "mcp__demo__get_item",
		Description: "Get item with structured Meta",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`),
	}, func(_ context.Context, _ json.RawMessage) (react.ToolResult, error) {
		res := react.TextResult("fallback")
		res.Meta = map[string]any{"codemode_value": map[string]any{"id": "99", "ok": true}}
		return res, nil
	})

	imgTool := react.NewRawTool(react.ToolSpec{
		Name:        "capture_image",
		Description: "Returns an image part",
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	}, func(_ context.Context, _ json.RawMessage) (react.ToolResult, error) {
		return react.ToolResult{
			Content: []react.Part{
				react.TextPart("captured"),
				react.ImageDataPart("image/png", []byte{1, 2, 3}),
			},
		}, nil
	})

	return []react.Tool{echo, upper, readFile, failTool, mcpList, mcpMeta, imgTool}
}

func TestCatalog_SearchAndDescribe(t *testing.T) {
	cat := NewCatalog(makeTestTools(), map[string]bool{"read_file": true})

	// code_execute must never be included
	cat2 := NewCatalog(append(makeTestTools(), react.NewTool(ToolExecuteName, "self", func(context.Context, struct{}) (string, error) {
		return "", nil
	})), nil)
	if _, ok := cat2.Lookup(ToolExecuteName); ok {
		t.Fatalf("code_execute must be excluded from catalog")
	}

	// Deterministic namespace ordering
	ns := cat.Namespaces()
	for i := 1; i < len(ns); i++ {
		if ns[i-1] > ns[i] {
			t.Fatalf("namespaces not sorted: %v", ns)
		}
	}

	// BM25 search with snippet
	snips := []store.CodeModeSnippet{
		{Name: "triage-issues", Description: "List and triage GitHub issues"},
	}
	res := cat.Search("github issues", 5, snips)
	if res.Total < 2 || len(res.Results) < 2 {
		t.Fatalf("expected >=2 results for 'github issues', got %+v", res)
	}
	if res.Results[0].Path != "github.list_issues" && res.Results[0].Name != "triage-issues" {
		t.Fatalf("unexpected top hit: %+v", res.Results[0])
	}

	// Empty query returns all deterministically
	all := cat.Search("", 50, snips)
	if all.Total != cat.Count()+1 {
		t.Fatalf("expected %d total, got %d", cat.Count()+1, all.Total)
	}

	// Describe tool
	dTool, err := cat.Describe("github.list_issues", snips)
	if err != nil {
		t.Fatalf("Describe tool: %v", err)
	}
	if !strings.Contains(dTool.Types, "owner: string;") || !strings.Contains(dTool.Types, `"open" | "closed"`) {
		t.Fatalf("unexpected TS decl:\n%s", dTool.Types)
	}

	// Describe namespace
	dNS, err := cat.Describe("github", snips)
	if err != nil || dNS.Kind != "namespace" || !strings.Contains(dNS.Types, "declare namespace github") {
		t.Fatalf("Describe namespace failed: %+v err=%v", dNS, err)
	}

	// Describe snippet
	dSnip, err := cat.Describe("triage-issues", snips)
	if err != nil || dSnip.Kind != "snippet" || !strings.Contains(dSnip.Types, `codemode.run("triage-issues"`) {
		t.Fatalf("Describe snippet failed: %+v err=%v", dSnip, err)
	}
}

func TestSandbox_LanguageFeaturesAndIsolation(t *testing.T) {
	rt := NewRuntime(Options{
		Catalog: NewCatalog(makeTestTools(), nil),
		Config:  config.CodeModeConfig{Enabled: true, TimeoutSeconds: 5, MaxToolCalls: 20, MaxConcurrency: 4},
	})
	ctx := context.Background()

	// Top-level await + return + unawaited Promise inside args
	r1 := rt.Execute(ctx, `
		const out = await tools.echo({ text: tools.upper({ text: "hello" }) });
		return out;
	`, nil)
	if r1.Status != "completed" || r1.Value != "HELLO" {
		t.Fatalf("r1 failed: %+v", r1)
	}

	// Single expression without return
	r2 := rt.Execute(ctx, `search("github")`, nil)
	if r2.Status != "completed" || !strings.Contains(r2.ResultJSON, "github.list_issues") {
		t.Fatalf("r2 failed: %+v", r2)
	}

	// Cloudflare arrow function with input
	r3 := rt.Execute(ctx, "```js\nasync (input) => {\n  const x = await tools.echo({ text: input.msg });\n  return { echoed: x };\n}\n```", map[string]any{"msg": "yo"})
	if r3.Status != "completed" || !strings.Contains(r3.ResultJSON, `"echoed": "yo"`) {
		t.Fatalf("r3 failed: %+v", r3)
	}

	// tools.search alias + nested tools.github.list_issues + tools.mcp.github.list_issues
	r4 := rt.Execute(ctx, `
		const s = tools.search("echo");
		const a = await tools.github.list_issues({ owner: "o", repo: "r" });
		const b = await tools.mcp.github.list_issues({ owner: "o", repo: "r" });
		const m = await tools.demo.get_item({ id: "99" });
		const raw = await tools.read_file({ path: "config.json" });
		return { found: s.total > 0, countA: a.length, countB: b.length, metaOk: m.ok, rawType: typeof raw };
	`, nil)
	if r4.Status != "completed" {
		t.Fatalf("r4 failed: %+v", r4)
	}
	if !strings.Contains(r4.ResultJSON, `"metaOk": true`) || !strings.Contains(r4.ResultJSON, `"rawType": "string"`) || !strings.Contains(r4.ResultJSON, `"countA": 2`) {
		t.Fatalf("unexpected r4 result: %s", r4.ResultJSON)
	}

	// Sandbox isolation
	r5 := rt.Execute(ctx, `
		return {
			req: typeof require,
			proc: typeof process,
			fetch: typeof fetch,
		};
	`, nil)
	if r5.Status != "completed" || strings.Contains(r5.ResultJSON, `"function"`) || strings.Contains(r5.ResultJSON, `"object"`) {
		t.Fatalf("sandbox leaked globals: %s", r5.ResultJSON)
	}

	// Tool error -> rejected Promise catchable with try/catch and Promise.allSettled
	r6 := rt.Execute(ctx, `
		let caught = "";
		try {
			await tools.always_fail({ msg: "oops" });
		} catch (e) {
			caught = e.message;
		}
		const settled = await Promise.allSettled([
			tools.echo({ text: "ok" }),
			tools.always_fail({ msg: "bad" }),
		]);
		return { caught, s0: settled[0].status, s1: settled[1].status };
	`, nil)
	if r6.Status != "completed" || !strings.Contains(r6.ResultJSON, "boom: oops") || !strings.Contains(r6.ResultJSON, `"rejected"`) {
		t.Fatalf("r6 failed: %+v", r6)
	}

	// Non-text part passthrough
	r7 := rt.Execute(ctx, `return await tools.capture_image({});`, nil)
	if r7.Status != "completed" || len(r7.ExtraParts) != 1 || r7.ExtraParts[0].MIMEType != "image/png" {
		t.Fatalf("r7 failed to preserve image part: %+v", r7)
	}
}

func TestSandbox_ConcurrencyAndSequential(t *testing.T) {
	var (
		inFlight atomic.Int32
		maxSeen  atomic.Int32
		seqLock  sync.Mutex
		seqBusy  atomic.Int32
		seqViol  atomic.Bool
	)
	slow := react.NewTool("slow", "slow parallel tool", func(_ context.Context, _ struct{}) (string, error) {
		n := inFlight.Add(1)
		for {
			cur := maxSeen.Load()
			if n <= cur || maxSeen.CompareAndSwap(cur, n) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		inFlight.Add(-1)
		return "done", nil
	}, react.ReadOnly())

	seq := react.NewTool("serial", "sequential tool", func(_ context.Context, _ struct{}) (string, error) {
		if seqBusy.Add(1) > 1 {
			seqViol.Store(true)
		}
		seqLock.Lock()
		time.Sleep(20 * time.Millisecond)
		seqLock.Unlock()
		seqBusy.Add(-1)
		return "ok", nil
	}, react.Sequential())

	rt := NewRuntime(Options{
		Catalog: NewCatalog([]react.Tool{slow, seq}, nil),
		Config:  config.CodeModeConfig{Enabled: true, TimeoutSeconds: 5, MaxConcurrency: 2, MaxToolCalls: 20},
	})
	res := rt.Execute(context.Background(), `
		const a = await Promise.all([tools.slow({}), tools.slow({}), tools.slow({}), tools.slow({})]);
		const b = await Promise.all([tools.serial({}), tools.serial({}), tools.serial({})]);
		return { aLen: a.length, bLen: b.length };
	`, nil)
	if res.Status != "completed" {
		t.Fatalf("failed: %+v", res)
	}
	if maxSeen.Load() > 2 {
		t.Fatalf("expected max concurrency <= 2, saw %d", maxSeen.Load())
	}
	if seqViol.Load() {
		t.Fatalf("sequential tool ran concurrently")
	}
}

func TestSandbox_TimeoutAndMaxToolCalls(t *testing.T) {
	rt := NewRuntime(Options{
		Catalog: NewCatalog(makeTestTools(), nil),
		Config:  config.CodeModeConfig{Enabled: true, TimeoutSeconds: 1, MaxToolCalls: 2},
	})

	// Infinite CPU loop must be interrupted
	rLoop := rt.Execute(context.Background(), `while (true) {}`, nil)
	if rLoop.Status != "error" || !strings.Contains(strings.ToLower(rLoop.Error), "timed out") {
		t.Fatalf("expected timeout error on infinite loop, got: %+v", rLoop)
	}

	// MaxToolCalls enforcement
	rCalls := rt.Execute(context.Background(), `
		await tools.echo({ text: "1" });
		await tools.echo({ text: "2" });
		await tools.echo({ text: "3" });
	`, nil)
	if rCalls.Status != "error" || !strings.Contains(rCalls.Error, "max_tool_calls") {
		t.Fatalf("expected max_tool_calls error, got: %+v", rCalls)
	}
}

func TestSandbox_StashStepsSnippetsAndLLM(t *testing.T) {
	ctxS1 := react.WithRunContext(context.Background(), &react.RunContext{SessionID: "s1"})
	ctxS2 := react.WithRunContext(context.Background(), &react.RunContext{SessionID: "s2"})

	rt := NewRuntime(Options{
		Catalog: NewCatalog(makeTestTools(), nil),
		Config:  config.CodeModeConfig{Enabled: true, TimeoutSeconds: 5, MaxToolCalls: 20},
		LLMCaller: func(_ context.Context, prompt string, opts LLMOptions) (string, error) {
			return fmt.Sprintf("[%s] %s", opts.Profile, prompt), nil
		},
	})

	// Store in s1
	r1 := rt.Execute(ctxS1, `
		const v = await codemode.step("compute", () => ({ count: 3, label: "bugs" }));
		store("summary", v);
		const ans = await llm("hi", { profile: "fast" });
		return { v, ans };
	`, nil)
	if r1.Status != "completed" || !strings.Contains(r1.ResultJSON, "[fast] hi") {
		t.Fatalf("r1 failed: %+v", r1)
	}

	// Load in s1 succeeds, isolated from s2
	r2 := rt.Execute(ctxS1, `return load("summary");`, nil)
	if r2.Status != "completed" || !strings.Contains(r2.ResultJSON, `"count": 3`) {
		t.Fatalf("expected s1 stash hit, got %+v", r2)
	}
	r3 := rt.Execute(ctxS2, `return load("summary") === undefined;`, nil)
	if r3.Status != "completed" || r3.Value != true {
		t.Fatalf("expected s2 stash isolated, got %+v", r3)
	}

	// Save r1 as snippet and invoke it via codemode.run
	if _, err := rt.SaveSnippet(ctxS1, "greet-summary", r1.ExecutionID, "Compute and greet"); err != nil {
		t.Fatalf("SaveSnippet: %v", err)
	}
	r4 := rt.Execute(ctxS1, `return await codemode.run("greet-summary");`, nil)
	if r4.Status != "completed" || !strings.Contains(r4.ResultJSON, "[fast] hi") {
		t.Fatalf("snippet run failed: %+v", r4)
	}

	// Verify audit trail recorded step + llm + snippet
	execRec, err := rt.GetExecution(ctxS1, r4.ExecutionID)
	if err != nil || execRec == nil || len(execRec.Calls) < 3 {
		t.Fatalf("expected audit calls recorded, got %+v err=%v", execRec, err)
	}
}
