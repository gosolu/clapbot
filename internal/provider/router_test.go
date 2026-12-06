package provider

import (
	"context"
	"iter"
	"testing"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/react"
	"github.com/gosolu/react/provider/mock"
)

func TestRouterProfilesAndFallback(t *testing.T) {
	cfg := &config.Config{
		DefaultProfile: "default",
		Profiles: map[string]config.ProfileConfig{
			"default": {
				Provider: "mock",
				Model:    "mock-gpt",
			},
			"fast": {
				Provider: "mock",
				Model:    "mock-mini",
			},
		},
	}

	router, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	mockDefault := mock.New(mock.Text("response from default"))
	mockFast := mock.New(mock.Text("response from fast"))
	router.RegisterProfile("default", cfg.Profiles["default"], mockDefault)
	router.RegisterProfile("fast", cfg.Profiles["fast"], mockFast)

	if !router.HasProfile("default") || !router.HasProfile("fast") {
		t.Fatalf("expected router to have default and fast profiles")
	}
	if router.HasProfile("nonexistent") {
		t.Fatalf("expected false for nonexistent profile")
	}

	profiles := router.Profiles()
	if len(profiles) != 2 || profiles[0] != "default" || profiles[1] != "fast" {
		t.Fatalf("unexpected profiles: %v", profiles)
	}

	ctx := context.Background()

	// Call with fast profile
	respFast, err := router.Generate(ctx, &react.Request{
		Model: "fast",
		Messages: []react.Message{
			react.UserText("hello"),
		},
	})
	if err != nil {
		t.Fatalf("Generate(fast): %v", err)
	}
	if respFast.Message.Text() != "response from fast" {
		t.Fatalf("expected 'response from fast', got %q", respFast.Message.Text())
	}

	// Call with empty profile (should fallback to default)
	respDef, err := router.Generate(ctx, &react.Request{
		Model: "",
		Messages: []react.Message{
			react.UserText("hello"),
		},
	})
	if err != nil {
		t.Fatalf("Generate(default fallback): %v", err)
	}
	if respDef.Message.Text() != "response from default" {
		t.Fatalf("expected 'response from default', got %q", respDef.Message.Text())
	}
}

func TestBuildProviderGemini(t *testing.T) {
	// Native Gemini API
	pNative, err := buildProvider(config.ProfileConfig{
		Provider: "gemini",
		APIKey:   "test-key",
	})
	if err != nil {
		t.Fatalf("buildProvider(gemini native): %v", err)
	}
	if pNative.Name() != "gemini" {
		t.Fatalf("expected provider name 'gemini', got %q", pNative.Name())
	}

	// OpenAI-compatible Chat Completions endpoint
	pChat, err := buildProvider(config.ProfileConfig{
		Provider: "gemini",
		APIKey:   "test-key",
		WireAPI:  "chat",
	})
	if err != nil {
		t.Fatalf("buildProvider(gemini chat): %v", err)
	}
	if pChat.Name() != "gemini" {
		t.Fatalf("expected provider name 'gemini', got %q", pChat.Name())
	}

	// Provider alias "google"
	pGoogle, err := buildProvider(config.ProfileConfig{
		Provider: "google",
		APIKey:   "test-key",
	})
	if err != nil {
		t.Fatalf("buildProvider(google alias): %v", err)
	}
	if pGoogle.Name() != "gemini" {
		t.Fatalf("expected provider name 'gemini', got %q", pGoogle.Name())
	}

	// API key fallback from GEMINI_API_KEY env
	t.Setenv("GEMINI_API_KEY", "env-gemini-key")
	pEnv, err := buildProvider(config.ProfileConfig{
		Provider: "gemini",
	})
	if err != nil {
		t.Fatalf("buildProvider(gemini env fallback): %v", err)
	}
	if pEnv.Name() != "gemini" {
		t.Fatalf("expected provider name 'gemini', got %q", pEnv.Name())
	}

	// End-to-end NewRouter with gemini profile
	cfg := &config.Config{
		DefaultProfile: "gemini",
		Profiles: map[string]config.ProfileConfig{
			"gemini": {
				Provider: "gemini",
				Model:    "gemini-3.8-flash",
				APIKey:   "test-gemini-key",
			},
		},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter with gemini profile: %v", err)
	}
	if !r.HasProfile("gemini") {
		t.Fatalf("expected router to have gemini profile")
	}
	desc, ok := r.Describe("gemini")
	if !ok || desc.Model != "gemini-3.8-flash" || desc.Provider != "gemini" {
		t.Fatalf("unexpected describe info: %+v", desc)
	}
}

func TestBuildProviderAllTypes(t *testing.T) {
	tests := []struct {
		name     string
		cfg      config.ProfileConfig
		wantName string
		wantErr  bool
	}{
		{
			name:     "openai default",
			cfg:      config.ProfileConfig{Provider: "openai", APIKey: "k"},
			wantName: "openai",
		},
		{
			name:     "empty defaults to openai",
			cfg:      config.ProfileConfig{APIKey: "k"},
			wantName: "openai",
		},
		{
			name:     "openai responses wire api",
			cfg:      config.ProfileConfig{Provider: "openai", APIKey: "k", WireAPI: "responses"},
			wantName: "openai",
		},
		{
			name:     "anthropic",
			cfg:      config.ProfileConfig{Provider: "anthropic", APIKey: "k"},
			wantName: "anthropic",
		},
		{
			name:     "deepseek",
			cfg:      config.ProfileConfig{Provider: "deepseek", APIKey: "k"},
			wantName: "deepseek",
		},
		{
			name:     "deepseek responses wire api",
			cfg:      config.ProfileConfig{Provider: "deepseek", APIKey: "k", WireAPI: "responses"},
			wantName: "deepseek",
		},
		{
			name:     "opencode",
			cfg:      config.ProfileConfig{Provider: "opencode", APIKey: "k"},
			wantName: "opencode-go",
		},
		{
			name:     "opencode responses wire api",
			cfg:      config.ProfileConfig{Provider: "opencode", APIKey: "k", WireAPI: "responses"},
			wantName: "opencode-go",
		},
		{
			name:     "mock",
			cfg:      config.ProfileConfig{Provider: "mock"},
			wantName: "mock",
		},
		{
			name:    "unsupported provider",
			cfg:     config.ProfileConfig{Provider: "unknown-provider"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := buildProvider(tt.cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for provider %q, got nil", tt.cfg.Provider)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildProvider(%+v): %v", tt.cfg, err)
			}
			if p.Name() != tt.wantName {
				t.Fatalf("provider name = %q, want %q", p.Name(), tt.wantName)
			}
		})
	}
}

type spyProvider struct {
	name string
	last *react.Request
}

func (s *spyProvider) Name() string { return s.name }
func (s *spyProvider) Generate(_ context.Context, req *react.Request) (*react.Response, error) {
	s.last = req
	return &react.Response{Message: react.AssistantText("ok"), StopReason: react.StopEnd}, nil
}
func (s *spyProvider) Stream(_ context.Context, req *react.Request) iter.Seq2[react.StreamEvent, error] {
	s.last = req
	return func(yield func(react.StreamEvent, error) bool) {
		yield(react.StreamEvent{Type: react.StreamTextDelta, Text: "ok"}, nil)
		yield(react.StreamEvent{Type: react.StreamDone, StopReason: react.StopEnd}, nil)
	}
}

func TestRouterConsecutiveUserMergeAndProviderCacheControls(t *testing.T) {
	cfg := &config.Config{DefaultProfile: "deepseek", Profiles: map[string]config.ProfileConfig{}}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	dsSpy := &spyProvider{name: "deepseek"}
	antSpy := &spyProvider{name: "anthropic"}
	oaiSpy := &spyProvider{name: "openai"}
	oaiCustomSpy := &spyProvider{name: "openai"}

	r.RegisterProfile("deepseek", config.ProfileConfig{Provider: "deepseek", Model: "deepseek-reasoner"}, dsSpy)
	r.RegisterProfile("anthropic", config.ProfileConfig{Provider: "anthropic", Model: "claude-sonnet-4-5"}, antSpy)
	r.RegisterProfile("openai", config.ProfileConfig{Provider: "openai", Model: "gpt-4o"}, oaiSpy)
	r.RegisterProfile("openai-proxy", config.ProfileConfig{Provider: "openai", Model: "gpt-4o", BaseURL: "https://proxy.example.com/v1"}, oaiCustomSpy)

	ctx := react.WithRunContext(t.Context(), &react.RunContext{SessionID: "sess_42"})
	baseMsgs := []react.Message{
		react.UserText("<system-reminder>\nRuntime\n</system-reminder>"),
		react.UserText("Hello"),
		react.AssistantText("Hi!"),
		react.UserText("<system-reminder>\nClock\n</system-reminder>"),
		{Role: react.RoleUser, Content: []react.Part{react.TextPart("Look at this"), react.ImageURLPart("https://example.com/a.png")}},
	}

	// 1. DeepSeek: consecutive user messages merged, no unknown Extra fields injected.
	if _, err := r.Generate(ctx, &react.Request{Model: "deepseek", System: "SYS", Messages: baseMsgs}); err != nil {
		t.Fatalf("Generate deepseek: %v", err)
	}
	if len(dsSpy.last.Messages) != 3 {
		t.Fatalf("expected 3 merged messages for deepseek, got %d: %+v", len(dsSpy.last.Messages), dsSpy.last.Messages)
	}
	if got := dsSpy.last.Messages[0].Text(); got != "<system-reminder>\nRuntime\n</system-reminder>\n\nHello" {
		t.Fatalf("unexpected merged first user message: %q", got)
	}
	if len(dsSpy.last.Messages[2].Content) != 2 || dsSpy.last.Messages[2].Content[1].Type != react.PartImage {
		t.Fatalf("expected image part preserved in merged message, got: %+v", dsSpy.last.Messages[2].Content)
	}
	if len(dsSpy.last.Extra) != 0 {
		t.Fatalf("expected clean Extra for deepseek, got: %+v", dsSpy.last.Extra)
	}

	// 2. Anthropic: system wrapped with cache_control ephemeral.
	if _, err := r.Generate(ctx, &react.Request{Model: "anthropic", System: "STATIC_SYS", Messages: []react.Message{react.UserText("hi")}}); err != nil {
		t.Fatalf("Generate anthropic: %v", err)
	}
	sysBlocks, ok := antSpy.last.Extra["system"].([]map[string]any)
	if !ok || len(sysBlocks) != 1 || sysBlocks[0]["text"] != "STATIC_SYS" {
		t.Fatalf("expected anthropic system cache_control block, got: %#v", antSpy.last.Extra["system"])
	}
	cc, ok := sysBlocks[0]["cache_control"].(map[string]string)
	if !ok || cc["type"] != "ephemeral" {
		t.Fatalf("expected ephemeral cache_control, got: %#v", sysBlocks[0]["cache_control"])
	}

	// 3. Official OpenAI: prompt_cache_key set from RunContext.SessionID.
	if _, err := r.Generate(ctx, &react.Request{Model: "openai", System: "SYS", Messages: []react.Message{react.UserText("hi")}}); err != nil {
		t.Fatalf("Generate openai: %v", err)
	}
	if got := oaiSpy.last.Extra["prompt_cache_key"]; got != "clapbot:sess_42" {
		t.Fatalf("expected prompt_cache_key=clapbot:sess_42, got %#v", got)
	}

	// 4. Custom OpenAI proxy: must NOT inject prompt_cache_key.
	if _, err := r.Generate(ctx, &react.Request{Model: "openai-proxy", System: "SYS", Messages: []react.Message{react.UserText("hi")}}); err != nil {
		t.Fatalf("Generate openai-proxy: %v", err)
	}
	if _, exists := oaiCustomSpy.last.Extra["prompt_cache_key"]; exists {
		t.Fatalf("custom OpenAI base URL should not receive prompt_cache_key, got %#v", oaiCustomSpy.last.Extra)
	}
}
