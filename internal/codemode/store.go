// Package codemode implements an in-process, sandboxed JavaScript execution
// environment (powered by pure-Go dop251/goja) for discovering, describing, and
// composing Clapbot and MCP tools with BM25 search, TypeScript schema views,
// session-scoped persistent stash, audited executions, and reusable snippets.
package codemode

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gosolu/clapbot/internal/store"
)

// Store defines the persistence operations required by Runtime for execution
// audit logs, reusable snippets, and session-scoped stash data.
type Store interface {
	CreateCodeModeExecution(ctx context.Context, exec store.CodeModeExecution) error
	FinishCodeModeExecution(ctx context.Context, exec store.CodeModeExecution) error
	PruneCodeModeExecutions(ctx context.Context, maxKeep int) error
	RecordCodeModeCall(ctx context.Context, call store.CodeModeCall) error
	GetCodeModeExecution(ctx context.Context, id string) (*store.CodeModeExecution, error)
	ListCodeModeExecutions(ctx context.Context, sessionID string, limit int) ([]store.CodeModeExecution, error)

	SaveCodeModeSnippet(ctx context.Context, snip store.CodeModeSnippet) error
	GetCodeModeSnippet(ctx context.Context, name string) (*store.CodeModeSnippet, error)
	ListCodeModeSnippets(ctx context.Context) ([]store.CodeModeSnippet, error)
	DeleteCodeModeSnippet(ctx context.Context, name string) (bool, error)

	SetCodeModeStash(ctx context.Context, sessionID, key, valueJSON string) error
	GetCodeModeStash(ctx context.Context, sessionID, key string) (string, bool, error)
	DeleteCodeModeStash(ctx context.Context, sessionID, key string) error
	ListCodeModeStashKeys(ctx context.Context, sessionID string) ([]string, error)
	ClearCodeModeStash(ctx context.Context, sessionID string) error
}

// NewMemoryStore creates an in-memory Store suitable for unit tests and ephemeral runs.
func NewMemoryStore() Store {
	return &memoryStore{
		executions: map[string]*store.CodeModeExecution{},
		snippets:   map[string]store.CodeModeSnippet{},
		stash:      map[string]map[string]string{},
	}
}

type memoryStore struct {
	mu         sync.RWMutex
	executions map[string]*store.CodeModeExecution
	order      []string
	snippets   map[string]store.CodeModeSnippet
	stash      map[string]map[string]string
}

func (m *memoryStore) CreateCodeModeExecution(_ context.Context, exec store.CodeModeExecution) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if exec.CreatedAt.IsZero() {
		exec.CreatedAt = time.Now().UTC()
	}
	if exec.Status == "" {
		exec.Status = "running"
	}
	cp := exec
	cp.Logs = slices.Clone(exec.Logs)
	m.executions[exec.ID] = &cp
	m.order = append(m.order, exec.ID)
	return nil
}

func (m *memoryStore) FinishCodeModeExecution(_ context.Context, exec store.CodeModeExecution) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.executions[exec.ID]
	if !ok {
		return nil
	}
	now := time.Now().UTC()
	if exec.FinishedAt != nil {
		t := exec.FinishedAt.UTC()
		cur.FinishedAt = &t
	} else {
		cur.FinishedAt = &now
	}
	cur.Status = exec.Status
	cur.ResultJSON = exec.ResultJSON
	cur.Logs = slices.Clone(exec.Logs)
	cur.ErrorText = exec.ErrorText
	cur.CallCount = exec.CallCount
	cur.DurationMs = exec.DurationMs
	return nil
}

func (m *memoryStore) PruneCodeModeExecutions(_ context.Context, maxKeep int) error {
	if maxKeep <= 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	keptTerminal := 0
	var newOrder []string
	for i := len(m.order) - 1; i >= 0; i-- {
		id := m.order[i]
		e := m.executions[id]
		if e == nil {
			continue
		}
		if e.Status == "running" {
			newOrder = append(newOrder, id)
			continue
		}
		if keptTerminal < maxKeep {
			keptTerminal++
			newOrder = append(newOrder, id)
		} else {
			delete(m.executions, id)
		}
	}
	slices.Reverse(newOrder)
	m.order = newOrder
	return nil
}

func (m *memoryStore) RecordCodeModeCall(_ context.Context, call store.CodeModeCall) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.executions[call.ExecutionID]
	if !ok {
		return nil
	}
	if call.CreatedAt.IsZero() {
		call.CreatedAt = time.Now().UTC()
	}
	call.ID = int64(len(e.Calls) + 1)
	e.Calls = append(e.Calls, call)
	return nil
}

func (m *memoryStore) GetCodeModeExecution(_ context.Context, id string) (*store.CodeModeExecution, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.executions[id]
	if !ok {
		return nil, nil
	}
	cp := *e
	cp.Logs = slices.Clone(e.Logs)
	cp.Calls = slices.Clone(e.Calls)
	return &cp, nil
}

func (m *memoryStore) ListCodeModeExecutions(_ context.Context, sessionID string, limit int) ([]store.CodeModeExecution, error) {
	if limit <= 0 {
		limit = 20
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []store.CodeModeExecution
	for i := len(m.order) - 1; i >= 0 && len(out) < limit; i-- {
		e := m.executions[m.order[i]]
		if e == nil {
			continue
		}
		if sessionID != "" && e.SessionID != sessionID {
			continue
		}
		cp := *e
		cp.Logs = slices.Clone(e.Logs)
		cp.Calls = nil
		out = append(out, cp)
	}
	return out, nil
}

func (m *memoryStore) SaveCodeModeSnippet(_ context.Context, snip store.CodeModeSnippet) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	name := strings.TrimSpace(snip.Name)
	if name == "" {
		return fmt.Errorf("snippet name cannot be empty")
	}
	now := time.Now().UTC()
	if prev, ok := m.snippets[name]; ok {
		snip.CreatedAt = prev.CreatedAt
	} else if snip.CreatedAt.IsZero() {
		snip.CreatedAt = now
	}
	snip.Name = name
	snip.UpdatedAt = now
	m.snippets[name] = snip
	return nil
}

func (m *memoryStore) GetCodeModeSnippet(_ context.Context, name string) (*store.CodeModeSnippet, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.snippets[strings.TrimSpace(name)]
	if !ok {
		return nil, nil
	}
	cp := s
	return &cp, nil
}

func (m *memoryStore) ListCodeModeSnippets(_ context.Context) ([]store.CodeModeSnippet, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]store.CodeModeSnippet, 0, len(m.snippets))
	for _, s := range m.snippets {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b store.CodeModeSnippet) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (m *memoryStore) DeleteCodeModeSnippet(_ context.Context, name string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.TrimSpace(name)
	if _, ok := m.snippets[key]; !ok {
		return false, nil
	}
	delete(m.snippets, key)
	return true, nil
}

func (m *memoryStore) SetCodeModeStash(_ context.Context, sessionID, key, valueJSON string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stash[sessionID] == nil {
		m.stash[sessionID] = map[string]string{}
	}
	m.stash[sessionID][key] = valueJSON
	return nil
}

func (m *memoryStore) GetCodeModeStash(_ context.Context, sessionID, key string) (string, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sess := m.stash[sessionID]
	if sess == nil {
		return "", false, nil
	}
	v, ok := sess[key]
	return v, ok, nil
}

func (m *memoryStore) DeleteCodeModeStash(_ context.Context, sessionID, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sess := m.stash[sessionID]; sess != nil {
		delete(sess, key)
	}
	return nil
}

func (m *memoryStore) ListCodeModeStashKeys(_ context.Context, sessionID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sess := m.stash[sessionID]
	if sess == nil {
		return nil, nil
	}
	keys := make([]string, 0, len(sess))
	for k := range sess {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, nil
}

func (m *memoryStore) ClearCodeModeStash(_ context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.stash, sessionID)
	return nil
}
