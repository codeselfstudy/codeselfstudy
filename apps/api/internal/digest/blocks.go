// Package digest builds the Slack digest message and drives the once-per-interval
// posting state machine over the store. It is framework-free.
package digest

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/expiry"
	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/store"
)

// MaxDealsPerDigest bounds how many deals a single digest renders; the rest stay
// queued for the next one. Slack also limits a message to 50 blocks, and each
// deal uses two (section + divider), so 25 keeps us well under that.
const MaxDealsPerDigest = 25

// Slack Block Kit payload types (only the subset we emit).
type payload struct {
	Blocks []any `json:"blocks"`
}

type textObject struct {
	Type string `json:"type"` // "plain_text" | "mrkdwn"
	Text string `json:"text"`
}

type headerBlock struct {
	Type string     `json:"type"` // "header"
	Text textObject `json:"text"`
}

type sectionBlock struct {
	Type string     `json:"type"` // "section"
	Text textObject `json:"text"`
}

type dividerBlock struct {
	Type string `json:"type"` // "divider"
}

type contextBlock struct {
	Type     string       `json:"type"` // "context"
	Elements []textObject `json:"elements"`
}

// BuildBlocks renders the deals as a Slack incoming-webhook payload. At most
// MaxDealsPerDigest deals are shown; if more are supplied, a context line notes
// how many remain queued. The header count reflects the full set of new deals.
// No timestamp is rendered — Slack already stamps every message. now is the
// posting time: a stored deadline already before it is suppressed from the
// meta line (the deal itself still posts — a past date is more often a wrong
// date than a dead deal). Run filters ended deals out before they get here
// (see dropExpired), so this only matters to a caller that does not.
func BuildBlocks(deals []store.Deal, now time.Time) ([]byte, error) {
	shown := deals
	overflow := 0
	if len(shown) > MaxDealsPerDigest {
		overflow = len(shown) - MaxDealsPerDigest
		shown = shown[:MaxDealsPerDigest]
	}

	blocks := []any{
		headerBlock{Type: "header", Text: textObject{Type: "plain_text", Text: headerText(len(deals))}},
	}
	for _, d := range shown {
		blocks = append(blocks,
			sectionBlock{Type: "section", Text: textObject{Type: "mrkdwn", Text: dealText(d, now)}},
			dividerBlock{Type: "divider"},
		)
	}
	if overflow > 0 {
		blocks = append(blocks, contextBlock{
			Type:     "context",
			Elements: []textObject{{Type: "mrkdwn", Text: fmt.Sprintf("+ %d more — they'll stay queued for the next digest", overflow)}},
		})
	}

	return json.MarshalIndent(payload{Blocks: blocks}, "", "  ")
}

func headerText(n int) string {
	if n == 1 {
		return "1 new deal"
	}
	return fmt.Sprintf("%d new deals", n)
}

// buildCondensedBlocks renders condensed groups: one section per source with a
// bold source name and minimal linked bullets. Each bullet's link comes from
// the stored deal its DealID cites (see Condenser); the header counts bullets,
// not consumed deals. The cited deal's deadline follows its link, taken from
// the stored deal rather than from the model's wording. overflow notes deals
// beyond MaxDealsPerDigest that stay queued, same as BuildBlocks.
func buildCondensedBlocks(groups []CondensedGroup, queued []store.Deal, overflow int, now time.Time) ([]byte, error) {
	dealByID := make(map[int64]store.Deal, len(queued))
	for _, d := range queued {
		dealByID[d.ID] = d
	}

	blocks := []any{
		headerBlock{Type: "header", Text: textObject{Type: "plain_text", Text: headerText(countBullets(groups))}},
	}
	for _, g := range groups {
		var lines []string
		if g.Source != "" {
			lines = append(lines, "*"+escapeMrkdwn(g.Source)+"*")
		}
		for _, b := range g.Bullets {
			d := dealByID[b.DealID]
			line := "• " + escapeMrkdwn(b.Text)
			if d.URL != "" {
				line = fmt.Sprintf("• <%s|%s>", escapeLinkURL(stripQueryParams(d.URL)), escapeMrkdwn(b.Text))
			}
			if ends := endsText(d, now); ends != "" {
				line += " · " + ends
			}
			lines = append(lines, line)
		}
		blocks = append(blocks,
			sectionBlock{Type: "section", Text: textObject{Type: "mrkdwn", Text: strings.Join(lines, "\n")}},
			dividerBlock{Type: "divider"},
		)
	}
	if overflow > 0 {
		blocks = append(blocks, contextBlock{
			Type:     "context",
			Elements: []textObject{{Type: "mrkdwn", Text: fmt.Sprintf("+ %d more — they'll stay queued for the next digest", overflow)}},
		})
	}
	return json.MarshalIndent(payload{Blocks: blocks}, "", "  ")
}

// dealText renders one deal as Slack mrkdwn: a bold linked title, a middot-joined
// meta line (price · ends <date> · source), and an italic description. Empty
// fields are omitted, as is a deadline already before now (see BuildBlocks).
func dealText(d store.Deal, now time.Time) string {
	var lines []string

	title := escapeMrkdwn(d.Title)
	if d.URL != "" {
		lines = append(lines, fmt.Sprintf("*<%s|%s>*", escapeLinkURL(stripQueryParams(d.URL)), title))
	} else {
		lines = append(lines, "*"+title+"*")
	}

	var meta []string
	if d.Price != "" {
		meta = append(meta, escapeMrkdwn(d.Price))
	}
	if ends := endsText(d, now); ends != "" {
		meta = append(meta, ends)
	}
	if d.Source != "" {
		meta = append(meta, escapeMrkdwn(d.Source))
	}
	if len(meta) > 0 {
		lines = append(lines, strings.Join(meta, " · "))
	}

	if d.Description != "" {
		lines = append(lines, "_"+escapeMrkdwn(d.Description)+"_")
	}
	return strings.Join(lines, "\n")
}

// endsText renders a deal's deadline as "ends 2026-08-01", or "" when it has
// none or the deadline has passed. Rows stored before ingest reduced deadlines
// to a bare day can still carry a time, which is dropped here.
func endsText(d store.Deal, now time.Time) string {
	if d.EndsAt == "" || expiry.Expired(d.EndsAt, now) {
		return ""
	}
	if day := expiry.Normalize(d.EndsAt); day != "" {
		return "ends " + day
	}
	return "ends " + escapeMrkdwn(d.EndsAt)
}

// escapeMrkdwn escapes the three characters Slack treats specially in mrkdwn text.
// Ampersand must be replaced first to avoid double-escaping.
func escapeMrkdwn(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

// stripQueryParams drops the query string from a deal URL so the digest posts a
// clean canonical link instead of the long tracking URL newsletters attach
// (utm_*, mcID, linkID, …). Any fragment is preserved: per RFC 3986 the query
// only exists when a "?" precedes the "#", so a "?" that sits inside the
// fragment is left alone and a URL with no query is returned unchanged. This is
// a Slack-display transform only — the raw URL is left intact on the stored
// deal. A plain string split (rather than net/url) is deliberate: the query
// we're discarding often holds unescaped junk like "linkID={$linkID}" that
// url.Parse would reject.
func stripQueryParams(u string) string {
	end := len(u)
	if h := strings.IndexByte(u, '#'); h >= 0 {
		end = h // only the part before the fragment can hold a query
	}
	if i := strings.IndexByte(u[:end], '?'); i >= 0 {
		return u[:i] + u[end:] // drop the query, keep any fragment
	}
	return u
}

// escapeLinkURL percent-encodes the characters that would break Slack's
// <url|text> link syntax. The entity-escaping used for display text is wrong for
// a URL (it would corrupt the path/fragment), so only these three delimiters are
// encoded; everything else in the link is left intact.
var linkURLEscaper = strings.NewReplacer("<", "%3C", ">", "%3E", "|", "%7C")

func escapeLinkURL(u string) string {
	return linkURLEscaper.Replace(u)
}
