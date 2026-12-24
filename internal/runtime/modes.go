package runtime

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

func effectiveTurnMode(sessionMode, overrideMode string) string {
	m := strings.ToLower(strings.TrimSpace(overrideMode))
	if m == "" {
		m = strings.ToLower(strings.TrimSpace(sessionMode))
	}
	if m == store.SessionModePlan {
		return store.SessionModePlan
	}
	return store.SessionModeNormal
}

func isPlanModeActive(ctx context.Context, rc *react.RunContext) bool {
	if rc == nil {
		rc = react.RunContextFrom(ctx)
	}
	if rc == nil {
		return false
	}
	if v, ok := rc.Get(contextKeySessionMode); ok {
		if s, ok := v.(string); ok {
			return strings.EqualFold(strings.TrimSpace(s), store.SessionModePlan)
		}
	}
	return false
}

func isToolAllowedInPlanMode(toolName string, spec react.ToolSpec, specKnown bool, readOnlySubagents map[string]bool) bool {
	switch toolName {
	case "activate_skill", "read_skill_file", "code_execute":
		return true
	}
	if readOnlySubagents[toolName] {
		return true
	}
	if specKnown {
		return spec.Annotations.ReadOnly && !spec.Annotations.Destructive
	}
	return false
}

func wrapPlanModePermissionPolicy(base react.PermissionPolicy, readOnlySubagents map[string]bool) react.PermissionPolicy {
	return react.PermissionPolicyFunc(func(ctx context.Context, spec react.ToolSpec, call react.ToolCall) react.PolicyDecision {
		if isPlanModeActive(ctx, nil) {
			if !isToolAllowedInPlanMode(call.Name, spec, true, readOnlySubagents) {
				return react.PolicyDeny
			}
		}
		if base != nil {
			return base.Check(ctx, spec, call)
		}
		return react.AllowAllPermissionPolicy().Check(ctx, spec, call)
	})
}

func allToolsReadOnly(tools []react.Tool) bool {
	if len(tools) == 0 {
		return false
	}
	for _, t := range tools {
		ann := t.Spec().Annotations
		if !ann.ReadOnly || ann.Destructive {
			return false
		}
	}
	return true
}

func readPromptFileOrFallback(promptFile, fallback string) string {
	if strings.TrimSpace(promptFile) != "" {
		if b, err := os.ReadFile(promptFile); err == nil && strings.TrimSpace(string(b)) != "" {
			return strings.TrimSpace(string(b))
		}
	}
	return strings.TrimSpace(fallback)
}

type forkPinnedSystemTool struct {
	inner react.Tool
}

func wrapForkToolWithParentSystem(t react.Tool) react.Tool {
	return forkPinnedSystemTool{inner: t}
}

func (f forkPinnedSystemTool) Spec() react.ToolSpec {
	return f.inner.Spec()
}

func (f forkPinnedSystemTool) Call(ctx context.Context, args json.RawMessage) (react.ToolResult, error) {
	if rc := react.RunContextFrom(ctx); rc != nil {
		if pinned, ok := rc.Get(contextKeyPinnedSystem); ok {
			if s, ok := pinned.(string); ok && s != "" {
				ctx = context.WithValue(ctx, forkParentPinnedSystemKey{}, s)
			}
		}
	}
	return f.inner.Call(ctx, args)
}
