package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestCodeModeExecutionsAndPruning(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	base := time.Now().UTC().Add(-10 * time.Minute)
	for i := 0; i < 4; i++ {
		id := "exec_" + string(rune('a'+i))
		if err := st.CreateCodeModeExecution(ctx, CodeModeExecution{
			ID:        id,
			SessionID: "s1",
			AgentName: "main",
			Code:      "return 1",
			Status:    "running",
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
		if err := st.RecordCodeModeCall(ctx, CodeModeCall{
			ExecutionID:   id,
			Seq:           1,
			Kind:          "tool",
			Target:        "read_file",
			ArgsJSON:      `{"path":"a.txt"}`,
			Status:        "ok",
			ResultPreview: "hello",
			DurationMs:    12,
		}); err != nil {
			t.Fatalf("RecordCall %s: %v", id, err)
		}
		if err := st.FinishCodeModeExecution(ctx, CodeModeExecution{
			ID:         id,
			Status:     "completed",
			ResultJSON: "1",
			Logs:       []string{"log-" + id},
			CallCount:  1,
			DurationMs: 25,
		}); err != nil {
			t.Fatalf("Finish %s: %v", id, err)
		}
	}

	if err := st.PruneCodeModeExecutions(ctx, 2); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	list, err := st.ListCodeModeExecutions(ctx, "s1", 10)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 executions after prune, got %d", len(list))
	}
	if list[0].ID != "exec_d" || list[1].ID != "exec_c" {
		t.Fatalf("unexpected order after prune: %s, %s", list[0].ID, list[1].ID)
	}

	got, err := st.GetCodeModeExecution(ctx, "exec_d")
	if err != nil || got == nil {
		t.Fatalf("Get exec_d: %v", err)
	}
	if len(got.Calls) != 1 || got.Calls[0].Target != "read_file" {
		t.Fatalf("unexpected calls: %+v", got.Calls)
	}
	if !slices.Equal(got.Logs, []string{"log-exec_d"}) {
		t.Fatalf("unexpected logs: %+v", got.Logs)
	}
	old, err := st.GetCodeModeExecution(ctx, "exec_a")
	if err != nil || old != nil {
		t.Fatalf("expected exec_a pruned, got %+v err=%v", old, err)
	}
}

func TestCodeModeSnippetsCRUD(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SaveCodeModeSnippet(ctx, CodeModeSnippet{
		Name:              "list-issues",
		Description:       "List open issues",
		Code:              "return 42",
		SourceExecutionID: "exec_1",
	}); err != nil {
		t.Fatalf("Save snippet: %v", err)
	}
	got, err := st.GetCodeModeSnippet(ctx, "list-issues")
	if err != nil || got == nil {
		t.Fatalf("Get snippet: %v", err)
	}
	if got.Code != "return 42" || got.Description != "List open issues" {
		t.Fatalf("unexpected snippet: %+v", got)
	}

	// Upsert
	if err := st.SaveCodeModeSnippet(ctx, CodeModeSnippet{
		Name:        "list-issues",
		Description: "Updated",
		Code:        "return 99",
	}); err != nil {
		t.Fatalf("Update snippet: %v", err)
	}
	list, err := st.ListCodeModeSnippets(ctx)
	if err != nil || len(list) != 1 || list[0].Code != "return 99" {
		t.Fatalf("unexpected snippets list: %+v err=%v", list, err)
	}

	deleted, err := st.DeleteCodeModeSnippet(ctx, "list-issues")
	if err != nil || !deleted {
		t.Fatalf("Delete snippet: deleted=%v err=%v", deleted, err)
	}
	gone, err := st.GetCodeModeSnippet(ctx, "list-issues")
	if err != nil || gone != nil {
		t.Fatalf("expected deleted snippet to be nil, got %+v err=%v", gone, err)
	}
}

func TestCodeModeStashAndClearMessages(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SetCodeModeStash(ctx, "s1", "items", `[1,2,3]`); err != nil {
		t.Fatalf("Set s1: %v", err)
	}
	if err := st.SetCodeModeStash(ctx, "s2", "items", `[4,5]`); err != nil {
		t.Fatalf("Set s2: %v", err)
	}

	val, ok, err := st.GetCodeModeStash(ctx, "s1", "items")
	if err != nil || !ok || val != `[1,2,3]` {
		t.Fatalf("Get s1: val=%q ok=%v err=%v", val, ok, err)
	}
	keys, err := st.ListCodeModeStashKeys(ctx, "s1")
	if err != nil || !slices.Equal(keys, []string{"items"}) {
		t.Fatalf("List keys: %+v err=%v", keys, err)
	}

	if err := st.ClearMessages(ctx, "s1"); err != nil {
		t.Fatalf("ClearMessages: %v", err)
	}
	_, ok, err = st.GetCodeModeStash(ctx, "s1", "items")
	if err != nil || ok {
		t.Fatalf("expected s1 stash cleared on ClearMessages, ok=%v err=%v", ok, err)
	}
	val2, ok2, err := st.GetCodeModeStash(ctx, "s2", "items")
	if err != nil || !ok2 || val2 != `[4,5]` {
		t.Fatalf("expected s2 stash untouched, val=%q ok=%v err=%v", val2, ok2, err)
	}
}
