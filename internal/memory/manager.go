package memory

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gosolu/clapbot/internal/store"
)

// Manager manages Markdown memory files under a memory root (memory/ or agents/<name>/memory/),
// shared USER.md, optional agent SOUL.md, and synchronizes them with the SQLite FTS5 index.
type Manager struct {
	root         string // memory/ or agents/<name>/memory/
	userFile     string // always <home>/memory/USER.md
	soulFile     string // optional <home>/agents/<name>/SOUL.md
	sourcePrefix string // e.g. "memory/" or "agents/<name>/memory/"
	store        *store.SQLiteStore
	mu           *sync.RWMutex
}

// New creates a memory Manager rooted at root.
func New(root, userFile, soulFile, sourcePrefix string, st *store.SQLiteStore) *Manager {
	if sourcePrefix != "" && !strings.HasSuffix(sourcePrefix, "/") {
		sourcePrefix += "/"
	}
	m := &Manager{
		root:         root,
		userFile:     userFile,
		soulFile:     soulFile,
		sourcePrefix: sourcePrefix,
		store:        st,
		mu:           &sync.RWMutex{},
	}
	_ = m.SyncIndex(context.Background())
	return m
}

// ForAgent returns a view of m bound to a specific agent's SOUL.md while sharing
// the underlying directory lock, memory root, and store.
func (m *Manager) ForAgent(soulFile string) *Manager {
	if m == nil {
		return nil
	}
	return &Manager{
		root:         m.root,
		userFile:     m.userFile,
		soulFile:     soulFile,
		sourcePrefix: m.sourcePrefix,
		store:        m.store,
		mu:           m.mu,
	}
}

// SourcePrefixes returns the SQLite source prefixes visible to this Manager during search.
func (m *Manager) SourcePrefixes() []string {
	if m == nil || m.sourcePrefix == "" {
		return nil
	}
	return []string{m.sourcePrefix}
}

// SyncIndex rebuilds the derived FTS5 index entries for this manager's memory root.
func (m *Manager) SyncIndex(ctx context.Context) error {
	if m == nil || m.store == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.sourcePrefix != "" {
		_ = m.store.ClearMemoryBySourcePrefix(ctx, m.sourcePrefix)
	}

	if m.userFile != "" {
		if b, err := os.ReadFile(m.userFile); err == nil && len(b) > 0 {
			_ = m.store.IndexMemoryEntry(ctx, "user", string(b), "memory/USER.md")
		}
	}

	if m.root == "" {
		return nil
	}

	if b, err := os.ReadFile(filepath.Join(m.root, "MEMORY.md")); err == nil && len(b) > 0 {
		_ = m.store.IndexMemoryEntry(ctx, "memory", string(b), m.sourcePrefix+"MEMORY.md")
	}

	for _, sub := range []struct {
		dir         string
		topicPrefix string
		srcSub      string
	}{
		{dir: filepath.Join(m.root, "topics"), topicPrefix: "", srcSub: "topics/"},
		{dir: filepath.Join(m.root, "daily"), topicPrefix: "daily/", srcSub: "daily/"},
	} {
		entries, err := os.ReadDir(sub.dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			p := filepath.Join(sub.dir, e.Name())
			if b, err := os.ReadFile(p); err == nil && len(b) > 0 {
				stem := strings.TrimSuffix(e.Name(), ".md")
				_ = m.store.IndexMemoryEntry(ctx, sub.topicPrefix+stem, string(b), m.sourcePrefix+sub.srcSub+e.Name())
			}
		}
	}
	return nil
}

// ComposeSystemContext assembles the dynamic system prompt context in strict order:
// prompt.md -> SOUL.md -> USER.md -> MEMORY.md -> topic/daily names -> workspace file -> runtime context.
// It is nil-safe on m (used when an agent configures memory.scope = "none").
func (m *Manager) ComposeSystemContext(promptFile, soulFile, userFile, workspaceDir, channel, sessionID, agentName, fallbackPrompt string) string {
	if m != nil {
		m.mu.RLock()
		defer m.mu.RUnlock()
	}

	var sections []string

	if promptFile != "" {
		if b, err := os.ReadFile(promptFile); err == nil && strings.TrimSpace(string(b)) != "" {
			sections = append(sections, strings.TrimSpace(string(b)))
		} else if strings.TrimSpace(fallbackPrompt) != "" {
			sections = append(sections, strings.TrimSpace(fallbackPrompt))
		}
	} else if strings.TrimSpace(fallbackPrompt) != "" {
		sections = append(sections, strings.TrimSpace(fallbackPrompt))
	}

	if soulFile != "" {
		if b, err := os.ReadFile(soulFile); err == nil && strings.TrimSpace(string(b)) != "" {
			sections = append(sections, strings.TrimSpace(string(b)))
		}
	}

	resolvedUser := userFile
	if resolvedUser == "" && m != nil {
		resolvedUser = m.userFile
	}
	if resolvedUser != "" {
		if b, err := os.ReadFile(resolvedUser); err == nil && strings.TrimSpace(string(b)) != "" {
			sections = append(sections, strings.TrimSpace(string(b)))
		}
	}

	if m != nil && m.root != "" {
		if b, err := os.ReadFile(filepath.Join(m.root, "MEMORY.md")); err == nil && strings.TrimSpace(string(b)) != "" {
			sections = append(sections, strings.TrimSpace(string(b)))
		}

		if topics := listMarkdownStems(filepath.Join(m.root, "topics")); len(topics) > 0 {
			sections = append(sections, fmt.Sprintf("## Available Memory Topics (`memory_read`)\n%s", strings.Join(topics, ", ")))
		}

		if dailies := listRecentDailyNames(filepath.Join(m.root, "daily"), 7); len(dailies) > 0 {
			sections = append(sections, fmt.Sprintf("## Recent Daily Notes (`memory_read` / `memory_save target=DAILY`)\n%s", strings.Join(dailies, ", ")))
		}
	}

	if workspaceDir != "" {
		for _, wf := range []string{"CLAPBOT.md", "AGENTS.md"} {
			p := filepath.Join(workspaceDir, wf)
			if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
				sections = append(sections, fmt.Sprintf("## Workspace Instructions (%s)\n%s", wf, strings.TrimSpace(string(b))))
				break
			}
		}
	}

	var envLines []string
	envLines = append(envLines, "## Runtime Context")
	if agentName != "" {
		envLines = append(envLines, fmt.Sprintf("- Agent: %s", agentName))
	}
	envLines = append(envLines,
		fmt.Sprintf("- Current Time: %s", time.Now().Format(time.RFC3339)),
		fmt.Sprintf("- Active Workspace: %s", workspaceDir),
		fmt.Sprintf("- Channel: %s", channel),
		fmt.Sprintf("- Session ID: %s", sessionID),
	)
	sections = append(sections, strings.Join(envLines, "\n"))

	return strings.Join(sections, "\n\n---\n\n")
}

func listMarkdownStems(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			out = append(out, strings.TrimSuffix(e.Name(), ".md"))
		}
	}
	sort.Strings(out)
	return out
}

func listRecentDailyNames(dir string, maxCount int) []string {
	stems := listMarkdownStems(dir)
	if len(stems) == 0 {
		return nil
	}
	sort.Sort(sort.Reverse(sort.StringSlice(stems)))
	if maxCount > 0 && len(stems) > maxCount {
		stems = stems[:maxCount]
	}
	out := make([]string, len(stems))
	for i, s := range stems {
		out[i] = "daily/" + s
	}
	return out
}

// Read reads a target memory file ("USER", "MEMORY", "SOUL", "DAILY", "daily/<date>", or a topic under topics/<topic>.md).
func (m *Manager) Read(target string) (string, error) {
	if m == nil {
		return "", fmt.Errorf("memory is disabled for this agent")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	t, err := m.resolveTarget(target)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(t.path)
	if err != nil {
		if os.IsNotExist(err) {
			return "(empty)", nil
		}
		return "", err
	}
	return string(b), nil
}

// Save writes or appends content to USER.md, MEMORY.md, SOUL.md, daily/<YYYY-MM-DD>.md, or topics/<topic>.md.
func (m *Manager) Save(ctx context.Context, target, content, mode string) (string, error) {
	if m == nil {
		return "", fmt.Errorf("memory is disabled for this agent")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	t, err := m.resolveTarget(target)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0755); err != nil {
		return "", err
	}

	finalContent := content
	if t.forceAppend || strings.EqualFold(mode, "append") {
		existing, _ := os.ReadFile(t.path)
		if len(existing) > 0 {
			sep := "\n"
			if strings.HasSuffix(string(existing), "\n") {
				sep = ""
			}
			finalContent = string(existing) + sep + content + "\n"
		} else {
			finalContent = content + "\n"
		}
	}

	if err := os.WriteFile(t.path, []byte(finalContent), 0644); err != nil {
		slog.ErrorContext(ctx, "failed to write memory file", "path", t.path, "target", target, "error", err)
		return "", err
	}

	if m.store != nil && !t.skipIndex {
		_ = m.store.IndexMemoryEntry(ctx, t.indexTopic, finalContent, t.relSource)
	}
	slog.InfoContext(ctx, "saved memory", "source", t.relSource, "bytes", len(finalContent), "mode", mode)
	return fmt.Sprintf("Saved memory to %s (%d bytes)", t.relSource, len(finalContent)), nil
}

type resolvedTarget struct {
	path        string
	relSource   string
	indexTopic  string
	forceAppend bool
	skipIndex   bool
}

func (m *Manager) resolveTarget(target string) (resolvedTarget, error) {
	t := strings.TrimSpace(target)
	if strings.HasSuffix(strings.ToLower(t), ".md") {
		t = t[:len(t)-3]
	}

	switch strings.ToUpper(t) {
	case "PROMPT":
		return resolvedTarget{}, fmt.Errorf("target 'PROMPT' is read-only (human-authored prompt.md); use 'SOUL' for additive persona notes")
	case "USER":
		if m.userFile == "" {
			return resolvedTarget{}, fmt.Errorf("USER.md path is not configured")
		}
		return resolvedTarget{
			path:       m.userFile,
			relSource:  "memory/USER.md",
			indexTopic: "user",
		}, nil
	case "MEMORY", "":
		return resolvedTarget{
			path:       filepath.Join(m.root, "MEMORY.md"),
			relSource:  m.sourcePrefix + "MEMORY.md",
			indexTopic: "memory",
		}, nil
	case "SOUL":
		if m.soulFile == "" {
			return resolvedTarget{}, fmt.Errorf("SOUL.md path is not configured for this agent")
		}
		return resolvedTarget{
			path:       m.soulFile,
			relSource:  "SOUL.md",
			indexTopic: "soul",
			skipIndex:  true,
		}, nil
	case "DAILY":
		today := time.Now().Format("2006-01-02")
		return resolvedTarget{
			path:        filepath.Join(m.root, "daily", today+".md"),
			relSource:   m.sourcePrefix + "daily/" + today + ".md",
			indexTopic:  "daily/" + today,
			forceAppend: true,
		}, nil
	}

	lower := strings.ToLower(t)
	if strings.HasPrefix(lower, "daily/") {
		safe := sanitizeTopicName(t[len("daily/"):])
		if safe == "" {
			return resolvedTarget{}, fmt.Errorf("invalid daily note target %q", target)
		}
		return resolvedTarget{
			path:        filepath.Join(m.root, "daily", safe+".md"),
			relSource:   m.sourcePrefix + "daily/" + safe + ".md",
			indexTopic:  "daily/" + safe,
			forceAppend: true,
		}, nil
	}

	if strings.HasPrefix(lower, "topics/") {
		t = t[len("topics/"):]
	}
	safe := sanitizeTopicName(t)
	if safe == "" {
		return resolvedTarget{}, fmt.Errorf("invalid memory topic %q", target)
	}
	return resolvedTarget{
		path:       filepath.Join(m.root, "topics", safe+".md"),
		relSource:  m.sourcePrefix + "topics/" + safe + ".md",
		indexTopic: safe,
	}, nil
}

func sanitizeTopicName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' || r == '/' || r == '.' {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
