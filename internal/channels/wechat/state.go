package wechat

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	sessionPauseDuration = time.Hour

	configCacheTTL          = 24 * time.Hour
	configCacheInitialRetry = 2 * time.Second
	configCacheMaxRetry     = time.Hour
)

type persistedState struct {
	GetUpdatesBuf string            `json:"get_updates_buf,omitempty"`
	ContextTokens map[string]string `json:"context_tokens,omitempty"`
}

// StateStore persists the WeChat sync cursor (get_updates_buf) and per-user context_tokens
// atomically under <stateDir>/wechat/<account>.json so they survive restarts.
type StateStore struct {
	path string

	mu            sync.RWMutex
	getUpdatesBuf string
	contextTokens map[string]string
}

// NewStateStore loads (or initializes) a StateStore for the given stateDir and accountID.
func NewStateStore(stateDir, accountID string) *StateStore {
	name := sanitizeFilename(accountID)
	if name == "" {
		name = "default"
	}
	p := filepath.Join(stateDir, "wechat", name+".json")
	s := &StateStore{
		path:          p,
		contextTokens: map[string]string{},
	}
	s.load()
	return s
}

func (s *StateStore) load() {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getUpdatesBuf = st.GetUpdatesBuf
	if st.ContextTokens != nil {
		for k, v := range st.ContextTokens {
			if k != "" && v != "" {
				s.contextTokens[k] = v
			}
		}
	}
}

func (s *StateStore) saveLocked() {
	if s.path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.path), 0o755)
	st := persistedState{
		GetUpdatesBuf: s.getUpdatesBuf,
		ContextTokens: s.contextTokens,
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

// Cursor returns the persisted get_updates_buf cursor.
func (s *StateStore) Cursor() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getUpdatesBuf
}

// SetCursor updates and persists get_updates_buf when non-empty.
func (s *StateStore) SetCursor(buf string) {
	if buf == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getUpdatesBuf == buf {
		return
	}
	s.getUpdatesBuf = buf
	s.saveLocked()
}

// ContextToken returns the cached context_token for a WeChat user ID.
func (s *StateStore) ContextToken(userID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.contextTokens[userID]
}

// SetContextToken stores and persists a context_token for a WeChat user ID.
func (s *StateStore) SetContextToken(userID, token string) {
	userID = strings.TrimSpace(userID)
	token = strings.TrimSpace(token)
	if userID == "" || token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.contextTokens[userID] == token {
		return
	}
	s.contextTokens[userID] = token
	s.saveLocked()
}

func sanitizeFilename(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// typingConfigEntry caches getConfig results per user with randomized 24h refresh and exponential backoff.
type typingConfigEntry struct {
	typingTicket string
	nextFetchAt  time.Time
	retryDelay   time.Duration
}

type configCache struct {
	mu      sync.Mutex
	entries map[string]*typingConfigEntry
	nowFn   func() time.Time
}

func newConfigCache() *configCache {
	return &configCache{
		entries: map[string]*typingConfigEntry{},
		nowFn:   time.Now,
	}
}

func (c *configCache) getTypingTicket(ctx context.Context, client *Client, userID, contextToken string) string {
	userID = strings.TrimSpace(userID)
	if userID == "" || client == nil {
		return ""
	}
	now := c.nowFn()
	c.mu.Lock()
	entry := c.entries[userID]
	if entry != nil && now.Before(entry.nextFetchAt) {
		ticket := entry.typingTicket
		c.mu.Unlock()
		return ticket
	}
	c.mu.Unlock()

	resp, err := client.GetConfig(ctx, userID, contextToken)
	c.mu.Lock()
	defer c.mu.Unlock()

	if err == nil && resp != nil && resp.Ret == 0 {
		jitter := time.Duration(rand.Int64N(int64(configCacheTTL)))
		if jitter < time.Minute {
			jitter = time.Minute
		}
		c.entries[userID] = &typingConfigEntry{
			typingTicket: resp.TypingTicket,
			nextFetchAt:  now.Add(jitter),
			retryDelay:   configCacheInitialRetry,
		}
		return resp.TypingTicket
	}

	cur := c.entries[userID]
	if cur == nil {
		c.entries[userID] = &typingConfigEntry{
			typingTicket: "",
			nextFetchAt:  now.Add(configCacheInitialRetry),
			retryDelay:   configCacheInitialRetry,
		}
		return ""
	}
	nextDelay := min(cur.retryDelay*2, configCacheMaxRetry)
	cur.retryDelay = nextDelay
	cur.nextFetchAt = now.Add(nextDelay)
	return cur.typingTicket
}

// sessionGuard pauses API activity for 1 hour after receiving stale token errcode -14.
type sessionGuard struct {
	mu    sync.Mutex
	until time.Time
	nowFn func() time.Time
}

func newSessionGuard() *sessionGuard {
	return &sessionGuard{nowFn: time.Now}
}

func (g *sessionGuard) pause(d time.Duration) {
	if d <= 0 {
		d = sessionPauseDuration
	}
	g.mu.Lock()
	g.until = g.nowFn().Add(d)
	g.mu.Unlock()
}

func (g *sessionGuard) remaining() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.until.IsZero() {
		return 0
	}
	rem := g.until.Sub(g.nowFn())
	if rem <= 0 {
		g.until = time.Time{}
		return 0
	}
	return rem
}

func (g *sessionGuard) isPaused() bool {
	return g.remaining() > 0
}
