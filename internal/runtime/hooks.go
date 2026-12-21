package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/tools/cron"
	"github.com/gosolu/react"
)

const defaultCommandHookTimeout = 10 * time.Second

type hookEventPayload struct {
	Event     string          `json:"event"`
	SessionID string          `json:"session_id,omitempty"`
	RunID     string          `json:"run_id,omitempty"`
	Agent     string          `json:"agent,omitempty"`
	Workspace string          `json:"workspace,omitempty"`
	Channel   string          `json:"channel,omitempty"`
	Prompt    string          `json:"prompt,omitempty"`
	ToolName  string          `json:"tool_name,omitempty"`
	ToolArgs  json.RawMessage `json:"tool_args,omitempty"`
	ToolOut   string          `json:"tool_output,omitempty"`
	ToolError bool            `json:"tool_is_error,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// UserCommandHooks builds a react.Hooks value backed by deterministic shell commands
// configured under [hooks] in config.toml.
//
// Exit code semantics (modeled on Claude Code hooks):
//   - 0: allow / continue; non-empty stdout on before_prompt or post_tool is injected
//     as a durable <system-reminder> via rc.AddContext.
//   - 2: deterministically block the prompt or tool call (HookDeny) with stderr/stdout
//     returned as the denial reason.
//   - other non-zero: log warning and fail-open so transient script bugs do not wedge runs.
func UserCommandHooks(cfg config.HooksConfig) react.Hooks {
	var h react.Hooks
	if len(cfg.BeforePrompt) > 0 {
		hooks := cfg.BeforePrompt
		h.BeforePrompt = func(ctx context.Context, rc *react.RunContext, prompt string) (react.HookPromptDecision, error) {
			payload := baseHookPayload("before_prompt", rc)
			payload.Prompt = prompt
			for _, hk := range hooks {
				if strings.TrimSpace(hk.Command) == "" {
					continue
				}
				code, stdout, stderr, err := runCommandHook(ctx, hk, payload)
				if err != nil && code != 2 {
					slog.WarnContext(ctx, "before_prompt hook failed (fail-open)", "command", hk.Command, "exit_code", code, "error", err, "stderr", stderr)
					continue
				}
				if code == 2 {
					reason := firstNonEmpty(stderr, stdout, "blocked by before_prompt hook")
					return react.HookPromptDecision{Action: react.HookDeny, Reason: reason}, nil
				}
				if out := strings.TrimSpace(stdout); out != "" && rc != nil {
					rc.AddContext(out)
				}
			}
			return react.HookPromptDecision{Action: react.HookContinue}, nil
		}
	}

	if len(cfg.PreTool) > 0 {
		hooks := cfg.PreTool
		h.BeforeTool = func(ctx context.Context, rc *react.RunContext, call *react.ToolCall) (react.HookDecision, error) {
			payload := baseHookPayload("pre_tool", rc)
			payload.ToolName = call.Name
			payload.ToolArgs = call.Arguments
			for _, hk := range hooks {
				if strings.TrimSpace(hk.Command) == "" || !matchHookTool(hk.Matcher, call.Name) {
					continue
				}
				code, stdout, stderr, err := runCommandHook(ctx, hk, payload)
				if err != nil && code != 2 {
					slog.WarnContext(ctx, "pre_tool hook failed (fail-open)", "tool", call.Name, "command", hk.Command, "exit_code", code, "error", err, "stderr", stderr)
					continue
				}
				if code == 2 {
					reason := firstNonEmpty(stderr, stdout, fmt.Sprintf("tool %q blocked by pre_tool hook", call.Name))
					return react.HookDecision{Action: react.HookDeny, Reason: reason}, nil
				}
			}
			return react.HookDecision{Action: react.HookContinue}, nil
		}
	}

	if len(cfg.PostTool) > 0 {
		hooks := cfg.PostTool
		h.AfterTool = func(ctx context.Context, rc *react.RunContext, call react.ToolCall, res *react.ToolResult) error {
			payload := baseHookPayload("post_tool", rc)
			payload.ToolName = call.Name
			payload.ToolArgs = call.Arguments
			if res != nil {
				payload.ToolOut = res.Text()
				payload.ToolError = res.IsError
			}
			for _, hk := range hooks {
				if strings.TrimSpace(hk.Command) == "" || !matchHookTool(hk.Matcher, call.Name) {
					continue
				}
				code, stdout, stderr, err := runCommandHook(ctx, hk, payload)
				if err != nil && code != 2 {
					slog.WarnContext(ctx, "post_tool hook failed (fail-open)", "tool", call.Name, "command", hk.Command, "exit_code", code, "error", err, "stderr", stderr)
					continue
				}
				if code == 2 {
					msg := firstNonEmpty(stderr, stdout, fmt.Sprintf("post_tool hook flagged issue after %s", call.Name))
					if rc != nil {
						rc.AddContext("[Hook feedback after " + call.Name + "]\n" + msg)
					}
					continue
				}
				if out := strings.TrimSpace(stdout); out != "" && rc != nil {
					rc.AddContext(out)
				}
			}
			return nil
		}
	}

	if len(cfg.OnRunEnd) > 0 {
		hooks := cfg.OnRunEnd
		h.OnRunEnd = func(ctx context.Context, rc *react.RunContext, runErr error) {
			payload := baseHookPayload("on_run_end", rc)
			if runErr != nil {
				payload.Error = runErr.Error()
			}
			for _, hk := range hooks {
				if strings.TrimSpace(hk.Command) == "" {
					continue
				}
				code, _, stderr, err := runCommandHook(context.WithoutCancel(ctx), hk, payload)
				if err != nil {
					slog.WarnContext(ctx, "on_run_end hook failed", "command", hk.Command, "exit_code", code, "error", err, "stderr", stderr)
				}
			}
		}
	}

	return h
}

func baseHookPayload(event string, rc *react.RunContext) hookEventPayload {
	p := hookEventPayload{Event: event}
	if rc == nil {
		return p
	}
	p.SessionID = rc.SessionID
	p.RunID = rc.RunID
	p.Agent = rc.AgentName
	if ws, ok := rc.Get(cron.ContextKeyWorkspace); ok {
		p.Workspace, _ = ws.(string)
	}
	if ch, ok := rc.Get(cron.ContextKeyChannel); ok {
		p.Channel, _ = ch.(string)
	}
	return p
}

// matchHookTool checks whether toolName matches matcher (empty or "*" matches all;
// supports pipe-separated path.Match glob patterns such as "edit_file|write_file" or "web_*").
func matchHookTool(matcher, toolName string) bool {
	m := strings.TrimSpace(matcher)
	if m == "" || m == "*" {
		return true
	}
	for _, pat := range strings.Split(m, "|") {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if ok, err := path.Match(pat, toolName); err == nil && ok {
			return true
		}
	}
	return false
}

func runCommandHook(ctx context.Context, hk config.CommandHookConfig, payload hookEventPayload) (int, string, string, error) {
	timeout := defaultCommandHookTimeout
	if hk.TimeoutSeconds > 0 {
		timeout = time.Duration(hk.TimeoutSeconds) * time.Second
	}
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shell := "bash"
	if _, err := exec.LookPath("bash"); err != nil {
		shell = "sh"
	}
	cmd := exec.CommandContext(hctx, shell, "-c", hk.Command)
	if payload.Workspace != "" {
		if fi, err := os.Stat(payload.Workspace); err == nil && fi.IsDir() {
			cmd.Dir = payload.Workspace
		}
	}

	raw, _ := json.Marshal(payload)
	cmd.Stdin = bytes.NewReader(raw)

	env := append(os.Environ(),
		"CLAPBOT_HOOK_EVENT="+payload.Event,
		"CLAPBOT_SESSION_ID="+payload.SessionID,
		"CLAPBOT_WORKSPACE="+payload.Workspace,
		"CLAPBOT_CHANNEL="+payload.Channel,
		"CLAPBOT_TOOL_NAME="+payload.ToolName,
	)
	cmd.Env = env

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return exitCode, strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String()), err
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
