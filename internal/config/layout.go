package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// PathsConfig allows overriding default storage directories in config.toml [paths].
type PathsConfig struct {
	Workspace   string   `toml:"workspace,omitempty"`
	Work        string   `toml:"work,omitempty"`
	Uploads     string   `toml:"uploads,omitempty"`
	ExtraSkills []string `toml:"extra_skills,omitempty"`
}

// Layout is the single source of truth for every path under ~/.clapbot.
type Layout struct {
	Home  string
	Paths PathsConfig
}

// NewLayout constructs a Layout rooted at homeDir (expanding leading ~/ if present).
func NewLayout(homeDir string, paths PathsConfig) Layout {
	return Layout{
		Home:  ExpandPath(homeDir),
		Paths: paths,
	}
}

func (l Layout) ConfigFile() string          { return filepath.Join(l.Home, "config.toml") }
func (l Layout) AgentsDir() string           { return filepath.Join(l.Home, "agents") }
func (l Layout) AgentDir(name string) string { return filepath.Join(l.Home, "agents", name) }
func (l Layout) AgentTOML(name string) string {
	return filepath.Join(l.Home, "agents", name, "agent.toml")
}
func (l Layout) AgentPrompt(name string) string {
	return filepath.Join(l.Home, "agents", name, "prompt.md")
}
func (l Layout) AgentSoul(name string) string {
	return filepath.Join(l.Home, "agents", name, "SOUL.md")
}
func (l Layout) AgentMemoryDir(name string) string {
	return filepath.Join(l.Home, "agents", name, "memory")
}

func (l Layout) SkillsDir() string       { return filepath.Join(l.Home, "skills") }
func (l Layout) PluginsDir() string      { return filepath.Join(l.Home, "plugins") }
func (l Layout) PluginsReadme() string   { return filepath.Join(l.Home, "plugins", "README.txt") }
func (l Layout) MemoryDir() string       { return filepath.Join(l.Home, "memory") }
func (l Layout) UserFile() string        { return filepath.Join(l.Home, "memory", "USER.md") }
func (l Layout) MemoryFile() string      { return filepath.Join(l.Home, "memory", "MEMORY.md") }
func (l Layout) MemoryTopicsDir() string { return filepath.Join(l.Home, "memory", "topics") }
func (l Layout) MemoryDailyDir() string  { return filepath.Join(l.Home, "memory", "daily") }
func (l Layout) StateDir() string        { return filepath.Join(l.Home, "state") }
func (l Layout) SpillsDir() string       { return filepath.Join(l.Home, "state", "spills") }
func (l Layout) DBPath() string          { return filepath.Join(l.Home, "state", "clapbot.db") }
func (l Layout) LogsDir() string         { return filepath.Join(l.Home, "logs") }
func (l Layout) LogFile() string         { return filepath.Join(l.Home, "logs", "clapbot.log") }

func (l Layout) WorkspaceDir() string {
	if p := strings.TrimSpace(l.Paths.Workspace); p != "" {
		return ExpandPath(p)
	}
	return filepath.Join(l.Home, "workspace")
}

func (l Layout) WorkDir() string {
	if p := strings.TrimSpace(l.Paths.Work); p != "" {
		return ExpandPath(p)
	}
	return filepath.Join(l.Home, "work")
}

func (l Layout) UploadsDir() string {
	if p := strings.TrimSpace(l.Paths.Uploads); p != "" {
		return ExpandPath(p)
	}
	return filepath.Join(l.Home, "uploads")
}

func (l Layout) ExtraSkillsDirs() []string {
	var out []string
	for _, p := range l.Paths.ExtraSkills {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, ExpandPath(trimmed))
		}
	}
	return out
}

// DetectLegacy returns a descriptive error if l.Home contains legacy v1 layout artifacts
// (root SOUL.md/USER.md/MEMORY.md/clapbot.db/config.yaml, or [[subagents]] in config.toml).
func (l Layout) DetectLegacy() error {
	if l.Home == "" {
		return nil
	}
	var found []string
	for _, name := range []string{"SOUL.md", "USER.md", "MEMORY.md", "clapbot.db", "config.yaml"} {
		if _, err := os.Stat(filepath.Join(l.Home, name)); err == nil {
			found = append(found, name)
		}
	}

	if raw, err := os.ReadFile(l.ConfigFile()); err == nil {
		var probe struct {
			Subagents []any `toml:"subagents"`
		}
		if err := toml.Unmarshal(raw, &probe); err == nil && len(probe.Subagents) > 0 {
			found = append(found, "config.toml ([[subagents]])")
		}
	}

	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf(
		"legacy clapbot home layout detected in %s (%s); clapbot now uses agents/, memory/, and state/ without automatic migration — move or back up the directory (e.g. `mv %s %s.old`) or set CLAPBOT_HOME to a new path",
		l.Home, strings.Join(found, ", "), l.Home, l.Home,
	)
}
