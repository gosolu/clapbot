package agents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gosolu/clapbot/internal/config"
)

func TestLoadAllAndValidateDefaults(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	specs, err := LoadAll(cfg.Layout)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if err := Validate(specs, cfg); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(specs) != 3 {
		t.Fatalf("expected 3 seeded agents, got %d", len(specs))
	}

	mainSpec := specs["main"]
	if mainSpec == nil || mainSpec.Subagent || mainSpec.MaxTurns != 25 || mainSpec.Memory.Scope != MemoryScopeShared {
		t.Fatalf("unexpected main spec: %+v", mainSpec)
	}
	if mainSpec.Prompt != cfg.Layout.AgentPrompt("main") || mainSpec.Soul != cfg.Layout.AgentSoul("main") {
		t.Fatalf("unexpected prompt/soul paths: %s / %s", mainSpec.Prompt, mainSpec.Soul)
	}

	resSpec := specs["researcher"]
	if resSpec == nil || !resSpec.Subagent || resSpec.MaxTurns != 15 {
		t.Fatalf("unexpected researcher spec: %+v", resSpec)
	}
	if !resSpec.Tools.Permits("web_search") || !resSpec.Tools.Permits("twitter_search") || !resSpec.Tools.Permits("bluesky_search") || !resSpec.Tools.Permits("read_file") || resSpec.Tools.Permits("shell") {
		t.Fatalf("unexpected researcher tool filter behavior: %+v", resSpec.Tools)
	}
}

func TestFilterPermits(t *testing.T) {
	f := Filter{
		Allow: []string{"web_*", "memory_*", "read_file"},
		Deny:  []string{"memory_save"},
	}
	if !f.Permits("web_search") || !f.Permits("memory_read") || !f.Permits("read_file") {
		t.Fatalf("expected allowed tools to pass")
	}
	if f.Permits("memory_save") || f.Permits("shell") {
		t.Fatalf("expected denied or non-matching tools to be rejected")
	}

	open := Filter{Deny: []string{"shell"}}
	if !open.Permits("read_file") || open.Permits("shell") {
		t.Fatalf("expected empty allow to allow everything except deny")
	}
}

func TestValidationErrors(t *testing.T) {
	t.Run("name dir mismatch", func(t *testing.T) {
		tmp := t.TempDir()
		cfg, err := config.Load(tmp)
		if err != nil {
			t.Fatal(err)
		}
		badDir := cfg.Layout.AgentDir("wrong-dir")
		if err := os.MkdirAll(badDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badDir, "agent.toml"), []byte("name = \"other\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err = LoadAll(cfg.Layout)
		if err == nil || !strings.Contains(err.Error(), "must match directory name") {
			t.Fatalf("expected name mismatch error, got: %v", err)
		}
	})

	t.Run("unknown profile", func(t *testing.T) {
		tmp := t.TempDir()
		cfg, err := config.Load(tmp)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.Layout.AgentTOML("coder"), []byte("name = \"coder\"\nprofile = \"nonexistent\"\nsubagent = true\n"), 0600); err != nil {
			t.Fatal(err)
		}
		specs, err := LoadAll(cfg.Layout)
		if err != nil {
			t.Fatal(err)
		}
		err = Validate(specs, cfg)
		if err == nil || !strings.Contains(err.Error(), "nonexistent") {
			t.Fatalf("expected unknown profile error, got: %v", err)
		}
	})

	t.Run("missing default_agent", func(t *testing.T) {
		tmp := t.TempDir()
		cfg, err := config.Load(tmp)
		if err != nil {
			t.Fatal(err)
		}
		specs, err := LoadAll(cfg.Layout)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DefaultAgent = "ghost"
		err = Validate(specs, cfg)
		if err == nil || !strings.Contains(err.Error(), "ghost") {
			t.Fatalf("expected missing default_agent error, got: %v", err)
		}
	})

	t.Run("default_agent marked subagent", func(t *testing.T) {
		tmp := t.TempDir()
		cfg, err := config.Load(tmp)
		if err != nil {
			t.Fatal(err)
		}
		specs, err := LoadAll(cfg.Layout)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DefaultAgent = "researcher"
		err = Validate(specs, cfg)
		if err == nil || !strings.Contains(err.Error(), "subagent = true") {
			t.Fatalf("expected subagent default_agent error, got: %v", err)
		}
	})

	t.Run("missing prompt.md and SOUL.md allowed", func(t *testing.T) {
		tmp := t.TempDir()
		cfg, err := config.Load(tmp)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(cfg.Layout.AgentPrompt("coder"))
		specs, err := LoadAll(cfg.Layout)
		if err != nil {
			t.Fatalf("LoadAll: %v", err)
		}
		if err := Validate(specs, cfg); err != nil {
			t.Fatalf("expected missing prompt.md to be allowed, got: %v", err)
		}
	})
}
