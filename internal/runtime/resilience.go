package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/react"
)

// ResilienceOptions constructs the gosolu/react v0.2.3 resilience options from cfg
// for consistent application across main agents, subagents, superagent workers,
// and the superagent orchestrator.
func ResilienceOptions(cfg *config.Config) []react.Option {
	var rcfg config.ResilienceConfig
	if cfg != nil {
		rcfg = cfg.Resilience
	}

	opts := []react.Option{
		react.WithPrefixStabilityCallback(func(ctx context.Context, rc *react.RunContext, reason string) {
			slog.WarnContext(ctx, "kv prefix stability regression detected",
				"agent", rc.AgentName,
				"session_id", rc.SessionID,
				"run_id", rc.RunID,
				"turn", rc.Turn,
				"reason", reason,
			)
		}),
	}

	if rcfg.OverflowRecoveryEnabled() {
		opts = append(opts, react.WithOverflowRecovery(react.OverflowRecoveryConfig{
			MaxRetries:   rcfg.EffectiveOverflowMaxRetries(),
			ShrinkFactor: 0.70,
		}))
	}

	if rcfg.LoopDetectorEnabled() {
		opts = append(opts, react.WithLoopDetector(react.LoopDetectorConfig{
			MaxIdenticalCalls: rcfg.EffectiveLoopMaxIdentical(),
			MaxCycleRepeats:   rcfg.EffectiveLoopMaxCycles(),
			Action:            react.LoopActionWarn,
			MaxWarnings:       rcfg.EffectiveLoopMaxWarnings(),
		}))
	}

	if maxCont := rcfg.EffectiveAutoContinueOnLength(); maxCont > 0 {
		opts = append(opts, react.WithAutoContinueOnLength(maxCont))
	}

	if modelTimeoutSec := rcfg.EffectiveModelTimeoutSeconds(); modelTimeoutSec > 0 {
		opts = append(opts, react.WithModelTimeout(time.Duration(modelTimeoutSec)*time.Second))
	}

	if rcfg.MaxToolCalls > 0 || rcfg.MaxWallSeconds > 0 {
		opts = append(opts, react.WithBudget(react.BudgetLimits{
			MaxToolCalls: rcfg.MaxToolCalls,
			MaxWallTime:  time.Duration(rcfg.MaxWallSeconds) * time.Second,
		}))
	}

	return opts
}

// FormatRuntimeError returns a concise, user-actionable error message for known
// react v0.2.3 sentinel errors, falling back to err.Error().
func FormatRuntimeError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, react.ErrLoopDetected):
		return fmt.Sprintf("Stopped to prevent a tool loop (%v). Try refining your request or inspecting the last tool error.", err)
	case errors.Is(err, react.ErrContextOverflow):
		return fmt.Sprintf("Context window exceeded even after automatic compaction (%v). Try running /compact or /new.", err)
	case errors.Is(err, react.ErrRateLimited):
		return fmt.Sprintf("Provider rate limit reached (%v). Please retry shortly or switch profile with /model.", err)
	case errors.Is(err, react.ErrProviderOverloaded):
		return fmt.Sprintf("Provider is temporarily overloaded (%v). Please retry shortly.", err)
	default:
		return err.Error()
	}
}
