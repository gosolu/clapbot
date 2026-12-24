package agents

import (
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/react"
	"github.com/pelletier/go-toml/v2"
)

const (
	MemoryScopeShared  = "shared"
	MemoryScopePrivate = "private"
	MemoryScopeNone    = "none"
)

// Filter configures allow/deny glob patterns (path.Match syntax) for tools or skills.
// An empty Allow list permits everything not matched by Deny.
type Filter struct {
	Allow []string `toml:"allow,omitempty"`
	Deny  []string `toml:"deny,omitempty"`
}

// Validate checks that all glob patterns in Allow and Deny compile cleanly.
func (f Filter) Validate() error {
	for _, pat := range f.Allow {
		if _, err := path.Match(pat, ""); err != nil {
			return fmt.Errorf("invalid allow pattern %q: %w", pat, err)
		}
	}
	for _, pat := range f.Deny {
		if _, err := path.Match(pat, ""); err != nil {
			return fmt.Errorf("invalid deny pattern %q: %w", pat, err)
		}
	}
	return nil
}

// Permits reports whether name passes the allow and deny filters.
func (f Filter) Permits(name string) bool {
	if len(f.Allow) > 0 {
		matched := false
		for _, pat := range f.Allow {
			if ok, _ := path.Match(pat, name); ok {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, pat := range f.Deny {
		if ok, _ := path.Match(pat, name); ok {
			return false
		}
	}
	return true
}

// MemorySpec configures an agent's memory scope.
type MemorySpec struct {
	Scope string `toml:"scope,omitempty"` // shared (default) | private | none
}

// Spec describes an agent loaded from ~/.clapbot/agents/<name>/agent.toml.
type Spec struct {
	Name        string                    `toml:"name"`
	Description string                    `toml:"description"`
	Profile     string                    `toml:"profile,omitempty"`
	MaxTurns    int                       `toml:"max_turns,omitempty"`
	Subagent    bool                      `toml:"subagent,omitempty"`
	Fork        bool                      `toml:"fork,omitempty"`
	Workspace   string                    `toml:"workspace,omitempty"`
	Tools       Filter                    `toml:"tools,omitempty"`
	Skills      Filter                    `toml:"skills,omitempty"`
	Permissions *config.PermissionsConfig `toml:"permissions,omitempty"`
	CodeMode    *config.CodeModeConfig    `toml:"codemode,omitempty"`
	Memory      MemorySpec                `toml:"memory,omitempty"`

	Dir    string `toml:"-"` // agents/<name>
	Prompt string `toml:"-"` // agents/<name>/prompt.md (system prompt, read-only to tools)
	Soul   string `toml:"-"` // agents/<name>/SOUL.md (optional additive persona)
}

// EffectiveProfile returns the profile alias configured for this agent,
// falling back to defaultProfile when empty.
func (s *Spec) EffectiveProfile(defaultProfile string) string {
	if p := strings.TrimSpace(s.Profile); p != "" {
		return p
	}
	return defaultProfile
}

// LoadAll discovers and parses every agent directory under l.AgentsDir().
func LoadAll(l config.Layout) (map[string]*Spec, error) {
	agentsDir := l.AgentsDir()
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		return nil, fmt.Errorf("read agents dir %s: %w", agentsDir, err)
	}

	specs := make(map[string]*Spec)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirName := e.Name()
		tomlPath := l.AgentTOML(dirName)
		raw, err := os.ReadFile(tomlPath)
		if err != nil {
			return nil, fmt.Errorf("agent %q: read %s: %w", dirName, tomlPath, err)
		}

		var spec Spec
		if err := toml.Unmarshal(raw, &spec); err != nil {
			return nil, fmt.Errorf("agent %q: parse %s: %w", dirName, tomlPath, err)
		}
		if spec.Name != dirName {
			return nil, fmt.Errorf("agent %q: name in agent.toml (%q) must match directory name", dirName, spec.Name)
		}
		if err := react.ValidateSkillName(spec.Name); err != nil {
			return nil, fmt.Errorf("agent %q: invalid name: %w", dirName, err)
		}

		spec.Memory.Scope = strings.ToLower(strings.TrimSpace(spec.Memory.Scope))
		if spec.Memory.Scope == "" {
			spec.Memory.Scope = MemoryScopeShared
		}
		if spec.MaxTurns <= 0 {
			if spec.Subagent {
				spec.MaxTurns = 15
			} else {
				spec.MaxTurns = 25
			}
		}
		if spec.Workspace != "" {
			spec.Workspace = config.ExpandPath(spec.Workspace)
		}
		spec.Dir = l.AgentDir(dirName)
		spec.Prompt = l.AgentPrompt(dirName)
		spec.Soul = l.AgentSoul(dirName)

		specs[spec.Name] = &spec
	}
	return specs, nil
}

// Validate checks cross-references and invariants across all loaded agent specs and config.
func Validate(specs map[string]*Spec, cfg *config.Config) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	if len(specs) == 0 {
		return fmt.Errorf("no agents found in %s", cfg.Layout.AgentsDir())
	}

	defName := strings.TrimSpace(cfg.DefaultAgent)
	if defName == "" {
		defName = "main"
	}
	defSpec, ok := specs[defName]
	if !ok {
		return fmt.Errorf("default_agent %q not found in %s", defName, cfg.Layout.AgentsDir())
	}
	if defSpec.Subagent {
		return fmt.Errorf("default_agent %q cannot have subagent = true", defName)
	}

	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sort.Strings(names)

	if err := validateCodeModeConfig("global", cfg.CodeMode); err != nil {
		return err
	}

	for _, name := range names {
		spec := specs[name]
		if err := react.ValidateSkillName(spec.Name); err != nil {
			return fmt.Errorf("agent %q: invalid name: %w", name, err)
		}

		prof := spec.EffectiveProfile(cfg.DefaultProfile)
		if _, exists := cfg.Profiles[prof]; !exists {
			return fmt.Errorf("agent %q: profile %q is not defined in [profiles]", name, prof)
		}

		scope := spec.Memory.Scope
		if scope == "" {
			scope = MemoryScopeShared
		}
		switch scope {
		case MemoryScopeShared, MemoryScopePrivate, MemoryScopeNone:
		default:
			return fmt.Errorf("agent %q: invalid memory.scope %q (must be shared, private, or none)", name, scope)
		}

		if err := spec.Tools.Validate(); err != nil {
			return fmt.Errorf("agent %q tools filter: %w", name, err)
		}
		if err := spec.Skills.Validate(); err != nil {
			return fmt.Errorf("agent %q skills filter: %w", name, err)
		}

		if spec.Permissions != nil {
			mode := strings.ToLower(strings.TrimSpace(spec.Permissions.Mode))
			if mode != "" && mode != "allow_all" && mode != "rules" {
				return fmt.Errorf("agent %q: invalid permissions.mode %q (must be allow_all or rules)", name, spec.Permissions.Mode)
			}
		}

		if spec.CodeMode != nil {
			if err := validateCodeModeConfig(fmt.Sprintf("agent %q", name), *spec.CodeMode); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateCodeModeConfig(scope string, cm config.CodeModeConfig) error {
	mode := strings.ToLower(strings.TrimSpace(cm.Mode))
	if mode != "" && mode != "hybrid" && mode != "only" {
		return fmt.Errorf("%s codemode.mode %q must be \"hybrid\" or \"only\"", scope, cm.Mode)
	}
	for _, pat := range cm.Pinned {
		if _, err := path.Match(pat, ""); err != nil {
			return fmt.Errorf("%s codemode.pinned invalid pattern %q: %w", scope, pat, err)
		}
	}
	return nil
}
