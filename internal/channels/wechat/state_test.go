package wechat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestStateStorePersistence(t *testing.T) {
	dir := t.TempDir()
	st := NewStateStore(dir, "bot@im.wechat")
	if st.Cursor() != "" {
		t.Fatalf("expected empty initial cursor, got %q", st.Cursor())
	}

	st.SetCursor("cursor_abc_123")
	st.SetContextToken("user_1", "ctx_tok_1")
	st.SetContextToken("user_2", "ctx_tok_2")

	// Reload from disk and verify persistence.
	reloaded := NewStateStore(dir, "bot@im.wechat")
	if reloaded.Cursor() != "cursor_abc_123" {
		t.Fatalf("reloaded cursor = %q, want cursor_abc_123", reloaded.Cursor())
	}
	if reloaded.ContextToken("user_1") != "ctx_tok_1" || reloaded.ContextToken("user_2") != "ctx_tok_2" {
		t.Fatalf("reloaded context tokens mismatch: u1=%q u2=%q", reloaded.ContextToken("user_1"), reloaded.ContextToken("user_2"))
	}
}

func TestConfigCacheAndSessionGuard(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			_ = json.NewEncoder(w).Encode(GetConfigResp{Ret: 0, TypingTicket: "ticket_v1"})
			return
		}
		_ = json.NewEncoder(w).Encode(GetConfigResp{Ret: 0, TypingTicket: "ticket_v2"})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "tok", "")
	client.httpDo = func(_ context.Context, req *http.Request) (*http.Response, error) {
		return srv.Client().Do(req)
	}

	now := time.Now()
	cache := newConfigCache()
	cache.nowFn = func() time.Time { return now }

	if got := cache.getTypingTicket(context.Background(), client, "u1", "ctx"); got != "ticket_v1" {
		t.Fatalf("first ticket = %q, want ticket_v1", got)
	}
	// Cached hit should not call server again.
	if got := cache.getTypingTicket(context.Background(), client, "u1", "ctx"); got != "ticket_v1" {
		t.Fatalf("cached ticket = %q, want ticket_v1", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 getConfig call, got %d", calls.Load())
	}

	// Session guard test.
	g := newSessionGuard()
	g.nowFn = func() time.Time { return now }
	if g.isPaused() {
		t.Fatalf("guard should not be paused initially")
	}
	g.pause(30 * time.Minute)
	if !g.isPaused() || g.remaining() != 30*time.Minute {
		t.Fatalf("expected 30m pause, got paused=%v rem=%v", g.isPaused(), g.remaining())
	}
	now = now.Add(31 * time.Minute)
	if g.isPaused() {
		t.Fatalf("guard should expire after pause duration")
	}
}
