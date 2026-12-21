package fxembed

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/gosolu/react"
)

type twitterSearchInput struct {
	Query  string `json:"query" desc:"Search query (non-empty, max 512 characters)."`
	Type   string `json:"type,omitempty" enum:"posts,users,typeahead" desc:"Search type: 'posts' (default), 'users', or 'typeahead'."`
	Feed   string `json:"feed,omitempty" enum:"latest,top,media" desc:"Posts search tab: 'latest' (default), 'top', or 'media' (used when type='posts')."`
	Count  int    `json:"count,omitempty" desc:"Page size (default 20, max 100)."`
	Cursor string `json:"cursor,omitempty" desc:"Pagination cursor from a previous response."`
	Lang   string `json:"lang,omitempty" desc:"Optional target language code (e.g. 'en', 'es', 'zh-cn') for inline translation."`
}

type twitterStatusInput struct {
	ID           string `json:"id" desc:"Numeric X/Twitter status ID or full post URL (x.com, twitter.com, fxtwitter.com, fixupx.com)."`
	View         string `json:"view,omitempty" enum:"status,thread,conversation,reposts,quotes" desc:"What to fetch: 'status' (default), 'thread' (unrolled), 'conversation' (thread + replies), 'reposts' (reposting users), or 'quotes' (quote posts)."`
	RankingMode  string `json:"ranking_mode,omitempty" enum:"likes,recency" desc:"Reply sorting for view='conversation': 'likes' (default) or 'recency'."`
	Count        int    `json:"count,omitempty" desc:"Page size for reposts or quotes (default 20, max 100)."`
	Cursor       string `json:"cursor,omitempty" desc:"Pagination cursor for conversation replies, reposts, or quotes."`
	Lang         string `json:"lang,omitempty" desc:"Optional target language code (e.g. 'en', 'zh-cn') for inline translation."`
	Captions     bool   `json:"captions,omitempty" desc:"Include video caption tracks when available (status, thread, conversation)."`
	AboutAccount bool   `json:"about_account,omitempty" desc:"Include About Account metadata on the author when available."`
}

type twitterProfileInput struct {
	Handle       string `json:"handle" desc:"X/Twitter username (with or without @), 'id:<numeric_id>', or profile URL."`
	View         string `json:"view,omitempty" enum:"profile,about,followers,following" desc:"What to fetch: 'profile' (default), 'about' (About Account stats), 'followers', or 'following'."`
	AboutAccount bool   `json:"about_account,omitempty" desc:"Include About Account metadata when view='profile'."`
	Count        int    `json:"count,omitempty" desc:"Page size for followers/following (default 20, max 100)."`
	Cursor       string `json:"cursor,omitempty" desc:"Pagination cursor for followers/following."`
}

type twitterTimelineInput struct {
	Handle       string `json:"handle" desc:"X/Twitter username (with or without @), 'id:<numeric_id>', or profile URL."`
	Tab          string `json:"tab,omitempty" enum:"statuses,media,articles" desc:"Timeline tab: 'statuses' (default), 'media', or 'articles'."`
	Count        int    `json:"count,omitempty" desc:"Page size (default 20, max 100)."`
	Cursor       string `json:"cursor,omitempty" desc:"Pagination cursor from a previous response."`
	Since        int64  `json:"since,omitempty" desc:"Optional Unix timestamp (seconds or ms). On tab='statuses' without cursor, returns a notice if no posts are newer."`
	WithReplies  bool   `json:"with_replies,omitempty" desc:"Include replies when tab='statuses'."`
	GroupThreads bool   `json:"group_threads,omitempty" desc:"Group self-reply threads when tab='statuses'."`
	Lang         string `json:"lang,omitempty" desc:"Optional target language code for inline translation."`
}

type twitterTrendsInput struct {
	Count int `json:"count,omitempty" desc:"Number of trending topics to return (default 20, max 50)."`
}

func newTwitterTools(c *client) []react.Tool {
	return []react.Tool{
		newTwitterSearchTool(c),
		newTwitterStatusTool(c),
		newTwitterProfileTool(c),
		newTwitterTimelineTool(c),
		newTwitterTrendsTool(c),
	}
}

func newTwitterSearchTool(c *client) react.Tool {
	return react.NewTool(
		"twitter_search",
		"Search X/Twitter posts, users, or typeahead suggestions via FxTwitter API v2. Note: public api.fxtwitter.com search endpoints may return HTTP 503 due to upstream X API limits (self-hosted instances supported via [fxembed].twitter_base_url).",
		func(ctx context.Context, in twitterSearchInput) (string, error) {
			q := strings.TrimSpace(in.Query)
			if q == "" {
				return "", fmt.Errorf("query is required")
			}
			if runes := []rune(q); len(runes) > 512 {
				q = string(runes[:512])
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
				if _, err := c.getTwitter(ctx, "/2/search", params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatTimelineResponse(&resp, "No Twitter posts found."), c.maxChars), nil

			case "users":
				params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				if lang := strings.TrimSpace(in.Lang); lang != "" {
					params.Set("lang", lang)
				}
				var resp UserListResponse
				if _, err := c.getTwitter(ctx, "/2/search/users", params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatUserListResponse(&resp, "No Twitter users found."), c.maxChars), nil

			case "typeahead":
				var resp TypeaheadResponse
				if _, err := c.getTwitter(ctx, "/2/typeahead", params, &resp); err != nil {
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

func newTwitterStatusTool(c *client) react.Tool {
	return react.NewTool(
		"twitter_status",
		"Fetch an X/Twitter post, unrolled thread, full conversation with replies, reposting users, or quote posts via FxTwitter API v2. Accepts numeric status IDs or full x.com/twitter.com/fxtwitter.com URLs.",
		func(ctx context.Context, in twitterStatusInput) (string, error) {
			id, err := parseTwitterStatusID(in.ID)
			if err != nil {
				return "", err
			}
			view := strings.ToLower(strings.TrimSpace(in.View))
			if view == "" {
				view = "status"
			}

			params := url.Values{}
			switch view {
			case "status", "thread":
				if lang := strings.TrimSpace(in.Lang); lang != "" {
					params.Set("lang", lang)
				}
				if in.Captions {
					params.Set("captions", "1")
				}
				if in.AboutAccount {
					params.Set("about_account", "1")
				}
				path := "/2/status/" + id
				if view == "thread" {
					path = "/2/thread/" + id
				}
				var resp StatusResponse
				if _, err := c.getTwitter(ctx, path, params, &resp); err != nil {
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
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				if lang := strings.TrimSpace(in.Lang); lang != "" {
					params.Set("lang", lang)
				}
				if in.Captions {
					params.Set("captions", "1")
				}
				if in.AboutAccount {
					params.Set("about_account", "1")
				}
				var resp ConversationResponse
				if _, err := c.getTwitter(ctx, "/2/conversation/"+id, params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatConversationResponse(&resp), c.maxChars), nil

			case "reposts":
				params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				var resp UserListResponse
				if _, err := c.getTwitter(ctx, "/2/status/"+id+"/reposts", params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatUserListResponse(&resp, "No reposters found."), c.maxChars), nil

			case "quotes":
				params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				if lang := strings.TrimSpace(in.Lang); lang != "" {
					params.Set("lang", lang)
				}
				var resp TimelineResponse
				if _, err := c.getTwitter(ctx, "/2/status/"+id+"/quotes", params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatTimelineResponse(&resp, "No quote posts found."), c.maxChars), nil

			default:
				return "", fmt.Errorf("invalid view %q (must be status, thread, conversation, reposts, or quotes)", in.View)
			}
		},
		react.ReadOnly(),
	)
}

func newTwitterProfileTool(c *client) react.Tool {
	return react.NewTool(
		"twitter_profile",
		"Fetch an X/Twitter user profile, About Account metadata, followers, or following list via FxTwitter API v2.",
		func(ctx context.Context, in twitterProfileInput) (string, error) {
			handle, err := parseTwitterHandle(in.Handle)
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
				if in.AboutAccount {
					params.Set("about_account", "1")
				}
				var resp UserResponse
				if _, err := c.getTwitter(ctx, "/2/profile/"+esc, params, &resp); err != nil {
					return "", err
				}
				if resp.User == nil {
					return "", fmt.Errorf("Twitter user %q not found", handle)
				}
				return truncateRunes(formatUser(resp.User, true), c.maxChars), nil

			case "about":
				var resp AboutResponse
				if _, err := c.getTwitter(ctx, "/2/profile/"+esc+"/about", nil, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatAboutAccount(handle, resp.AboutAccount), c.maxChars), nil

			case "followers", "following":
				params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 100)))
				if cur := strings.TrimSpace(in.Cursor); cur != "" {
					params.Set("cursor", cur)
				}
				var resp UserListResponse
				if _, err := c.getTwitter(ctx, "/2/profile/"+esc+"/"+view, params, &resp); err != nil {
					return "", err
				}
				return truncateRunes(formatUserListResponse(&resp, fmt.Sprintf("No %s found.", view)), c.maxChars), nil

			default:
				return "", fmt.Errorf("invalid view %q (must be profile, about, followers, or following)", in.View)
			}
		},
		react.ReadOnly(),
	)
}

func newTwitterTimelineTool(c *client) react.Tool {
	return react.NewTool(
		"twitter_timeline",
		"Fetch an X/Twitter user's recent posts, media posts, or long-form articles timeline via FxTwitter API v2.",
		func(ctx context.Context, in twitterTimelineInput) (string, error) {
			handle, err := parseTwitterHandle(in.Handle)
			if err != nil {
				return "", err
			}
			tab := strings.ToLower(strings.TrimSpace(in.Tab))
			if tab == "" {
				tab = "statuses"
			}
			switch tab {
			case "statuses", "media", "articles":
			default:
				return "", fmt.Errorf("invalid tab %q (must be statuses, media, or articles)", in.Tab)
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
			noContent, err := c.getTwitter(ctx, "/2/profile/"+escapePathSegment(handle)+"/"+tab, params, &resp)
			if err != nil {
				return "", err
			}
			if noContent {
				return "No new posts since the specified timestamp.", nil
			}
			return truncateRunes(formatTimelineResponse(&resp, fmt.Sprintf("No %s found for @%s.", tab, handle)), c.maxChars), nil
		},
		react.ReadOnly(),
	)
}

func newTwitterTrendsTool(c *client) react.Tool {
	return react.NewTool(
		"twitter_trends",
		"Fetch current X/Twitter trending topics via FxTwitter API v2.",
		func(ctx context.Context, in twitterTrendsInput) (string, error) {
			params := url.Values{}
			params.Set("type", "trending")
			params.Set("count", strconv.Itoa(clampInt(in.Count, 20, 1, 50)))

			var resp TrendsResponse
			if _, err := c.getTwitter(ctx, "/2/trends", params, &resp); err != nil {
				return "", err
			}
			return truncateRunes(formatTrendsResponse(&resp), c.maxChars), nil
		},
		react.ReadOnly(),
	)
}
