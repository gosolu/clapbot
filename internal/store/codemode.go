package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CodeModeExecution represents an audited JavaScript execution in Code Mode.
type CodeModeExecution struct {
	ID         string         `json:"id"`
	SessionID  string         `json:"session_id"`
	AgentName  string         `json:"agent_name"`
	Code       string         `json:"code"`
	Status     string         `json:"status"` // "running" | "completed" | "error"
	ResultJSON string         `json:"result_json,omitempty"`
	Logs       []string       `json:"logs,omitempty"`
	ErrorText  string         `json:"error_text,omitempty"`
	CallCount  int            `json:"call_count"`
	DurationMs int64          `json:"duration_ms"`
	CreatedAt  time.Time      `json:"created_at"`
	FinishedAt *time.Time     `json:"finished_at,omitempty"`
	Calls      []CodeModeCall `json:"calls,omitempty"`
}

// CodeModeCall records a single nested tool, step, snippet, or llm call inside a Code Mode execution.
type CodeModeCall struct {
	ID            int64     `json:"id,omitempty"`
	ExecutionID   string    `json:"execution_id"`
	Seq           int       `json:"seq"`
	Kind          string    `json:"kind"` // "tool" | "step" | "snippet" | "llm"
	Target        string    `json:"target"`
	ArgsJSON      string    `json:"args_json,omitempty"`
	Status        string    `json:"status"` // "ok" | "error"
	ResultPreview string    `json:"result_preview,omitempty"`
	ErrorText     string    `json:"error_text,omitempty"`
	DurationMs    int64     `json:"duration_ms"`
	CreatedAt     time.Time `json:"created_at"`
}

// CodeModeSnippet is a saved reusable JavaScript program promoted from an execution.
type CodeModeSnippet struct {
	Name              string    `json:"name"`
	Description       string    `json:"description"`
	Code              string    `json:"code"`
	SourceExecutionID string    `json:"source_execution_id,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// CreateCodeModeExecution inserts a new running execution record.
func (s *SQLiteStore) CreateCodeModeExecution(ctx context.Context, exec CodeModeExecution) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if exec.CreatedAt.IsZero() {
		exec.CreatedAt = time.Now().UTC()
	}
	if exec.Status == "" {
		exec.Status = "running"
	}
	logsBytes, _ := json.Marshal(exec.Logs)
	if len(logsBytes) == 0 || string(logsBytes) == "null" {
		logsBytes = []byte("[]")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO cm_executions (id, session_id, agent_name, code, status, result_json, logs_json, error_text, call_count, duration_ms, created_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		exec.ID, exec.SessionID, exec.AgentName, exec.Code, exec.Status, exec.ResultJSON,
		string(logsBytes), exec.ErrorText, exec.CallCount, exec.DurationMs, exec.CreatedAt.UTC(), exec.FinishedAt,
	)
	return err
}

// FinishCodeModeExecution updates an execution record with its terminal status and output.
func (s *SQLiteStore) FinishCodeModeExecution(ctx context.Context, exec CodeModeExecution) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	finishedAt := time.Now().UTC()
	if exec.FinishedAt != nil {
		finishedAt = exec.FinishedAt.UTC()
	}
	logsBytes, _ := json.Marshal(exec.Logs)
	if len(logsBytes) == 0 || string(logsBytes) == "null" {
		logsBytes = []byte("[]")
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE cm_executions
		 SET status = ?, result_json = ?, logs_json = ?, error_text = ?, call_count = ?, duration_ms = ?, finished_at = ?
		 WHERE id = ?`,
		exec.Status, exec.ResultJSON, string(logsBytes), exec.ErrorText, exec.CallCount, exec.DurationMs, finishedAt, exec.ID,
	)
	return err
}

// PruneCodeModeExecutions removes terminal executions older than the newest maxKeep rows.
func (s *SQLiteStore) PruneCodeModeExecutions(ctx context.Context, maxKeep int) error {
	if maxKeep <= 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM cm_executions
		 WHERE status != 'running'
		 ORDER BY created_at DESC, rowid DESC
		 LIMIT -1 OFFSET ?`,
		maxKeep,
	)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return tx.Commit()
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM cm_calls WHERE execution_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM cm_executions WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecordCodeModeCall appends a nested call audit row for an execution.
func (s *SQLiteStore) RecordCodeModeCall(ctx context.Context, call CodeModeCall) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if call.CreatedAt.IsZero() {
		call.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO cm_calls (execution_id, seq, kind, target, args_json, status, result_preview, error_text, duration_ms, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		call.ExecutionID, call.Seq, call.Kind, call.Target, call.ArgsJSON,
		call.Status, call.ResultPreview, call.ErrorText, call.DurationMs, call.CreatedAt.UTC(),
	)
	return err
}

// GetCodeModeExecution returns an execution record along with its ordered call log.
func (s *SQLiteStore) GetCodeModeExecution(ctx context.Context, id string) (*CodeModeExecution, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, session_id, agent_name, code, status, result_json, logs_json, error_text, call_count, duration_ms, created_at, finished_at
		 FROM cm_executions WHERE id = ?`,
		id,
	)
	exec, err := scanCodeModeExecution(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, execution_id, seq, kind, target, args_json, status, result_preview, error_text, duration_ms, created_at
		 FROM cm_calls WHERE execution_id = ? ORDER BY seq ASC, id ASC`,
		id,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var c CodeModeCall
		if err := rows.Scan(&c.ID, &c.ExecutionID, &c.Seq, &c.Kind, &c.Target, &c.ArgsJSON, &c.Status, &c.ResultPreview, &c.ErrorText, &c.DurationMs, &c.CreatedAt); err != nil {
			return nil, err
		}
		exec.Calls = append(exec.Calls, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return exec, nil
}

// ListCodeModeExecutions returns recent Code Mode executions (across all sessions when sessionID is empty).
func (s *SQLiteStore) ListCodeModeExecutions(ctx context.Context, sessionID string, limit int) ([]CodeModeExecution, error) {
	if limit <= 0 {
		limit = 20
	}
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(sessionID) != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, session_id, agent_name, code, status, result_json, logs_json, error_text, call_count, duration_ms, created_at, finished_at
			 FROM cm_executions WHERE session_id = ?
			 ORDER BY created_at DESC, rowid DESC LIMIT ?`,
			sessionID, limit,
		)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, session_id, agent_name, code, status, result_json, logs_json, error_text, call_count, duration_ms, created_at, finished_at
			 FROM cm_executions
			 ORDER BY created_at DESC, rowid DESC LIMIT ?`,
			limit,
		)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []CodeModeExecution
	for rows.Next() {
		exec, err := scanCodeModeExecution(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *exec)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanCodeModeExecution(rs rowScanner) (*CodeModeExecution, error) {
	var e CodeModeExecution
	var logsJSON string
	var finished sql.NullTime
	if err := rs.Scan(&e.ID, &e.SessionID, &e.AgentName, &e.Code, &e.Status, &e.ResultJSON, &logsJSON, &e.ErrorText, &e.CallCount, &e.DurationMs, &e.CreatedAt, &finished); err != nil {
		return nil, err
	}
	if finished.Valid {
		t := finished.Time
		e.FinishedAt = &t
	}
	if logsJSON != "" && logsJSON != "[]" {
		_ = json.Unmarshal([]byte(logsJSON), &e.Logs)
	}
	return &e, nil
}

// SaveCodeModeSnippet inserts or updates a named snippet.
func (s *SQLiteStore) SaveCodeModeSnippet(ctx context.Context, snip CodeModeSnippet) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	name := strings.TrimSpace(snip.Name)
	if name == "" {
		return fmt.Errorf("snippet name cannot be empty")
	}
	now := time.Now().UTC()
	created := snip.CreatedAt
	if created.IsZero() {
		created = now
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO cm_snippets (name, description, code, source_execution_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
		   description = excluded.description,
		   code = excluded.code,
		   source_execution_id = excluded.source_execution_id,
		   updated_at = excluded.updated_at`,
		name, snip.Description, snip.Code, snip.SourceExecutionID, created.UTC(), now,
	)
	return err
}

// GetCodeModeSnippet retrieves a snippet by name (nil if not found).
func (s *SQLiteStore) GetCodeModeSnippet(ctx context.Context, name string) (*CodeModeSnippet, error) {
	var snip CodeModeSnippet
	err := s.db.QueryRowContext(ctx,
		`SELECT name, description, code, source_execution_id, created_at, updated_at
		 FROM cm_snippets WHERE name = ?`,
		strings.TrimSpace(name),
	).Scan(&snip.Name, &snip.Description, &snip.Code, &snip.SourceExecutionID, &snip.CreatedAt, &snip.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &snip, nil
}

// ListCodeModeSnippets returns all saved snippets sorted by name.
func (s *SQLiteStore) ListCodeModeSnippets(ctx context.Context) ([]CodeModeSnippet, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, description, code, source_execution_id, created_at, updated_at
		 FROM cm_snippets ORDER BY name ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []CodeModeSnippet
	for rows.Next() {
		var snip CodeModeSnippet
		if err := rows.Scan(&snip.Name, &snip.Description, &snip.Code, &snip.SourceExecutionID, &snip.CreatedAt, &snip.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, snip)
	}
	return out, rows.Err()
}

// DeleteCodeModeSnippet deletes a saved snippet by name. Returns true if a row was deleted.
func (s *SQLiteStore) DeleteCodeModeSnippet(ctx context.Context, name string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.db.ExecContext(ctx, `DELETE FROM cm_snippets WHERE name = ?`, strings.TrimSpace(name))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetCodeModeStash upserts a JSON-serialized stash value for (sessionID, key).
func (s *SQLiteStore) SetCodeModeStash(ctx context.Context, sessionID, key, valueJSON string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO cm_stash (session_id, key, value_json, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(session_id, key) DO UPDATE SET
		   value_json = excluded.value_json,
		   updated_at = excluded.updated_at`,
		sessionID, key, valueJSON, time.Now().UTC(),
	)
	return err
}

// GetCodeModeStash fetches a JSON-serialized stash value for (sessionID, key).
func (s *SQLiteStore) GetCodeModeStash(ctx context.Context, sessionID, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx,
		`SELECT value_json FROM cm_stash WHERE session_id = ? AND key = ?`,
		sessionID, key,
	).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// DeleteCodeModeStash removes a single key from a session's stash.
func (s *SQLiteStore) DeleteCodeModeStash(ctx context.Context, sessionID, key string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.db.ExecContext(ctx, `DELETE FROM cm_stash WHERE session_id = ? AND key = ?`, sessionID, key)
	return err
}

// ListCodeModeStashKeys lists all stash keys stored for sessionID in sorted order.
func (s *SQLiteStore) ListCodeModeStashKeys(ctx context.Context, sessionID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT key FROM cm_stash WHERE session_id = ? ORDER BY key ASC`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// ClearCodeModeStash removes all stash entries for sessionID.
func (s *SQLiteStore) ClearCodeModeStash(ctx context.Context, sessionID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.db.ExecContext(ctx, `DELETE FROM cm_stash WHERE session_id = ?`, sessionID)
	return err
}
