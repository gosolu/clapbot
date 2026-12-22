package runtime

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gosolu/clapbot/internal/memory"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

const defaultTimeRefreshInterval = 10 * time.Minute

// PromptCoordinator enforces node-0 system prompt pinning and diff-gated / throttled
// tail <system-reminder> delivery backed by SQLiteStore so KV prefixes stay byte-identical
// across steps, turns, and process restarts.
type PromptCoordinator struct {
	store                *store.SQLiteStore
	memory               *memory.Manager
	promptFile           string
	soulFile             string
	userFile             string
	agentName            string
	fallbackPrompt       string
	skillsCatalogFunc    func() string
	skillsCatalogForFunc func(workspaceDir string) string
	timeRefreshInterval  time.Duration
	nowFunc              func() time.Time

	mu sync.Mutex
}

// PromptCoordinatorConfig configures a PromptCoordinator.
type PromptCoordinatorConfig struct {
	Store                *store.SQLiteStore
	Memory               *memory.Manager
	PromptFile           string
	SoulFile             string
	UserFile             string
	AgentName            string
	FallbackPrompt       string
	SkillsCatalogFunc    func() string
	SkillsCatalogForFunc func(workspaceDir string) string
	TimeRefreshInterval  time.Duration
	NowFunc              func() time.Time
}

// NewPromptCoordinator constructs a PromptCoordinator with safe defaults.
func NewPromptCoordinator(cfg PromptCoordinatorConfig) *PromptCoordinator {
	interval := cfg.TimeRefreshInterval
	if interval <= 0 {
		interval = defaultTimeRefreshInterval
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	return &PromptCoordinator{
		store:                cfg.Store,
		memory:               cfg.Memory,
		promptFile:           cfg.PromptFile,
		soulFile:             cfg.SoulFile,
		userFile:             cfg.UserFile,
		agentName:            cfg.AgentName,
		fallbackPrompt:       cfg.FallbackPrompt,
		skillsCatalogFunc:    cfg.SkillsCatalogFunc,
		skillsCatalogForFunc: cfg.SkillsCatalogForFunc,
		timeRefreshInterval:  interval,
		nowFunc:              nowFn,
	}
}

// SetClock overrides the clock used for throttled time reminders (useful in tests).
func (p *PromptCoordinator) SetClock(fn func() time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if fn == nil {
		p.nowFunc = time.Now
		return
	}
	p.nowFunc = fn
}

func (p *PromptCoordinator) skillsCatalog(workspaceDir string) string {
	if p.skillsCatalogForFunc != nil {
		return p.skillsCatalogForFunc(workspaceDir)
	}
	if p.skillsCatalogFunc != nil {
		return p.skillsCatalogFunc()
	}
	return ""
}

// PrepareTurn ensures sessionID has a pinned node-0 system prompt and durably
// appends a single <system-reminder> RoleUser message only when sections,
// runtime context, or the throttled clock changed.
//
// It returns the byte-identical pinned system prompt to send in req.System for
// every ReAct step of this turn.
func (p *PromptCoordinator) PrepareTurn(ctx context.Context, sessionID, workspaceDir, channel string) (string, error) {
	return p.PrepareTurnWithMode(ctx, sessionID, workspaceDir, channel, "")
}

// PrepareTurnWithMode is like PrepareTurn but also includes the active session
// execution mode (such as "plan") in the diff-gated runtime context block so
// toggling Plan Mode never invalidates the node-0 pinned system prompt.
func (p *PromptCoordinator) PrepareTurnWithMode(ctx context.Context, sessionID, workspaceDir, channel, mode string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.nowFunc()
	sections := p.memory.SnapshotSystemSections(
		p.promptFile, p.soulFile, p.userFile, workspaceDir, p.fallbackPrompt, p.skillsCatalog(workspaceDir),
	)
	runtimeText, runtimeDigest := memory.RenderRuntimeContextWithMode(p.agentName, workspaceDir, channel, sessionID, mode)

	if p.store == nil || sessionID == "" {
		return memory.RenderSections(sections), nil
	}

	state, err := p.store.GetPromptState(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("prompt coordinator: load state: %w", err)
	}

	// Case A: Fresh session, post-/reset, or post-compaction deferred rebuild.
	if state == nil || state.PinnedSystem == "" || state.NeedsRebuild {
		pinned := memory.RenderSections(sections)
		reminder := wrapSystemReminder(runtimeText, memory.RenderTimeContext(now))
		if err := p.store.Append(ctx, sessionID, react.UserText(reminder)); err != nil {
			return "", fmt.Errorf("prompt coordinator: append initial reminder: %w", err)
		}
		nextState := store.SessionPromptState{
			SessionID:      sessionID,
			PinnedSystem:   pinned,
			SectionDigests: memory.SectionDigests(sections),
			RuntimeDigest:  runtimeDigest,
			LastTimeSentAt: now.UTC(),
			NeedsRebuild:   false,
		}
		if err := p.store.SavePromptState(ctx, nextState); err != nil {
			return "", fmt.Errorf("prompt coordinator: save initial state: %w", err)
		}
		return pinned, nil
	}

	// Case B: Existing active session — keep node-0 PinnedSystem byte-identical and
	// emit only changed sections, changed runtime context, or throttled time deltas.
	var reminderBlocks []string
	sectionDelta, nextDigests := memory.DiffSections(state.SectionDigests, sections)
	if sectionDelta != "" {
		reminderBlocks = append(reminderBlocks, sectionDelta)
	}

	runtimeChanged := runtimeDigest != state.RuntimeDigest
	if runtimeChanged {
		reminderBlocks = append(reminderBlocks, runtimeText)
	}

	nextTimeSent := state.LastTimeSentAt
	timeDue := state.LastTimeSentAt.IsZero() || now.UTC().Sub(state.LastTimeSentAt.UTC()) >= p.timeRefreshInterval
	if timeDue {
		reminderBlocks = append(reminderBlocks, memory.RenderTimeContext(now))
		nextTimeSent = now.UTC()
	}

	if len(reminderBlocks) > 0 {
		reminder := wrapSystemReminder(reminderBlocks...)
		if err := p.store.Append(ctx, sessionID, react.UserText(reminder)); err != nil {
			return "", fmt.Errorf("prompt coordinator: append delta reminder: %w", err)
		}
		nextState := store.SessionPromptState{
			SessionID:      sessionID,
			PinnedSystem:   state.PinnedSystem,
			SectionDigests: nextDigests,
			RuntimeDigest:  runtimeDigest,
			LastTimeSentAt: nextTimeSent,
			NeedsRebuild:   false,
		}
		if err := p.store.SavePromptState(ctx, nextState); err != nil {
			return "", fmt.Errorf("prompt coordinator: save updated state: %w", err)
		}
	}

	return state.PinnedSystem, nil
}

// PinnedSystem returns the persisted node-0 system prompt for sessionID, or
// renders a fresh static-first snapshot if no state is persisted yet.
func (p *PromptCoordinator) PinnedSystem(ctx context.Context, sessionID, workspaceDir string) string {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.store != nil && sessionID != "" {
		if st, err := p.store.GetPromptState(ctx, sessionID); err == nil && st != nil && st.PinnedSystem != "" {
			return st.PinnedSystem
		}
	}
	sections := p.memory.SnapshotSystemSections(
		p.promptFile, p.soulFile, p.userFile, workspaceDir, p.fallbackPrompt, p.skillsCatalog(workspaceDir),
	)
	return memory.RenderSections(sections)
}

func wrapSystemReminder(blocks ...string) string {
	var nonEmpty []string
	for _, b := range blocks {
		if trimmed := strings.TrimSpace(b); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	return "<system-reminder>\n" + strings.Join(nonEmpty, "\n\n") + "\n</system-reminder>"
}
