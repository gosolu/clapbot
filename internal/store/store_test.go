package store

import (
	"context"
	"testing"

	"github.com/gosolu/clapbot/internal/superagent"
	"github.com/gosolu/react"
)

func TestSQLiteStoreCRUDAndFTS(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	sess, err := st.EnsureSession(ctx, "s1", "/tmp/work", "default")
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if sess.WorkspaceDir != "/tmp/work" || sess.Profile != "default" {
		t.Fatalf("unexpected session metadata: %+v", sess)
	}

	if err := st.Append(ctx, "s1", react.UserText("Hello Clapbot!"), react.AssistantText("Hi there!")); err != nil {
		t.Fatalf("Append: %v", err)
	}

	msgs, err := st.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Text() != "Hello Clapbot!" || msgs[1].Text() != "Hi there!" {
		t.Fatalf("unexpected loaded messages: %+v", msgs)
	}

	sessAfter, err := st.GetSession(ctx, "s1")
	if err != nil || sessAfter == nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sessAfter.Title != "Hello Clapbot!" || sessAfter.MessageCount != 2 {
		t.Fatalf("expected auto title and count=2, got %+v", sessAfter)
	}

	if err := st.SetBoundSession(ctx, "telegram", "12345", "s1"); err != nil {
		t.Fatalf("SetBoundSession: %v", err)
	}
	bound, err := st.GetBoundSession(ctx, "telegram", "12345")
	if err != nil || bound != "s1" {
		t.Fatalf("expected bound session s1, got %q (err=%v)", bound, err)
	}

	if err := st.IndexMemoryEntry(ctx, "architecture", "We chose modernc.org/sqlite for pure Go.", "memory/MEMORY.md"); err != nil {
		t.Fatalf("IndexMemoryEntry: %v", err)
	}
	hits, err := st.SearchMemory(ctx, "modernc", []string{"memory/"}, 5)
	if err != nil {
		t.Fatalf("SearchMemory: %v", err)
	}
	if len(hits) == 0 {
		t.Fatalf("expected at least 1 search hit for modernc")
	}
	isolated, err := st.SearchMemory(ctx, "modernc", []string{"agents/other/memory/"}, 5)
	if err != nil {
		t.Fatalf("SearchMemory filtered: %v", err)
	}
	if len(isolated) != 0 {
		t.Fatalf("expected 0 hits under different prefix, got %d", len(isolated))
	}

	// Prompt state persistence, rebuild flagging, usage accumulation, and ClearMessages cleanup.
	ps := SessionPromptState{
		SessionID:      "s1",
		PinnedSystem:   "PINNED_SYSTEM_PROMPT",
		SectionDigests: map[string]string{"prompt": "abc123"},
		RuntimeDigest:  "rt456",
	}
	if err := st.SavePromptState(ctx, ps); err != nil {
		t.Fatalf("SavePromptState: %v", err)
	}
	gotPS, err := st.GetPromptState(ctx, "s1")
	if err != nil || gotPS == nil || gotPS.PinnedSystem != "PINNED_SYSTEM_PROMPT" || gotPS.SectionDigests["prompt"] != "abc123" {
		t.Fatalf("GetPromptState mismatch: %+v (err=%v)", gotPS, err)
	}
	if err := st.MarkPromptNeedsRebuild(ctx, "s1"); err != nil {
		t.Fatalf("MarkPromptNeedsRebuild: %v", err)
	}
	gotPS, _ = st.GetPromptState(ctx, "s1")
	if !gotPS.NeedsRebuild {
		t.Fatalf("expected NeedsRebuild=true")
	}

	if err := st.AddSessionUsage(ctx, "s1", "deepseek", react.Usage{InputTokens: 1000, OutputTokens: 100, CacheReadTokens: 900, CacheWriteTokens: 100}); err != nil {
		t.Fatalf("AddSessionUsage 1: %v", err)
	}
	if err := st.AddSessionUsage(ctx, "s1", "deepseek", react.Usage{InputTokens: 1200, OutputTokens: 50, CacheReadTokens: 1150, CacheWriteTokens: 50}); err != nil {
		t.Fatalf("AddSessionUsage 2: %v", err)
	}
	sessWithUsage, err := st.GetSession(ctx, "s1")
	if err != nil || sessWithUsage == nil || sessWithUsage.Usage == nil {
		t.Fatalf("expected Session.Usage populated, got %+v (err=%v)", sessWithUsage, err)
	}
	if sessWithUsage.Usage.ModelCalls != 2 || sessWithUsage.Usage.CacheReadTokens != 2050 || sessWithUsage.Usage.InputTokens != 2200 {
		t.Fatalf("unexpected accumulated SessionUsage: %+v", sessWithUsage.Usage)
	}

	if err := st.ClearMessages(ctx, "s1"); err != nil {
		t.Fatalf("ClearMessages: %v", err)
	}
	if clearedPS, err := st.GetPromptState(ctx, "s1"); err != nil || clearedPS != nil {
		t.Fatalf("expected ClearMessages to clear prompt state, got %+v (err=%v)", clearedPS, err)
	}
}

type dummyPolicyProvider struct{ p superagent.Policy }

func (d dummyPolicyProvider) CurrentPolicy() superagent.Policy { return d.p }

func TestSQLiteStoreSuperAgentIntegration(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	pol := superagent.Policy{
		Sources: map[string]superagent.SourcePolicy{
			"feishu": {Allowed: []string{"ou_user_1"}},
		},
	}
	eng := superagent.NewEngine(st, dummyPolicyProvider{p: pol})

	tr := superagent.Trigger{
		ID:        "msg_feishu_1",
		Source:    "feishu",
		Thread:    "chat_feishu_100",
		Actor:     superagent.Actor{ID: "ou_user_1", Name: "FeishuUser"},
		Addressed: superagent.AddressMention,
		Text:      "Deploy new release",
		Channel:   superagent.ChannelAddress{Source: "feishu", ChatID: "chat_feishu_100"},
	}

	res, err := eng.Receive(ctx, tr)
	if err != nil || res != superagent.ReceiveEvaluating {
		t.Fatalf("receive error: %v, res: %s", err, res)
	}

	dec, err := eng.Decide(ctx, tr.ID, superagent.OutcomeAccept, "Approved deploy", nil)
	if err != nil {
		t.Fatalf("decide error: %v", err)
	}
	if dec.TicketID == "" {
		t.Fatalf("ticket id empty")
	}

	var ticket *superagent.Ticket
	_ = st.Transact(ctx, func(tx superagent.Tx) error {
		var err error
		ticket, err = tx.GetTicket(dec.TicketID)
		return err
	})
	if ticket == nil || ticket.Status != superagent.TicketOpen {
		t.Fatalf("expected open ticket in sqlite, got: %+v", ticket)
	}
}
