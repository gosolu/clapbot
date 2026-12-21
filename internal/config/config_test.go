package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureLayoutAndLoadTOML(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("OPENAI_API_KEY", "sk-test-123")

	cfg, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.DefaultAgent != "main" {
		t.Fatalf("expected default_agent=main, got %q", cfg.DefaultAgent)
	}
	if cfg.DefaultProfile != "default" {
		t.Fatalf("expected default_profile=default, got %q", cfg.DefaultProfile)
	}
	defProf, ok := cfg.Profiles["default"]
	if !ok {
		t.Fatalf("missing default profile")
	}
	if defProf.APIKey != "sk-test-123" {
		t.Fatalf("expected expanded APIKey sk-test-123, got %q", defProf.APIKey)
	}

	expectedFiles := []string{
		"config.toml",
		"plugins/README.txt",
		"memory/USER.md",
		"memory/MEMORY.md",
		"agents/main/agent.toml",
		"agents/main/prompt.md",
		"agents/researcher/agent.toml",
		"agents/researcher/prompt.md",
		"agents/coder/agent.toml",
		"agents/coder/prompt.md",
	}
	for _, rel := range expectedFiles {
		if _, err := os.Stat(filepath.Join(tmp, rel)); err != nil {
			t.Errorf("expected %s to exist: %v", rel, err)
		}
	}

	expectedDirs := []string{
		"agents", "skills", "plugins", "memory/topics", "memory/daily",
		"state", "workspace", "work", "uploads", "logs",
	}
	for _, rel := range expectedDirs {
		info, err := os.Stat(filepath.Join(tmp, rel))
		if err != nil || !info.IsDir() {
			t.Errorf("expected dir %s to exist: err=%v", rel, err)
		}
	}

	if cfg.DBPath() != filepath.Join(tmp, "state", "clapbot.db") {
		t.Fatalf("unexpected DBPath: %s", cfg.DBPath())
	}

	// Editing prompt.md and removing coder must survive subsequent Load calls.
	customPrompt := "# Custom Main Prompt"
	if err := os.WriteFile(cfg.Layout.AgentPrompt("main"), []byte(customPrompt), 0600); err != nil {
		t.Fatalf("write prompt.md: %v", err)
	}
	if err := os.RemoveAll(cfg.Layout.AgentDir("coder")); err != nil {
		t.Fatalf("remove coder dir: %v", err)
	}

	// Test Save round-trip
	cfg.GatewayAddr = "127.0.0.1:9999"
	if err := Save(cfg); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Reload after Save failed: %v", err)
	}
	if reloaded.GatewayAddr != "127.0.0.1:9999" {
		t.Fatalf("expected saved gateway_addr=127.0.0.1:9999, got %q", reloaded.GatewayAddr)
	}
	gotPrompt, err := os.ReadFile(reloaded.Layout.AgentPrompt("main"))
	if err != nil || string(gotPrompt) != customPrompt {
		t.Fatalf("expected custom prompt preserved, got %q (err=%v)", string(gotPrompt), err)
	}
	if _, err := os.Stat(reloaded.Layout.AgentDir("coder")); !os.IsNotExist(err) {
		t.Fatalf("deleted default agent should not be re-seeded when agents/ is non-empty")
	}
}

func TestDetectLegacyLayout(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  string
	}{
		{
			name: "root SOUL.md",
			setup: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "SOUL.md"), []byte("old"), 0600); err != nil {
					t.Fatal(err)
				}
			},
			want: "SOUL.md",
		},
		{
			name: "root clapbot.db",
			setup: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "clapbot.db"), []byte("sqlite"), 0600); err != nil {
					t.Fatal(err)
				}
			},
			want: "clapbot.db",
		},
		{
			name: "legacy config.yaml",
			setup: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("default_profile: default\n"), 0600); err != nil {
					t.Fatal(err)
				}
			},
			want: "config.yaml",
		},
		{
			name: "config.toml with [[subagents]]",
			setup: func(t *testing.T, dir string) {
				tomlCfg := "default_profile = \"default\"\n[[subagents]]\nname = \"researcher\"\n"
				if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tomlCfg), 0600); err != nil {
					t.Fatal(err)
				}
			},
			want: "[[subagents]]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			tc.setup(t, tmp)
			_, err := Load(tmp)
			if err == nil {
				t.Fatalf("expected legacy layout error for %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error mentioning %q, got: %v", tc.want, err)
			}
		})
	}
}

func TestPathsOverridesAndExpansion(t *testing.T) {
	fakeUserHome := t.TempDir()
	t.Setenv("HOME", fakeUserHome)

	clapHome := filepath.Join(t.TempDir(), "clap")
	if err := os.MkdirAll(clapHome, 0755); err != nil {
		t.Fatal(err)
	}
	cfgContent := `default_agent = "main"
default_profile = "default"

[paths]
workspace    = "~/custom-ws"
work         = "~/custom-work"
uploads      = "~/custom-uploads"
extra_skills = ["~/my-skills"]

[profiles.default]
provider = "openai"
model = "gpt-4o"
api_key = "test"
`
	if err := os.WriteFile(filepath.Join(clapHome, "config.toml"), []byte(cfgContent), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(clapHome)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Workspace() != filepath.Join(fakeUserHome, "custom-ws") {
		t.Fatalf("unexpected expanded workspace: %s", cfg.Workspace())
	}
	if cfg.Layout.WorkDir() != filepath.Join(fakeUserHome, "custom-work") {
		t.Fatalf("unexpected expanded work dir: %s", cfg.Layout.WorkDir())
	}
	if cfg.Layout.UploadsDir() != filepath.Join(fakeUserHome, "custom-uploads") {
		t.Fatalf("unexpected expanded uploads dir: %s", cfg.Layout.UploadsDir())
	}
	extra := cfg.Layout.ExtraSkillsDirs()
	if len(extra) != 1 || extra[0] != filepath.Join(fakeUserHome, "my-skills") {
		t.Fatalf("unexpected extra_skills: %v", extra)
	}
}

func TestConfigExampleTOML(t *testing.T) {
	examplePath := filepath.Join("..", "..", "config.example.toml")
	data, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatalf("read config.example.toml: %v", err)
	}

	tmp := t.TempDir()
	targetPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(targetPath, data, 0600); err != nil {
		t.Fatalf("write temp config.toml: %v", err)
	}

	t.Setenv("OPENAI_API_KEY", "sk-test-key")
	t.Setenv("DEEPSEEK_API_KEY", "sk-deepseek-key")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-key")
	t.Setenv("GEMINI_API_KEY", "sk-gemini-key")

	cfg, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load config.example.toml failed: %v", err)
	}

	if cfg.DefaultAgent != "main" {
		t.Errorf("expected default_agent 'main', got %q", cfg.DefaultAgent)
	}
	if cfg.DefaultProfile != "default" {
		t.Errorf("expected default profile 'default', got %q", cfg.DefaultProfile)
	}
	if len(cfg.Profiles) < 4 {
		t.Errorf("expected at least 4 profiles, got %d", len(cfg.Profiles))
	}
}

func TestFxEmbedConfigDefaultsAndOverrides(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load default failed: %v", err)
	}
	if cfg.FxEmbed.IsEnabled() {
		t.Fatalf("expected FxEmbed to be disabled by default (opt-in)")
	}
	if got := cfg.FxEmbed.EffectiveTwitterBaseURL(); got != DefaultFxTwitterBaseURL {
		t.Fatalf("unexpected default TwitterBaseURL: %q", got)
	}
	if got := cfg.FxEmbed.EffectiveBlueskyBaseURL(); got != DefaultFxBlueskyBaseURL {
		t.Fatalf("unexpected default BlueskyBaseURL: %q", got)
	}

	custom := `
default_agent = "main"
default_profile = "default"

[profiles.default]
provider = "openai"
model = "gpt-4o"
api_key = "test"

[fxembed]
enabled = true
twitter_base_url = "https://fx.internal.example/"
bluesky_base_url = "https://bsky.internal.example/"
`
	if err := os.WriteFile(filepath.Join(tmp, "config.toml"), []byte(custom), 0600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load custom failed: %v", err)
	}
	if !reloaded.FxEmbed.IsEnabled() {
		t.Fatalf("expected FxEmbed to be enabled when enabled=true")
	}
	if got := reloaded.FxEmbed.EffectiveTwitterBaseURL(); got != "https://fx.internal.example" {
		t.Fatalf("unexpected TwitterBaseURL: %q", got)
	}
	if got := reloaded.FxEmbed.EffectiveBlueskyBaseURL(); got != "https://bsky.internal.example" {
		t.Fatalf("unexpected BlueskyBaseURL: %q", got)
	}
}
