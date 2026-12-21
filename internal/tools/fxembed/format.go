package fxembed

import (
	"fmt"
	"strings"
)

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "\n...[truncated]"
}

func formatStatus(s *Status, indent string) string {
	if s == nil {
		return indent + "(unavailable post)"
	}
	if s.IsTombstone() {
		reason := strings.TrimSpace(s.Reason)
		if reason == "" {
			reason = "unavailable"
		}
		msg := strings.TrimSpace(s.Message)
		if msg != "" {
			return fmt.Sprintf("%s[Unavailable post (%s): %s]", indent, reason, msg)
		}
		return fmt.Sprintf("%s[Unavailable post (%s)]", indent, reason)
	}

	var b strings.Builder

	// Author & metadata header
	authorLabel := formatAuthorInline(s.Author)
	if authorLabel == "" {
		authorLabel = "Unknown author"
	}
	fmt.Fprintf(&b, "%s**%s**", indent, authorLabel)
	if s.CreatedAt != "" {
		fmt.Fprintf(&b, " · %s", s.CreatedAt)
	}
	if s.URL != "" {
		fmt.Fprintf(&b, "\n%sURL: %s", indent, s.URL)
	} else if s.ID != "" {
		fmt.Fprintf(&b, "\n%sID: %s", indent, s.ID)
	}
	if s.RepostedBy != nil && s.RepostedBy.ScreenName != "" {
		fmt.Fprintf(&b, "\n%sReposted by: %s (@%s)", indent, fallbackStr(s.RepostedBy.Name, s.RepostedBy.ScreenName), s.RepostedBy.ScreenName)
	}
	if s.ReplyingTo != nil && s.ReplyingTo.ScreenName != "" {
		if s.ReplyingTo.Status != "" {
			fmt.Fprintf(&b, "\n%sReplying to: @%s (status %s)", indent, s.ReplyingTo.ScreenName, s.ReplyingTo.Status)
		} else {
			fmt.Fprintf(&b, "\n%sReplying to: @%s", indent, s.ReplyingTo.ScreenName)
		}
	}

	// Body text
	text := strings.TrimSpace(s.Text)
	if text != "" {
		b.WriteString("\n")
		b.WriteString(indentLines(text, indent))
	}

	// Inline translation (when ?lang= returned one)
	if s.Translation != nil && strings.TrimSpace(s.Translation.Text) != "" {
		src := fallbackStr(s.Translation.SourceLangEn, s.Translation.SourceLang)
		if src == "" {
			src = "auto"
		}
		fmt.Fprintf(&b, "\n%sTranslation (%s -> %s):\n%s", indent, src, s.Translation.TargetLang, indentLines(strings.TrimSpace(s.Translation.Text), indent+"> "))
	}

	// X Article (long-form post)
	if s.Article != nil {
		if strings.TrimSpace(s.Article.Title) != "" {
			fmt.Fprintf(&b, "\n%sArticle: **%s**", indent, strings.TrimSpace(s.Article.Title))
		}
		articleBody := extractArticleText(s.Article)
		if articleBody != "" {
			b.WriteString("\n")
			b.WriteString(indentLines(articleBody, indent+"> "))
		}
	}

	// Poll
	if s.Poll != nil && len(s.Poll.Choices) > 0 {
		fmt.Fprintf(&b, "\n%sPoll (%d votes", indent, s.Poll.TotalVotes)
		if s.Poll.TimeLeftEn != "" {
			fmt.Fprintf(&b, ", %s", s.Poll.TimeLeftEn)
		}
		b.WriteString("):")
		for _, ch := range s.Poll.Choices {
			fmt.Fprintf(&b, "\n%s- %s: %.1f%% (%d)", indent, ch.Label, ch.Percentage, ch.Count)
		}
	}

	// Media summary
	if s.Media != nil {
		for i, p := range s.Media.Photos {
			label := "Photo"
			if strings.EqualFold(p.Type, "gif") {
				label = "GIF"
			}
			fmt.Fprintf(&b, "\n%s[%s %d] %s", indent, label, i+1, p.URL)
			if alt := strings.TrimSpace(p.AltText); alt != "" {
				fmt.Fprintf(&b, " (alt: %s)", alt)
			}
		}
		for i, v := range s.Media.Videos {
			label := "Video"
			if strings.EqualFold(v.Type, "gif") {
				label = "GIF"
			}
			if v.Duration > 0 {
				fmt.Fprintf(&b, "\n%s[%s %d, %.1fs] %s", indent, label, i+1, v.Duration, v.URL)
			} else {
				fmt.Fprintf(&b, "\n%s[%s %d] %s", indent, label, i+1, v.URL)
			}
		}
		if s.Media.External != nil && s.Media.External.URL != "" {
			fmt.Fprintf(&b, "\n%s[External %s] %s", indent, fallbackStr(s.Media.External.Type, "media"), s.Media.External.URL)
		}
	}

	// Community Note
	if s.CommunityNote != nil && strings.TrimSpace(s.CommunityNote.Text) != "" {
		fmt.Fprintf(&b, "\n%sCommunity Note: %s", indent, strings.TrimSpace(s.CommunityNote.Text))
	}

	// Quoted post
	if s.Quote != nil {
		fmt.Fprintf(&b, "\n%sQuoted post:\n%s", indent, formatStatus(s.Quote, indent+"> "))
	}

	// Engagement metrics
	metrics := []string{
		fmt.Sprintf("%d likes", s.Likes),
		fmt.Sprintf("%d reposts", s.Reposts),
		fmt.Sprintf("%d replies", s.Replies),
	}
	if s.Quotes > 0 {
		metrics = append(metrics, fmt.Sprintf("%d quotes", s.Quotes))
	}
	if s.Views != nil && *s.Views > 0 {
		metrics = append(metrics, fmt.Sprintf("%d views", *s.Views))
	}
	if s.Bookmarks != nil && *s.Bookmarks > 0 {
		metrics = append(metrics, fmt.Sprintf("%d bookmarks", *s.Bookmarks))
	}
	fmt.Fprintf(&b, "\n%sStats: %s", indent, strings.Join(metrics, " · "))

	return b.String()
}

func extractArticleText(a *Article) string {
	if a == nil {
		return ""
	}
	if a.Content != nil && len(a.Content.Blocks) > 0 {
		var parts []string
		for _, blk := range a.Content.Blocks {
			if t := strings.TrimSpace(blk.Text); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n\n")
		}
	}
	return strings.TrimSpace(a.PreviewText)
}

func formatStatusResponse(resp *StatusResponse, includeThread bool) string {
	if resp == nil {
		return "No post found."
	}
	var b strings.Builder
	if includeThread && len(resp.Thread) > 0 {
		fmt.Fprintf(&b, "### Thread (%d posts)\n\n", len(resp.Thread))
		for i := range resp.Thread {
			marker := ""
			if resp.Status != nil && resp.Thread[i].ID != "" && resp.Thread[i].ID == resp.Status.ID {
				marker = " [focal post]"
			}
			fmt.Fprintf(&b, "%d.%s\n%s\n\n", i+1, marker, formatStatus(&resp.Thread[i], "   "))
		}
		return strings.TrimSpace(b.String())
	}
	if resp.Status == nil {
		return "No post found."
	}
	return formatStatus(resp.Status, "")
}

func formatConversationResponse(resp *ConversationResponse) string {
	if resp == nil {
		return "No conversation found."
	}
	var b strings.Builder
	if len(resp.Thread) > 0 {
		fmt.Fprintf(&b, "### Thread (%d posts)\n\n", len(resp.Thread))
		for i := range resp.Thread {
			marker := ""
			if resp.Status != nil && resp.Thread[i].ID != "" && resp.Thread[i].ID == resp.Status.ID {
				marker = " [focal post]"
			}
			fmt.Fprintf(&b, "%d.%s\n%s\n\n", i+1, marker, formatStatus(&resp.Thread[i], "   "))
		}
	} else if resp.Status != nil {
		b.WriteString("### Post\n\n")
		b.WriteString(formatStatus(resp.Status, ""))
		b.WriteString("\n\n")
	}

	if len(resp.Replies) > 0 {
		fmt.Fprintf(&b, "### Replies (%d)\n\n", len(resp.Replies))
		for i := range resp.Replies {
			fmt.Fprintf(&b, "%d.\n%s\n\n", i+1, formatStatus(&resp.Replies[i], "   "))
		}
	} else {
		b.WriteString("### Replies\n\nNo replies returned.\n\n")
	}

	if next := resp.Cursor.Next(); next != "" {
		fmt.Fprintf(&b, "Next cursor: %s", next)
	}
	return strings.TrimSpace(b.String())
}

func formatTimelineResponse(resp *TimelineResponse, emptyMsg string) string {
	if resp == nil || len(resp.Results) == 0 {
		return emptyMsg
	}
	var b strings.Builder
	for i, item := range resp.Results {
		if strings.EqualFold(item.Type, "thread") {
			suffix := ""
			if item.Truncated {
				suffix = " (truncated)"
			}
			fmt.Fprintf(&b, "%d. **Thread (%d posts%s)**\n", i+1, len(item.Statuses), suffix)
			for j := range item.Statuses {
				fmt.Fprintf(&b, "   [%d/%d]\n%s\n", j+1, len(item.Statuses), formatStatus(&item.Statuses[j], "   "))
			}
			b.WriteString("\n")
			continue
		}
		fmt.Fprintf(&b, "%d.\n%s\n\n", i+1, formatStatus(item.Status, "   "))
	}
	if next := resp.Cursor.Next(); next != "" {
		fmt.Fprintf(&b, "Next cursor: %s", next)
	}
	return strings.TrimSpace(b.String())
}

func formatUser(u *User, verbose bool) string {
	if u == nil {
		return "User not found."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**%s**", formatAuthorInline(u))
	if u.Protected {
		b.WriteString(" [protected]")
	}
	if u.URL != "" {
		fmt.Fprintf(&b, "\nURL: %s", u.URL)
	}
	if u.ID != "" {
		fmt.Fprintf(&b, "\nID: %s", u.ID)
	}
	if desc := strings.TrimSpace(u.Description); desc != "" {
		fmt.Fprintf(&b, "\nBio: %s", desc)
	}
	if verbose {
		if loc := strings.TrimSpace(u.Location); loc != "" {
			fmt.Fprintf(&b, "\nLocation: %s", loc)
		}
		if u.Website != nil && strings.TrimSpace(u.Website.URL) != "" {
			fmt.Fprintf(&b, "\nWebsite: %s", u.Website.URL)
		}
		if u.Joined != "" {
			fmt.Fprintf(&b, "\nJoined: %s", u.Joined)
		}
	}
	if u.Followers > 0 || u.Following > 0 || u.Statuses > 0 || verbose {
		fmt.Fprintf(&b, "\nStats: %d followers · %d following · %d posts", u.Followers, u.Following, u.Statuses)
		if verbose && u.MediaCount > 0 {
			fmt.Fprintf(&b, " · %d media", u.MediaCount)
		}
		if verbose && u.Likes > 0 {
			fmt.Fprintf(&b, " · %d likes", u.Likes)
		}
	}
	if verbose && u.AboutAccount != nil {
		b.WriteString("\n")
		b.WriteString(formatAboutAccountFields(u.AboutAccount))
	}
	return b.String()
}

func formatUserListResponse(resp *UserListResponse, emptyMsg string) string {
	if resp == nil || len(resp.Results) == 0 {
		return emptyMsg
	}
	var b strings.Builder
	for i := range resp.Results {
		fmt.Fprintf(&b, "%d. %s\n\n", i+1, indentFollowingLines(formatUser(&resp.Results[i], false), "   "))
	}
	if next := resp.Cursor.Next(); next != "" {
		fmt.Fprintf(&b, "Next cursor: %s", next)
	}
	return strings.TrimSpace(b.String())
}

func formatAboutAccount(handle string, about *AboutAccount) string {
	if about == nil {
		return fmt.Sprintf("No About Account metadata available for @%s.", handle)
	}
	return fmt.Sprintf("**About @%s**\n%s", handle, formatAboutAccountFields(about))
}

func formatAboutAccountFields(about *AboutAccount) string {
	var lines []string
	if about.BasedIn != nil && strings.TrimSpace(*about.BasedIn) != "" {
		lines = append(lines, fmt.Sprintf("Based in: %s (location accurate: %t)", strings.TrimSpace(*about.BasedIn), about.LocationAccurate))
	}
	if about.Source != nil && strings.TrimSpace(*about.Source) != "" {
		lines = append(lines, fmt.Sprintf("Connected via: %s", strings.TrimSpace(*about.Source)))
	}
	if about.UsernameChanges != nil {
		line := fmt.Sprintf("Username changes: %d", about.UsernameChanges.Count)
		if about.UsernameChanges.LastChangedAt != nil && strings.TrimSpace(*about.UsernameChanges.LastChangedAt) != "" {
			line += fmt.Sprintf(" (last: %s)", strings.TrimSpace(*about.UsernameChanges.LastChangedAt))
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "About Account: (no details)"
	}
	return strings.Join(lines, "\n")
}

func formatTrendsResponse(resp *TrendsResponse) string {
	if resp == nil || len(resp.Trends) == 0 {
		return "No trending topics found."
	}
	var b strings.Builder
	if resp.TimelineType != "" {
		fmt.Fprintf(&b, "### Trends (%s)\n\n", resp.TimelineType)
	}
	for i, tr := range resp.Trends {
		rank := fmt.Sprintf("%d", i+1)
		if tr.Rank != nil && strings.TrimSpace(*tr.Rank) != "" {
			rank = strings.TrimSpace(*tr.Rank)
		}
		fmt.Fprintf(&b, "%s. **%s**", rank, tr.Name)
		if tr.Context != nil && strings.TrimSpace(*tr.Context) != "" {
			fmt.Fprintf(&b, " — %s", strings.TrimSpace(*tr.Context))
		}
		if len(tr.GroupedTopics) > 0 {
			names := make([]string, 0, len(tr.GroupedTopics))
			for _, g := range tr.GroupedTopics {
				if strings.TrimSpace(g.Name) != "" {
					names = append(names, strings.TrimSpace(g.Name))
				}
			}
			if len(names) > 0 {
				fmt.Fprintf(&b, "\n   Related: %s", strings.Join(names, ", "))
			}
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

func formatTypeaheadResponse(resp *TypeaheadResponse) string {
	if resp == nil || (len(resp.Users) == 0 && len(resp.Topics) == 0 && len(resp.Events) == 0) {
		return "No typeahead suggestions found."
	}
	var b strings.Builder
	if len(resp.Users) > 0 {
		b.WriteString("### Users\n")
		for i := range resp.Users {
			fmt.Fprintf(&b, "%d. %s\n", i+1, formatAuthorInline(&resp.Users[i]))
			if desc := strings.TrimSpace(resp.Users[i].Description); desc != "" {
				fmt.Fprintf(&b, "   %s\n", desc)
			}
		}
		b.WriteString("\n")
	}
	if len(resp.Topics) > 0 {
		b.WriteString("### Topics\n")
		for i, tp := range resp.Topics {
			line := tp.Topic
			if tp.ResultContext != nil && strings.TrimSpace(tp.ResultContext.DisplayString) != "" {
				line += " — " + strings.TrimSpace(tp.ResultContext.DisplayString)
			}
			fmt.Fprintf(&b, "%d. %s\n", i+1, line)
		}
		b.WriteString("\n")
	}
	if len(resp.Events) > 0 {
		b.WriteString("### Events\n")
		for i, ev := range resp.Events {
			fmt.Fprintf(&b, "%d. **%s**", i+1, ev.Topic)
			if strings.TrimSpace(ev.SupportingText) != "" {
				fmt.Fprintf(&b, " — %s", strings.TrimSpace(ev.SupportingText))
			}
			if strings.TrimSpace(ev.URL) != "" {
				fmt.Fprintf(&b, " (%s)", strings.TrimSpace(ev.URL))
			}
			b.WriteString("\n")
		}
	}
	return strings.TrimSpace(b.String())
}

func formatAuthorInline(u *User) string {
	if u == nil {
		return ""
	}
	name := strings.TrimSpace(u.Name)
	handle := strings.TrimSpace(u.ScreenName)
	label := ""
	switch {
	case name != "" && handle != "":
		label = fmt.Sprintf("%s (@%s)", name, handle)
	case handle != "":
		label = "@" + handle
	default:
		label = name
	}
	if u.Verification != nil && u.Verification.Verified {
		if u.Verification.Type != nil && strings.TrimSpace(*u.Verification.Type) != "" {
			label += fmt.Sprintf(" [verified:%s]", strings.TrimSpace(*u.Verification.Type))
		} else {
			label += " [verified]"
		}
	}
	return label
}

func indentLines(s, indent string) string {
	if indent == "" {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = indent + l
	}
	return strings.Join(lines, "\n")
}

func indentFollowingLines(s, indent string) string {
	lines := strings.Split(s, "\n")
	for i := 1; i < len(lines); i++ {
		lines[i] = indent + lines[i]
	}
	return strings.Join(lines, "\n")
}

func fallbackStr(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}
	return strings.TrimSpace(b)
}
