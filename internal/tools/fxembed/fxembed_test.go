package fxembed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gosolu/clapbot/internal/config"
	"github.com/gosolu/react"
)

func toolByName(t *testing.T, tools []react.Tool, name string) react.Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Spec().Name == name {
			return tl
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func TestToolsSpecAndReadOnly(t *testing.T) {
	tools := Tools()
	wantNames := []string{
		"twitter_search",
		"twitter_status",
		"twitter_profile",
		"twitter_timeline",
		"twitter_trends",
		"bluesky_search",
		"bluesky_status",
		"bluesky_profile",
		"bluesky_timeline",
		"bluesky_trends",
	}
	if len(tools) != len(wantNames) {
		t.Fatalf("expected %d tools, got %d", len(wantNames), len(tools))
	}
	seen := make(map[string]bool, len(tools))
	for _, tl := range tools {
		sp := tl.Spec()
		seen[sp.Name] = true
		if !sp.Annotations.ReadOnly {
			t.Errorf("tool %q must be ReadOnly", sp.Name)
		}
		if sp.Annotations.Destructive {
			t.Errorf("tool %q must not be Destructive", sp.Name)
		}
		if len(sp.InputSchema) == 0 || !json.Valid(sp.InputSchema) {
			t.Errorf("tool %q has invalid input schema: %s", sp.Name, string(sp.InputSchema))
		}
	}
	for _, name := range wantNames {
		if !seen[name] {
			t.Errorf("missing expected tool %q", name)
		}
	}
}

func TestParsers(t *testing.T) {
	t.Run("twitter status ID", func(t *testing.T) {
		cases := map[string]string{
			"20":                                "20",
			"https://x.com/jack/status/20?s=20": "20",
			"https://twitter.com/i/web/status/123456":  "123456",
			"https://fxtwitter.com/user/status/999":    "999",
			"https://fixupx.com/user/status/888/photo": "888",
			"x.com/user/status/777":                    "777",
		}
		for in, want := range cases {
			got, err := parseTwitterStatusID(in)
			if err != nil {
				t.Errorf("parseTwitterStatusID(%q) unexpected err: %v", in, err)
				continue
			}
			if got != want {
				t.Errorf("parseTwitterStatusID(%q) = %q, want %q", in, got, want)
			}
		}
		for _, bad := range []string{"", "not-a-number", "https://x.com/openai"} {
			if _, err := parseTwitterStatusID(bad); err == nil {
				t.Errorf("parseTwitterStatusID(%q) expected error", bad)
			}
		}
	})

	t.Run("twitter handle", func(t *testing.T) {
		cases := map[string]string{
			"@OpenAI":               "OpenAI",
			"OpenAI":                "OpenAI",
			"id:783214":             "id:783214",
			"https://x.com/OpenAI/": "OpenAI",
			"twitter.com/jack":      "jack",
		}
		for in, want := range cases {
			got, err := parseTwitterHandle(in)
			if err != nil || got != want {
				t.Errorf("parseTwitterHandle(%q) = (%q, %v), want %q", in, got, err, want)
			}
		}
		if _, err := parseTwitterHandle(""); err == nil {
			t.Errorf("expected error for empty handle")
		}
	})

	t.Run("bluesky handle", func(t *testing.T) {
		cases := map[string]string{
			"@bsky.app":                         "bsky.app",
			"bsky.app":                          "bsky.app",
			"did:plc:z72i7hdynmk6r22z27h6tvur":  "did:plc:z72i7hdynmk6r22z27h6tvur",
			"https://bsky.app/profile/bsky.app": "bsky.app",
			"https://fxbsky.app/profile/did:plc:abc123/likes": "did:plc:abc123",
			"at://did:plc:abc123/app.bsky.feed.post/3l6xyz":   "did:plc:abc123",
		}
		for in, want := range cases {
			got, err := parseBlueskyHandle(in)
			if err != nil || got != want {
				t.Errorf("parseBlueskyHandle(%q) = (%q, %v), want %q", in, got, err, want)
			}
		}
	})

	t.Run("bluesky post ref", func(t *testing.T) {
		type want struct {
			h, r string
		}
		cases := []struct {
			url, h, r string
			want      want
		}{
			{url: "https://bsky.app/profile/bsky.app/post/3l6xyz?foo=1", want: want{"bsky.app", "3l6xyz"}},
			{url: "https://fxbsky.app/profile/did:plc:abc/post/3rkey", want: want{"did:plc:abc", "3rkey"}},
			{url: "at://did:plc:abc/app.bsky.feed.post/3rkey", want: want{"did:plc:abc", "3rkey"}},
			{h: "@grain.social", r: "3n4ye63gvls24", want: want{"grain.social", "3n4ye63gvls24"}},
		}
		for _, tc := range cases {
			h, r, err := parseBlueskyPostRef(tc.url, tc.h, tc.r)
			if err != nil || h != tc.want.h || r != tc.want.r {
				t.Errorf("parseBlueskyPostRef(%q,%q,%q) = (%q,%q,%v), want (%q,%q)", tc.url, tc.h, tc.r, h, r, err, tc.want.h, tc.want.r)
			}
		}
		if _, _, err := parseBlueskyPostRef("", "bsky.app", ""); err == nil {
			t.Errorf("expected error when rkey missing")
		}
		if _, _, err := parseBlueskyPostRef("https://bsky.app/profile/bsky.app", "", ""); err == nil {
			t.Errorf("expected error for profile URL without /post/<rkey>")
		}
	})
}

func TestTwitterToolsAllEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/2/search":
			if r.URL.Query().Get("q") != "golang" || r.URL.Query().Get("feed") != "top" || r.URL.Query().Get("lang") != "en" {
				t.Errorf("unexpected /2/search query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{
				"code": 200,
				"results": [{
					"type": "status",
					"id": "101",
					"url": "https://x.com/gopher/status/101",
					"text": "Go 1.26 is awesome!",
					"created_at": "Mon Jan 01 00:00:00 +0000 2026",
					"likes": 42, "reposts": 5, "replies": 2, "views": 900,
					"author": {"name": "Gopher", "screen_name": "gopher", "verification": {"verified": true, "type": "organization"}},
					"translation": {"text": "Go 1.26 is great!", "source_lang_en": "Japanese", "target_lang": "en"},
					"community_note": {"text": "Verified release note."},
					"quote": {"type": "tombstone", "reason": "deleted", "message": "Post deleted"}
				}],
				"cursor": {"top": "t1", "bottom": "next_cur_1"}
			}`))
		case "/2/search/users":
			_, _ = w.Write([]byte(`{
				"code": 200,
				"results": [{"id": "1", "name": "Go Team", "screen_name": "golang", "description": "Official Go", "followers": 500000, "following": 10, "statuses": 300}],
				"cursor": {"top": null, "bottom": "u_next"}
			}`))
		case "/2/typeahead":
			_, _ = w.Write([]byte(`{
				"code": 200, "query": "go", "num_results": 2,
				"users": [{"name": "Go", "screen_name": "golang", "description": "The Go language"}],
				"topics": [{"topic": "golang", "result_context": {"display_string": "Programming"}}],
				"events": [{"topic": "GopherCon", "supporting_text": "Annual conference", "url": "https://x.com/i/events/1"}]
			}`))
		case "/2/status/20":
			if r.URL.Query().Get("captions") != "1" || r.URL.Query().Get("about_account") != "1" {
				t.Errorf("expected captions=1 and about_account=1, got %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{
				"status": {
					"type": "status", "id": "20", "url": "https://x.com/jack/status/20",
					"text": "just setting up my twttr",
					"likes": 1000, "reposts": 500, "replies": 200,
					"author": {"name": "jack", "screen_name": "jack"},
					"poll": {"total_votes": 100, "time_left_en": "Final results", "choices": [{"label": "Yes", "count": 80, "percentage": 80.0}]},
					"media": {"photos": [{"type": "photo", "url": "https://pbs.twimg.com/1.jpg", "altText": "Launch screenshot"}]},
					"article": {"title": "Long Read", "content": {"blocks": [{"type": "unstyled", "text": "Paragraph one."}]}}
				}
			}`))
		case "/2/thread/20":
			_, _ = w.Write([]byte(`{
				"code": 200,
				"status": {"id": "20", "text": "Part 2", "author": {"name": "jack", "screen_name": "jack"}},
				"thread": [
					{"id": "19", "text": "Part 1", "author": {"name": "jack", "screen_name": "jack"}},
					{"id": "20", "text": "Part 2", "author": {"name": "jack", "screen_name": "jack"}}
				]
			}`))
		case "/2/conversation/20":
			if r.URL.Query().Get("ranking_mode") != "recency" {
				t.Errorf("expected ranking_mode=recency, got %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{
				"code": 200,
				"status": {"id": "20", "text": "Root post", "author": {"name": "jack", "screen_name": "jack"}},
				"replies": [{"id": "21", "text": "Nice reply!", "author": {"name": "alice", "screen_name": "alice"}}],
				"cursor": {"bottom": "conv_next"}
			}`))
		case "/2/status/20/reposts":
			_, _ = w.Write([]byte(`{"code": 200, "results": [{"name": "Bob", "screen_name": "bob"}], "cursor": {"bottom": null}}`))
		case "/2/status/20/quotes":
			_, _ = w.Write([]byte(`{"code": 200, "results": [{"id": "30", "text": "Quoting jack", "author": {"name": "Carol", "screen_name": "carol"}}], "cursor": {"bottom": null}}`))
		case "/2/profile/OpenAI":
			_, _ = w.Write([]byte(`{
				"code": 200, "message": "OK",
				"user": {
					"id": "4398626122", "name": "OpenAI", "screen_name": "OpenAI",
					"url": "https://x.com/OpenAI", "description": "AI research",
					"location": "San Francisco", "followers": 5000000, "following": 4, "statuses": 2000,
					"website": {"url": "https://openai.com", "display_url": "openai.com"},
					"about_account": {"based_in": "United States", "location_accurate": true, "username_changes": {"count": 0}}
				}
			}`))
		case "/2/profile/OpenAI/about":
			_, _ = w.Write([]byte(`{"code": 200, "about_account": {"based_in": "United States", "location_accurate": true, "source": "Web"}}`))
		case "/2/profile/OpenAI/followers", "/2/profile/OpenAI/following":
			_, _ = w.Write([]byte(`{"code": 200, "results": [{"name": "Sam", "screen_name": "sama"}], "cursor": {"bottom": "f_cur"}}`))
		case "/2/profile/OpenAI/statuses":
			if r.URL.Query().Get("since") == "9999999999" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.URL.Query().Get("groupthreads") == "1" {
				_, _ = w.Write([]byte(`{
					"code": 200,
					"results": [{
						"type": "thread",
						"conversation_id": "500",
						"truncated": true,
						"statuses": [
							{"id": "500", "text": "Thread start", "author": {"name": "OpenAI", "screen_name": "OpenAI"}},
							{"id": "501", "text": "Thread follow-up", "author": {"name": "OpenAI", "screen_name": "OpenAI"}}
						]
					}],
					"cursor": {"bottom": "tl_cur"}
				}`))
				return
			}
			_, _ = w.Write([]byte(`{"code": 200, "results": [{"id": "500", "text": "New release!", "author": {"name": "OpenAI", "screen_name": "OpenAI"}}], "cursor": {"bottom": "tl_cur"}}`))
		case "/2/profile/OpenAI/media", "/2/profile/OpenAI/articles":
			_, _ = w.Write([]byte(`{"code": 200, "results": [{"id": "600", "text": "Media/article item", "author": {"name": "OpenAI", "screen_name": "OpenAI"}}]}`))
		case "/2/trends":
			_, _ = w.Write([]byte(`{
				"code": 200, "timeline_type": "trending",
				"trends": [{"name": "#Golang", "rank": "1", "context": "Technology", "grouped_topics": [{"name": "Go 1.26"}]}]
			}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tools := TwitterTools(WithTwitterBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	ctx := context.Background()

	// twitter_search: posts, users, typeahead
	searchTool := toolByName(t, tools, "twitter_search")
	res, err := searchTool.Call(ctx, json.RawMessage(`{"query":"golang","feed":"top","lang":"en"}`))
	if err != nil {
		t.Fatalf("twitter_search posts failed: %v", err)
	}
	for _, want := range []string{"Go 1.26 is awesome!", "Go 1.26 is great!", "Verified release note.", "Unavailable post (deleted)", "Next cursor: next_cur_1"} {
		if !strings.Contains(res.Text(), want) {
			t.Errorf("twitter_search output missing %q:\n%s", want, res.Text())
		}
	}

	res, err = searchTool.Call(ctx, json.RawMessage(`{"query":"golang","type":"users"}`))
	if err != nil || !strings.Contains(res.Text(), "@golang") || !strings.Contains(res.Text(), "Next cursor: u_next") {
		t.Fatalf("twitter_search users failed: err=%v out=%s", err, res.Text())
	}

	res, err = searchTool.Call(ctx, json.RawMessage(`{"query":"go","type":"typeahead"}`))
	if err != nil || !strings.Contains(res.Text(), "GopherCon") || !strings.Contains(res.Text(), "Programming") {
		t.Fatalf("twitter_search typeahead failed: err=%v out=%s", err, res.Text())
	}

	// twitter_status: status, thread, conversation, reposts, quotes
	statusTool := toolByName(t, tools, "twitter_status")
	res, err = statusTool.Call(ctx, json.RawMessage(`{"id":"https://x.com/jack/status/20","captions":true,"about_account":true}`))
	if err != nil {
		t.Fatalf("twitter_status failed: %v", err)
	}
	for _, want := range []string{"just setting up my twttr", "Long Read", "Paragraph one.", "Poll (100 votes", "Launch screenshot"} {
		if !strings.Contains(res.Text(), want) {
			t.Errorf("twitter_status output missing %q:\n%s", want, res.Text())
		}
	}

	res, err = statusTool.Call(ctx, json.RawMessage(`{"id":"20","view":"thread"}`))
	if err != nil || !strings.Contains(res.Text(), "Thread (2 posts)") || !strings.Contains(res.Text(), "[focal post]") {
		t.Fatalf("twitter_status thread failed: err=%v out=%s", err, res.Text())
	}

	res, err = statusTool.Call(ctx, json.RawMessage(`{"id":"20","view":"conversation","ranking_mode":"recency"}`))
	if err != nil || !strings.Contains(res.Text(), "Nice reply!") || !strings.Contains(res.Text(), "Next cursor: conv_next") {
		t.Fatalf("twitter_status conversation failed: err=%v out=%s", err, res.Text())
	}

	res, err = statusTool.Call(ctx, json.RawMessage(`{"id":"20","view":"reposts"}`))
	if err != nil || !strings.Contains(res.Text(), "@bob") {
		t.Fatalf("twitter_status reposts failed: err=%v out=%s", err, res.Text())
	}

	res, err = statusTool.Call(ctx, json.RawMessage(`{"id":"20","view":"quotes"}`))
	if err != nil || !strings.Contains(res.Text(), "Quoting jack") {
		t.Fatalf("twitter_status quotes failed: err=%v out=%s", err, res.Text())
	}

	// twitter_profile: profile, about, followers, following
	profTool := toolByName(t, tools, "twitter_profile")
	res, err = profTool.Call(ctx, json.RawMessage(`{"handle":"@OpenAI","about_account":true}`))
	if err != nil || !strings.Contains(res.Text(), "https://openai.com") || !strings.Contains(res.Text(), "Based in: United States") {
		t.Fatalf("twitter_profile failed: err=%v out=%s", err, res.Text())
	}
	res, err = profTool.Call(ctx, json.RawMessage(`{"handle":"OpenAI","view":"about"}`))
	if err != nil || !strings.Contains(res.Text(), "Connected via: Web") {
		t.Fatalf("twitter_profile about failed: err=%v out=%s", err, res.Text())
	}
	res, err = profTool.Call(ctx, json.RawMessage(`{"handle":"OpenAI","view":"followers"}`))
	if err != nil || !strings.Contains(res.Text(), "@sama") {
		t.Fatalf("twitter_profile followers failed: err=%v out=%s", err, res.Text())
	}

	// twitter_timeline: statuses, grouped threads, 204 since, media, articles
	tlTool := toolByName(t, tools, "twitter_timeline")
	res, err = tlTool.Call(ctx, json.RawMessage(`{"handle":"OpenAI","group_threads":true}`))
	if err != nil || !strings.Contains(res.Text(), "Thread (2 posts (truncated))") || !strings.Contains(res.Text(), "Thread follow-up") {
		t.Fatalf("twitter_timeline group_threads failed: err=%v out=%s", err, res.Text())
	}
	res, err = tlTool.Call(ctx, json.RawMessage(`{"handle":"OpenAI","since":9999999999}`))
	if err != nil || !strings.Contains(res.Text(), "No new posts since") {
		t.Fatalf("twitter_timeline 204 since failed: err=%v out=%s", err, res.Text())
	}
	res, err = tlTool.Call(ctx, json.RawMessage(`{"handle":"OpenAI","tab":"articles"}`))
	if err != nil || !strings.Contains(res.Text(), "Media/article item") {
		t.Fatalf("twitter_timeline articles failed: err=%v out=%s", err, res.Text())
	}

	// twitter_trends
	trendsTool := toolByName(t, tools, "twitter_trends")
	res, err = trendsTool.Call(ctx, json.RawMessage(`{"count":5}`))
	if err != nil || !strings.Contains(res.Text(), "#Golang") || !strings.Contains(res.Text(), "Related: Go 1.26") {
		t.Fatalf("twitter_trends failed: err=%v out=%s", err, res.Text())
	}
}

func TestBlueskyToolsAllEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/2/search":
			_, _ = w.Write([]byte(`{
				"code": 200,
				"results": [{"id": "3rkey", "url": "https://bsky.app/profile/bsky.app/post/3rkey", "text": "Hello Bluesky!", "likes": 12, "reposts": 3, "replies": 1, "author": {"name": "Bluesky", "screen_name": "bsky.app"}}],
				"cursor": {"bottom": "bsky_cur"}
			}`))
		case "/2/search/users":
			_, _ = w.Write([]byte(`{"code": 200, "results": [{"id": "bsky.app", "name": "Bluesky", "screen_name": "bsky.app", "description": "Official Bluesky"}]}`))
		case "/2/typeahead":
			_, _ = w.Write([]byte(`{"code": 200, "query": "bsky", "num_results": 1, "users": [{"name": "Bluesky", "screen_name": "bsky.app"}], "topics": [], "events": []}`))
		case "/2/status/did:plc:abc123/3rkey":
			_, _ = w.Write([]byte(`{"status": {"id": "3rkey", "text": "AT URI post", "author": {"name": "Alice", "screen_name": "alice.bsky.social"}}}`))
		case "/2/thread/bsky.app/3rkey":
			_, _ = w.Write([]byte(`{"code": 200, "status": {"id": "3rkey", "text": "Second"}, "thread": [{"id": "3root", "text": "First"}, {"id": "3rkey", "text": "Second"}]}`))
		case "/2/conversation/bsky.app/3rkey":
			_, _ = w.Write([]byte(`{"code": 200, "status": {"id": "3rkey", "text": "Main"}, "replies": [{"id": "3rep", "text": "Bsky reply"}], "cursor": {"bottom": "bc_next"}}`))
		case "/2/status/bsky.app/3rkey/reposts", "/2/status/bsky.app/3rkey/likes":
			_, _ = w.Write([]byte(`{"code": 200, "results": [{"name": "Fan", "screen_name": "fan.bsky.social"}]}`))
		case "/2/profile/did:plc:abc123":
			_, _ = w.Write([]byte(`{"code": 200, "user": {"id": "did:plc:abc123", "name": "Alice", "screen_name": "alice.bsky.social", "followers": 100, "following": 50, "statuses": 25}}`))
		case "/2/profile/bsky.app/followers", "/2/profile/bsky.app/following":
			_, _ = w.Write([]byte(`{"code": 200, "results": [{"name": "Dev", "screen_name": "dev.bsky.social"}]}`))
		case "/2/profile/bsky.app/statuses", "/2/profile/bsky.app/media", "/2/profile/bsky.app/likes":
			_, _ = w.Write([]byte(`{"code": 200, "results": [{"id": "3tl", "text": "Bsky timeline item"}]}`))
		case "/2/trends":
			if r.URL.Query().Get("type") != "suggested" {
				t.Errorf("expected type=suggested, got %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code": 200, "timeline_type": "suggested", "trends": [{"name": "ATProto", "rank": "1", "context": "https://bsky.app/profile/did:plc:1/feed/1"}]}`))
		default:
			t.Errorf("unexpected bluesky path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tools := BlueskyTools(WithBlueskyBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	ctx := context.Background()

	// bluesky_search
	searchTool := toolByName(t, tools, "bluesky_search")
	res, err := searchTool.Call(ctx, json.RawMessage(`{"query":"bluesky"}`))
	if err != nil || !strings.Contains(res.Text(), "Hello Bluesky!") || !strings.Contains(res.Text(), "Next cursor: bsky_cur") {
		t.Fatalf("bluesky_search posts failed: err=%v out=%s", err, res.Text())
	}
	res, err = searchTool.Call(ctx, json.RawMessage(`{"query":"bsky","type":"users"}`))
	if err != nil || !strings.Contains(res.Text(), "@bsky.app") {
		t.Fatalf("bluesky_search users failed: err=%v out=%s", err, res.Text())
	}
	res, err = searchTool.Call(ctx, json.RawMessage(`{"query":"bsky","type":"typeahead"}`))
	if err != nil || !strings.Contains(res.Text(), "Bluesky (@bsky.app)") {
		t.Fatalf("bluesky_search typeahead failed: err=%v out=%s", err, res.Text())
	}

	// bluesky_status (AT URI + URL + views)
	statusTool := toolByName(t, tools, "bluesky_status")
	res, err = statusTool.Call(ctx, json.RawMessage(`{"url":"at://did:plc:abc123/app.bsky.feed.post/3rkey"}`))
	if err != nil || !strings.Contains(res.Text(), "AT URI post") {
		t.Fatalf("bluesky_status AT URI failed: err=%v out=%s", err, res.Text())
	}
	res, err = statusTool.Call(ctx, json.RawMessage(`{"url":"https://bsky.app/profile/bsky.app/post/3rkey","view":"thread"}`))
	if err != nil || !strings.Contains(res.Text(), "Thread (2 posts)") {
		t.Fatalf("bluesky_status thread failed: err=%v out=%s", err, res.Text())
	}
	res, err = statusTool.Call(ctx, json.RawMessage(`{"handle":"bsky.app","rkey":"3rkey","view":"conversation"}`))
	if err != nil || !strings.Contains(res.Text(), "Bsky reply") || !strings.Contains(res.Text(), "Next cursor: bc_next") {
		t.Fatalf("bluesky_status conversation failed: err=%v out=%s", err, res.Text())
	}
	res, err = statusTool.Call(ctx, json.RawMessage(`{"handle":"bsky.app","rkey":"3rkey","view":"likes"}`))
	if err != nil || !strings.Contains(res.Text(), "@fan.bsky.social") {
		t.Fatalf("bluesky_status likes failed: err=%v out=%s", err, res.Text())
	}

	// bluesky_profile (DID + followers)
	profTool := toolByName(t, tools, "bluesky_profile")
	res, err = profTool.Call(ctx, json.RawMessage(`{"handle":"did:plc:abc123"}`))
	if err != nil || !strings.Contains(res.Text(), "Alice (@alice.bsky.social)") {
		t.Fatalf("bluesky_profile DID failed: err=%v out=%s", err, res.Text())
	}
	res, err = profTool.Call(ctx, json.RawMessage(`{"handle":"bsky.app","view":"following"}`))
	if err != nil || !strings.Contains(res.Text(), "@dev.bsky.social") {
		t.Fatalf("bluesky_profile following failed: err=%v out=%s", err, res.Text())
	}

	// bluesky_timeline
	tlTool := toolByName(t, tools, "bluesky_timeline")
	res, err = tlTool.Call(ctx, json.RawMessage(`{"handle":"bsky.app","tab":"likes"}`))
	if err != nil || !strings.Contains(res.Text(), "Bsky timeline item") {
		t.Fatalf("bluesky_timeline likes failed: err=%v out=%s", err, res.Text())
	}

	// bluesky_trends
	trendsTool := toolByName(t, tools, "bluesky_trends")
	res, err = trendsTool.Call(ctx, json.RawMessage(`{"type":"suggested","count":5}`))
	if err != nil || !strings.Contains(res.Text(), "ATProto") {
		t.Fatalf("bluesky_trends failed: err=%v out=%s", err, res.Text())
	}
}

func TestErrorAndRetryBehavior(t *testing.T) {
	t.Run("503 fails fast without retries", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":503,"message":"X/Twitter search is unavailable due to current API limitations."}`))
		}))
		defer srv.Close()

		tools := TwitterTools(WithTwitterBaseURL(srv.URL), WithHTTPClient(srv.Client()))
		searchTool := toolByName(t, tools, "twitter_search")
		_, err := searchTool.Call(context.Background(), json.RawMessage(`{"query":"golang"}`))
		if err == nil {
			t.Fatalf("expected error on 503")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("expected 503 to fail fast on 1 attempt, got %d attempts", got)
		}
		out := err.Error()
		for _, want := range []string{"HTTP 503", "current API limitations", "web_search", "[fxembed]"} {
			if !strings.Contains(out, want) {
				t.Errorf("expected 503 error message to contain %q, got: %s", want, out)
			}
		}
	})

	t.Run("500 fails fast without retries", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":500,"results":[]}`))
		}))
		defer srv.Close()

		tools := BlueskyTools(WithBlueskyBaseURL(srv.URL), WithHTTPClient(srv.Client()))
		searchTool := toolByName(t, tools, "bluesky_search")
		_, err := searchTool.Call(context.Background(), json.RawMessage(`{"query":"golang"}`))
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("expected HTTP 500 error, got: %v", err)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("expected 500 to fail fast on 1 attempt, got %d attempts", got)
		}
	})

	t.Run("HTTP 200 with JSON error code", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":404,"message":"User not found"}`))
		}))
		defer srv.Close()

		tools := TwitterTools(WithConfig(config.FxEmbedConfig{TwitterBaseURL: srv.URL}), WithHTTPClient(srv.Client()))
		profTool := toolByName(t, tools, "twitter_profile")
		_, err := profTool.Call(context.Background(), json.RawMessage(`{"handle":"nonexistent"}`))
		if err == nil || !strings.Contains(err.Error(), "code 404") || !strings.Contains(err.Error(), "User not found") {
			t.Fatalf("expected JSON code 404 error, got: %v", err)
		}
	})

	t.Run("502 retries and succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"timeline_type":"trending","trends":[{"name":"Recovered"}]}`))
		}))
		defer srv.Close()

		tools := TwitterTools(WithTwitterBaseURL(srv.URL), WithHTTPClient(srv.Client()))
		trendsTool := toolByName(t, tools, "twitter_trends")
		res, err := trendsTool.Call(context.Background(), json.RawMessage(`{}`))
		if err != nil || res.IsError {
			t.Fatalf("expected retry recovery on 502, got err=%v isError=%v text=%s", err, res.IsError, res.Text())
		}
		if attempts.Load() < 2 {
			t.Fatalf("expected >= 2 attempts on 502, got %d", attempts.Load())
		}
		if !strings.Contains(res.Text(), "Recovered") {
			t.Errorf("unexpected output: %s", res.Text())
		}
	})
}
