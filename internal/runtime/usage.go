package runtime

import (
	"fmt"
	"math"
	"strings"

	"github.com/gosolu/react"
)

// CacheHitDenominator returns the provider-appropriate total prompt token denominator
// for computing prompt KV cache hit ratios from react.Usage.
//
// Anthropic reports uncached input tokens separately from cache_read and cache_write,
// whereas DeepSeek and OpenAI report total prompt tokens in InputTokens.
func CacheHitDenominator(providerName string, u react.Usage) int {
	switch strings.ToLower(strings.TrimSpace(providerName)) {
	case "anthropic":
		return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	default:
		return max(u.InputTokens, u.CacheReadTokens+u.CacheWriteTokens)
	}
}

// FormatCacheHitPercent formats cacheRead / totalInput as a high-precision percentage
// string (e.g. "0%", "97.4%", "99.5%", "99.95%"). Partial hits (cacheRead < totalInput)
// are never falsely rounded up to "100%".
func FormatCacheHitPercent(cacheRead, totalInput int) string {
	if totalInput <= 0 || cacheRead <= 0 {
		return "0%"
	}
	if cacheRead >= totalInput {
		return "100%"
	}

	// Use exact integer arithmetic to avoid floating-point rounding a partial hit to 100%.
	read64 := int64(cacheRead)
	total64 := int64(totalInput)

	for decimals := 1; decimals <= 4; decimals++ {
		scale := int64(math.Pow10(decimals))
		maxScaled := 100*scale - 1
		// Floor-scaled percentage: floor(read * 100 * scale / total)
		scaled := (read64 * 100 * scale) / total64
		// For values below 99%, round half-up at 1 decimal place for natural display.
		if decimals == 1 && scaled < 99*scale {
			rounded := (read64*100*scale + total64/2) / total64
			if rounded <= maxScaled {
				scaled = rounded
			}
			return formatScaledPercent(scaled, scale, decimals)
		}
		// At >=99%, keep increasing precision until we stay strictly below 100% (or hit 4 decimals).
		if scaled < maxScaled || decimals == 4 {
			if scaled > maxScaled {
				scaled = maxScaled
			}
			return formatScaledPercent(scaled, scale, decimals)
		}
	}
	return "99.9999%"
}

func formatScaledPercent(scaled, scale int64, decimals int) string {
	whole := scaled / scale
	frac := scaled % scale
	fracStr := fmt.Sprintf("%0*d", decimals, frac)
	fracStr = strings.TrimRight(fracStr, "0")
	if fracStr == "" {
		return fmt.Sprintf("%d%%", whole)
	}
	return fmt.Sprintf("%d.%s%%", whole, fracStr)
}

// formatIntCommas formats a non-negative integer with thousands separators (e.g. 42150 -> "42,150").
func formatIntCommas(n int) string {
	if n < 0 {
		return "-" + formatIntCommas(-n)
	}
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
