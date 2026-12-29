package extract

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// maxAddressHint is the longest link address printed inside a placeholder. It
// fits a descriptive deal-page path; anything longer is an opaque tracker path
// that tells the model nothing.
const maxAddressHint = 160

// minEncodedDestination is the shortest URL piece worth trying to decode: a
// base64 JSON object holding even a tiny URL is longer than this.
const minEncodedDestination = 24

var urlPattern = regexp.MustCompile(`(?i)https?://[^\s<>"]+`)

// shortenLinks replaces every http(s) URL in text with a numbered placeholder
// and returns the URLs the numbers stand for (link N is urls[N-1]). A URL that
// repeats keeps its first number.
//
// Click-tracking URLs run to hundreds of characters and make up most of a
// newsletter's text, so left in place they push real copy past maxPromptChars.
// Placeholders also mean the model cites a number instead of transcribing a
// long URL, so it cannot garble or invent one.
//
// A placeholder shows the link's address, "[link 3: example.com/books/go]",
// when that address is short enough to mean something. In a newsletter built
// from images, that address is the only text describing the offer. When a
// tracker carries its destination inside the URL (see embeddedDestination),
// the destination is what gets shown and returned.
func shortenLinks(text string) (short string, urls []string) {
	numbers := map[string]int{}
	short = urlPattern.ReplaceAllStringFunc(text, func(match string) string {
		raw := trimURLTail(match)
		tail := match[len(raw):]

		target := raw
		if dest := embeddedDestination(raw); dest != "" {
			target = dest
		}
		n, seen := numbers[target]
		if !seen {
			urls = append(urls, target)
			n = len(urls)
			numbers[target] = n
		}
		if hint := addressHint(target); hint != "" {
			return fmt.Sprintf("[link %d: %s]%s", n, hint, tail)
		}
		return fmt.Sprintf("[link %d]%s", n, tail)
	})
	return short, urls
}

// trimURLTail drops trailing punctuation that belongs to the sentence around a
// URL rather than to the URL: a final period, or the closing parenthesis of
// "text (url)". A parenthesis opened inside the URL is kept.
func trimURLTail(u string) string {
	for u != "" {
		last := u[len(u)-1]
		switch {
		case strings.IndexByte(".,;:!?'*", last) >= 0:
		case last == ')' && strings.Count(u, ")") > strings.Count(u, "("):
		case last == ']' && strings.Count(u, "]") > strings.Count(u, "["):
		default:
			return u
		}
		u = u[:len(u)-1]
	}
	return u
}

// addressHint renders a URL as host and path for the model to read, or "" when
// that would be too long to be a readable address.
func addressHint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	hint := u.Host + strings.TrimSuffix(u.EscapedPath(), "/")
	if len(hint) > maxAddressHint {
		return ""
	}
	return hint
}

// embeddedDestination returns the destination URL that some click trackers
// carry inside their own links, as one base64url-encoded JSON object with a
// single URL among its values, or "" when the link has none. Reading it needs
// no request, which matters because the links in an email include one-click
// unsubscribe links that must never be fetched speculatively.
func embeddedDestination(raw string) string {
	_, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return ""
	}
	pieces := strings.FieldsFunc(rest, func(r rune) bool {
		return strings.ContainsRune("/?&=#.", r)
	})
	for _, piece := range pieces {
		if len(piece) < minEncodedDestination {
			continue
		}
		decoded, err := base64.RawURLEncoding.DecodeString(piece)
		if err != nil {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal(decoded, &fields); err != nil {
			continue
		}
		if dest := soleURL(fields); dest != "" {
			return dest
		}
	}
	return ""
}

// soleURL returns the one http(s) URL among an object's values, or "" when
// there is none or the choice would be a guess.
func soleURL(fields map[string]any) string {
	found := ""
	for _, v := range fields {
		s, ok := v.(string)
		if !ok {
			continue
		}
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		if found != "" && found != s {
			return ""
		}
		found = s
	}
	return found
}
