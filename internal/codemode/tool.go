package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gosolu/react"
)

type executeInput struct {
	Code  string `json:"code" desc:"JavaScript code to execute (supports async/await, return, or async () => { ... })"`
	Input any    `json:"input,omitempty" desc:"Optional JSON input value passed as input to arrow functions or snippets"`
}

// Tool returns the outer code_execute react.Tool exposed to the model.
// Its description is strictly deterministic (KV-cache-stable across turns and restarts).
func (r *Runtime) Tool() react.Tool {
	desc := r.buildToolDescription()
	spec := react.ToolSpec{
		Name:        ToolExecuteName,
		Description: desc,
		InputSchema: react.SchemaFor[executeInput](),
	}

	return react.NewRawTool(spec, func(ctx context.Context, raw json.RawMessage) (react.ToolResult, error) {
		var in executeInput
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil {
				return react.ErrorResult(fmt.Sprintf("invalid code_execute arguments: %v", err)), nil
			}
		}
		if strings.TrimSpace(in.Code) == "" {
			return react.ErrorResult("code cannot be empty"), nil
		}

		res := r.Execute(ctx, in.Code, in.Input)
		meta := map[string]any{
			"execution_id": res.ExecutionID,
			"call_count":   res.CallCount,
			"duration_ms":  res.Duration.Milliseconds(),
		}

		if res.Status != "completed" {
			var b strings.Builder
			fmt.Fprintf(&b, "Error: %s", res.Error)
			if len(res.Logs) > 0 {
				b.WriteString("\n\n[logs]\n")
				b.WriteString(strings.Join(res.Logs, "\n"))
			}
			out := react.ErrorResult(b.String())
			out.Meta = meta
			return out, nil
		}

		var b strings.Builder
		if res.ResultJSON != "" {
			b.WriteString(res.ResultJSON)
		} else if len(res.ExtraParts) == 0 {
			b.WriteString("(completed with undefined result)")
		}
		if len(res.Logs) > 0 {
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString("[logs]\n")
			b.WriteString(strings.Join(res.Logs, "\n"))
		}

		parts := make([]react.Part, 0, len(res.ExtraParts)+1)
		if b.Len() > 0 {
			parts = append(parts, react.TextPart(b.String()))
		}
		parts = append(parts, res.ExtraParts...)
		return react.ToolResult{
			Content: parts,
			Meta:    meta,
		}, nil
	})
}

func (r *Runtime) buildToolDescription() string {
	var b strings.Builder
	b.WriteString("Execute sandboxed JavaScript in-process to discover and compose tools in a single turn. ")
	b.WriteString("Supports async/await, Promise.all, top-level return, or async (input) => { ... }. ")
	b.WriteString("No filesystem/network/Node globals; all external actions go through `tools.*`.\n\n")
	b.WriteString("Globals:\n")
	b.WriteString("- `search(query, limit?)` (alias `tools.search`, `codemode.search`): BM25 search over tools and saved snippets.\n")
	b.WriteString("- `describe(target)` (alias `tools.describe`, `codemode.describe`): TypeScript signature for a tool, namespace, or snippet.\n")
	b.WriteString("- `tools.<name>(args)` or `tools.<namespace>.<method>(args)` (MCP also at `tools.mcp.<server>.<method>`).\n")
	b.WriteString("- `store(key, value)` / `load(key)` (alias `stash.{set,get,delete,keys}`): persist JSON data across turns in this session.\n")
	b.WriteString("- `codemode.step(name, fn)` / `codemode.run(snippetName, input?)`: audited steps and reusable snippets.\n")
	if r.llm != nil {
		b.WriteString("- `llm(prompt, { profile?, system?, max_tokens? })`: one-shot LLM helper for synthesis/classification.\n")
	}
	b.WriteString("- `console.log(...)`: captured execution logs.\n\n")
	b.WriteString("Available namespaces:\n")
	b.WriteString(r.catalog.NamespaceSummary())
	return b.String()
}
