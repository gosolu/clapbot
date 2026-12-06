package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

func TestMemoryManagerAndTools(t *testing.T) {
	tmpDir := t.TempDir()
	cfg, err := config.Load(tmpDir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	promptFile := cfg.Layout.AgentPrompt("main")
	soulFile := cfg.Layout.AgentSoul("main")
	mgr := New(cfg.Layout.MemoryDir(), cfg.Layout.UserFile(), soulFile, "memory/", st)

	// Verify ComposeSystemContext static-first order: prompt.md -> SOUL.md -> USER.md -> MEMORY.md -> workspace
	// and verify volatile runtime metadata / wall-clock timestamps are NOT inside the system prompt.
	if err := os.WriteFile(soulFile, []byte("# Additive Soul"), 0600); err != nil {
		t.Fatal(err)
	}
	sysCtx := mgr.ComposeSystemContext(promptFile, soulFile, cfg.Layout.UserFile(), cfg.Workspace(), "cli", "test_session", "main", "")
	pIdx := strings.Index(sysCtx, "Clapbot — System Instructions")
	sIdx := strings.Index(sysCtx, "# Additive Soul")
	uIdx := strings.Index(sysCtx, "# USER.md")
	mIdx := strings.Index(sysCtx, "# MEMORY.md")
	if pIdx < 0 || sIdx <= pIdx || uIdx <= sIdx || mIdx <= uIdx {
		t.Fatalf("unexpected ComposeSystemContext ordering: p=%d s=%d u=%d m=%d\n%s", pIdx, sIdx, uIdx, mIdx, sysCtx)
	}
	if strings.Contains(sysCtx, "Runtime Context") || strings.Contains(sysCtx, "Current Time") {
		t.Fatalf("volatile Runtime Context / Current Time must NOT appear in static system prompt:\n%s", sysCtx)
	}

	// Verify SnapshotSystemSections places Skills before SOUL/USER/MEMORY/Workspace and DiffSections detects changes cleanly.
	secs1 := mgr.SnapshotSystemSections(promptFile, soulFile, cfg.Layout.UserFile(), cfg.Workspace(), "", "## Skills\n- demo: Demo skill")
	rendered1 := RenderSections(secs1)
	skIdx := strings.Index(rendered1, "## Skills")
	sIdx2 := strings.Index(rendered1, "# Additive Soul")
	if skIdx < 0 || sIdx2 <= skIdx {
		t.Fatalf("expected skills catalog before SOUL.md in static-first prompt:\n%s", rendered1)
	}
	digests1 := SectionDigests(secs1)
	if delta, _ := DiffSections(digests1, secs1); delta != "" {
		t.Fatalf("expected empty delta for unchanged sections, got: %s", delta)
	}
	if err := os.WriteFile(soulFile, []byte("# Updated Soul V2"), 0600); err != nil {
		t.Fatal(err)
	}
	secs2 := mgr.SnapshotSystemSections(promptFile, soulFile, cfg.Layout.UserFile(), cfg.Workspace(), "", "## Skills\n- demo: Demo skill")
	delta, _ := DiffSections(digests1, secs2)
	if !strings.Contains(delta, "Updated Soul V2") || !strings.Contains(delta, "Updated section") {
		t.Fatalf("expected SOUL update delta, got: %q", delta)
	}
	// Restore SOUL.md for subsequent assertions in this test.
	if err := os.WriteFile(soulFile, []byte("# Additive Soul"), 0600); err != nil {
		t.Fatal(err)
	}

	// Verify PROMPT target is rejected
	if _, err := mgr.Save(ctx, "PROMPT", "hacked", "overwrite"); err == nil {
		t.Fatalf("expected PROMPT target to be rejected")
	}

	// Verify SOUL target writes agents/main/SOUL.md without touching prompt.md
	if _, err := mgr.Save(ctx, "SOUL", "Extra persona line", "append"); err != nil {
		t.Fatalf("Save SOUL: %v", err)
	}
	gotSoul, err := mgr.Read("SOUL")
	if err != nil || !strings.Contains(gotSoul, "Extra persona line") {
		t.Fatalf("unexpected SOUL content: %q (err=%v)", gotSoul, err)
	}
	gotPromptBytes, _ := os.ReadFile(promptFile)
	if strings.Contains(string(gotPromptBytes), "Extra persona line") {
		t.Fatalf("prompt.md must not be modified by SOUL save")
	}

	// Verify Save and Read USER
	msg, err := mgr.Save(ctx, "USER", "- Loves writing Go and TOML", "append")
	if err != nil {
		t.Fatalf("Save USER: %v", err)
	}
	if !strings.Contains(msg, "Saved memory to memory/USER.md") {
		t.Fatalf("unexpected save message: %s", msg)
	}
	readUser, err := mgr.Read("USER")
	if err != nil || !strings.Contains(readUser, "Loves writing Go and TOML") {
		t.Fatalf("Read USER error: %v, got %q", err, readUser)
	}

	// Save a topic note under memory/topics/<topic>.md (explicit topics/memory has no collision with MEMORY.md!)
	msg, err = mgr.Save(ctx, "topics/memory", "Topic named memory lives safely in topics/.", "overwrite")
	if err != nil {
		t.Fatalf("Save topic memory: %v", err)
	}
	if !strings.Contains(msg, "memory/topics/memory.md") {
		t.Fatalf("unexpected save topic message: %s", msg)
	}
	if _, err := os.Stat(filepath.Join(cfg.Layout.MemoryTopicsDir(), "memory.md")); err != nil {
		t.Fatalf("expected topics/memory.md on disk: %v", err)
	}

	// Save DAILY (forced append even when mode="overwrite") and ensure contents are NOT injected into system prompt
	if _, err := mgr.Save(ctx, "DAILY", "First daily secret note", "overwrite"); err != nil {
		t.Fatalf("Save DAILY 1: %v", err)
	}
	if _, err := mgr.Save(ctx, "DAILY", "Second daily secret note", "overwrite"); err != nil {
		t.Fatalf("Save DAILY 2: %v", err)
	}
	today := time.Now().Format("2006-01-02")
	readDaily, err := mgr.Read("daily/" + today)
	if err != nil || !strings.Contains(readDaily, "First daily secret note") || !strings.Contains(readDaily, "Second daily secret note") {
		t.Fatalf("expected DAILY to force append, got %q (err=%v)", readDaily, err)
	}

	sysCtxAfter := mgr.ComposeSystemContext(promptFile, soulFile, cfg.Layout.UserFile(), cfg.Workspace(), "cli", "test_session", "main", "")
	if strings.Contains(sysCtxAfter, "First daily secret note") {
		t.Fatalf("daily note contents must NOT be injected into system prompt")
	}
	if !strings.Contains(sysCtxAfter, "daily/"+today) {
		t.Fatalf("expected recent daily filename listed in system context, got: %s", sysCtxAfter)
	}

	// Test Memory Tools
	tools := mgr.Tools()
	var readTool, saveTool, searchTool react.Tool
	for _, tool := range tools {
		switch tool.Spec().Name {
		case "memory_read":
			readTool = tool
		case "memory_save":
			saveTool = tool
		case "memory_search":
			searchTool = tool
		}
	}
	if readTool == nil || saveTool == nil || searchTool == nil {
		t.Fatalf("expected all 3 memory tools")
	}

	saveArg, _ := json.Marshal(map[string]string{
		"target":  "golang-tips",
		"content": "Use CGO_ENABLED=0 for portable binaries.",
	})
	res, err := saveTool.Call(ctx, saveArg)
	if err != nil || res.IsError {
		t.Fatalf("memory_save tool error: %v, res: %v", err, res)
	}

	searchArg, _ := json.Marshal(map[string]string{
		"query": "CGO_ENABLED",
	})
	res, err = searchTool.Call(ctx, searchArg)
	if err != nil || res.IsError || !strings.Contains(res.Text(), "CGO_ENABLED") {
		t.Fatalf("memory_search tool failed: %v, res: %v", err, res)
	}

	// Private scope isolation
	privMgr := New(cfg.Layout.AgentMemoryDir("researcher"), cfg.Layout.UserFile(), cfg.Layout.AgentSoul("researcher"), "agents/researcher/memory/", st)
	if _, err := privMgr.Save(ctx, "USER", "- Shared user note", "append"); err != nil {
		t.Fatalf("private mgr Save USER: %v", err)
	}
	if _, err := privMgr.Save(ctx, "findings", "Private researcher discovery XYZ123", "overwrite"); err != nil {
		t.Fatalf("private mgr Save topic: %v", err)
	}
	privSearchTool := privMgr.Tools()[2]
	// Private agent should NOT see shared CGO_ENABLED note, and SHOULD see XYZ123
	resSharedInPriv, _ := privSearchTool.Call(ctx, searchArg)
	if strings.Contains(resSharedInPriv.Text(), "CGO_ENABLED") {
		t.Fatalf("private agent should not see shared memory in search: %s", resSharedInPriv.Text())
	}
	privQueryArg, _ := json.Marshal(map[string]string{"query": "XYZ123"})
	resPrivOwn, _ := privSearchTool.Call(ctx, privQueryArg)
	if !strings.Contains(resPrivOwn.Text(), "XYZ123") {
		t.Fatalf("private agent should find its own note: %s", resPrivOwn.Text())
	}
}
