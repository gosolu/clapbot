package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/gosolu/react"
)

// DefaultSpillMaxBytes is the default inline tool output limit (~12.5K tokens)
// above which tool outputs are spilled verbatim to disk with a head+tail excerpt.
const DefaultSpillMaxBytes = 50_000

// SpillMiddleware returns a react.ToolMiddleware that spills oversized tool
// outputs verbatim to spillsDir/<session>/<call>.txt and returns a deterministic
// head+tail excerpt with the file path. Exempt tools (such as "read_file") pass
// through unmodified. A maxBytes <= 0 disables spilling.
func SpillMiddleware(spillsDir string, maxBytes int, exemptTools ...string) react.ToolMiddleware {
	exempt := make(map[string]bool, len(exemptTools))
	for _, name := range exemptTools {
		exempt[name] = true
	}

	return func(next react.ToolHandler) react.ToolHandler {
		return func(ctx context.Context, call react.ToolCall) (react.ToolResult, error) {
			res, err := next(ctx, call)
			if err != nil || maxBytes <= 0 || exempt[call.Name] {
				return res, err
			}

			var textParts []string
			var nonTextParts []react.Part
			totalBytes := 0
			for _, p := range res.Content {
				if p.Type == react.PartText {
					textParts = append(textParts, p.Text)
					totalBytes += len(p.Text)
				} else {
					nonTextParts = append(nonTextParts, p)
				}
			}
			if totalBytes <= maxBytes {
				return res, nil
			}

			fullText := strings.Join(textParts, "\n")
			totalLines := strings.Count(fullText, "\n") + 1

			spillPath := writeSpillFile(ctx, spillsDir, call, fullText)
			excerpt := formatSpillExcerpt(fullText, maxBytes, totalBytes, totalLines, spillPath)

			newContent := make([]react.Part, 0, len(nonTextParts)+1)
			newContent = append(newContent, react.TextPart(excerpt))
			newContent = append(newContent, nonTextParts...)
			res.Content = newContent
			res.Truncated = true
			return res, nil
		}
	}
}

func writeSpillFile(ctx context.Context, spillsDir string, call react.ToolCall, content string) string {
	if strings.TrimSpace(spillsDir) == "" {
		return ""
	}
	sessionID := "ephemeral"
	if rc := react.RunContextFrom(ctx); rc != nil && strings.TrimSpace(rc.SessionID) != "" {
		sessionID = rc.SessionID
	}
	safeSession := sanitizeFilenameSegment(sessionID, "ephemeral")
	callID := strings.TrimSpace(call.ID)
	if callID == "" {
		sum := sha256.Sum256([]byte(content))
		callID = call.Name + "_" + hex.EncodeToString(sum[:6])
	}
	safeCall := sanitizeFilenameSegment(callID, "output")

	dir := filepath.Join(spillsDir, safeSession)
	if err := os.MkdirAll(dir, 0755); err != nil {
		slog.WarnContext(ctx, "failed to create spill directory", "dir", dir, "error", err)
		return ""
	}
	path := filepath.Join(dir, safeCall+".txt")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		slog.WarnContext(ctx, "failed to write spill file", "path", path, "error", err)
		return ""
	}
	return path
}

func formatSpillExcerpt(full string, maxBytes, totalBytes, totalLines int, spillPath string) string {
	// Reserve space for the separator and footer metadata so total excerpt stays bounded.
	const footerReserve = 320
	usable := maxBytes - footerReserve
	if usable < 256 {
		usable = maxBytes
	}
	headBudget := (usable * 7) / 10
	tailBudget := usable - headBudget
	if headBudget <= 0 {
		headBudget = usable
		tailBudget = 0
	}

	head := truncateHeadUTF8(full, headBudget)
	tail := ""
	if tailBudget > 0 && len(full) > len(head) {
		tail = truncateTailUTF8(full[len(head):], tailBudget)
	}

	omitted := totalBytes - len(head) - len(tail)
	if omitted < 0 {
		omitted = 0
	}

	var b strings.Builder
	b.WriteString(head)
	if tail != "" {
		fmt.Fprintf(&b, "\n\n... [%d bytes omitted] ...\n\n", omitted)
		b.WriteString(tail)
	}
	if spillPath != "" {
		fmt.Fprintf(&b, "\n\n[Output spilled: %d bytes across %d lines. Full verbatim output saved to: %s]", totalBytes, totalLines, spillPath)
	} else {
		fmt.Fprintf(&b, "\n\n[Output truncated: %d bytes across %d lines]", totalBytes, totalLines)
	}
	return b.String()
}

func truncateHeadUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func truncateTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func sanitizeFilenameSegment(s, fallback string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return fallback
	}
	if len(out) > 80 {
		out = out[:80]
	}
	return out
}
