package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"strings"

	"github.com/gosolu/clapbot/internal/codemode"
	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/provider"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

func effectiveCodeModeConfig(global config.CodeModeConfig, override *config.CodeModeConfig) config.CodeModeConfig {
	if override == nil {
		return global
	}
	out := *override
	if strings.TrimSpace(out.Mode) == "" {
		out.Mode = global.Mode
	}
	if out.TimeoutSeconds <= 0 {
		out.TimeoutSeconds = global.TimeoutSeconds
	}
	if out.MaxToolCalls <= 0 {
		out.MaxToolCalls = global.MaxToolCalls
	}
	if out.MaxConcurrency <= 0 {
		out.MaxConcurrency = global.MaxConcurrency
	}
	if out.MaxResultBytes <= 0 {
		out.MaxResultBytes = global.MaxResultBytes
	}
	if out.MaxExecutions <= 0 {
		out.MaxExecutions = global.MaxExecutions
	}
	if out.EnableLLM == nil {
		out.EnableLLM = global.EnableLLM
	}
	return out
}

func isToolPinned(name string, isMCP bool, cmCfg config.CodeModeConfig) bool {
	if cmCfg.EffectiveMode() == "hybrid" {
		if !isMCP {
			return true
		}
		return matchesAnyPattern(name, cmCfg.Pinned)
	}
	return matchesAnyPattern(name, cmCfg.Pinned)
}

func matchesAnyPattern(name string, patterns []string) bool {
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if ok, err := path.Match(pat, name); err == nil && ok {
			return true
		}
	}
	return false
}

func buildCodeModeRuntime(
	agentName string,
	cmCfg config.CodeModeConfig,
	cat *codemode.Catalog,
	st *store.SQLiteStore,
	router *provider.Router,
	defaultProfile string,
	policy react.PermissionPolicy,
	userHooks react.Hooks,
	readOnlySubagents map[string]bool,
) *codemode.Runtime {
	var cmStore codemode.Store
	if st != nil {
		cmStore = st
	}

	invoker := func(ctx context.Context, entry *codemode.Entry, args json.RawMessage) (react.ToolResult, error) {
		rc := react.RunContextFrom(ctx)
		call := react.ToolCall{
			Name:      entry.Name,
			Arguments: args,
		}

		// 1. Enforce Plan Mode on every nested tool call.
		if isPlanModeActive(ctx, rc) {
			if !isToolAllowedInPlanMode(entry.Name, entry.Spec, true, readOnlySubagents) {
				slog.InfoContext(ctx, "codemode tool blocked by plan mode", "tool", entry.Name)
				return react.ErrorResult(fmt.Sprintf("tool %q is blocked by Plan Mode (read-only).", entry.Name)), nil
			}
		}

		// 2. Enforce PermissionPolicy on every nested tool call.
		if policy != nil {
			if decision := policy.Check(ctx, entry.Spec, call); decision == react.PolicyDeny {
				slog.WarnContext(ctx, "codemode tool permission denied", "tool", entry.Name)
				return react.ErrorResult(fmt.Sprintf("permission denied for tool %q", entry.Name)), nil
			}
		}

		// 3. Run deterministic pre_tool user command hooks.
		if userHooks.BeforeTool != nil {
			dec, err := userHooks.BeforeTool(ctx, rc, &call)
			if err != nil {
				return react.ErrorResult(err.Error()), nil
			}
			if dec.Action == react.HookDeny {
				reason := dec.Reason
				if reason == "" {
					reason = fmt.Sprintf("tool %q denied by pre_tool hook", entry.Name)
				}
				return react.ErrorResult(reason), nil
			}
		}

		sid := ""
		if rc != nil {
			sid = rc.SessionID
		}
		slog.InfoContext(ctx, "codemode invoke tool", "session_id", sid, "tool", entry.Name, "args", string(args))
		res, err := entry.Tool.Call(ctx, args)
		if err != nil {
			slog.ErrorContext(ctx, "codemode tool failure", "session_id", sid, "tool", entry.Name, "error", err)
			return res, err
		}
		if res.IsError {
			slog.ErrorContext(ctx, "codemode tool error", "session_id", sid, "tool", entry.Name, "error", res.Text())
		}

		// 4. Run deterministic post_tool user command hooks.
		if userHooks.AfterTool != nil {
			_ = userHooks.AfterTool(ctx, rc, call, &res)
		}
		return res, nil
	}

	var llmCaller codemode.LLMCaller
	if cmCfg.LLMEnabled() && router != nil {
		llmCaller = func(ctx context.Context, prompt string, opts codemode.LLMOptions) (string, error) {
			profile := strings.TrimSpace(opts.Profile)
			if profile != "" {
				if !router.HasProfile(profile) {
					return "", fmt.Errorf("unknown profile %q", profile)
				}
			} else {
				if rc := react.RunContextFrom(ctx); rc != nil {
					if p, ok := rc.Get(contextKeyProfile); ok {
						if ps, ok := p.(string); ok && ps != "" {
							profile = ps
						}
					}
				}
				if profile == "" {
					profile = defaultProfile
				}
			}
			req := react.Request{
				Model:     profile,
				System:    opts.System,
				Messages:  []react.Message{react.UserText(prompt)},
				MaxTokens: opts.MaxTokens,
			}
			resp, err := router.Generate(ctx, &req)
			if err != nil {
				return "", err
			}
			if resp == nil {
				return "", nil
			}
			return resp.Message.Text(), nil
		}
	}

	return codemode.NewRuntime(codemode.Options{
		Catalog:   cat,
		Config:    cmCfg,
		Store:     cmStore,
		Invoker:   invoker,
		LLMCaller: llmCaller,
		AgentName: agentName,
	})
}
