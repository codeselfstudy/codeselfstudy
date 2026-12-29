package extract

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"

	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/htmltext"
	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/mailparse"
)

// trackerLink builds a click-tracking URL that carries payload base64url-encoded
// in its path, the shape Humble's mailer uses.
func trackerLink(payload string) string {
	return "https://e.mailer.example.com/c2/102:abc/" +
		base64.RawURLEncoding.EncodeToString([]byte(payload)) + "/" + strings.Repeat("s", 43)
}

func TestShortenLinks(t *testing.T) {
	opaque := "https://t.example.com/Ctc/" + strings.Repeat("Ab3", 100)
	tracked := trackerLink(`{"iat":1767000000,"tk":"r@example.com","linkUrl":"https://www.humblebundle.com/books/go-books?x=1"}`)

	tests := []struct {
		name, in, want string
		urls           []string
	}{
		{
			"short address is shown",
			"Buy (https://x.com/books/go)", "Buy ([link 1: x.com/books/go])",
			[]string{"https://x.com/books/go"},
		},
		{
			"query is hidden but kept in the URL",
			"Buy https://x.com/a?utm_source=n now", "Buy [link 1: x.com/a] now",
			[]string{"https://x.com/a?utm_source=n"},
		},
		{
			"opaque tracker shows only its number",
			"Buy (" + opaque + ")", "Buy ([link 1])",
			[]string{opaque},
		},
		{
			"tracker carrying its destination is replaced by it",
			tracked, "[link 1: www.humblebundle.com/books/go-books]",
			[]string{"https://www.humblebundle.com/books/go-books?x=1"},
		},
		{
			"repeats keep their number",
			"https://x.com/a https://x.com/b https://x.com/a", "[link 1: x.com/a] [link 2: x.com/b] [link 1: x.com/a]",
			[]string{"https://x.com/a", "https://x.com/b"},
		},
		{
			"sentence punctuation stays outside",
			"See https://x.com/a. Or https://x.com/b, ok?", "See [link 1: x.com/a]. Or [link 2: x.com/b], ok?",
			[]string{"https://x.com/a", "https://x.com/b"},
		},
		{
			"balanced parentheses belong to the URL",
			"Go (https://x.com/Go_(language))", "Go ([link 1: x.com/Go_(language)])",
			[]string{"https://x.com/Go_(language)"},
		},
		{
			"non-breaking spaces end a URL",
			"https://x.com/a\u00a0Ends July 30, https://x.com/b\u202fnow",
			"[link 1: x.com/a]\u00a0Ends July 30, [link 2: x.com/b]\u202fnow",
			[]string{"https://x.com/a", "https://x.com/b"},
		},
		{
			"punctuation inside the wrapping parentheses belongs to the URL",
			"Buy (https://x.com/Go!), or (see (https://x.com/Why?)).",
			"Buy ([link 1: x.com/Go!]), or (see ([link 2: x.com/Why])).",
			[]string{"https://x.com/Go!", "https://x.com/Why?"},
		},
		{
			"punctuation after a parenthesized aside stays outside",
			"(see https://x.com/a.) (https://x.com/b).",
			"(see [link 1: x.com/a].) ([link 2: x.com/b]).",
			[]string{"https://x.com/a", "https://x.com/b"},
		},
		{"no links", "50% off everything", "50% off everything", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, urls := shortenLinks(tt.in)
			if got != tt.want {
				t.Errorf("text = %q, want %q", got, tt.want)
			}
			if !reflect.DeepEqual(urls, tt.urls) {
				t.Errorf("urls = %q, want %q", urls, tt.urls)
			}
		})
	}
}

func TestShortenLinksKeepsAnchorAddress(t *testing.T) {
	// Every anchor in an HTML email reaches shortenLinks as "text (href)", and
	// the href must come out exactly as the vendor wrote it.
	for _, href := range []string{"https://x.com/books/Go!", "https://x.com/Go_(language)", "https://x.com/a."} {
		text, err := htmltext.Convert(`<p><a href="` + href + `">Buy</a>, today only.</p>`)
		if err != nil {
			t.Fatalf("Convert: %v", err)
		}
		if _, urls := shortenLinks(text); !reflect.DeepEqual(urls, []string{href}) {
			t.Errorf("%q gave urls %q, want just the href", text, urls)
		}
	}
}

func TestEmbeddedDestination(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"destination in JSON", trackerLink(`{"cd":".example.com","linkUrl":"https://x.com/a"}`), "https://x.com/a"},
		{"same URL twice is unambiguous", trackerLink(`{"a":"https://x.com/a","b":"https://x.com/a"}`), "https://x.com/a"},
		{"two different URLs are not guessed between", trackerLink(`{"a":"https://x.com/a","b":"https://x.com/b"}`), ""},
		{"non-http destination ignored", trackerLink(`{"linkUrl":"javascript:alert(1)//padding"}`), ""},
		{"JSON without a URL", trackerLink(`{"iat":1767000000,"tk":"someone"}`), ""},
		{"base64 that is not JSON", trackerLink("just some ordinary text, long enough"), ""},
		{"ordinary link", "https://www.manning.com/books/build-a-reasoning-model-from-scratch", ""},
		{"not a URL", "nothing here", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := embeddedDestination(tt.in); got != tt.want {
				t.Errorf("embeddedDestination = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBuildUserPromptShortensLinksBeforeCapping(t *testing.T) {
	// A newsletter whose tracker links alone exceed the cap must still deliver
	// the copy that comes after them.
	var b strings.Builder
	for range 60 {
		b.WriteString("Item (https://t.example.com/" + strings.Repeat("x", 540) + ")\n")
	}
	b.WriteString("Last offer: 40% off liveVideos")
	if len(b.String()) <= maxPromptChars {
		t.Fatal("test email must exceed the cap before shortening")
	}
	prompt, links := buildUserPrompt(mailparse.Email{Subject: "S", Text: b.String()})
	if !strings.Contains(prompt, "Last offer: 40% off liveVideos") {
		t.Error("prompt lost the copy after the links")
	}
	if len(links) != 1 {
		t.Errorf("got %d links, want the repeated one listed once", len(links))
	}
}

func TestParseDealsMapsLinkNumbers(t *testing.T) {
	links := []string{"https://x.com/a", "https://x.com/b"}
	deals, err := parseDeals(`[
		{"source":"S","title":"cited","link":2},
		{"source":"S","title":"none","link":null},
		{"source":"S","title":"out of range","link":3},
		{"source":"S","title":"zero","link":0},
		{"source":"S","title":"spelled out","url":"https://invented.example"}
	]`, links)
	if err != nil {
		t.Fatalf("parseDeals: %v", err)
	}
	want := map[string]string{"cited": "https://x.com/b", "none": "", "out of range": "", "zero": "", "spelled out": ""}
	if len(deals) != len(want) {
		t.Fatalf("got %d deals, want %d", len(deals), len(want))
	}
	for _, d := range deals {
		if d.URL != want[d.Title] {
			t.Errorf("%s: URL = %q, want %q", d.Title, d.URL, want[d.Title])
		}
	}
}
