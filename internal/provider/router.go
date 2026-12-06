package provider

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	neturl "net/url"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/react"
	rprovider "github.com/gosolu/react/provider"
	"github.com/gosolu/react/provider/anthropic"
	"github.com/gosolu/react/provider/deepseek"
	"github.com/gosolu/react/provider/gemini"
	"github.com/gosolu/react/provider/mock"
	"github.com/gosolu/react/provider/openai"
	"github.com/gosolu/react/provider/opencode"
)

type profileEntry struct {
	alias    string
	cfg      config.ProfileConfig
	provider react.Provider
}

// Router implements react.Provider and routes model calls by profile alias.
type Router struct {
	mu             sync.RWMutex
	defaultProfile string
	entries        map[string]profileEntry
}

// NewRouter constructs a multi-profile Router from configuration.
func NewRouter(cfg *config.Config) (*Router, error) {
	r := &Router{
		defaultProfile: cfg.DefaultProfile,
		entries:        make(map[string]profileEntry, len(cfg.Profiles)),
	}
	if r.defaultProfile == "" {
		r.defaultProfile = "default"
	}
	for alias, pcfg := range cfg.Profiles {
		p, err := buildProvider(pcfg)
		if err != nil {
			return nil, fmt.Errorf("provider profile %q: %w", alias, err)
		}
		r.entries[alias] = profileEntry{
			alias:    alias,
			cfg:      pcfg,
			provider: p,
		}
	}
	return r, nil
}

func buildProvider(pcfg config.ProfileConfig) (react.Provider, error) {
	apiType := rprovider.APITypeChatCompletions
	if strings.EqualFold(pcfg.WireAPI, "responses") {
		apiType = rprovider.APITypeResponses
	}

	switch strings.ToLower(strings.TrimSpace(pcfg.Provider)) {
	case "openai", "":
		return openai.New(rprovider.Config{
			APIKey:  pcfg.APIKey,
			BaseURL: pcfg.BaseURL,
			APIType: apiType,
		}), nil
	case "anthropic":
		return anthropic.New(rprovider.Config{
			APIKey:  pcfg.APIKey,
			BaseURL: pcfg.BaseURL,
		}), nil
	case "deepseek":
		return deepseek.New(rprovider.Config{
			APIKey:  pcfg.APIKey,
			BaseURL: pcfg.BaseURL,
			APIType: apiType,
		}), nil
	case "gemini", "google":
		apiKey := pcfg.APIKey
		if apiKey == "" {
			apiKey = os.Getenv("GEMINI_API_KEY")
			if apiKey == "" {
				apiKey = os.Getenv("GOOGLE_API_KEY")
			}
		}
		gCfg := rprovider.Config{
			APIKey:  apiKey,
			BaseURL: pcfg.BaseURL,
		}
		if strings.EqualFold(pcfg.WireAPI, "chat") || strings.EqualFold(pcfg.WireAPI, "chat_completions") || strings.EqualFold(pcfg.WireAPI, "openai") {
			return gemini.NewChatCompletions(gCfg), nil
		}
		return gemini.New(gCfg), nil
	case "opencode":
		return opencode.New(rprovider.Config{
			APIKey:  pcfg.APIKey,
			BaseURL: pcfg.BaseURL,
			APIType: apiType,
		}), nil
	case "mock":
		return mock.New(mock.Text("(mock response)")), nil
	default:
		return nil, fmt.Errorf("unsupported provider type %q", pcfg.Provider)
	}
}

// RegisterProfile adds or replaces a profile entry at runtime (useful for tests or live reload).
func (r *Router) RegisterProfile(alias string, pcfg config.ProfileConfig, p react.Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = map[string]profileEntry{}
	}
	r.entries[alias] = profileEntry{
		alias:    alias,
		cfg:      pcfg,
		provider: p,
	}
}

// Profiles returns sorted profile names and their configuration.
func (r *Router) Profiles() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.entries))
	for k := range r.entries {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Describe returns human-readable info for a profile alias.
func (r *Router) Describe(alias string) (config.ProfileConfig, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if alias == "" {
		alias = r.defaultProfile
	}
	e, ok := r.entries[alias]
	return e.cfg, ok
}

// HasProfile reports whether a profile alias exists.
func (r *Router) HasProfile(alias string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.entries[alias]
	return ok
}

// DefaultProfile returns the default profile alias.
func (r *Router) DefaultProfile() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.defaultProfile
}

// Name implements react.Provider.
func (r *Router) Name() string {
	return "clapbot-router"
}

func (r *Router) resolve(ctx context.Context, req *react.Request) (react.Provider, *react.Request, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	target := strings.TrimSpace(req.Model)
	if target == "" {
		target = r.defaultProfile
	}

	if entry, ok := r.entries[target]; ok {
		return entry.provider, prepareRoutedRequest(ctx, req, entry.cfg, true), nil
	}

	// Fallback to default profile's provider with req.Model preserved if set.
	if entry, ok := r.entries[r.defaultProfile]; ok {
		return entry.provider, prepareRoutedRequest(ctx, req, entry.cfg, false), nil
	}

	// Pick any available profile if default is missing.
	for _, entry := range r.entries {
		return entry.provider, prepareRoutedRequest(ctx, req, entry.cfg, false), nil
	}
	return nil, nil, fmt.Errorf("no model profiles configured")
}

func prepareRoutedRequest(ctx context.Context, req *react.Request, pcfg config.ProfileConfig, overrideModel bool) *react.Request {
	cloned := *req
	if overrideModel || cloned.Model == "" {
		cloned.Model = pcfg.Model
	}
	cloned.Messages = MergeConsecutiveUserMessages(cloned.Messages)
	applyProviderCacheControls(ctx, &cloned, pcfg)
	return &cloned
}

// MergeConsecutiveUserMessages deterministically merges adjacent RoleUser messages
// into a single RoleUser message without mutating msgs. This preserves append-only
// KV prefix stability while satisfying strict user/assistant alternation required
// by reasoning models such as deepseek-reasoner.
func MergeConsecutiveUserMessages(msgs []react.Message) []react.Message {
	if len(msgs) <= 1 {
		return msgs
	}
	needsMerge := false
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Role == react.RoleUser && msgs[i-1].Role == react.RoleUser {
			needsMerge = true
			break
		}
	}
	if !needsMerge {
		return msgs
	}

	out := make([]react.Message, 0, len(msgs))
	for _, m := range msgs {
		if len(out) > 0 && m.Role == react.RoleUser && out[len(out)-1].Role == react.RoleUser {
			out[len(out)-1] = combineUserMessages(out[len(out)-1], m)
			continue
		}
		out = append(out, m.Clone())
	}
	return out
}

func combineUserMessages(a, b react.Message) react.Message {
	// Fast path: both messages contain only text parts -> merge into a single text part separated by "\n\n".
	if isTextOnlyParts(a.Content) && isTextOnlyParts(b.Content) {
		ta := a.Text()
		tb := b.Text()
		switch {
		case ta == "":
			return react.UserText(tb)
		case tb == "":
			return react.UserText(ta)
		default:
			return react.UserText(ta + "\n\n" + tb)
		}
	}

	parts := make([]react.Part, 0, len(a.Content)+len(b.Content)+1)
	for _, p := range a.Content {
		if p.Data != nil {
			p.Data = append([]byte(nil), p.Data...)
		}
		parts = append(parts, p)
	}
	if len(parts) > 0 && len(b.Content) > 0 {
		// Merge boundary text parts with "\n\n" when both sides are text to keep content clean.
		if parts[len(parts)-1].Type == react.PartText && b.Content[0].Type == react.PartText {
			parts[len(parts)-1].Text = parts[len(parts)-1].Text + "\n\n" + b.Content[0].Text
			for _, p := range b.Content[1:] {
				if p.Data != nil {
					p.Data = append([]byte(nil), p.Data...)
				}
				parts = append(parts, p)
			}
			return react.Message{Role: react.RoleUser, Content: parts}
		}
	}
	for _, p := range b.Content {
		if p.Data != nil {
			p.Data = append([]byte(nil), p.Data...)
		}
		parts = append(parts, p)
	}
	return react.Message{Role: react.RoleUser, Content: parts}
}

func isTextOnlyParts(parts []react.Part) bool {
	for _, p := range parts {
		if p.Type != react.PartText {
			return false
		}
	}
	return true
}

func applyProviderCacheControls(ctx context.Context, req *react.Request, pcfg config.ProfileConfig) {
	prov := strings.ToLower(strings.TrimSpace(pcfg.Provider))
	switch prov {
	case "anthropic":
		if req.System != "" && (req.Extra == nil || req.Extra["system"] == nil) {
			extra := cloneExtra(req.Extra)
			extra["system"] = []map[string]any{{
				"type":          "text",
				"text":          req.System,
				"cache_control": map[string]string{"type": "ephemeral"},
			}}
			req.Extra = extra
		}
	case "openai", "":
		if isOfficialOpenAIBaseURL(pcfg.BaseURL) && (req.Extra == nil || req.Extra["prompt_cache_key"] == nil) {
			if rc := react.RunContextFrom(ctx); rc != nil && strings.TrimSpace(rc.SessionID) != "" {
				extra := cloneExtra(req.Extra)
				extra["prompt_cache_key"] = "clapbot:" + rc.SessionID
				req.Extra = extra
			}
		}
	}
}

func cloneExtra(src map[string]any) map[string]any {
	out := make(map[string]any, len(src)+1)
	maps.Copy(out, src)
	return out
}

func isOfficialOpenAIBaseURL(baseURL string) bool {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return true
	}
	u, err := neturl.Parse(trimmed)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), "api.openai.com")
}

// Generate implements react.Provider.
func (r *Router) Generate(ctx context.Context, req *react.Request) (*react.Response, error) {
	p, routedReq, err := r.resolve(ctx, req)
	if err != nil {
		slog.ErrorContext(ctx, "router resolve error", "target", req.Model, "error", err)
		return nil, err
	}
	resp, err := p.Generate(ctx, routedReq)
	if err != nil {
		slog.ErrorContext(ctx, "model generate error", "provider", p.Name(), "model", routedReq.Model, "error", err)
		return nil, err
	}
	return resp, nil
}

// Stream implements react.Provider.
func (r *Router) Stream(ctx context.Context, req *react.Request) iter.Seq2[react.StreamEvent, error] {
	p, routedReq, err := r.resolve(ctx, req)
	if err != nil {
		slog.ErrorContext(ctx, "router resolve error", "target", req.Model, "error", err)
		return func(yield func(react.StreamEvent, error) bool) {
			yield(react.StreamEvent{}, err)
		}
	}
	return func(yield func(react.StreamEvent, error) bool) {
		for ev, err := range p.Stream(ctx, routedReq) {
			if err != nil {
				slog.ErrorContext(ctx, "model stream error", "provider", p.Name(), "model", routedReq.Model, "error", err)
			}
			if !yield(ev, err) {
				return
			}
		}
	}
}
