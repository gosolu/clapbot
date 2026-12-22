package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/gosolu/clapbot/internal/agents"
	"github.com/gosolu/clapbot/internal/config"
	builtin_skills "github.com/gosolu/clapbot/skills/builtin"
	"github.com/gosolu/react"
)

// skillLoader dynamically discovers, filters, and validates progressive-disclosure
// SKILL.md skills from configured directories on demand using gosolu/react's
// SkillRegistry and SkillSource primitives.
type skillLoader struct {
	cfg              *config.Config
	defaultWorkspace string
	filter           agents.Filter
}

func newSkillLoader(cfg *config.Config, defaultWorkspace string, filter agents.Filter) *skillLoader {
	return &skillLoader{
		cfg:              cfg,
		defaultWorkspace: strings.TrimSpace(defaultWorkspace),
		filter:           filter,
	}
}

func (l *skillLoader) sourcesFor(workspaceDir string) []react.SkillSource {
	ws := strings.TrimSpace(workspaceDir)
	if ws == "" {
		ws = l.defaultWorkspace
	}

	sources := []react.SkillSource{
		builtin_skills.SkillSource(),
	}

	seenDirs := make(map[string]bool)
	addDir := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if seenDirs[clean] {
			return
		}
		seenDirs[clean] = true
		sources = append(sources, react.SkillDir(clean))
	}

	addDir(l.cfg.Layout.SkillsDir())
	for _, dir := range l.cfg.Layout.ExtraSkillsDirs() {
		addDir(dir)
	}
	if ws != "" {
		addDir(filepath.Join(ws, ".clapbot", "skills"))
	}
	for _, dir := range react.StandardSkillDirs(ws) {
		addDir(dir)
	}
	return sources
}

// Load scans configured skill sources for workspaceDir (falling back to the
// loader's default workspace), applies the agent's skill filter, prunes invalid
// skills, and returns a fresh react.SkillRegistry.
func (l *skillLoader) Load(workspaceDir string) *react.SkillRegistry {
	reg := react.NewSkillRegistry()
	if l == nil || l.cfg == nil {
		return reg
	}
	for _, src := range l.sourcesFor(workspaceDir) {
		skills, err := src.Skills()
		if err != nil {
			slog.Debug("skipped invalid skill while loading skills", "error", err)
		}
		for _, sk := range skills {
			if sk == nil {
				continue
			}
			if !l.filter.Permits(sk.Name) {
				continue
			}
			if err := sk.Validate(); err != nil {
				slog.Debug("pruned invalid skill while loading skills", "skill", sk.Name, "error", err)
				continue
			}
			if err := reg.Add(sk); err != nil {
				// Earlier source wins on duplicate skill names, matching react.SkillRegistry.Load.
				slog.Debug("skipped duplicate skill while loading skills", "skill", sk.Name, "error", err)
			}
		}
	}
	return reg
}

// List returns the latest discovered skills sorted by name.
func (l *skillLoader) List(workspaceDir string) []*react.Skill {
	return l.Load(workspaceDir).List()
}

// Catalog renders the latest system-prompt skills catalog section.
func (l *skillLoader) Catalog(workspaceDir string) string {
	return l.Load(workspaceDir).Catalog()
}

// Tools returns dynamic wrappers for gosolu/react's activate_skill and
// read_skill_file tools that resolve the latest skills on each invocation.
func (l *skillLoader) Tools(wsFunc func(context.Context) string) []react.Tool {
	baseTools := react.NewSkillRegistry().Tools()
	out := make([]react.Tool, 0, len(baseTools))
	for _, bt := range baseTools {
		out = append(out, dynamicSkillTool{
			spec:   bt.Spec(),
			loader: l,
			wsFunc: wsFunc,
		})
	}
	return out
}

type dynamicSkillTool struct {
	spec   react.ToolSpec
	loader *skillLoader
	wsFunc func(context.Context) string
}

func (t dynamicSkillTool) Spec() react.ToolSpec {
	return t.spec
}

func (t dynamicSkillTool) Call(ctx context.Context, args json.RawMessage) (react.ToolResult, error) {
	ws := ""
	if t.wsFunc != nil {
		ws = t.wsFunc(ctx)
	}
	reg := t.loader.Load(ws)
	for _, tool := range reg.Tools() {
		if tool.Spec().Name == t.spec.Name {
			return tool.Call(ctx, args)
		}
	}
	return react.ErrorResult(fmt.Sprintf("skill tool %q unavailable", t.spec.Name)), nil
}
