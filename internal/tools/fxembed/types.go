package fxembed

import (
	"encoding/json"
	"strings"
)

// Cursor holds pagination cursors returned by FxEmbed v2 list endpoints.
type Cursor struct {
	Top    *string `json:"top"`
	Bottom *string `json:"bottom"`
}

// Next returns the bottom cursor token if non-empty.
func (c *Cursor) Next() string {
	if c == nil || c.Bottom == nil {
		return ""
	}
	return strings.TrimSpace(*c.Bottom)
}

// UserWebsite describes a profile's website link.
type UserWebsite struct {
	URL        string `json:"url"`
	DisplayURL string `json:"display_url"`
}

// UserVerification describes an account's verification badge.
type UserVerification struct {
	Verified         bool    `json:"verified"`
	Type             *string `json:"type"`
	VerifiedAt       *string `json:"verified_at"`
	IdentityVerified bool    `json:"identity_verified"`
	VerifiedBy       string  `json:"verified_by"`
}

// UsernameChanges describes historical handle changes from About Account.
type UsernameChanges struct {
	Count         int     `json:"count"`
	LastChangedAt *string `json:"last_changed_at"`
}

// AboutAccount holds X/Twitter About Account metadata.
type AboutAccount struct {
	BasedIn                *string          `json:"based_in"`
	LocationAccurate       bool             `json:"location_accurate"`
	CreatedCountryAccurate *bool            `json:"created_country_accurate"`
	Source                 *string          `json:"source"`
	UsernameChanges        *UsernameChanges `json:"username_changes"`
}

// User represents a profile returned by FxTwitter or FxBluesky API v2.
type User struct {
	Type         string            `json:"type"`
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	ScreenName   string            `json:"screen_name"`
	AvatarURL    *string           `json:"avatar_url"`
	BannerURL    *string           `json:"banner_url"`
	Description  string            `json:"description"`
	Location     string            `json:"location"`
	URL          string            `json:"url"`
	Protected    bool              `json:"protected"`
	Followers    int               `json:"followers"`
	Following    int               `json:"following"`
	Statuses     int               `json:"statuses"`
	MediaCount   int               `json:"media_count"`
	Likes        int               `json:"likes"`
	Joined       string            `json:"joined"`
	Website      *UserWebsite      `json:"website"`
	Verification *UserVerification `json:"verification"`
	AboutAccount *AboutAccount     `json:"about_account"`
}

// MediaPhoto represents an attached photo or GIF.
type MediaPhoto struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	URL     string `json:"url"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	AltText string `json:"altText"`
}

// MediaVideo represents an attached video or animated GIF.
type MediaVideo struct {
	ID           string  `json:"id"`
	Type         string  `json:"type"`
	URL          string  `json:"url"`
	ThumbnailURL *string `json:"thumbnail_url"`
	Width        int     `json:"width"`
	Height       int     `json:"height"`
	Duration     float64 `json:"duration"`
}

// MediaExternal represents an embedded external media item.
type MediaExternal struct {
	Type         string `json:"type"`
	URL          string `json:"url"`
	ThumbnailURL string `json:"thumbnail_url"`
}

// Media aggregates attachments on a status.
type Media struct {
	Photos   []MediaPhoto   `json:"photos"`
	Videos   []MediaVideo   `json:"videos"`
	External *MediaExternal `json:"external"`
}

// PollChoice represents a single poll option.
type PollChoice struct {
	Label      string  `json:"label"`
	Count      int     `json:"count"`
	Percentage float64 `json:"percentage"`
}

// Poll represents an embedded poll on a status.
type Poll struct {
	Choices    []PollChoice `json:"choices"`
	TotalVotes int          `json:"total_votes"`
	EndsAt     string       `json:"ends_at"`
	TimeLeftEn string       `json:"time_left_en"`
}

// ArticleBlock represents a Draft.js text block in an X Article.
type ArticleBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ArticleContent holds Draft.js content blocks for an X Article.
type ArticleContent struct {
	Blocks []ArticleBlock `json:"blocks"`
}

// Article represents a long-form X Article attached to a status.
type Article struct {
	ID          string          `json:"id"`
	Title       string          `json:"title"`
	PreviewText string          `json:"preview_text"`
	CreatedAt   string          `json:"created_at"`
	ModifiedAt  string          `json:"modified_at"`
	Content     *ArticleContent `json:"content"`
}

// Translation represents an inline post translation returned when ?lang= is provided.
type Translation struct {
	Text         string `json:"text"`
	SourceLang   string `json:"source_lang"`
	SourceLangEn string `json:"source_lang_en"`
	TargetLang   string `json:"target_lang"`
	Provider     string `json:"provider"`
}

// CommunityNote represents a Birdwatch / Community Note on a post.
type CommunityNote struct {
	Text string `json:"text"`
}

// ReplyingTo identifies the parent post being replied to.
type ReplyingTo struct {
	ScreenName  string `json:"screen_name"`
	Status      string `json:"status"`
	URL         string `json:"url"`
	ProfileURL  string `json:"profile_url"`
	DisplayName string `json:"display_name"`
}

// RepostedBy identifies the actor who reposted a status in a timeline.
type RepostedBy struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ScreenName string `json:"screen_name"`
	URL        string `json:"url"`
}

// Status represents a Twitter/X post, Bluesky post, or tombstone placeholder.
type Status struct {
	Type              string         `json:"type"`
	Provider          string         `json:"provider"`
	Reason            string         `json:"reason"`
	Message           string         `json:"message"`
	ID                string         `json:"id"`
	CID               string         `json:"cid"`
	ATURI             string         `json:"at_uri"`
	URL               string         `json:"url"`
	Text              string         `json:"text"`
	CreatedAt         string         `json:"created_at"`
	CreatedTimestamp  int64          `json:"created_timestamp"`
	Likes             int            `json:"likes"`
	Reposts           int            `json:"reposts"`
	Quotes            int            `json:"quotes"`
	Replies           int            `json:"replies"`
	Views             *int           `json:"views"`
	Bookmarks         *int           `json:"bookmarks"`
	Lang              string         `json:"lang"`
	PossiblySensitive bool           `json:"possibly_sensitive"`
	Author            *User          `json:"author"`
	Quote             *Status        `json:"quote"`
	Media             *Media         `json:"media"`
	Poll              *Poll          `json:"poll"`
	Article           *Article       `json:"article"`
	Translation       *Translation   `json:"translation"`
	CommunityNote     *CommunityNote `json:"community_note"`
	ReplyingTo        *ReplyingTo    `json:"replying_to"`
	RepostedBy        *RepostedBy    `json:"reposted_by"`
}

// IsTombstone reports whether this entry is a tombstone for an unavailable post.
func (s *Status) IsTombstone() bool {
	return s != nil && strings.EqualFold(s.Type, "tombstone")
}

// TimelineItem represents either a single status/tombstone or a grouped thread row
// (returned when groupthreads is enabled on timeline endpoints).
type TimelineItem struct {
	Type           string
	Status         *Status
	ConversationID string
	Statuses       []Status
	Truncated      bool
}

// UnmarshalJSON decodes either a TimelineThreadTwitter ("type":"thread") or a Status/Tombstone.
func (t *TimelineItem) UnmarshalJSON(data []byte) error {
	var disc struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &disc); err != nil {
		return err
	}
	t.Type = disc.Type
	if strings.EqualFold(disc.Type, "thread") {
		var th struct {
			ConversationID string   `json:"conversation_id"`
			Statuses       []Status `json:"statuses"`
			Truncated      bool     `json:"truncated"`
		}
		if err := json.Unmarshal(data, &th); err != nil {
			return err
		}
		t.ConversationID = th.ConversationID
		t.Statuses = th.Statuses
		t.Truncated = th.Truncated
		return nil
	}
	var st Status
	if err := json.Unmarshal(data, &st); err != nil {
		return err
	}
	t.Status = &st
	return nil
}

// StatusResponse is the envelope for /2/status/... and /2/thread/...
type StatusResponse struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Status  *Status  `json:"status"`
	Thread  []Status `json:"thread"`
	Author  *User    `json:"author"`
}

// ConversationResponse is the envelope for /2/conversation/...
type ConversationResponse struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Status  *Status  `json:"status"`
	Thread  []Status `json:"thread"`
	Replies []Status `json:"replies"`
	Author  *User    `json:"author"`
	Cursor  *Cursor  `json:"cursor"`
}

// TimelineResponse is the envelope for /2/search and /2/profile/{handle}/statuses|media|articles|likes.
type TimelineResponse struct {
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Results []TimelineItem `json:"results"`
	Cursor  *Cursor        `json:"cursor"`
}

// UserListResponse is the envelope for /2/search/users, /followers, /following, /reposts, /likes.
type UserListResponse struct {
	Code    int     `json:"code"`
	Message string  `json:"message"`
	Results []User  `json:"results"`
	Cursor  *Cursor `json:"cursor"`
}

// UserResponse is the envelope for /2/profile/{handle}.
type UserResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	User    *User  `json:"user"`
	Reason  string `json:"reason"`
	ID      string `json:"id"`
}

// AboutResponse is the envelope for /2/profile/{handle}/about.
type AboutResponse struct {
	Code         int           `json:"code"`
	Message      string        `json:"message"`
	AboutAccount *AboutAccount `json:"about_account"`
}

// TrendGroupedTopic is a related topic nested under a Trend.
type TrendGroupedTopic struct {
	Name string `json:"name"`
}

// Trend represents a single trending topic entry.
type Trend struct {
	Name          string              `json:"name"`
	Rank          *string             `json:"rank"`
	Context       *string             `json:"context"`
	GroupedTopics []TrendGroupedTopic `json:"grouped_topics"`
}

// TrendsResponse is the envelope for /2/trends.
type TrendsResponse struct {
	Code         int     `json:"code"`
	Message      string  `json:"message"`
	TimelineType string  `json:"timeline_type"`
	Trends       []Trend `json:"trends"`
	Cursor       *Cursor `json:"cursor"`
}

// TypeaheadTopicContext holds display context for a typeahead topic.
type TypeaheadTopicContext struct {
	DisplayString string `json:"display_string"`
	RedirectURL   string `json:"redirect_url"`
}

// TypeaheadTopic is a topic suggestion from /2/typeahead.
type TypeaheadTopic struct {
	Topic         string                 `json:"topic"`
	ResultContext *TypeaheadTopicContext `json:"result_context"`
}

// TypeaheadEvent is an event suggestion from /2/typeahead.
type TypeaheadEvent struct {
	Topic          string `json:"topic"`
	URL            string `json:"url"`
	SupportingText string `json:"supporting_text"`
}

// TypeaheadResponse is the envelope for /2/typeahead.
type TypeaheadResponse struct {
	Code       int              `json:"code"`
	Query      string           `json:"query"`
	NumResults int              `json:"num_results"`
	Users      []User           `json:"users"`
	Topics     []TypeaheadTopic `json:"topics"`
	Events     []TypeaheadEvent `json:"events"`
}
