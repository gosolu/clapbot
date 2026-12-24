package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gosolu/react"
	_ "modernc.org/sqlite"
)

// SessionUsage tracks cumulative LLM token and prompt cache statistics for a session.
type SessionUsage struct {
	SessionID        string    `json:"session_id"`
	ModelCalls       int       `json:"model_calls"`
	InputTokens      int       `json:"input_tokens"`
	OutputTokens     int       `json:"output_tokens"`
	CacheReadTokens  int       `json:"cache_read_tokens"`
	CacheWriteTokens int       `json:"cache_write_tokens"`
	Provider         string    `json:"provider,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// SessionPromptState persists the pinned node-0 system prompt and committed
// section/runtime/time digests for a session so KV prefix stability survives restarts.
type SessionPromptState struct {
	SessionID      string            `json:"session_id"`
	PinnedSystem   string            `json:"pinned_system"`
	SectionDigests map[string]string `json:"section_digests"`
	RuntimeDigest  string            `json:"runtime_digest"`
	LastTimeSentAt time.Time         `json:"last_time_sent_at"`
	NeedsRebuild   bool              `json:"needs_rebuild"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

const (
	SessionModeNormal = "normal"
	SessionModePlan   = "plan"
)

// Session represents metadata for a conversation session.
type Session struct {
	ID           string        `json:"id"`
	Title        string        `json:"title"`
	WorkspaceDir string        `json:"workspace_dir"`
	Profile      string        `json:"profile"`
	Mode         string        `json:"mode,omitempty"`
	MessageCount int           `json:"message_count"`
	Usage        *SessionUsage `json:"usage,omitempty"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

// Schedule represents a recurring cron job or one-shot timer persisted in SQLite.
type Schedule struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	CronExpr  string     `json:"cron_expr,omitempty"` // Standard 5-field cron expression
	RunAt     *time.Time `json:"run_at,omitempty"`    // Non-nil for one-shot timers
	Prompt    string     `json:"prompt"`
	Channel   string     `json:"channel"`    // cli | telegram | feishu
	ChatID    string     `json:"chat_id"`    // Target chat ID for delivery
	SessionID string     `json:"session_id"` // Session to run in (empty = ephemeral or bound)
	Enabled   bool       `json:"enabled"`
	CreatedAt time.Time  `json:"created_at"`
	LastRunAt *time.Time `json:"last_run_at,omitempty"`
}

// SQLiteStore implements react.Store and manages sessions, channel bindings, schedules, and search.
type SQLiteStore struct {
	db      *sql.DB
	writeMu sync.Mutex
	hasFTS5 bool
}

// Open opens or creates the SQLite store at dbPath (or ":memory:" for tests).
func Open(dbPath string) (*SQLiteStore, error) {
	dsn := dbPath
	if dbPath != ":memory:" && !strings.Contains(dbPath, "?") {
		dsn = dbPath + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite %s: %w", dbPath, err)
	}
	if dbPath == ":memory:" {
		db.SetMaxOpenConns(1)
	}
	s := &SQLiteStore{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database connection.
func (s *SQLiteStore) Close() error {
	return s.db.Close()
}

func (s *SQLiteStore) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			workspace_dir TEXT NOT NULL DEFAULT '',
			profile TEXT NOT NULL DEFAULT '',
			mode TEXT NOT NULL DEFAULT 'normal',
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS session_messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			role TEXT NOT NULL,
			text_content TEXT NOT NULL DEFAULT '',
			payload_json TEXT NOT NULL,
			created_at DATETIME NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_session_messages_sid_seq ON session_messages(session_id, seq);`,
		`CREATE TABLE IF NOT EXISTS session_prompt_state (
			session_id TEXT PRIMARY KEY,
			pinned_system TEXT NOT NULL DEFAULT '',
			section_digests_json TEXT NOT NULL DEFAULT '{}',
			runtime_digest TEXT NOT NULL DEFAULT '',
			last_time_sent_at DATETIME,
			needs_rebuild INTEGER NOT NULL DEFAULT 0,
			updated_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS session_usage (
			session_id TEXT PRIMARY KEY,
			model_calls INTEGER NOT NULL DEFAULT 0,
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens INTEGER NOT NULL DEFAULT 0,
			cache_write_tokens INTEGER NOT NULL DEFAULT 0,
			provider TEXT NOT NULL DEFAULT '',
			updated_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS channel_bindings (
			channel TEXT NOT NULL,
			chat_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			updated_at DATETIME NOT NULL,
			PRIMARY KEY (channel, chat_id)
		);`,
		`CREATE TABLE IF NOT EXISTS schedules (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			cron_expr TEXT NOT NULL DEFAULT '',
			run_at DATETIME,
			prompt TEXT NOT NULL,
			channel TEXT NOT NULL DEFAULT '',
			chat_id TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL,
			last_run_at DATETIME
		);`,
		`CREATE TABLE IF NOT EXISTS memory_entries (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			topic TEXT NOT NULL COLLATE NOCASE,
			content TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'MEMORY.md',
			updated_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS sa_triggers (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			thread TEXT NOT NULL,
			scope TEXT NOT NULL DEFAULT '',
			actor_json TEXT NOT NULL,
			addressed TEXT NOT NULL DEFAULT '',
			text_content TEXT NOT NULL DEFAULT '',
			channel_json TEXT NOT NULL,
			strength TEXT NOT NULL DEFAULT '',
			basis TEXT NOT NULL DEFAULT '',
			disposition TEXT NOT NULL,
			delivered_to TEXT NOT NULL DEFAULT '[]',
			handed_back_json TEXT NOT NULL DEFAULT '[]',
			expiries INTEGER NOT NULL DEFAULT 0,
			at DATETIME NOT NULL,
			received_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS sa_threads (
			key TEXT PRIMARY KEY,
			queue_json TEXT NOT NULL DEFAULT '[]',
			eval_id TEXT NOT NULL DEFAULT '',
			last_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS sa_evals (
			id TEXT PRIMARY KEY,
			thread TEXT NOT NULL,
			trigger_ids_json TEXT NOT NULL,
			decided_json TEXT NOT NULL DEFAULT '{}',
			policy_version TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			delivered_at DATETIME,
			deadline DATETIME
		);`,
		`CREATE TABLE IF NOT EXISTS sa_decisions (
			id TEXT PRIMARY KEY,
			eval_id TEXT NOT NULL DEFAULT '',
			thread TEXT NOT NULL,
			trigger_id TEXT NOT NULL,
			outcome TEXT NOT NULL,
			reason TEXT NOT NULL DEFAULT '',
			ticket_id TEXT NOT NULL DEFAULT '',
			would_accept INTEGER NOT NULL DEFAULT 0,
			matched_rules_json TEXT NOT NULL DEFAULT '[]',
			policy_version TEXT NOT NULL,
			at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS sa_tickets (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			title TEXT NOT NULL,
			note TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			end_reason TEXT NOT NULL DEFAULT '',
			mandate_json TEXT NOT NULL,
			decision_id TEXT NOT NULL,
			origin_trigger TEXT NOT NULL,
			origin_thread TEXT NOT NULL,
			channels_json TEXT NOT NULL,
			answer_channel_json TEXT,
			assignment_id TEXT NOT NULL DEFAULT '',
			last_report_json TEXT,
			released_by_human INTEGER NOT NULL DEFAULT 0,
			attention TEXT NOT NULL DEFAULT '',
			delivery_error TEXT NOT NULL DEFAULT '',
			acknowledged INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			ended_at DATETIME
		);`,
		`CREATE TABLE IF NOT EXISTS sa_assignments (
			id TEXT PRIMARY KEY,
			ticket_id TEXT NOT NULL,
			status TEXT NOT NULL,
			recovery INTEGER NOT NULL DEFAULT 0,
			resume INTEGER NOT NULL DEFAULT 0,
			busy INTEGER NOT NULL DEFAULT 0,
			turn_reported INTEGER NOT NULL DEFAULT 0,
			end_reason TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL,
			started_at DATETIME,
			ended_at DATETIME
		);`,
		`CREATE TABLE IF NOT EXISTS sa_subscriptions (
			ticket_id TEXT NOT NULL,
			thread TEXT NOT NULL,
			kind TEXT NOT NULL,
			created_at DATETIME NOT NULL,
			PRIMARY KEY (ticket_id, thread)
		);`,
		`CREATE TABLE IF NOT EXISTS sa_inputs (
			id TEXT PRIMARY KEY,
			ticket_id TEXT NOT NULL,
			kind TEXT NOT NULL,
			trigger_id TEXT NOT NULL DEFAULT '',
			text_content TEXT NOT NULL DEFAULT '',
			owned INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL,
			assignment_id TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS sa_effects (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			lane TEXT NOT NULL DEFAULT '',
			payload BLOB NOT NULL,
			status TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			next_at DATETIME NOT NULL,
			last_error TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS cm_executions (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL DEFAULT '',
			agent_name TEXT NOT NULL DEFAULT '',
			code TEXT NOT NULL,
			status TEXT NOT NULL,
			result_json TEXT NOT NULL DEFAULT '',
			logs_json TEXT NOT NULL DEFAULT '[]',
			error_text TEXT NOT NULL DEFAULT '',
			call_count INTEGER NOT NULL DEFAULT 0,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL,
			finished_at DATETIME
		);`,
		`CREATE INDEX IF NOT EXISTS idx_cm_executions_created_at ON cm_executions(created_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_cm_executions_session_created ON cm_executions(session_id, created_at DESC);`,
		`CREATE TABLE IF NOT EXISTS cm_calls (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			execution_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			kind TEXT NOT NULL,
			target TEXT NOT NULL,
			args_json TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			result_preview TEXT NOT NULL DEFAULT '',
			error_text TEXT NOT NULL DEFAULT '',
			duration_ms INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_cm_calls_exec_seq ON cm_calls(execution_id, seq);`,
		`CREATE TABLE IF NOT EXISTS cm_snippets (
			name TEXT PRIMARY KEY,
			description TEXT NOT NULL DEFAULT '',
			code TEXT NOT NULL,
			source_execution_id TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS cm_stash (
			session_id TEXT NOT NULL,
			key TEXT NOT NULL,
			value_json TEXT NOT NULL,
			updated_at DATETIME NOT NULL,
			PRIMARY KEY (session_id, key)
		);`,
	}

	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}

	// Idempotent column migration for existing databases created before Plan Mode.
	if _, err := s.db.Exec(`ALTER TABLE sessions ADD COLUMN mode TEXT NOT NULL DEFAULT 'normal'`); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return fmt.Errorf("store: migrate sessions.mode: %w", err)
		}
	}

	// Attempt FTS5 virtual table creation; gracefully fall back to LIKE search if unavailable.
	if _, err := s.db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS memory_fts USING fts5(topic, content, source);`); err == nil {
		s.hasFTS5 = true
	}
	return nil
}

// Load implements react.Store.
func (s *SQLiteStore) Load(ctx context.Context, sessionID string) ([]react.Message, error) {
	if sessionID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT payload_json FROM session_messages WHERE session_id = ? ORDER BY seq ASC, id ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: load session %s: %w", sessionID, err)
	}
	defer func() { _ = rows.Close() }()

	var msgs []react.Message
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var m react.Message
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, fmt.Errorf("store: unmarshal message in session %s: %w", sessionID, err)
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return msgs, nil
}

// Append implements react.Store.
func (s *SQLiteStore) Append(ctx context.Context, sessionID string, msgs ...react.Message) error {
	if sessionID == "" || len(msgs) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Ensure session row exists.
	_, err = tx.ExecContext(ctx,
		`INSERT INTO sessions (id, title, workspace_dir, profile, created_at, updated_at)
		 VALUES (?, '', '', '', ?, ?)
		 ON CONFLICT(id) DO UPDATE SET updated_at = excluded.updated_at`,
		sessionID, now, now,
	)
	if err != nil {
		return err
	}

	var maxSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(seq) FROM session_messages WHERE session_id = ?`, sessionID).Scan(&maxSeq); err != nil {
		return err
	}
	seq := int(maxSeq.Int64)

	var firstUserText string
	for _, m := range msgs {
		seq++
		cloned := m.Clone()
		b, err := json.Marshal(cloned)
		if err != nil {
			return err
		}
		txt := cloned.Text()
		if firstUserText == "" && cloned.Role == react.RoleUser && strings.TrimSpace(txt) != "" && !strings.HasPrefix(strings.TrimSpace(txt), "<system-reminder>") {
			firstUserText = strings.TrimSpace(txt)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_messages (session_id, seq, role, text_content, payload_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			sessionID, seq, string(cloned.Role), txt, string(b), now,
		); err != nil {
			return err
		}
	}

	if firstUserText != "" {
		title := firstUserText
		if idx := strings.IndexAny(title, "\r\n"); idx >= 0 {
			title = title[:idx]
		}
		runes := []rune(title)
		if len(runes) > 60 {
			title = string(runes[:60]) + "..."
		}
		_, _ = tx.ExecContext(ctx,
			`UPDATE sessions SET title = ? WHERE id = ? AND title = ''`,
			title, sessionID,
		)
	}

	return tx.Commit()
}

// Replace implements react.Store.
func (s *SQLiteStore) Replace(ctx context.Context, sessionID string, msgs []react.Message) error {
	if sessionID == "" {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO sessions (id, title, workspace_dir, profile, created_at, updated_at)
		 VALUES (?, '', '', '', ?, ?)
		 ON CONFLICT(id) DO UPDATE SET updated_at = excluded.updated_at`,
		sessionID, now, now,
	)
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM session_messages WHERE session_id = ?`, sessionID); err != nil {
		return err
	}

	for i, m := range msgs {
		cloned := m.Clone()
		b, err := json.Marshal(cloned)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_messages (session_id, seq, role, text_content, payload_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			sessionID, i+1, string(cloned.Role), cloned.Text(), string(b), now,
		); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// Delete implements react.Store.
func (s *SQLiteStore) Delete(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM session_messages WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_prompt_state WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_usage WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cm_stash WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearMessages deletes all messages and pinned prompt state in a session while keeping its metadata (workspace, profile).
func (s *SQLiteStore) ClearMessages(ctx context.Context, sessionID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin clear messages tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_messages WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("store: clear session_messages: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_prompt_state WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("store: clear session_prompt_state: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cm_stash WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("store: clear cm_stash: %w", err)
	}
	return tx.Commit()
}

// EnsureSession creates a session if it doesn't exist, or returns the existing one (filling empty defaults).
func (s *SQLiteStore) EnsureSession(ctx context.Context, sessionID, defaultWorkspace, defaultProfile string) (*Session, error) {
	s.writeMu.Lock()
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, title, workspace_dir, profile, created_at, updated_at)
		 VALUES (?, '', ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   workspace_dir = CASE WHEN sessions.workspace_dir = '' THEN excluded.workspace_dir ELSE sessions.workspace_dir END,
		   profile = CASE WHEN sessions.profile = '' THEN excluded.profile ELSE sessions.profile END`,
		sessionID, defaultWorkspace, defaultProfile, now, now,
	)
	s.writeMu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.GetSession(ctx, sessionID)
}

// GetSession retrieves session metadata by ID.
func (s *SQLiteStore) GetSession(ctx context.Context, sessionID string) (*Session, error) {
	var sess Session
	var (
		uCalls, uIn, uOut, uRead, uWrite sql.NullInt64
		uProv                            sql.NullString
		uUpdated                         sql.NullTime
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT s.id, s.title, s.workspace_dir, s.profile, s.mode, s.created_at, s.updated_at,
		        (SELECT COUNT(*) FROM session_messages m WHERE m.session_id = s.id),
		        u.model_calls, u.input_tokens, u.output_tokens, u.cache_read_tokens, u.cache_write_tokens, u.provider, u.updated_at
		 FROM sessions s
		 LEFT JOIN session_usage u ON u.session_id = s.id
		 WHERE s.id = ?`,
		sessionID,
	).Scan(&sess.ID, &sess.Title, &sess.WorkspaceDir, &sess.Profile, &sess.Mode, &sess.CreatedAt, &sess.UpdatedAt, &sess.MessageCount,
		&uCalls, &uIn, &uOut, &uRead, &uWrite, &uProv, &uUpdated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if sess.Mode == "" {
		sess.Mode = SessionModeNormal
	}
	if uCalls.Valid && uCalls.Int64 > 0 {
		sess.Usage = &SessionUsage{
			SessionID:        sess.ID,
			ModelCalls:       int(uCalls.Int64),
			InputTokens:      int(uIn.Int64),
			OutputTokens:     int(uOut.Int64),
			CacheReadTokens:  int(uRead.Int64),
			CacheWriteTokens: int(uWrite.Int64),
			Provider:         uProv.String,
			UpdatedAt:        uUpdated.Time,
		}
	}
	return &sess, nil
}

// UpdateSessionWorkspace updates the bound workspace directory for a session.
func (s *SQLiteStore) UpdateSessionWorkspace(ctx context.Context, sessionID, workspaceDir string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET workspace_dir = ?, updated_at = ? WHERE id = ?`,
		workspaceDir, time.Now().UTC(), sessionID,
	)
	return err
}

// UpdateSessionProfile updates the bound model profile for a session.
func (s *SQLiteStore) UpdateSessionProfile(ctx context.Context, sessionID, profile string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET profile = ?, updated_at = ? WHERE id = ?`,
		profile, time.Now().UTC(), sessionID,
	)
	return err
}

// UpdateSessionMode updates the execution mode ("normal" or "plan") for a session.
func (s *SQLiteStore) UpdateSessionMode(ctx context.Context, sessionID, mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != SessionModePlan {
		mode = SessionModeNormal
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET mode = ?, updated_at = ? WHERE id = ?`,
		mode, time.Now().UTC(), sessionID,
	)
	return err
}

// ListSessions lists recent sessions ordered by updated_at DESC.
func (s *SQLiteStore) ListSessions(ctx context.Context, limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.id, s.title, s.workspace_dir, s.profile, s.mode, s.created_at, s.updated_at,
		        (SELECT COUNT(*) FROM session_messages m WHERE m.session_id = s.id),
		        u.model_calls, u.input_tokens, u.output_tokens, u.cache_read_tokens, u.cache_write_tokens, u.provider, u.updated_at
		 FROM sessions s
		 LEFT JOIN session_usage u ON u.session_id = s.id
		 ORDER BY s.updated_at DESC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Session
	for rows.Next() {
		var sess Session
		var (
			uCalls, uIn, uOut, uRead, uWrite sql.NullInt64
			uProv                            sql.NullString
			uUpdated                         sql.NullTime
		)
		if err := rows.Scan(&sess.ID, &sess.Title, &sess.WorkspaceDir, &sess.Profile, &sess.Mode, &sess.CreatedAt, &sess.UpdatedAt, &sess.MessageCount,
			&uCalls, &uIn, &uOut, &uRead, &uWrite, &uProv, &uUpdated); err != nil {
			return nil, err
		}
		if sess.Mode == "" {
			sess.Mode = SessionModeNormal
		}
		if uCalls.Valid && uCalls.Int64 > 0 {
			sess.Usage = &SessionUsage{
				SessionID:        sess.ID,
				ModelCalls:       int(uCalls.Int64),
				InputTokens:      int(uIn.Int64),
				OutputTokens:     int(uOut.Int64),
				CacheReadTokens:  int(uRead.Int64),
				CacheWriteTokens: int(uWrite.Int64),
				Provider:         uProv.String,
				UpdatedAt:        uUpdated.Time,
			}
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// GetPromptState loads the persisted pinned prompt state for sessionID, or nil if none exists.
func (s *SQLiteStore) GetPromptState(ctx context.Context, sessionID string) (*SessionPromptState, error) {
	if sessionID == "" {
		return nil, nil
	}
	var (
		st           SessionPromptState
		digestsJSON  string
		lastTimeSent sql.NullTime
		needsRebuild int
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id, pinned_system, section_digests_json, runtime_digest, last_time_sent_at, needs_rebuild, updated_at
		 FROM session_prompt_state WHERE session_id = ?`,
		sessionID,
	).Scan(&st.SessionID, &st.PinnedSystem, &digestsJSON, &st.RuntimeDigest, &lastTimeSent, &needsRebuild, &st.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get prompt state %s: %w", sessionID, err)
	}
	st.NeedsRebuild = needsRebuild != 0
	if lastTimeSent.Valid {
		st.LastTimeSentAt = lastTimeSent.Time
	}
	st.SectionDigests = map[string]string{}
	if strings.TrimSpace(digestsJSON) != "" {
		if err := json.Unmarshal([]byte(digestsJSON), &st.SectionDigests); err != nil {
			return nil, fmt.Errorf("store: unmarshal prompt section digests for %s: %w", sessionID, err)
		}
	}
	return &st, nil
}

// SavePromptState upserts the pinned system prompt and committed digests for a session.
func (s *SQLiteStore) SavePromptState(ctx context.Context, st SessionPromptState) error {
	if st.SessionID == "" {
		return nil
	}
	digests := st.SectionDigests
	if digests == nil {
		digests = map[string]string{}
	}
	digestsJSON, err := json.Marshal(digests)
	if err != nil {
		return fmt.Errorf("store: marshal prompt section digests: %w", err)
	}
	needsRebuild := 0
	if st.NeedsRebuild {
		needsRebuild = 1
	}
	var lastTime any
	if !st.LastTimeSentAt.IsZero() {
		lastTime = st.LastTimeSentAt.UTC()
	}
	now := time.Now().UTC()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO session_prompt_state
		 (session_id, pinned_system, section_digests_json, runtime_digest, last_time_sent_at, needs_rebuild, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET
		   pinned_system = excluded.pinned_system,
		   section_digests_json = excluded.section_digests_json,
		   runtime_digest = excluded.runtime_digest,
		   last_time_sent_at = excluded.last_time_sent_at,
		   needs_rebuild = excluded.needs_rebuild,
		   updated_at = excluded.updated_at`,
		st.SessionID, st.PinnedSystem, string(digestsJSON), st.RuntimeDigest, lastTime, needsRebuild, now,
	)
	if err != nil {
		return fmt.Errorf("store: save prompt state %s: %w", st.SessionID, err)
	}
	return nil
}

// MarkPromptNeedsRebuild flags a session so its next turn consolidates latest files into a fresh node-0 system prompt.
func (s *SQLiteStore) MarkPromptNeedsRebuild(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx,
		`UPDATE session_prompt_state SET needs_rebuild = 1, updated_at = ? WHERE session_id = ?`,
		time.Now().UTC(), sessionID,
	)
	if err != nil {
		return fmt.Errorf("store: mark prompt rebuild %s: %w", sessionID, err)
	}
	return nil
}

// DeletePromptState removes persisted prompt state for a session.
func (s *SQLiteStore) DeletePromptState(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM session_prompt_state WHERE session_id = ?`, sessionID)
	if err != nil {
		return fmt.Errorf("store: delete prompt state %s: %w", sessionID, err)
	}
	return nil
}

// AddSessionUsage atomically accumulates a model call's token and prompt cache usage into SQLite.
func (s *SQLiteStore) AddSessionUsage(ctx context.Context, sessionID, providerName string, u react.Usage) error {
	if sessionID == "" {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO session_usage
		 (session_id, model_calls, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, provider, updated_at)
		 VALUES (?, 1, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET
		   model_calls = session_usage.model_calls + 1,
		   input_tokens = session_usage.input_tokens + excluded.input_tokens,
		   output_tokens = session_usage.output_tokens + excluded.output_tokens,
		   cache_read_tokens = session_usage.cache_read_tokens + excluded.cache_read_tokens,
		   cache_write_tokens = session_usage.cache_write_tokens + excluded.cache_write_tokens,
		   provider = CASE WHEN excluded.provider != '' THEN excluded.provider ELSE session_usage.provider END,
		   updated_at = excluded.updated_at`,
		sessionID, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens, providerName, now,
	)
	if err != nil {
		return fmt.Errorf("store: add session usage %s: %w", sessionID, err)
	}
	return nil
}

// GetSessionUsage retrieves cumulative token and cache usage for sessionID, or nil if no model calls were recorded.
func (s *SQLiteStore) GetSessionUsage(ctx context.Context, sessionID string) (*SessionUsage, error) {
	if sessionID == "" {
		return nil, nil
	}
	var u SessionUsage
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id, model_calls, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, provider, updated_at
		 FROM session_usage WHERE session_id = ?`,
		sessionID,
	).Scan(&u.SessionID, &u.ModelCalls, &u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens, &u.Provider, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get session usage %s: %w", sessionID, err)
	}
	return &u, nil
}

// GetBoundSession returns the active sessionID for a (channel, chatID) pair, or "" if unbound.
func (s *SQLiteStore) GetBoundSession(ctx context.Context, channel, chatID string) (string, error) {
	var sid string
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id FROM channel_bindings WHERE channel = ? AND chat_id = ?`,
		channel, chatID,
	).Scan(&sid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return sid, err
}

// SetBoundSession binds a (channel, chatID) pair to a sessionID.
func (s *SQLiteStore) SetBoundSession(ctx context.Context, channel, chatID, sessionID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO channel_bindings (channel, chat_id, session_id, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(channel, chat_id) DO UPDATE SET session_id = excluded.session_id, updated_at = excluded.updated_at`,
		channel, chatID, sessionID, time.Now().UTC(),
	)
	return err
}

// SaveSchedule inserts or updates a schedule.
func (s *SQLiteStore) SaveSchedule(ctx context.Context, sch Schedule) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if sch.CreatedAt.IsZero() {
		sch.CreatedAt = time.Now().UTC()
	}
	enabled := 0
	if sch.Enabled {
		enabled = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO schedules (id, name, cron_expr, run_at, prompt, channel, chat_id, session_id, enabled, created_at, last_run_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   name = excluded.name,
		   cron_expr = excluded.cron_expr,
		   run_at = excluded.run_at,
		   prompt = excluded.prompt,
		   channel = excluded.channel,
		   chat_id = excluded.chat_id,
		   session_id = excluded.session_id,
		   enabled = excluded.enabled,
		   last_run_at = excluded.last_run_at`,
		sch.ID, sch.Name, sch.CronExpr, sch.RunAt, sch.Prompt, sch.Channel, sch.ChatID, sch.SessionID, enabled, sch.CreatedAt, sch.LastRunAt,
	)
	return err
}

// ListSchedules returns all schedules.
func (s *SQLiteStore) ListSchedules(ctx context.Context) ([]Schedule, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, cron_expr, run_at, prompt, channel, chat_id, session_id, enabled, created_at, last_run_at
		 FROM schedules ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Schedule
	for rows.Next() {
		var sch Schedule
		var enabled int
		var runAt, lastRunAt sql.NullTime
		if err := rows.Scan(&sch.ID, &sch.Name, &sch.CronExpr, &runAt, &sch.Prompt, &sch.Channel, &sch.ChatID, &sch.SessionID, &enabled, &sch.CreatedAt, &lastRunAt); err != nil {
			return nil, err
		}
		sch.Enabled = enabled != 0
		if runAt.Valid {
			t := runAt.Time
			sch.RunAt = &t
		}
		if lastRunAt.Valid {
			t := lastRunAt.Time
			sch.LastRunAt = &t
		}
		out = append(out, sch)
	}
	return out, rows.Err()
}

// DeleteSchedule removes a schedule by ID.
func (s *SQLiteStore) DeleteSchedule(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, id)
	return err
}

// MarkScheduleRun updates last_run_at and optionally disables one-shot schedules.
func (s *SQLiteStore) MarkScheduleRun(ctx context.Context, id string, disable bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	now := time.Now().UTC()
	if disable {
		_, err := s.db.ExecContext(ctx, `UPDATE schedules SET last_run_at = ?, enabled = 0 WHERE id = ?`, now, id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE schedules SET last_run_at = ? WHERE id = ?`, now, id)
	return err
}
