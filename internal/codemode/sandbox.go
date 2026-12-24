package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

const (
	maxConsoleEntries    = 200
	maxConsoleBytes      = 64 * 1024
	maxStashValueBytes   = 256 * 1024
	maxStashKeysPerSess  = 100
	maxSnippetRecursion  = 4
	maxAuditPreviewBytes = 1024
)

// ToolInvoker executes a single nested tool call from inside a Code Mode script.
// Callers (such as internal/runtime) should enforce Plan Mode, PermissionPolicy,
// and lifecycle hooks inside this function.
type ToolInvoker func(ctx context.Context, entry *Entry, args json.RawMessage) (react.ToolResult, error)

// LLMOptions configures a one-shot llm() call invoked from JavaScript.
type LLMOptions struct {
	Profile   string
	System    string
	MaxTokens int
}

// LLMCaller performs a one-shot LLM completion for workflow scripts.
type LLMCaller func(ctx context.Context, prompt string, opts LLMOptions) (string, error)

// ExecResult is the outcome of a single Code Mode script execution.
type ExecResult struct {
	ExecutionID string
	Status      string // "completed" | "error"
	Value       any
	ResultJSON  string
	Logs        []string
	ExtraParts  []react.Part
	Error       string
	CallCount   int
	Duration    time.Duration
}

type sandbox struct {
	catalog *Catalog
	cfg     config.CodeModeConfig
	store   Store
	invoker ToolInvoker
	llm     LLMCaller
}

func (s *sandbox) run(ctx context.Context, executionID, sessionID, code string, input any) ExecResult {
	start := time.Now()
	timeout := time.Duration(s.cfg.EffectiveTimeoutSeconds()) * time.Second
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	maxCalls := s.cfg.EffectiveMaxToolCalls()
	maxConc := s.cfg.EffectiveMaxConcurrency()
	maxResBytes := s.cfg.EffectiveMaxResultBytes()

	vm := goja.New()
	// Stop watchdog cleanly when run returns.
	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		select {
		case <-execCtx.Done():
			vm.Interrupt(execCtx.Err())
		case <-watchDone:
		}
	}()

	completions := make(chan func(), 64)
	loopDone := make(chan struct{})
	defer close(loopDone)

	var (
		inflight     int
		callSeq      atomic.Int64
		snippetDepth int
		logs         []string
		logsBytes    int
		extraPartsMu sync.Mutex
		extraParts   []react.Part
		sem          = make(chan struct{}, maxConc)
		seqMu        sync.Mutex
	)

	appendLog := func(level string, args []goja.Value) {
		if len(logs) >= maxConsoleEntries || logsBytes >= maxConsoleBytes {
			return
		}
		parts := make([]string, len(args))
		for i, a := range args {
			parts[i] = formatJSValue(vm, a)
		}
		line := strings.Join(parts, " ")
		if level != "" && level != "log" {
			line = "[" + level + "] " + line
		}
		if logsBytes+len(line) > maxConsoleBytes {
			line = line[:max(0, maxConsoleBytes-logsBytes)]
		}
		logs = append(logs, line)
		logsBytes += len(line)
	}

	dispatchToLoop := func(fn func()) {
		select {
		case completions <- fn:
		case <-loopDone:
		}
	}

	recordCall := func(seq int, kind, target, argsJSON, status, preview, errText string, dur time.Duration) {
		if s.store == nil || executionID == "" {
			return
		}
		_ = s.store.RecordCodeModeCall(context.WithoutCancel(execCtx), store.CodeModeCall{
			ExecutionID:   executionID,
			Seq:           seq,
			Kind:          kind,
			Target:        target,
			ArgsJSON:      truncateString(argsJSON, maxAuditPreviewBytes),
			Status:        status,
			ResultPreview: truncateString(preview, maxAuditPreviewBytes),
			ErrorText:     truncateString(errText, maxAuditPreviewBytes),
			DurationMs:    dur.Milliseconds(),
			CreatedAt:     time.Now().UTC(),
		})
	}

	// Host tool invocation bridge returning a Promise.
	hostCallTool := func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return rejectImmediate(vm, "missing tool name")
		}
		toolName := call.Arguments[0].String()
		entry, ok := s.catalog.Lookup(toolName)
		if !ok {
			return rejectImmediate(vm, fmt.Sprintf("unknown tool %q", toolName))
		}
		seq := int(callSeq.Add(1))
		if seq > maxCalls {
			return rejectImmediate(vm, fmt.Sprintf("exceeded max_tool_calls limit (%d)", maxCalls))
		}
		var argsJSON json.RawMessage
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			b, err := json.Marshal(call.Arguments[1].Export())
			if err != nil {
				return rejectImmediate(vm, fmt.Sprintf("invalid arguments for %s: %v", entry.Name, err))
			}
			argsJSON = b
		} else {
			argsJSON = json.RawMessage(`{}`)
		}

		p, resolve, reject := vm.NewPromise()
		inflight++
		go func() {
			tStart := time.Now()
			// Acquire concurrency semaphore (cancellable).
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-execCtx.Done():
				err := execCtx.Err()
				recordCall(seq, "tool", entry.Name, string(argsJSON), "error", "", err.Error(), time.Since(tStart))
				dispatchToLoop(func() {
					inflight--
					_ = reject(vm.NewGoError(err))
				})
				return
			}

			if entry.Annotations.Sequential {
				seqMu.Lock()
				defer seqMu.Unlock()
			}

			var (
				res react.ToolResult
				err error
			)
			if s.invoker != nil {
				res, err = s.invoker(execCtx, entry, argsJSON)
			} else {
				res, err = entry.Tool.Call(execCtx, argsJSON)
			}
			dur := time.Since(tStart)

			if err != nil {
				recordCall(seq, "tool", entry.Name, string(argsJSON), "error", "", err.Error(), dur)
				dispatchToLoop(func() {
					inflight--
					_ = reject(vm.NewGoError(err))
				})
				return
			}
			if res.IsError {
				msg := res.Text()
				if msg == "" {
					msg = "tool reported error"
				}
				recordCall(seq, "tool", entry.Name, string(argsJSON), "error", "", msg, dur)
				dispatchToLoop(func() {
					inflight--
					_ = reject(vm.NewGoError(errors.New(msg)))
				})
				return
			}

			var nonText []react.Part
			for _, pt := range res.Content {
				if pt.Type != react.PartText {
					nonText = append(nonText, pt)
				}
			}
			if len(nonText) > 0 {
				extraPartsMu.Lock()
				extraParts = append(extraParts, nonText...)
				extraPartsMu.Unlock()
			}

			val, preview := convertToolResultValue(entry, res)
			recordCall(seq, "tool", entry.Name, string(argsJSON), "ok", preview, "", dur)
			dispatchToLoop(func() {
				inflight--
				_ = resolve(val)
			})
		}()

		return vm.ToValue(p)
	}

	_ = vm.Set("__hostCallTool", hostCallTool)

	// Deep promise resolver so models that omit `await` inside tool arguments still succeed.
	_, _ = vm.RunString(`
function __isPromiseLike(v) {
  return v !== null && (typeof v === "object" || typeof v === "function") && typeof v.then === "function";
}
async function __resolveDeep(v, depth) {
  if (depth > 8 || v === null || v === undefined) return v;
  if (__isPromiseLike(v)) {
    return await __resolveDeep(await v, depth + 1);
  }
  if (Array.isArray(v)) {
    const out = new Array(v.length);
    for (let i = 0; i < v.length; i++) {
      out[i] = await __resolveDeep(v[i], depth + 1);
    }
    return out;
  }
  if (typeof v === "object") {
    const proto = Object.getPrototypeOf(v);
    if (proto === Object.prototype || proto === null) {
      const out = {};
      const keys = Object.keys(v);
      for (let i = 0; i < keys.length; i++) {
        const k = keys[i];
        out[k] = await __resolveDeep(v[k], depth + 1);
      }
      return out;
    }
  }
  return v;
}
function __makeToolFn(name) {
  return async function(args) {
    const resolved = args === undefined ? {} : await __resolveDeep(args, 0);
    return await __hostCallTool(name, resolved);
  };
}
`)

	// search / describe bindings
	searchFn := func(call goja.FunctionCall) goja.Value {
		query := ""
		limit := 10
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) {
			query = call.Arguments[0].String()
		}
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) {
			limit = int(call.Arguments[1].ToInteger())
		}
		var snips []store.CodeModeSnippet
		if s.store != nil {
			snips, _ = s.store.ListCodeModeSnippets(execCtx)
		}
		out := s.catalog.Search(query, limit, snips)
		return toJSJSON(vm, out)
	}
	describeFn := func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 || goja.IsUndefined(call.Arguments[0]) {
			panic(vm.NewTypeError("describe requires a tool, namespace, or snippet name"))
		}
		target := call.Arguments[0].String()
		var snips []store.CodeModeSnippet
		if s.store != nil {
			snips, _ = s.store.ListCodeModeSnippets(execCtx)
		}
		out, err := s.catalog.Describe(target, snips)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return toJSJSON(vm, out)
	}

	_ = vm.Set("search", searchFn)
	_ = vm.Set("describe", describeFn)

	// Build tools object (flat + nested namespaces + tools.mcp.<server>.<method>).
	toolsObj := vm.NewObject()
	mcpRoot := vm.NewObject()
	nsObjs := map[string]*goja.Object{}
	mcpSrvObjs := map[string]*goja.Object{}

	makeToolJS := func(name string) goja.Value {
		fn, _ := goja.AssertFunction(vm.Get("__makeToolFn"))
		v, _ := fn(goja.Undefined(), vm.ToValue(name))
		return v
	}

	for _, e := range s.catalog.Entries() {
		fnVal := makeToolJS(e.Name)
		_ = toolsObj.Set(e.Name, fnVal)

		nsObj := nsObjs[e.Namespace]
		if nsObj == nil {
			nsObj = vm.NewObject()
			nsObjs[e.Namespace] = nsObj
		}
		_ = nsObj.Set(e.Method, fnVal)

		if e.IsMCP {
			srvObj := mcpSrvObjs[e.Namespace]
			if srvObj == nil {
				srvObj = vm.NewObject()
				mcpSrvObjs[e.Namespace] = srvObj
			}
			_ = srvObj.Set(e.Method, fnVal)
		}
	}
	for ns, obj := range nsObjs {
		// Avoid overwriting a flat tool name if one collides with a namespace name.
		if existing := toolsObj.Get(ns); existing == nil || goja.IsUndefined(existing) {
			_ = toolsObj.Set(ns, obj)
		}
	}
	if len(mcpSrvObjs) > 0 {
		for srv, obj := range mcpSrvObjs {
			_ = mcpRoot.Set(srv, obj)
		}
		if existing := toolsObj.Get("mcp"); existing == nil || goja.IsUndefined(existing) {
			_ = toolsObj.Set("mcp", mcpRoot)
		}
	}
	_ = toolsObj.Set("search", searchFn)
	_ = toolsObj.Set("describe", describeFn)
	_ = vm.Set("tools", toolsObj)

	// console.{log,info,warn,error}
	consoleObj := vm.NewObject()
	for _, lvl := range []string{"log", "info", "warn", "error"} {
		level := lvl
		_ = consoleObj.Set(level, func(call goja.FunctionCall) goja.Value {
			appendLog(level, call.Arguments)
			return goja.Undefined()
		})
	}
	_ = vm.Set("console", consoleObj)

	// Session-scoped persistent stash: store(k, v) / load(k) + stash.{get,set,delete,keys}.
	stashSet := func(key string, val goja.Value) {
		if s.store == nil {
			panic(vm.NewGoError(errors.New("stash store unavailable")))
		}
		key = strings.TrimSpace(key)
		if key == "" {
			panic(vm.NewTypeError("stash key cannot be empty"))
		}
		b, err := json.Marshal(val.Export())
		if err != nil {
			panic(vm.NewGoError(fmt.Errorf("stash value for %q is not JSON-serializable: %w", key, err)))
		}
		if len(b) > maxStashValueBytes {
			panic(vm.NewGoError(fmt.Errorf("stash value for %q exceeds max size (%d bytes)", key, maxStashValueBytes)))
		}
		keys, err := s.store.ListCodeModeStashKeys(execCtx, sessionID)
		if err == nil && len(keys) >= maxStashKeysPerSess {
			exists := false
			for _, k := range keys {
				if k == key {
					exists = true
					break
				}
			}
			if !exists {
				panic(vm.NewGoError(fmt.Errorf("session stash limit reached (%d keys)", maxStashKeysPerSess)))
			}
		}
		if err := s.store.SetCodeModeStash(execCtx, sessionID, key, string(b)); err != nil {
			panic(vm.NewGoError(err))
		}
	}
	stashGet := func(key string) goja.Value {
		if s.store == nil {
			return goja.Undefined()
		}
		raw, ok, err := s.store.GetCodeModeStash(execCtx, sessionID, strings.TrimSpace(key))
		if err != nil {
			panic(vm.NewGoError(err))
		}
		if !ok {
			return goja.Undefined()
		}
		var v any
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return vm.ToValue(raw)
		}
		return vm.ToValue(v)
	}
	stashObj := vm.NewObject()
	_ = stashObj.Set("set", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 {
			panic(vm.NewTypeError("stash.set(key, value) requires 2 arguments"))
		}
		stashSet(call.Arguments[0].String(), call.Arguments[1])
		return goja.Undefined()
	})
	_ = stashObj.Set("get", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return goja.Undefined()
		}
		return stashGet(call.Arguments[0].String())
	})
	_ = stashObj.Set("delete", func(call goja.FunctionCall) goja.Value {
		if s.store != nil && len(call.Arguments) > 0 {
			_ = s.store.DeleteCodeModeStash(execCtx, sessionID, strings.TrimSpace(call.Arguments[0].String()))
		}
		return goja.Undefined()
	})
	_ = stashObj.Set("keys", func(call goja.FunctionCall) goja.Value {
		if s.store == nil {
			return vm.ToValue([]string{})
		}
		keys, err := s.store.ListCodeModeStashKeys(execCtx, sessionID)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		if keys == nil {
			keys = []string{}
		}
		return vm.ToValue(keys)
	})
	_ = vm.Set("stash", stashObj)
	_ = vm.Set("store", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 2 {
			panic(vm.NewTypeError("store(key, value) requires 2 arguments"))
		}
		stashSet(call.Arguments[0].String(), call.Arguments[1])
		return goja.Undefined()
	})
	_ = vm.Set("load", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			return goja.Undefined()
		}
		return stashGet(call.Arguments[0].String())
	})

	// Helper to settle a step or snippet inside the JS runtime and record audit metadata.
	_ = vm.Set("__recordAudit", func(call goja.FunctionCall) goja.Value {
		kind := call.Arguments[0].String()
		target := call.Arguments[1].String()
		status := call.Arguments[2].String()
		preview := call.Arguments[3].String()
		errText := call.Arguments[4].String()
		durMs := call.Arguments[5].ToInteger()
		seq := int(callSeq.Add(1))
		recordCall(seq, kind, target, "", status, preview, errText, time.Duration(durMs)*time.Millisecond)
		return goja.Undefined()
	})

	codemodeObj := vm.NewObject()
	_ = codemodeObj.Set("search", searchFn)
	_ = codemodeObj.Set("describe", describeFn)
	_, _ = vm.RunString(`
function __codemodeStep(name, fn) {
  const start = Date.now();
  return (async () => {
    try {
      const val = await fn();
      let preview = "";
      try { preview = val === undefined ? "undefined" : JSON.stringify(val); } catch (_) { preview = String(val); }
      __recordAudit("step", String(name), "ok", preview, "", Date.now() - start);
      return val;
    } catch (err) {
      __recordAudit("step", String(name), "error", "", String(err && err.message ? err.message : err), Date.now() - start);
      throw err;
    }
  })();
}
`)
	_ = codemodeObj.Set("step", vm.Get("__codemodeStep"))

	_ = codemodeObj.Set("run", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return rejectImmediate(vm, "codemode.run requires a snippet name")
		}
		snipName := strings.TrimSpace(call.Arguments[0].String())
		if s.store == nil {
			return rejectImmediate(vm, "snippet store unavailable")
		}
		if snippetDepth >= maxSnippetRecursion {
			return rejectImmediate(vm, fmt.Sprintf("snippet recursion limit exceeded (%d)", maxSnippetRecursion))
		}
		snip, err := s.store.GetCodeModeSnippet(execCtx, snipName)
		if err != nil {
			return rejectImmediate(vm, err.Error())
		}
		if snip == nil {
			return rejectImmediate(vm, fmt.Sprintf("snippet %q not found", snipName))
		}
		var snipInput goja.Value = goja.Undefined()
		if len(call.Arguments) > 1 {
			snipInput = call.Arguments[1]
		}
		seq := int(callSeq.Add(1))
		tStart := time.Now()
		snippetDepth++
		resVal, err := evalWrapped(vm, snip.Code, snipInput)
		snippetDepth--
		if err != nil {
			recordCall(seq, "snippet", snipName, "", "error", "", err.Error(), time.Since(tStart))
			return rejectImmediate(vm, err.Error())
		}
		recordCall(seq, "snippet", snipName, "", "ok", "invoked", "", time.Since(tStart))
		return resVal
	})
	_ = vm.Set("codemode", codemodeObj)

	// Optional one-shot llm(prompt, opts?) helper.
	if s.llm != nil {
		_ = vm.Set("llm", func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) == 0 || goja.IsUndefined(call.Arguments[0]) {
				return rejectImmediate(vm, "llm(prompt, opts?) requires a prompt string")
			}
			prompt := call.Arguments[0].String()
			var opts LLMOptions
			if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
				if m, ok := call.Arguments[1].Export().(map[string]any); ok {
					if v, ok := m["profile"].(string); ok {
						opts.Profile = v
					} else if v, ok := m["model"].(string); ok {
						opts.Profile = v
					}
					if v, ok := m["system"].(string); ok {
						opts.System = v
					}
					if v, ok := m["max_tokens"].(int64); ok {
						opts.MaxTokens = int(v)
					} else if v, ok := m["max_tokens"].(float64); ok {
						opts.MaxTokens = int(v)
					} else if v, ok := m["maxTokens"].(int64); ok {
						opts.MaxTokens = int(v)
					} else if v, ok := m["maxTokens"].(float64); ok {
						opts.MaxTokens = int(v)
					}
				}
			}
			seq := int(callSeq.Add(1))
			if seq > maxCalls {
				return rejectImmediate(vm, fmt.Sprintf("exceeded max_tool_calls limit (%d)", maxCalls))
			}

			p, resolve, reject := vm.NewPromise()
			inflight++
			go func() {
				tStart := time.Now()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-execCtx.Done():
					err := execCtx.Err()
					recordCall(seq, "llm", opts.Profile, truncateString(prompt, 300), "error", "", err.Error(), time.Since(tStart))
					dispatchToLoop(func() {
						inflight--
						_ = reject(vm.NewGoError(err))
					})
					return
				}

				text, err := s.llm(execCtx, prompt, opts)
				dur := time.Since(tStart)
				if err != nil {
					recordCall(seq, "llm", opts.Profile, truncateString(prompt, 300), "error", "", err.Error(), dur)
					dispatchToLoop(func() {
						inflight--
						_ = reject(vm.NewGoError(err))
					})
					return
				}
				recordCall(seq, "llm", opts.Profile, truncateString(prompt, 300), "ok", truncateString(text, maxAuditPreviewBytes), "", dur)
				dispatchToLoop(func() {
					inflight--
					_ = resolve(text)
				})
			}()
			return vm.ToValue(p)
		})
	}

	// Evaluate the user/model script.
	var inputVal goja.Value = goja.Undefined()
	if input != nil {
		inputVal = vm.ToValue(input)
	}
	resVal, evalErr := evalWrapped(vm, code, inputVal)
	if evalErr != nil {
		return ExecResult{
			ExecutionID: executionID,
			Status:      "error",
			Logs:        logs,
			Error:       formatErr(execCtx, evalErr),
			CallCount:   int(callSeq.Load()),
			Duration:    time.Since(start),
		}
	}

	// Drive the event loop until the returned promise settles (and any pending host calls finish).
	var topPromise *goja.Promise
	if p, ok := resVal.Export().(*goja.Promise); ok {
		topPromise = p
	}

	for {
		if topPromise != nil && topPromise.State() != goja.PromiseStatePending {
			break
		}
		if topPromise == nil && inflight == 0 {
			break
		}
		if inflight == 0 {
			// No async host calls pending and promise is still pending -> avoid hanging forever.
			break
		}
		select {
		case fn := <-completions:
			fn()
		case <-execCtx.Done():
			return ExecResult{
				ExecutionID: executionID,
				Status:      "error",
				Logs:        logs,
				Error:       formatErr(execCtx, execCtx.Err()),
				CallCount:   int(callSeq.Load()),
				Duration:    time.Since(start),
			}
		}
	}

	var finalVal goja.Value = resVal
	if topPromise != nil {
		switch topPromise.State() {
		case goja.PromiseStateRejected:
			return ExecResult{
				ExecutionID: executionID,
				Status:      "error",
				Logs:        logs,
				Error:       formatJSValue(vm, topPromise.Result()),
				CallCount:   int(callSeq.Load()),
				Duration:    time.Since(start),
			}
		case goja.PromiseStateFulfilled:
			finalVal = topPromise.Result()
		default:
			return ExecResult{
				ExecutionID: executionID,
				Status:      "error",
				Logs:        logs,
				Error:       "script ended with an unresolved promise",
				CallCount:   int(callSeq.Load()),
				Duration:    time.Since(start),
			}
		}
	}

	exported, resJSON := serializeFinalValue(vm, finalVal, maxResBytes)
	extraPartsMu.Lock()
	partsCopy := append([]react.Part(nil), extraParts...)
	extraPartsMu.Unlock()

	return ExecResult{
		ExecutionID: executionID,
		Status:      "completed",
		Value:       exported,
		ResultJSON:  resJSON,
		Logs:        logs,
		ExtraParts:  partsCopy,
		CallCount:   int(callSeq.Load()),
		Duration:    time.Since(start),
	}
}

func evalWrapped(vm *goja.Runtime, rawCode string, input goja.Value) (goja.Value, error) {
	code := stripCodeFences(rawCode)
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return goja.Undefined(), nil
	}

	// 1. Check if the script is a standalone function/arrow expression (Cloudflare style: `async () => { ... }`).
	if strings.HasPrefix(trimmed, "async ") || strings.HasPrefix(trimmed, "async(") ||
		strings.HasPrefix(trimmed, "function") || strings.HasPrefix(trimmed, "(") {
		if prog, err := goja.Compile("codemode.js", "(\n"+code+"\n)", false); err == nil {
			v, err := vm.RunProgram(prog)
			if err != nil {
				return nil, err
			}
			if fn, ok := goja.AssertFunction(v); ok {
				return fn(goja.Undefined(), input)
			}
			return v, nil
		}
	}

	// 2. If it looks like a single expression (e.g. `search("slack")`), return its value automatically.
	if !startsWithStatement(trimmed) {
		if prog, err := goja.Compile("codemode.js", "(async function(input) {\nreturn (\n"+code+"\n);\n})", false); err == nil {
			v, err := vm.RunProgram(prog)
			if err != nil {
				return nil, err
			}
			if fn, ok := goja.AssertFunction(v); ok {
				return fn(goja.Undefined(), input)
			}
			return v, nil
		}
	}

	// 3. Default: wrap statements in an async function body.
	wrapped := "(async function(input) {\n" + code + "\n})"
	prog, err := goja.Compile("codemode.js", wrapped, false)
	if err != nil {
		return nil, err
	}
	v, err := vm.RunProgram(prog)
	if err != nil {
		return nil, err
	}
	fn, ok := goja.AssertFunction(v)
	if !ok {
		return v, nil
	}
	return fn(goja.Undefined(), input)
}

func stripCodeFences(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return s
	}
	nl := strings.IndexByte(trimmed, '\n')
	if nl < 0 {
		return s
	}
	rest := trimmed[nl+1:]
	if idx := strings.LastIndex(rest, "```"); idx >= 0 {
		return strings.TrimSpace(rest[:idx])
	}
	return s
}

func startsWithStatement(s string) bool {
	if strings.Contains(s, ";") || strings.Contains(s, "\n") {
		return true
	}
	for _, kw := range []string{
		"const ", "let ", "var ", "return ", "return;",
		"if ", "if(", "for ", "for(", "while ", "while(",
		"try ", "try{", "switch ", "switch(", "throw ",
		"class ", "function ", "async function ",
	} {
		if strings.HasPrefix(s, kw) {
			return true
		}
	}
	return false
}

func rejectImmediate(vm *goja.Runtime, msg string) goja.Value {
	p, _, reject := vm.NewPromise()
	_ = reject(vm.NewGoError(errors.New(msg)))
	return vm.ToValue(p)
}

func convertToolResultValue(entry *Entry, res react.ToolResult) (any, string) {
	if res.Meta != nil {
		if structured, ok := res.Meta["codemode_value"]; ok && structured != nil {
			b, err := json.Marshal(structured)
			if err == nil {
				return structured, string(b)
			}
			return structured, fmt.Sprint(structured)
		}
	}
	text := res.Text()
	if entry.StructuredJSON {
		trimmed := strings.TrimSpace(text)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var parsed any
			if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
				return parsed, text
			}
		}
	}
	return text, text
}

func toJSJSON(vm *goja.Runtime, v any) goja.Value {
	b, err := json.Marshal(v)
	if err != nil {
		return vm.ToValue(v)
	}
	var generic any
	if err := json.Unmarshal(b, &generic); err != nil {
		return vm.ToValue(v)
	}
	return vm.ToValue(generic)
}

func serializeFinalValue(vm *goja.Runtime, v goja.Value, maxBytes int) (any, string) {
	if v == nil || goja.IsUndefined(v) {
		return nil, ""
	}
	if goja.IsNull(v) {
		return nil, "null"
	}
	exp := v.Export()
	if s, ok := exp.(string); ok {
		return truncateString(s, maxBytes), truncateString(s, maxBytes)
	}
	b, err := json.MarshalIndent(exp, "", "  ")
	if err != nil {
		txt := truncateString(formatJSValue(vm, v), maxBytes)
		return txt, txt
	}
	out := string(b)
	if len(out) > maxBytes {
		return truncateString(out, maxBytes), truncateString(out, maxBytes)
	}
	return exp, out
}

func formatJSValue(vm *goja.Runtime, v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if obj, ok := v.(*goja.Object); ok {
		if msg := obj.Get("message"); msg != nil && !goja.IsUndefined(msg) {
			if name := obj.Get("name"); name != nil && !goja.IsUndefined(name) {
				return fmt.Sprintf("%s: %s", name.String(), msg.String())
			}
			return msg.String()
		}
		if b, err := json.Marshal(v.Export()); err == nil {
			return string(b)
		}
	}
	return v.String()
}

func formatErr(ctx context.Context, err error) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "execution timed out"
	}
	var ie *goja.InterruptedError
	if errors.As(err, &ie) {
		if inner, ok := ie.Value().(error); ok && inner != nil {
			if errors.Is(inner, context.DeadlineExceeded) {
				return "execution timed out"
			}
			return inner.Error()
		}
		return ie.Error()
	}
	return err.Error()
}

func truncateString(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + fmt.Sprintf("\n...[truncated at %d bytes]", maxBytes)
}
