package codemode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

// Options configures a Code Mode Runtime.
type Options struct {
	Catalog   *Catalog
	Config    config.CodeModeConfig
	Store     Store
	Invoker   ToolInvoker
	LLMCaller LLMCaller
	AgentName string
}

// Runtime coordinates the Code Mode catalog, sandbox executor, audit store,
// saved snippets, and session-scoped stash.
type Runtime struct {
	catalog   *Catalog
	cfg       config.CodeModeConfig
	store     Store
	invoker   ToolInvoker
	llm       LLMCaller
	agentName string
}

// NewRuntime creates a new Code Mode Runtime.
func NewRuntime(opts Options) *Runtime {
	st := opts.Store
	if st == nil {
		st = NewMemoryStore()
	}
	cat := opts.Catalog
	if cat == nil {
		cat = NewCatalog(nil, nil)
	}
	return &Runtime{
		catalog:   cat,
		cfg:       opts.Config,
		store:     st,
		invoker:   opts.Invoker,
		llm:       opts.LLMCaller,
		agentName: opts.AgentName,
	}
}

// Catalog returns the runtime's tool catalog.
func (r *Runtime) Catalog() *Catalog { return r.catalog }

// Config returns the runtime's CodeModeConfig.
func (r *Runtime) Config() config.CodeModeConfig { return r.cfg }

// Execute runs JavaScript code inside a fresh isolated sandbox, persisting the
// execution audit log and pruning older terminal executions.
func (r *Runtime) Execute(ctx context.Context, code string, input any) ExecResult {
	execID := newExecutionID()
	sessionID := "default"
	if rc := react.RunContextFrom(ctx); rc != nil && strings.TrimSpace(rc.SessionID) != "" {
		sessionID = rc.SessionID
	}

	now := time.Now().UTC()
	_ = r.store.CreateCodeModeExecution(ctx, store.CodeModeExecution{
		ID:        execID,
		SessionID: sessionID,
		AgentName: r.agentName,
		Code:      code,
		Status:    "running",
		CreatedAt: now,
	})

	sb := &sandbox{
		catalog: r.catalog,
		cfg:     r.cfg,
		store:   r.store,
		invoker: r.invoker,
		llm:     r.llm,
	}
	res := sb.run(ctx, execID, sessionID, code, input)

	finished := time.Now().UTC()
	_ = r.store.FinishCodeModeExecution(context.WithoutCancel(ctx), store.CodeModeExecution{
		ID:         execID,
		Status:     res.Status,
		ResultJSON: res.ResultJSON,
		Logs:       res.Logs,
		ErrorText:  res.Error,
		CallCount:  res.CallCount,
		DurationMs: res.Duration.Milliseconds(),
		FinishedAt: &finished,
	})
	_ = r.store.PruneCodeModeExecutions(context.WithoutCancel(ctx), r.cfg.EffectiveMaxExecutions())
	return res
}

// ListExecutions lists recent Code Mode executions (all sessions when sessionID is empty).
func (r *Runtime) ListExecutions(ctx context.Context, sessionID string, limit int) ([]store.CodeModeExecution, error) {
	return r.store.ListCodeModeExecutions(ctx, sessionID, limit)
}

// GetExecution returns an execution record and its ordered nested call log.
func (r *Runtime) GetExecution(ctx context.Context, id string) (*store.CodeModeExecution, error) {
	return r.store.GetCodeModeExecution(ctx, id)
}

// ListSnippets returns all saved reusable snippets sorted by name.
func (r *Runtime) ListSnippets(ctx context.Context) ([]store.CodeModeSnippet, error) {
	return r.store.ListCodeModeSnippets(ctx)
}

// SaveSnippet promotes a recorded execution into a named reusable snippet.
func (r *Runtime) SaveSnippet(ctx context.Context, name, executionID, description string) (*store.CodeModeSnippet, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("snippet name cannot be empty")
	}
	exec, err := r.store.GetCodeModeExecution(ctx, strings.TrimSpace(executionID))
	if err != nil {
		return nil, err
	}
	if exec == nil {
		return nil, fmt.Errorf("execution %q not found", executionID)
	}
	if exec.Status != "completed" {
		return nil, fmt.Errorf("execution %q has status %q (only completed executions can be saved as snippets)", executionID, exec.Status)
	}
	snip := store.CodeModeSnippet{
		Name:              name,
		Description:       strings.TrimSpace(description),
		Code:              exec.Code,
		SourceExecutionID: exec.ID,
	}
	if err := r.store.SaveCodeModeSnippet(ctx, snip); err != nil {
		return nil, err
	}
	return r.store.GetCodeModeSnippet(ctx, name)
}

// DeleteSnippet deletes a saved snippet by name.
func (r *Runtime) DeleteSnippet(ctx context.Context, name string) (bool, error) {
	return r.store.DeleteCodeModeSnippet(ctx, name)
}

// ListStashKeys returns the keys stored in sessionID's persistent stash.
func (r *Runtime) ListStashKeys(ctx context.Context, sessionID string) ([]string, error) {
	return r.store.ListCodeModeStashKeys(ctx, sessionID)
}

// ClearStash clears all stash entries for sessionID.
func (r *Runtime) ClearStash(ctx context.Context, sessionID string) error {
	return r.store.ClearCodeModeStash(ctx, sessionID)
}

func newExecutionID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("cm_%s_%s", time.Now().Format("0102"), hex.EncodeToString(b[:]))
}
