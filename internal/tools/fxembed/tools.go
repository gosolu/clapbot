package fxembed

import (
	"net/url"
	"strings"

	"github.com/gosolu/react"
)

// Tools returns all 10 FxEmbed v2 social tools (5 twitter_* and 5 bluesky_*).
func Tools(opts ...Option) []react.Tool {
	c := newClient(opts)
	out := make([]react.Tool, 0, 10)
	out = append(out, newTwitterTools(c)...)
	out = append(out, newBlueskyTools(c)...)
	return out
}

// TwitterTools returns the 5 FxTwitter API v2 tools.
func TwitterTools(opts ...Option) []react.Tool {
	return newTwitterTools(newClient(opts))
}

// BlueskyTools returns the 5 FxBluesky API v2 tools.
func BlueskyTools(opts ...Option) []react.Tool {
	return newBlueskyTools(newClient(opts))
}

// escapePathSegment escapes a single URL path segment while preserving unreserved
// RFC 3986 pchar colons (used in Bluesky DIDs "did:plc:..." and Twitter "id:12345").
func escapePathSegment(s string) string {
	return strings.ReplaceAll(url.PathEscape(s), "%3A", ":")
}
