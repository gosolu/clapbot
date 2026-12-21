package fxembed

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/gosolu/react"
)

type blueskySearchInput struct {
	Query  string `json:"query" desc:"Search query (non-empty)."`
	Type   string `json:"type,omitempty" enum:"posts,users,typeahead" desc:"Search type: 'posts' (default), 'users', or 'typeahead'."`
	Feed   string `json:"feed,omitempty" enum:"latest,top,media" desc:"Posts search tab: 'latest' (default), 'top', or 'media' (used when type='posts')."`
	Count  int    `json:"count,omitempty" desc:"Page size (default 20, max 100)."`
	Cursor string `json:"cursor,omitempty" desc:"Pagination cursor from a previous response."`
	Lang   string `json:"lang,omitempty" desc:"Optional target language code (ISO 639-1 or BCP 47) for inline translation."`
}

type blueskyStatusInput struct {
	URL         string `json:"url,omitempty" desc:"Bluesky post URL (bsky.app/profile/<handle>/post/<rkey> or fxbsky.app) or AT URI (at://<did>/app.bsky.feed.post/<rkey>)."`
	Handle      string `json:"handle,omitempty" desc:"Bluesky handle (e.g. 'bsky.app') or DID ('did:plc:...'). Required if url is omitted."`
	Rkey        string `json:"rkey,omitempty" desc:"Bluesky post record key (rkey). Required if url is omitted."`
	View        string `json:"view,omitempty" enum:"status,thread,conversation,reposts,likes" desc:"What to fetch: 'status' (default), 'thread' (unrolled), 'conversation' (thread + replies), 'reposts' (reposting users), or 'likes' (liking users)."`
	RankingMode string `json:"ranking_mode,omitempty" enum:"likes,recency" desc:"Reply sorting for view='conversation': 'likes' (default) or 'recency'."`
	Count       int    `json:"count,omitempty" desc:"Page size for conversation replies, reposts, or likes (default 20, max 100)."`
	Cursor      string `json:"cursor,omitempty" desc:"Pagination cursor for conversation replies, reposts, or likes."`
	Lang        string `json:"lang,omitempty" desc:"Optional target language code for inline translation."`
}

type blueskyProfileInput struct {
	Handle string `json:"handle" desc:"Bluesky handle (e.g. 'bsky.app'), DID ('did:plc:...'), or profile URL."`
	View   string `json:"view,omitempty" enum:"profile,followers,following" desc:"What to fetch: 'profile' (default), 'followers', or 'following'."`
	Count  int    `json:"count,omitempty" desc:"Page size for followers/following (default 20, max 100)."`
	Cursor string `json:"cursor,omitempty" desc:"Pagination cursor for followers/following."`
}

type blueskyTimelineInput struct {
	Handle       string `json:"handle" desc:"Bluesky handle (e.g. 'bsky.app'), DID ('did:plc:...'), or profile URL."`
	Tab          string `json:"tab,omitempty" enum:"statuses,media,likes" desc:"Timeline tab: 'statuses' (default), 'media', or 'likes'."`
	Count        int    `json:"count,omitempty" desc:"Page size (default 20, max 100)."`
	Cursor       string `json:"cursor,omitempty" desc:"Pagination cursor from a previous response."`
	Since        int64  `json:"since,omitempty" desc:"Optional Unix timestamp (seconds or ms). On tab='statuses' without cursor, returns a notice if no posts are newer."`
	WithReplies  bool   `json:"with_replies,omitempty" desc:"Include replies when tab='statuses'."`
	GroupThreads bool   `json:"group_threads,omitempty" desc:"Group consecutive self-reply threads when tab='statuses'."`
	Lang         string `json:"lang,omitempty" desc:"Optional target language code for inline translation."`
}

type blueskyTrendsInput struct {
	Type  string `json:"type,omitempty" enum:"trending,suggested" desc:"Trend list: 'trending' (default, live topics + suggested) or 'suggested' (suggested topic feeds only)."`
	Count int    `json:"count,omitempty" desc:"Number of trends to return (default 20, max 50)."`
}

func newBlueskyTools(c *client) []react.Tool {
	return []react.Tool{
		newBlueskySearchTool(c),
		newBlueskyStatusTool(c),
		newBlueskyProfileTool(c),
		newBlueskyTimelineTool(c),
		newBlueskyTrendsTool(c),
	}
}

func newBlueskySearchTool(c *client) react.Tool {
	return react.NewTool(
		"bluesky_search",
		"Search Bluesky posts, accounts, or account autocomplete typeahead via FxBluesky API v2.",
		func(ctx context.Context, in blueskySearchInput) (string, error) {
			q := strings.TrimSpace(in.Query)
			if q == "" {
				return "", fmt.Errorf("query is required")
			}
			searchType := strings.ToLower(strings.TrimSpace(in.Type))
			if searchType == "" {
				searchType = "posts"
			}

			params := url.Values{}
			params.Set("q", q)

			switch searchType {
			case "posts":
				feed := strings.ToLower(strings.TrimSpace(in.Feed))
				if feed == "" {
					feed = "latest"
				}
				switch feed {
				case "latest", "top", "media":
				default:
					return "", fmt.Errorf("invalid feed %q (must be latest, top, or media)", in.Feed)
				}
				params.Set("feed", feed)
				params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				if lang := strings.TrimSpace(in.Lang); lang != "" {
					params.Set("lang", lang)
				}
				var resp TimelineResponse
				if _, err := c.getBluesky(ctx, "/2/search", params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatTimelineResponse(&resp, "No Bluesky posts found."), c.maxChars), nil

			case "users":
				params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				var resp UserListResponse
				if _, err := c.getBluesky(ctx, "/2/search/users", params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatUserListResponse(&resp, "No Bluesky users found."), c.maxChars), nil

			case "typeahead":
				params.Set("count", strconv.Itoa(clampInt(in.Count, 10, 1, 100)))
				var resp TypeaheadResponse
				if _, err := c.getBluesky(ctx, "/2/typeahead", params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatTypeaheadResponse(&resp), c.maxChars), nil

			default:
				return "", fmt.Errorf("invalid type %q (must be posts, users, or typeahead)", in.Type)
			}
		},
		react.ReadOnly(),
	)
}

func newBlueskyStatusTool(c *client) react.Tool {
	return react.NewTool(
		"bluesky_status",
		"Fetch a Bluesky post, unrolled thread, full conversation with replies, reposting users, or liking users via FxBluesky API v2. Accepts a bsky.app/fxbsky.app URL, AT URI, or handle + rkey.",
		func(ctx context.Context, in blueskyStatusInput) (string, error) {
			handle, rkey, err := parseBlueskyPostRef(in.URL, in.Handle, in.Rkey)
			if err != nil {
				return "", err
			}
			view := strings.ToLower(strings.TrimSpace(in.View))
			if view == "" {
				view = "status"
			}
			escHandle := escapePathSegment(handle)
			escRkey := escapePathSegment(rkey)
			params := url.Values{}

			switch view {
			case "status", "thread":
				if lang := strings.TrimSpace(in.Lang); lang != "" {
					params.Set("lang", lang)
				}
				path := fmt.Sprintf("/2/status/%s/%s", escHandle, escRkey)
				if view == "thread" {
					path = fmt.Sprintf("/2/thread/%s/%s", escHandle, escRkey)
				}
				var resp StatusResponse
				if _, err := c.getBluesky(ctx, path, params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatStatusResponse(&resp, view == "thread"), c.maxChars), nil

			case "conversation":
				if rm := strings.ToLower(strings.TrimSpace(in.RankingMode)); rm != "" {
					switch rm {
					case "likes", "recency":
						params.Set("ranking_mode", rm)
					default:
						return "", fmt.Errorf("invalid ranking_mode %q (must be likes or recency)", in.RankingMode)
					}
				}
				if in.Count > 0 {
					params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
				}
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				if lang := strings.TrimSpace(in.Lang); lang != "" {
					params.Set("lang", lang)
				}
				var resp ConversationResponse
				if _, err := c.getBluesky(ctx, fmt.Sprintf("/2/conversation/%s/%s", escHandle, escRkey), params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatConversationResponse(&resp), c.maxChars), nil

			case "reposts", "likes":
				params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				var resp UserListResponse
				if _, err := c.getBluesky(ctx, fmt.Sprintf("/2/status/%s/%s/%s", escHandle, escRkey, view), params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatUserListResponse(&resp, fmt.Sprintf("No %s found.", view)), c.maxChars), nil

			default:
				return "", fmt.Errorf("invalid view %q (must be status, thread, conversation, reposts, or likes)", in.View)
			}
		},
		react.ReadOnly(),
	)
}

func newBlueskyProfileTool(c *client) react.Tool {
	return react.NewTool(
		"bluesky_profile",
		"Fetch a Bluesky user profile, followers, or following list via FxBluesky API v2. Accepts handles, DIDs, or profile URLs.",
		func(ctx context.Context, in blueskyProfileInput) (string, error) {
			handle, err := parseBlueskyHandle(in.Handle)
			if err != nil {
				return "", err
			}
			view := strings.ToLower(strings.TrimSpace(in.View))
			if view == "" {
				view = "profile"
			}
			esc := escapePathSegment(handle)
			params := url.Values{}

			switch view {
			case "profile":
				var resp UserResponse
				if _, err := c.getBluesky(ctx, "/2/profile/"+esc, nil, &resp); err != nil {
					return "", err
				}
				if resp.User == nil {
					return "", fmt.Errorf("Bluesky user %q not found", handle)
				}
				return truncateRunes(formatUser(resp.User, true), c.maxChars), nil

			case "followers", "following":
				params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				var resp UserListResponse
				if _, err := c.getBluesky(ctx, "/2/profile/"+esc+"/"+view, params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatUserListResponse(&resp, fmt.Sprintf("No %s found.", view)), c.maxChars), nil

			default:
				return "", fmt.Errorf("invalid view %q (must be profile, followers, or following)", in.View)
			}
		},
		react.ReadOnly(),
	)
}

func newBlueskyTimelineTool(c *client) react.Tool {
	return react.NewTool(
		"bluesky_timeline",
		"Fetch a Bluesky user's recent posts, media posts, or liked posts timeline via FxBluesky API v2.",
		func(ctx context.Context, in blueskyTimelineInput) (string, error) {
			handle, err := parseBlueskyHandle(in.Handle)
			if err != nil {
				return "", err
			}
			tab := strings.ToLower(strings.TrimSpace(in.Tab))
			if tab == "" {
				tab = "statuses"
			}
			switch tab {
			case "statuses", "media", "likes":
			default:
				return "", fmt.Errorf("invalid tab %q (must be statuses, media, or likes)", in.Tab)
			}

			params := url.Values{}
			params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
			if cur := strings.TrimSpace(in.Cursor); cur != "" {
				params.Set("cursor", cur)
			}
			if lang := strings.TrimSpace(in.Lang); lang != "" {
				params.Set("lang", lang)
			}
			if tab == "statuses" {
				if in.Since > 0 {
					params.Set("since", strconv.FormatInt(in.Since, 10))
				}
				if in.WithReplies {
					params.Set("with_replies", "1")
				}
				if in.GroupThreads {
					params.Set("groupthreads", "1")
				}
			}

			var resp TimelineResponse
			noContent, err := c.getBluesky(ctx, "/2/profile/"+escapePathSegment(handle)+"/"+tab, params, &resp)
			if err != nil {
				return "", err
			}
			if noContent {
				return "No new posts since the specified timestamp.", nil
			}
			return truncateRunes(formatTimelineResponse(&resp, fmt.Sprintf("No %s found for %s.", tab, handle)), c.maxChars), nil
		},
		react.ReadOnly(),
	)
}

func newBlueskyTrendsTool(c *client) react.Tool {
	return react.NewTool(
		"bluesky_trends",
		"Fetch Bluesky trending topics and suggested topic feeds via FxBluesky API v2.",
		func(ctx context.Context, in blueskyTrendsInput) (string, error) {
			trendType := strings.ToLower(strings.TrimSpace(in.Type))
			if trendType == "" {
				trendType = "trending"
			}
			switch trendType {
			case "trending", "suggested":
			default:
				return "", fmt.Errorf("invalid type %q (must be trending or suggested)", in.Type)
			}

			params := url.Values{}
			params.Set("type", trendType)
			params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 50)))

			var resp TrendsResponse
			if _, err := c.getBluesky(ctx, "/2/trends", params, &resp); err != nil {
				return "", err
			}
			return truncateRunes(formatTrendsResponse(&resp), c.maxChars), nil
		},
		react.ReadOnly(),
	)
}
