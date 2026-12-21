package memory

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Canonical static-first section identifiers and ordering ranks.
// Globally static sections come first; workspace-local sections come last so
// earlier prompt blocks stay cache-shared across sessions and workspaces.
const (
	SectionPrompt    = "prompt"
	SectionSkills    = "skills"
	SectionSoul      = "soul"
	SectionUser      = "user"
	SectionMemory    = "memory"
	SectionTopics    = "memory_topics"
	SectionDaily     = "memory_daily"
	SectionWorkspace = "workspace_instructions"
)

const (
	orderPrompt    = 100
	orderSkills    = 200
	orderSoul      = 300
	orderUser      = 400
	orderMemory    = 500
	orderTopics    = 600
	orderDaily     = 610
	orderWorkspace = 900
)

var sectionDisplayNames = map[string]string{
	SectionPrompt:    "Agent Instructions (prompt.md)",
	SectionSkills:    "Skills Catalog",
	SectionSoul:      "Agent Persona (SOUL.md)",
	SectionUser:      "User Profile (USER.md)",
	SectionMemory:    "Long-Term Memory (MEMORY.md)",
	SectionTopics:    "Available Memory Topics",
	SectionDaily:     "Recent Daily Notes",
	SectionWorkspace: "Workspace Instructions",
}

// PromptSection represents a single canonical, digest-tracked section of the system prompt.
type PromptSection struct {
	ID      string
	Order   int
	Title   string
	Content string
	Digest  string
}

// SnapshotSystemSections reads and snapshots the static-first system prompt sections
// in deterministic order:
// prompt.md -> skills catalog -> SOUL.md -> USER.md -> MEMORY.md -> topics -> daily -> workspace instructions.
//
// Volatile per-turn or session-specific facts (Current Time, Session ID, Channel,
// Active Workspace metadata) are intentionally excluded so the node-0 system prompt
// remains cache-stable across steps, turns, and sessions.
// It is nil-safe on m (used when an agent configures memory.scope = "none").
func (m *Manager) SnapshotSystemSections(promptFile, soulFile, userFile, workspaceDir, fallbackPrompt, skillsCatalog string) []PromptSection {
	if m != nil {
		m.mu.RLock()
		defer m.mu.RUnlock()
	}

	var sections []PromptSection
	addSection := func(id string, order int, title, content string) {
		trimmed := strings.TrimSpace(content)
		if trimmed == "" {
			return
		}
		sections = append(sections, PromptSection{
			ID:      id,
			Order:   order,
			Title:   title,
			Content: trimmed,
			Digest:  sha256Hex(trimmed),
		})
	}

	// 1. Agent instructions (prompt.md or fallback) — globally static per agent.
	if promptFile != "" {
		if b, err := os.ReadFile(promptFile); err == nil && strings.TrimSpace(string(b)) != "" {
			addSection(SectionPrompt, orderPrompt, sectionDisplayNames[SectionPrompt], string(b))
		} else if strings.TrimSpace(fallbackPrompt) != "" {
			addSection(SectionPrompt, orderPrompt, sectionDisplayNames[SectionPrompt], fallbackPrompt)
		}
	} else if strings.TrimSpace(fallbackPrompt) != "" {
		addSection(SectionPrompt, orderPrompt, sectionDisplayNames[SectionPrompt], fallbackPrompt)
	}

	// 2. Skills catalog — globally static per agent.
	if strings.TrimSpace(skillsCatalog) != "" {
		addSection(SectionSkills, orderSkills, sectionDisplayNames[SectionSkills], skillsCatalog)
	}

	// 3. Additive persona layer (SOUL.md).
	if soulFile != "" {
		if b, err := os.ReadFile(soulFile); err == nil && strings.TrimSpace(string(b)) != "" {
			addSection(SectionSoul, orderSoul, sectionDisplayNames[SectionSoul], string(b))
		}
	}

	// 4. Shared user profile (USER.md).
	resolvedUser := userFile
	if resolvedUser == "" && m != nil {
		resolvedUser = m.userFile
	}
	if resolvedUser != "" {
		if b, err := os.ReadFile(resolvedUser); err == nil && strings.TrimSpace(string(b)) != "" {
			addSection(SectionUser, orderUser, sectionDisplayNames[SectionUser], string(b))
		}
	}

	// 5. Long-term memory index and stems (MEMORY.md, topics/, daily/).
	if m != nil && m.root != "" {
		if b, err := os.ReadFile(filepath.Join(m.root, "MEMORY.md")); err == nil && strings.TrimSpace(string(b)) != "" {
			addSection(SectionMemory, orderMemory, sectionDisplayNames[SectionMemory], string(b))
		}

		if topics := listMarkdownStems(filepath.Join(m.root, "topics")); len(topics) > 0 {
			addSection(SectionTopics, orderTopics, sectionDisplayNames[SectionTopics],
				fmt.Sprintf("## Available Memory Topics (`memory_read`)\n%s", strings.Join(topics, ", ")))
		}

		if dailies := listRecentDailyNames(filepath.Join(m.root, "daily"), 7); len(dailies) > 0 {
			addSection(SectionDaily, orderDaily, sectionDisplayNames[SectionDaily],
				fmt.Sprintf("## Recent Daily Notes (`memory_read` / `memory_save target=DAILY`)\n%s", strings.Join(dailies, ", ")))
		}
	}

	// 6. Workspace-local instructions (CLAPBOT.md / AGENTS.md) — placed last for max cross-workspace prefix sharing.
	if workspaceDir != "" {
		for _, wf := range []string{"CLAPBOT.md", "AGENTS.md"} {
			p := filepath.Join(workspaceDir, wf)
			if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
				addSection(SectionWorkspace, orderWorkspace, fmt.Sprintf("Workspace Instructions (%s)", wf),
					fmt.Sprintf("## Workspace Instructions (%s)\n%s", wf, strings.TrimSpace(string(b))))
				break
			}
		}
	}

	// Enforce deterministic, locale-independent ordering by (Order, UTF-8 ID).
	slices.SortFunc(sections, func(a, b PromptSection) int {
		if c := cmp.Compare(a.Order, b.Order); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return sections
}

// RenderSections concatenates ordered sections into a deterministic system prompt string.
func RenderSections(sections []PromptSection) string {
	if len(sections) == 0 {
		return ""
	}
	parts := make([]string, 0, len(sections))
	for _, s := range sections {
		if strings.TrimSpace(s.Content) != "" {
			parts = append(parts, s.Content)
		}
	}
	return strings.Join(parts, "\n\n---\n\n")
}

// SectionDigests extracts the map of section ID to SHA-256 content digest.
func SectionDigests(sections []PromptSection) map[string]string {
	out := make(map[string]string, len(sections))
	for _, s := range sections {
		out[s.ID] = s.Digest
	}
	return out
}

// DiffSections compares current sections against committed digests and renders a
// concise in-history delta for any added, modified, or retired sections.
// When all sections are unchanged, it returns an empty delta string.
func DiffSections(committed map[string]string, current []PromptSection) (string, map[string]string) {
	nextDigests := SectionDigests(current)
	var blocks []string

	// Report added or updated sections in canonical static-first order.
	for _, s := range current {
		prev, existed := committed[s.ID]
		if existed && prev == s.Digest {
			continue
		}
		label := s.Title
		if label == "" {
			label = s.ID
		}
		if existed {
			blocks = append(blocks, fmt.Sprintf("[Updated section: %s — supersedes the earlier version]\n%s", label, s.Content))
		} else {
			blocks = append(blocks, fmt.Sprintf("[Added section: %s]\n%s", label, s.Content))
		}
	}

	// Report retired sections in deterministic UTF-8 key order.
	var retired []string
	for id := range committed {
		if _, ok := nextDigests[id]; !ok {
			retired = append(retired, id)
		}
	}
	slices.Sort(retired)
	for _, id := range retired {
		label := sectionDisplayNames[id]
		if label == "" {
			label = id
		}
		blocks = append(blocks, fmt.Sprintf("[Removed section: %s — no longer active]", label))
	}

	if len(blocks) == 0 {
		return "", nextDigests
	}
	return strings.Join(blocks, "\n\n"), nextDigests
}

// RenderRuntimeContext renders session-local environment metadata (excluding volatile clocks)
// and returns its text along with a SHA-256 digest for diff-gated tail injection.
func RenderRuntimeContext(agentName, workspaceDir, channel, sessionID string) (string, string) {
	return RenderRuntimeContextWithMode(agentName, workspaceDir, channel, sessionID, "")
}

// RenderRuntimeContextWithMode renders session-local environment metadata including
// execution mode (e.g. "plan") when active, returning text and its SHA-256 digest.
func RenderRuntimeContextWithMode(agentName, workspaceDir, channel, sessionID, mode string) (string, string) {
	var lines []string
	lines = append(lines, "## Runtime Context")
	if agentName != "" {
		lines = append(lines, fmt.Sprintf("- Agent: %s", agentName))
	}
	if workspaceDir != "" {
		lines = append(lines, fmt.Sprintf("- Active Workspace: %s", workspaceDir))
	}
	if channel != "" {
		lines = append(lines, fmt.Sprintf("- Channel: %s", channel))
	}
	if sessionID != "" {
		lines = append(lines, fmt.Sprintf("- Session ID: %s", sessionID))
	}
	if strings.EqualFold(strings.TrimSpace(mode), "plan") {
		lines = append(lines, "- Execution Mode: plan (READ-ONLY: mutating tools such as write_file, edit_file, and shell are blocked by policy; explore with read-only tools, propose a clear step-by-step plan, and ask the user to run `/plan off` to execute)")
	}
	text := strings.Join(lines, "\n")
	return text, sha256Hex(text)
}

// RenderTimeContext formats a minute-precision local timestamp with timezone offset
// for throttled tail injection (never placed inside the cached system prompt).
func RenderTimeContext(now time.Time) string {
	return fmt.Sprintf("Current time: %s (%s)", now.Format("2006-01-02 15:04 -07:00"), now.Weekday().String())
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
