package fxembed

import (
	"fmt"
	"net/url"
	"strings"
)

// parseTwitterStatusID extracts a numeric Twitter/X snowflake status ID from either
// a raw ID ("20") or a post URL (x.com, twitter.com, fxtwitter.com, fixupx.com, vxtwitter.com).
func parseTwitterStatusID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("id is required (numeric status ID or X/Twitter post URL)")
	}
	if isAllDigits(s) {
		return s, nil
	}
	if !strings.Contains(s, "://") && (strings.Contains(s, "x.com/") || strings.Contains(s, "twitter.com/") || strings.Contains(s, "fxtwitter.com/") || strings.Contains(s, "fixupx.com/") || strings.Contains(s, "vxtwitter.com/")) {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err == nil && u.Host != "" {
		parts := splitNonEmpty(u.Path, "/")
		for i := 0; i < len(parts)-1; i++ {
			if strings.EqualFold(parts[i], "status") || strings.EqualFold(parts[i], "statuses") {
				cand := strings.TrimSpace(parts[i+1])
				if isAllDigits(cand) {
					return cand, nil
				}
			}
		}
	}
	return "", fmt.Errorf("invalid Twitter/X status ID or URL %q", raw)
}

// parseTwitterHandle normalizes a Twitter/X handle from "@user", "user", "id:12345",
// or a profile URL (https://x.com/user).
func parseTwitterHandle(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("handle is required")
	}
	if strings.Contains(s, "://") || strings.HasPrefix(strings.ToLower(s), "x.com/") || strings.HasPrefix(strings.ToLower(s), "twitter.com/") {
		if !strings.Contains(s, "://") {
			s = "https://" + s
		}
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			parts := splitNonEmpty(u.Path, "/")
			if len(parts) > 0 {
				s = parts[0]
			}
		}
	}
	s = strings.TrimPrefix(s, "@")
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "/?# \t\n") {
		return "", fmt.Errorf("invalid Twitter/X handle %q", raw)
	}
	return s, nil
}

// parseBlueskyHandle normalizes a Bluesky handle or DID from "@user.bsky.social",
// "user.bsky.social", "did:plc:...", or a profile URL (https://bsky.app/profile/...).
func parseBlueskyHandle(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("handle is required (Bluesky handle or DID)")
	}
	if strings.HasPrefix(strings.ToLower(s), "at://") {
		rest := s[len("at://"):]
		parts := splitNonEmpty(rest, "/")
		if len(parts) > 0 {
			s = parts[0]
		}
	} else if strings.Contains(s, "://") || strings.HasPrefix(strings.ToLower(s), "bsky.app/") || strings.HasPrefix(strings.ToLower(s), "fxbsky.app/") {
		if !strings.Contains(s, "://") {
			s = "https://" + s
		}
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			parts := splitNonEmpty(u.Path, "/")
			if len(parts) >= 2 && strings.EqualFold(parts[0], "profile") {
				s = parts[1]
			} else if len(parts) > 0 {
				s = parts[0]
			}
		}
	}
	s = strings.TrimPrefix(s, "@")
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "/?# \t\n") {
		return "", fmt.Errorf("invalid Bluesky handle or DID %q", raw)
	}
	return s, nil
}

// parseBlueskyPostRef extracts (handleOrDID, rkey) from either an explicit handle+rkey pair,
// a bsky.app/fxbsky.app post URL, or an at:// URI.
func parseBlueskyPostRef(rawURL, handle, rkey string) (string, string, error) {
	rawURL = strings.TrimSpace(rawURL)
	handle = strings.TrimSpace(handle)
	rkey = strings.TrimSpace(rkey)

	if rawURL != "" {
		// Support at://<repo>/app.bsky.feed.post/<rkey>
		if strings.HasPrefix(strings.ToLower(rawURL), "at://") {
			rest := rawURL[len("at://"):]
			parts := splitNonEmpty(rest, "/")
			if len(parts) >= 3 {
				h, err := parseBlueskyHandle(parts[0])
				if err != nil {
					return "", "", err
				}
				rk := strings.TrimSpace(parts[len(parts)-1])
				if rk != "" && !strings.ContainsAny(rk, "/?# \t\n") {
					return h, rk, nil
				}
			}
			return "", "", fmt.Errorf("invalid Bluesky AT URI %q (expected at://<did-or-handle>/app.bsky.feed.post/<rkey>)", rawURL)
		}

		s := rawURL
		if !strings.Contains(s, "://") {
			s = "https://" + s
		}
		u, err := url.Parse(s)
		if err == nil && u.Host != "" {
			parts := splitNonEmpty(u.Path, "/")
			// /profile/<handle>/post/<rkey>
			for i := 0; i < len(parts)-3; i++ {
				if strings.EqualFold(parts[i], "profile") && strings.EqualFold(parts[i+2], "post") {
					h, err := parseBlueskyHandle(parts[i+1])
					if err != nil {
						return "", "", err
					}
					rk := strings.TrimSpace(parts[i+3])
					if rk != "" {
						return h, rk, nil
					}
				}
			}
		}
		return "", "", fmt.Errorf("invalid Bluesky post URL %q (expected https://bsky.app/profile/<handle>/post/<rkey> or at://...)", rawURL)
	}

	if handle == "" || rkey == "" {
		return "", "", fmt.Errorf("either url or both handle and rkey are required")
	}
	h, err := parseBlueskyHandle(handle)
	if err != nil {
		return "", "", err
	}
	if strings.ContainsAny(rkey, "/?# \t\n") {
		return "", "", fmt.Errorf("invalid Bluesky rkey %q", rkey)
	}
	return h, rkey, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func splitNonEmpty(s, sep string) []string {
	raw := strings.Split(s, sep)
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func clampInt(v, def, minVal, maxVal int) int {
	if v <= 0 {
		v = def
	}
	if v < minVal {
		v = minVal
	}
	if v > maxVal {
		v = maxVal
	}
	return v
}
