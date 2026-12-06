package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/gosolu/react"
)

// DefaultPrefixCompactionDirective is appended as the final user message during
// prefix-reusing compaction so the provider hits the warm KV cache for the
// shadowed conversation span while producing a structured continuation summary.
const DefaultPrefixCompactionDirective = `Context compaction required: do NOT call any tools.
Summarize the conversation above concisely and accurately so work can continue seamlessly from this point.
Preserve:
1. User goals, constraints, and explicit instructions.
2. Decisions made, key facts, file paths, symbols, and configuration values discovered.
3. Tool actions performed and their important outcomes or errors.
4. Any unfinished tasks, open questions, or next steps.
Output only the summary text.`

// CompactionContext provides the active session's model, pinned node-0 system prompt,
// sorted tool catalog, and effective token budget so compaction both budgets accurately
// and replays the exact warm KV prefix.
type CompactionContext struct {
	Model        string
	PinnedSystem string
	Tools        []react.ToolSpec
	Budget       int
}

// CacheAwareContextManager implements react.ContextManager using prefix-reusing
// summarization: when history exceeds budget, it replays the exact active model,
// pinned node-0 system prompt, sorted tool catalog, and shadowed message span
// verbatim with DefaultPrefixCompactionDirective as the final user message.
type CacheAwareContextManager struct {
	Provider          react.Provider
	DefaultModel      string
	CompactionProfile string // Optional override; empty reuses the active session model for KV cache hits.
	RecentRatio       float64
	MaxSummaryTokens  int
	ResolveContext    func(ctx context.Context, sessionID string) CompactionContext
	OnCompacted       func(ctx context.Context, sessionID string)

	mu    sync.Mutex
	cache map[string]string
	keys  []string
}

var _ react.ContextManager = (*CacheAwareContextManager)(nil)

// Fit implements react.ContextManager. It leaves msgs untouched while total
// estimated tokens stay within budget, avoiding premature cache invalidations.
func (c *CacheAwareContextManager) Fit(ctx context.Context, system string, msgs []react.Message, budget int) ([]react.Message, error) {
	if len(msgs) == 0 {
		return msgs, nil
	}

	sessionID := ""
	if rc := react.RunContextFrom(ctx); rc != nil {
		sessionID = rc.SessionID
	}

	cc := c.resolve(ctx, sessionID, system, budget)
	if cc.Budget <= 0 {
		return msgs, nil
	}

	overhead := react.EstimateText(cc.PinnedSystem) + estimateToolsTokens(cc.Tools)
	avail := cc.Budget - overhead
	us := splitMessageUnits(msgs)
	total := 0
	for _, u := range us {
		total += u.tokens
	}
	if total <= avail {
		return msgs, nil
	}
	if avail <= 0 {
		return windowMessages(msgs, us, avail), nil
	}

	return c.compact(ctx, sessionID, cc, msgs, us, avail)
}

// ForceCompact immediately compacts msgs for an explicit /compact request,
// preserving the most recent user turn while summarizing earlier history via
// the prefix-reusing path.
func (c *CacheAwareContextManager) ForceCompact(ctx context.Context, sessionID string, msgs []react.Message) ([]react.Message, error) {
	if len(msgs) <= 4 {
		return msgs, nil
	}
	cc := c.resolve(ctx, sessionID, "", 0)
	us := splitMessageUnits(msgs)
	keep := lastUserUnitIndex(msgs, us)
	cutMsg := us[keep].start
	if cutMsg <= 2 {
		return msgs, nil
	}

	summary, err := c.summarizePrefix(ctx, cc, msgs[:cutMsg])
	if err != nil {
		return nil, fmt.Errorf("compaction: summarize: %w", err)
	}
	out := buildCompactedHistory(summary, msgs[cutMsg:])
	if len(out) < len(msgs) && c.OnCompacted != nil && sessionID != "" {
		c.OnCompacted(ctx, sessionID)
	}
	return out, nil
}

func (c *CacheAwareContextManager) resolve(ctx context.Context, sessionID, fallbackSystem string, fallbackBudget int) CompactionContext {
	var cc CompactionContext
	if c.ResolveContext != nil {
		cc = c.ResolveContext(ctx, sessionID)
	}
	if cc.Model == "" {
		cc.Model = c.DefaultModel
	}
	if cc.PinnedSystem == "" {
		cc.PinnedSystem = fallbackSystem
	}
	if cc.Budget <= 0 {
		cc.Budget = fallbackBudget
	}
	cc.Tools = SortToolSpecs(cc.Tools)
	return cc
}

func (c *CacheAwareContextManager) compact(
	ctx context.Context,
	sessionID string,
	cc CompactionContext,
	msgs []react.Message,
	us []msgUnit,
	avail int,
) ([]react.Message, error) {
	ratio := c.RecentRatio
	if ratio <= 0 || ratio >= 1 {
		ratio = 0.5
	}

	keep := lastUserUnitIndex(msgs, us)
	cut := keep
	suffix := 0
	for i := len(us) - 1; i >= keep; i-- {
		suffix += us[i].tokens
	}
	for i := keep - 1; i >= 0; i-- {
		suffix += us[i].tokens
		if float64(suffix) > ratio*float64(avail) {
			break
		}
		if msgs[us[i].start].Role == react.RoleUser {
			cut = i
		}
	}

	cutMsg := us[cut].start
	// Replacing <=2 messages with a 2-message summary cannot shrink history length,
	// which react's persistCompaction requires (len(msgs) < len(history)).
	if cutMsg <= 2 {
		return windowMessages(msgs, us, avail), nil
	}

	summary, err := c.summarizePrefix(ctx, cc, msgs[:cutMsg])
	if err != nil {
		return nil, fmt.Errorf("compaction: summarize: %w", err)
	}
	out := buildCompactedHistory(summary, msgs[cutMsg:])
	outUnits := splitMessageUnits(out)
	out = windowMessages(out, outUnits, avail)
	if len(out) < len(msgs) && c.OnCompacted != nil && sessionID != "" {
		c.OnCompacted(ctx, sessionID)
	}
	return out, nil
}

func (c *CacheAwareContextManager) summarizePrefix(ctx context.Context, cc CompactionContext, prefix []react.Message) (string, error) {
	if c.Provider == nil {
		return "", errors.New("compaction provider is required")
	}

	cacheKey := summaryCacheKey(cc.Model, cc.PinnedSystem, prefix)
	c.mu.Lock()
	if cached, ok := c.cache[cacheKey]; ok {
		c.mu.Unlock()
		return cached, nil
	}
	c.mu.Unlock()

	maxTok := c.MaxSummaryTokens
	if maxTok <= 0 {
		maxTok = 1024
	}

	targetModel := cc.Model
	usePrefixReplay := true
	if override := strings.TrimSpace(c.CompactionProfile); override != "" && override != cc.Model {
		targetModel = override
		usePrefixReplay = false
	}

	var text string
	if usePrefixReplay {
		reqMsgs := make([]react.Message, 0, len(prefix)+1)
		reqMsgs = append(reqMsgs, react.CloneMessages(prefix)...)
		reqMsgs = append(reqMsgs, react.UserText(DefaultPrefixCompactionDirective))
		req := &react.Request{
			Model:     targetModel,
			System:    cc.PinnedSystem,
			Messages:  reqMsgs,
			Tools:     cc.Tools,
			MaxTokens: maxTok,
		}
		resp, err := c.Provider.Generate(ctx, req)
		if err != nil {
			return "", fmt.Errorf("prefix-reusing summarize call: %w", err)
		}
		slog.InfoContext(ctx, "compaction summary generated",
			"mode", "prefix_replay",
			"model", targetModel,
			"input_tokens", resp.Usage.InputTokens,
			"cache_read_tokens", resp.Usage.CacheReadTokens,
			"output_tokens", resp.Usage.OutputTokens,
		)
		text = strings.TrimSpace(resp.Message.Text())
	}

	// Fallback if an explicit separate compaction model was configured, or if the
	// prefix-replay call unexpectedly emitted only tool calls with no summary text.
	if text == "" {
		transcript := react.Render(prefix, 2000)
		req := &react.Request{
			Model:     targetModel,
			System:    react.DefaultSummaryPrompt,
			Messages:  []react.Message{react.UserText(transcript)},
			MaxTokens: maxTok,
		}
		resp, err := c.Provider.Generate(ctx, req)
		if err != nil {
			return "", fmt.Errorf("fallback transcript summarize call: %w", err)
		}
		text = strings.TrimSpace(resp.Message.Text())
	}

	c.storeCachedSummary(cacheKey, text)
	return text, nil
}

func (c *CacheAwareContextManager) storeCachedSummary(key, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache = map[string]string{}
	}
	if _, exists := c.cache[key]; !exists {
		if len(c.cache) >= 64 && len(c.keys) > 0 {
			oldest := c.keys[0]
			c.keys = c.keys[1:]
			delete(c.cache, oldest)
		}
		c.keys = append(c.keys, key)
	}
	c.cache[key] = text
}

func buildCompactedHistory(summary string, suffix []react.Message) []react.Message {
	cleaned := strings.ReplaceAll(summary, "<system-reminder>", "[system-reminder]")
	cleaned = strings.ReplaceAll(cleaned, "</system-reminder>", "[/system-reminder]")
	out := make([]react.Message, 0, len(suffix)+2)
	out = append(out,
		react.UserText("[Summary of the earlier conversation]\n"+cleaned),
		react.AssistantText("Understood. I'll continue from this summary."),
	)
	out = append(out, suffix...)
	return out
}

func summaryCacheKey(model, system string, msgs []react.Message) string {
	h := sha256.New()
	_, _ = h.Write([]byte(model))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(system))
	_, _ = h.Write([]byte{0})
	b, _ := json.Marshal(msgs)
	_, _ = h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func estimateToolsTokens(tools []react.ToolSpec) int {
	totalBytes := 0
	for _, t := range tools {
		totalBytes += len(t.Name) + len(t.Description) + len(t.InputSchema) + 32
	}
	return totalBytes / 4
}

type msgUnit struct {
	start, end, tokens int
}

func splitMessageUnits(msgs []react.Message) []msgUnit {
	var us []msgUnit
	for i := 0; i < len(msgs); {
		j := i + 1
		switch {
		case msgs[i].Role == react.RoleUser:
			// Keep a leading <system-reminder> paired with its adjacent user turn
			// so compaction never splits them and msgs[:cutMsg] always ends cleanly
			// on an assistant/tool message for exact KV prefix replay.
			for j < len(msgs) && msgs[j].Role == react.RoleUser {
				j++
			}
		case msgs[i].Role == react.RoleAssistant && len(msgs[i].ToolCalls) > 0:
			for j < len(msgs) && msgs[j].Role == react.RoleTool {
				j++
			}
		}
		t := 0
		for k := i; k < j; k++ {
			t += react.EstimateTokens(msgs[k])
		}
		us = append(us, msgUnit{start: i, end: j, tokens: t})
		i = j
	}
	return us
}

func lastUserUnitIndex(msgs []react.Message, us []msgUnit) int {
	for i, u := range slices.Backward(us) {
		if msgs[u.start].Role == react.RoleUser {
			return i
		}
	}
	return len(us) - 1
}

func windowMessages(msgs []react.Message, us []msgUnit, avail int) []react.Message {
	if len(msgs) == 0 || len(us) == 0 {
		return msgs
	}
	total := 0
	for _, u := range us {
		total += u.tokens
	}
	if total <= avail {
		return msgs
	}
	keep := lastUserUnitIndex(msgs, us)
	start := 0
	for total > avail && start < keep {
		total -= us[start].tokens
		start++
	}
	for start < keep && msgs[us[start].start].Role != react.RoleUser {
		start++
	}
	return msgs[us[start].start:]
}
