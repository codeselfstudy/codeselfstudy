package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/digest"
	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/mailparse"
	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/store"
)

var ctx = context.Background()

var sampleEmail = mailparse.Email{
	MessageID: "<x@humblebundle.com>",
	From:      "Humble Bundle <deals@humblebundle.com>",
	Subject:   "This week's deals",
	Text:      "Humble Programming Bundle — pay what you want. https://humblebundle.com/books/prog",
}

// geminiEnvelope wraps model output text in the API's response shape.
func geminiEnvelope(text string) []byte {
	b, _ := json.Marshal(map[string]any{
		"candidates": []map[string]any{
			{
				"content":      map[string]any{"role": "model", "parts": []map[string]any{{"text": text}}},
				"finishReason": "STOP",
			},
		},
	})
	return b
}

// newTestGemini points a Gemini extractor at an httptest server with fast retries.
func newTestGemini(t *testing.T, handler http.HandlerFunc) *Gemini {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	g, err := NewGemini(ctx, "test-key", "gemini-3.5-flash-lite", srv.URL)
	if err != nil {
		t.Fatalf("NewGemini: %v", err)
	}
	g.RetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	return g
}

// liveCallInterval keeps the live tests inside the free tier's 15 requests a
// minute. Live tests must not run in parallel, or the pacing breaks.
const liveCallInterval = 4500 * time.Millisecond

var lastLiveCall time.Time

// liveTransport paces requests to the real API and keeps the model's answers, so
// a failing live test can show what the model said.
type liveTransport struct {
	answers []string
}

func (l *liveTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	time.Sleep(time.Until(lastLiveCall.Add(liveCallInterval)))
	lastLiveCall = time.Now()
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	var answer genai.GenerateContentResponse
	if resp.StatusCode == http.StatusOK && json.Unmarshal(body, &answer) == nil {
		l.answers = append(l.answers, answer.Text())
	}
	return resp, nil
}

// newLiveGemini returns an extractor for the real API, or skips the test unless
// GEMINI_LIVE_TEST=1 is set.
func newLiveGemini(t *testing.T) (*Gemini, *liveTransport) {
	t.Helper()
	if os.Getenv("GEMINI_LIVE_TEST") != "1" {
		t.Skip("set GEMINI_LIVE_TEST=1 and GEMINI_API_KEY to run")
	}
	key := os.Getenv("GEMINI_API_KEY")
	g, err := NewGemini(ctx, key, "gemini-3.5-flash-lite", "")
	if err != nil {
		t.Fatalf("NewGemini: %v", err)
	}
	live := &liveTransport{}
	g.client, err = genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:     key,
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: &http.Client{Transport: live},
	})
	if err != nil {
		t.Fatalf("new live client: %v", err)
	}
	// Long enough to wait out the per-minute limit if something else uses the key.
	g.RetryDelays = []time.Duration{20 * time.Second, 40 * time.Second}
	return g, live
}

func TestExtractRecordedResponse(t *testing.T) {
	recorded, err := os.ReadFile(filepath.Join("testdata", "gemini_response.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(geminiEnvelope(string(recorded)))
	})

	deals, err := g.Extract(ctx, sampleEmail)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(deals) != 2 {
		t.Fatalf("got %d deals, want 2", len(deals))
	}
	if deals[0].Title != "Humble Programming Bundle" || deals[0].URL != "https://humblebundle.com/books/prog" {
		t.Errorf("deal[0] = %+v", deals[0])
	}
	if deals[0].Price != "$25 (96% off)" || deals[0].EndsAt != "2026-07-27" {
		t.Errorf("deal[0] price/ends = %+v", deals[0])
	}
	if deals[1].URL != "" {
		t.Errorf("deal[1] should have empty URL, got %q", deals[1].URL)
	}
}

func TestExtractEmptyArray(t *testing.T) {
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(geminiEnvelope("[]"))
	})
	deals, err := g.Extract(ctx, sampleEmail)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(deals) != 0 {
		t.Errorf("got %d deals, want 0", len(deals))
	}
}

func TestExtractRetriesThenSucceeds(t *testing.T) {
	var calls int32
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"code":429,"message":"rate limited","status":"RESOURCE_EXHAUSTED"}}`))
			return
		}
		w.Write(geminiEnvelope("[]"))
	})

	if _, err := g.Extract(ctx, sampleEmail); err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("made %d calls, want 3 (2 retries)", got)
	}
}

func TestExtractExhaustsRetries(t *testing.T) {
	var calls int32
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error":{"code":503,"message":"unavailable"}}`))
	})

	if _, err := g.Extract(ctx, sampleEmail); err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if got := atomic.LoadInt32(&calls); got != int32(g.MaxAttempts) {
		t.Errorf("made %d calls, want %d", got, g.MaxAttempts)
	}
}

func TestExtractMalformedJSONNotRetried(t *testing.T) {
	var calls int32
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Write(geminiEnvelope("this is not json"))
	})

	if _, err := g.Extract(ctx, sampleEmail); err == nil {
		t.Fatal("expected parse error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("made %d calls, want 1 (no retry on parse error)", got)
	}
}

func TestExtractEmptyCandidates(t *testing.T) {
	// A safety-blocked or zero-candidate response must not panic and yields no deals.
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"candidates":[]}`))
	})
	deals, err := g.Extract(ctx, sampleEmail)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(deals) != 0 {
		t.Errorf("got %d deals, want 0", len(deals))
	}
}

func TestExtractSendsSchemaAndSystemInstruction(t *testing.T) {
	var body []byte
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Write(geminiEnvelope("[]"))
	})
	if _, err := g.Extract(ctx, sampleEmail); err != nil {
		t.Fatalf("Extract: %v", err)
	}
	s := string(body)
	for _, want := range []string{"responseSchema", "systemInstruction", "responseMimeType"} {
		if !strings.Contains(s, want) {
			t.Errorf("request body missing %q\n%s", want, s)
		}
	}
}

func TestEnrichFromPage(t *testing.T) {
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(geminiEnvelope(`{"ends_at":"2026-08-20","price":"$19"}`))
	})
	sent := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	en, err := g.EnrichFromPage(ctx, "Bundle A", "Sale ends August 20. Get it for $19.", &sent)
	if err != nil {
		t.Fatalf("EnrichFromPage: %v", err)
	}
	if en.EndsAt != "2026-08-20" || en.Price != "$19" {
		t.Errorf("Enrichment = %+v, want ends 2026-08-20 and $19", en)
	}
}

func TestEnrichFromPageNulls(t *testing.T) {
	// The schema's nullable fields come back as JSON nulls when the page
	// states nothing; they must land as empty strings, not an error.
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(geminiEnvelope(`{"ends_at":null,"price":null}`))
	})
	en, err := g.EnrichFromPage(ctx, "Bundle A", "A page with no offer facts.", nil)
	if err != nil {
		t.Fatalf("EnrichFromPage: %v", err)
	}
	if en != (Enrichment{}) {
		t.Errorf("Enrichment = %+v, want zero", en)
	}
}

func TestEnrichFromPageMalformedJSON(t *testing.T) {
	var calls int32
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Write(geminiEnvelope("not json"))
	})
	if _, err := g.EnrichFromPage(ctx, "Bundle A", "text", nil); err == nil {
		t.Fatal("expected parse error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("made %d calls, want 1 (no retry on parse error)", got)
	}
}

func TestBuildEnrichPrompt(t *testing.T) {
	sent := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	got := buildEnrichPrompt("Bundle A", "page text here", &sent)
	want := "Date: 2026-07-20\nDeal: Bundle A\n\npage text here"
	if got != want {
		t.Errorf("buildEnrichPrompt = %q, want %q", got, want)
	}
	if withoutDate := buildEnrichPrompt("Bundle A", "x", nil); strings.Contains(withoutDate, "Date:") {
		t.Errorf("prompt without sentAt = %q, want no Date line", withoutDate)
	}
}

func TestBuildEnrichPromptTruncates(t *testing.T) {
	long := strings.Repeat("x", maxPromptChars+500)
	got := buildEnrichPrompt("Bundle A", long, nil)
	if len([]rune(got)) > maxPromptChars+100 {
		t.Errorf("prompt length = %d runes, want the page text capped at %d", len([]rune(got)), maxPromptChars)
	}
}

func TestDisabledExtractor(t *testing.T) {
	deals, err := Disabled{}.Extract(ctx, sampleEmail)
	if !errors.Is(err, ErrNotConfigured) {
		t.Errorf("err = %v, want ErrNotConfigured", err)
	}
	if deals != nil {
		t.Errorf("deals = %v, want nil", deals)
	}
}

func TestParseDeals(t *testing.T) {
	if d, err := parseDeals("  ", nil); err != nil || len(d) != 0 {
		t.Errorf("blank: deals=%v err=%v", d, err)
	}
	if d, err := parseDeals("[]", nil); err != nil || len(d) != 0 {
		t.Errorf("empty array: deals=%v err=%v", d, err)
	}
	if _, err := parseDeals("{bad", nil); err == nil {
		t.Error("expected error for malformed json")
	}
}

func TestBuildUserPromptDateLine(t *testing.T) {
	sent := time.Date(2026, 7, 26, 15, 29, 0, 0, time.UTC)
	e := mailparse.Email{From: "a@b.com", Subject: "S", Text: "body", SentAt: &sent}
	got, _ := buildUserPrompt(e)
	if !strings.HasPrefix(got, "Date: 2026-07-26\n") {
		t.Errorf("prompt missing Date line:\n%s", got)
	}

	// Without a parseable Date header there is no line to anchor on — the
	// prompt must simply omit it rather than invent one.
	e.SentAt = nil
	if got, _ := buildUserPrompt(e); strings.Contains(got, "Date:") {
		t.Errorf("prompt has a Date line without SentAt:\n%s", got)
	}
}

func TestBuildUserPromptTruncates(t *testing.T) {
	long := make([]rune, maxPromptChars+5000)
	for i := range long {
		long[i] = 'a'
	}
	e := mailparse.Email{From: "a@b.com", Subject: "S", Text: string(long)}
	got, _ := buildUserPrompt(e)
	// Header lines + at most maxPromptChars of body.
	if len([]rune(got)) > maxPromptChars+100 {
		t.Errorf("prompt not truncated: %d runes", len([]rune(got)))
	}
}

// TestExtractLive hits the real Gemini API; run with GEMINI_LIVE_TEST=1 and a key.
// It exercises the software-only filter: a programming bundle yields deals, a game
// bundle yields none.
func TestExtractLive(t *testing.T) {
	g, _ := newLiveGemini(t)

	tests := []struct {
		name     string
		email    mailparse.Email
		wantDeal bool // true: expect >=1 deal; false: expect 0
	}{
		{
			name: "software book bundle kept",
			email: mailparse.Email{
				From:    "Humble Bundle <deals@humblebundle.com>",
				Subject: "New bundle",
				Text:    "Humble Python Bundle: 12 ebooks, pay what you want, ends July 30. https://humblebundle.com/books/python",
			},
			wantDeal: true,
		},
		{
			name: "game/comic bundle dropped",
			email: mailparse.Email{
				From:    "Humble Bundle <deals@humblebundle.com>",
				Subject: "New bundle",
				Text:    "Teenage Mutant Ninja Turtles Humble Bundle: 20 games and comics, pay what you want, ends July 30. https://humblebundle.com/games/tmnt",
			},
			wantDeal: false,
		},
		{
			name: "game development bundle kept",
			email: mailparse.Email{
				From:    "Humble Bundle <deals@humblebundle.com>",
				Subject: "New bundle",
				Text:    "https://www.humblebundle.com/software/horror-and-survival-game-dev-bundle-for-unity-and-unreal-software",
			},
			wantDeal: true,
		},
		{
			name: "3D-printing bundle dropped",
			email: mailparse.Email{
				From:    "Humble Bundle <deals@humblebundle.com>",
				Subject: "New bundle",
				Text:    "https://www.humblebundle.com/software/fantasy-miniatures-stl-bundle",
			},
			wantDeal: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deals, err := g.Extract(ctx, tt.email)
			if err != nil {
				t.Fatalf("Extract: %v", err)
			}
			t.Logf("got %d deals: %+v", len(deals), deals)
			if tt.wantDeal && len(deals) == 0 {
				t.Errorf("expected at least one software deal, got none")
			}
			if !tt.wantDeal && len(deals) != 0 {
				t.Errorf("expected no deals, got %d: %+v", len(deals), deals)
			}
		})
	}
}

// TestSystemInstructionScopesToSoftware locks the filter's intent — software in,
// games out — so the prompt can't silently regress. The model-based behaviour
// itself is verified by TestExtractLive.
func TestSystemInstructionScopesToSoftware(t *testing.T) {
	lower := strings.ToLower(systemInstruction)
	for _, want := range []string{"software", "game"} {
		if !strings.Contains(lower, want) {
			t.Errorf("systemInstruction missing %q", want)
		}
	}
	// Game development is in scope; playing games, and the art, audio and
	// 3D-printing packs sold beside software, are not.
	for _, want := range []string{"making games is software development", "unity, unreal or godot", "games to play are not", "3d-printing", "sample libraries"} {
		if !strings.Contains(lower, want) {
			t.Errorf("systemInstruction missing %q", want)
		}
	}
	// The condenser re-applies the same rules once real titles are known.
	if !strings.Contains(condenseSystemInstruction, scopeRules) {
		t.Error("condenseSystemInstruction does not share scopeRules")
	}
}

// TestSystemInstructionCollapsesPromotions locks the overlap rule — one
// promotion spanning categories yields one umbrella entry, and a product
// merely carrying that promotion's discount gets no entry of its own — so the
// prompt can't silently regress. The model-based behaviour itself is verified
// by TestExtractLiveCollapsesPromotions.
func TestSystemInstructionCollapsesPromotions(t *testing.T) {
	lower := strings.ToLower(systemInstruction)
	for _, want := range []string{"promotion", "category or tier", "genuinely distinct"} {
		if !strings.Contains(lower, want) {
			t.Errorf("systemInstruction missing %q", want)
		}
	}
}

// TestCondenseSystemInstruction locks the condense rules — merge rewordings,
// drop sale-priced products, cite only given ids — so the prompt can't silently
// regress. The model behaviour is verified by TestCondenseLive.
func TestCondenseSystemInstruction(t *testing.T) {
	lower := strings.ToLower(condenseSystemInstruction)
	for _, want := range []string{"merge", "omit a product whose only offer", "cite only ids", "never invent"} {
		if !strings.Contains(lower, want) {
			t.Errorf("condenseSystemInstruction missing %q", want)
		}
	}
	// Seeing announced offers here made the model drop new books over old sales.
	if strings.Contains(lower, "announced") {
		t.Error("condenseSystemInstruction mentions announced offers, which the repeat check handles")
	}
}

// TestRepeatSystemInstruction locks the rules for spotting a repeated offer. The
// model behaviour is verified by TestCondenseLiveRepeats.
func TestRepeatSystemInstruction(t *testing.T) {
	lower := strings.ToLower(repeatSystemInstruction)
	for _, want := range []string{"announced", "set kind to", "set product to", "set repeats to", "new sale name", "a sale never does", "cite only ids"} {
		if !strings.Contains(lower, want) {
			t.Errorf("repeatSystemInstruction missing %q", want)
		}
	}
}

func TestBuildCondensePrompt(t *testing.T) {
	got := buildCondensePrompt([]store.Deal{{ID: 7, Source: "Manning", Title: "Sale A", Price: "50% off", EndsAt: "2026-07-31", Description: "line one\nline two"}})
	want := "DEALS:\n7 | Manning | Sale A | 50% off | 2026-07-31 | line one line two\n"
	if got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
}

func TestBuildRepeatPrompt(t *testing.T) {
	bullets := []*digest.Bullet{{DealID: 7, Text: "50% off all\nbooks"}, {DealID: 8, Text: "Free webinar"}}
	queued := []store.Deal{{ID: 8, Source: "Manning", Title: "Webinar"}, {ID: 7, Source: "Manning", Title: "Sale A"}}
	recent := []store.Deal{{ID: 3, Source: "Manning", Title: "Old Sale"}}
	got := buildRepeatPrompt(bullets, queued, recent)
	want := "NEW:\n1 | Manning | Sale A | 50% off all books\n2 | Manning | Webinar | Free webinar\n" +
		"\nANNOUNCED:\n3 | Manning | Old Sale |  |  | \n"
	if got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
}

// condenseHandler answers the condense call with condensed and the repeat check
// with repeats, and counts the repeat checks.
func condenseHandler(t *testing.T, condensed, repeats string, checks *int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		if strings.Contains(string(body), "ANNOUNCED:") {
			atomic.AddInt32(checks, 1)
			w.Write(geminiEnvelope(repeats))
			return
		}
		w.Write(geminiEnvelope(condensed))
	}
}

func TestCondenseParsesResponse(t *testing.T) {
	var checks int32
	g := newTestGemini(t, condenseHandler(t,
		`[{"source":"Manning","bullets":[{"deal_id":7,"text":"50% off all books"},{"deal_id":9,"text":"Free webinar: The Rust Journey"}]}]`,
		`[]`, &checks))
	groups, err := g.Condense(ctx, []store.Deal{{ID: 7}, {ID: 9}}, nil)
	if err != nil {
		t.Fatalf("Condense: %v", err)
	}
	want := []digest.CondensedGroup{{
		Source: "Manning",
		Bullets: []digest.Bullet{
			{DealID: 7, Text: "50% off all books"},
			{DealID: 9, Text: "Free webinar: The Rust Journey"},
		},
	}}
	if !reflect.DeepEqual(groups, want) {
		t.Errorf("Condense = %+v, want %+v", groups, want)
	}
	if checks != 0 {
		t.Errorf("made %d repeat checks with nothing announced, want 0", checks)
	}
}

// TestCondenseMarksRepeats covers what the repeat check's answer does to each
// bullet. The model really did call "Go in Practice" a repeat of a storewide
// sale, which must not stand: only an announced entry for that book covers it.
func TestCondenseMarksRepeats(t *testing.T) {
	recent := []store.Deal{
		{ID: 482, Title: "Last day: Grokking Relational Database Design!"},
		{ID: 478, Title: "Countdown to 2027 Mega Sale", Description: "Half off everything, including Go in Practice."},
	}
	for _, tc := range []struct {
		name, verdicts string
		want           []int64 // Repeats of each bullet
	}{
		{"sale repeats a sale", `[{"number":1,"kind":"sale","product":null,"repeats":478},{"number":2,"kind":"sale","product":null,"repeats":null}]`, []int64{478, 0}},
		{"sale with a name is still a sale", `[{"number":1,"kind":"sale","product":"select infrastructure titles","repeats":478}]`, []int64{478, 0}},
		{"book is not covered by a sale", `[{"number":2,"kind":"single","product":"Go in Practice, Second Edition","repeats":478}]`, []int64{0, 0}},
		{"book without a name", `[{"number":2,"kind":"single","product":null,"repeats":478}]`, []int64{0, 0}},
		{"announced book", `[{"number":2,"kind":"single","product":"Grokking relational database design","repeats":482}]`, []int64{0, 482}},
		{"announced book blamed on a sale", `[{"number":2,"kind":"single","product":"Grokking Relational Database Design","repeats":478}]`, []int64{0, 478}},
		{"announced book at a new price", `[{"number":2,"kind":"single","product":"Grokking Relational Database Design","repeats":null}]`, []int64{0, 0}},
		{"part of a word is not a name", `[{"number":2,"kind":"single","product":"Data","repeats":478}]`, []int64{0, 0}},
		{"unknown numbers", `[{"number":0,"kind":"sale","product":null,"repeats":478},{"number":3,"kind":"sale","product":null,"repeats":478}]`, []int64{0, 0}},
		{"no answer", ``, []int64{0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checks int32
			g := newTestGemini(t, condenseHandler(t,
				`[{"source":"Manning","bullets":[{"deal_id":1,"text":"50% off all books"}]},{"source":"Manning","bullets":[{"deal_id":2,"text":"A book, $27.49"}]}]`,
				tc.verdicts, &checks))
			groups, err := g.Condense(ctx, []store.Deal{{ID: 1}, {ID: 2}}, recent)
			if err != nil {
				t.Fatalf("Condense: %v", err)
			}
			var got []int64
			for _, g := range groups {
				for _, b := range g.Bullets {
					got = append(got, b.Repeats)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Repeats = %v, want %v", got, tc.want)
			}
			if checks != 1 {
				t.Errorf("made %d repeat checks, want 1", checks)
			}
		})
	}
}

func TestCondenseRepeatCheckMalformed(t *testing.T) {
	var checks int32
	g := newTestGemini(t, condenseHandler(t,
		`[{"source":"Manning","bullets":[{"deal_id":1,"text":"50% off all books"}]}]`, `not json`, &checks))
	if _, err := g.Condense(ctx, []store.Deal{{ID: 1}}, []store.Deal{{ID: 3}}); err == nil {
		t.Fatal("expected parse error")
	}
	if checks != 1 {
		t.Errorf("made %d repeat checks, want 1 (no retry on parse error)", checks)
	}
}

func TestCondenseMalformedJSONNotRetried(t *testing.T) {
	var calls int32
	g := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Write(geminiEnvelope("not json"))
	})
	if _, err := g.Condense(ctx, []store.Deal{{ID: 1}}, nil); err == nil {
		t.Fatal("expected parse error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("made %d calls, want 1 (no retry on parse error)", got)
	}
}

// TestExtractLiveCollapsesPromotions hits the real Gemini API; run with
// GEMINI_LIVE_TEST=1 and a key. A Manning-shaped email — one sitewide sale
// restated per category, a book merely at the sale's own discount, and one
// genuinely distinct free webinar — must collapse to exactly two deals: the
// umbrella promotion and the webinar. The sale-priced book must NOT get its
// own entry.
func TestExtractLiveCollapsesPromotions(t *testing.T) {
	g, _ := newLiveGemini(t)

	email := mailparse.Email{
		From:    "Manning Publications <promo@manning.com>",
		Subject: "Save half sitewide + a free Rust webinar",
		Text: `Our summer sale is on: save half sitewide on all Manning books, get any liveProject or liveVideo for $10, or a year of Manning Online Pro for $199.99. Sale ends July 31. https://www.manning.com/sale
All liveProjects and liveVideos $10! https://www.manning.com/liveprojects
Featured today at 50% off: Build a Reasoning Model (From Scratch), $23.99 for eBook. https://www.manning.com/books/build-a-reasoning-model-from-scratch
Free live webinar: The Rust Journey — Exploring Safe Systems Programming. https://www.manning.com/webinars/rust-journey`,
	}

	deals, err := g.Extract(ctx, email)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	t.Logf("got %d deals: %+v", len(deals), deals)
	if len(deals) != 2 {
		t.Errorf("expected exactly 2 deals (umbrella sale + free webinar), got %d", len(deals))
	}
	for _, d := range deals {
		if strings.Contains(strings.ToLower(d.Title), "reasoning") {
			t.Errorf("sale-priced book got its own entry: %+v", d)
		}
	}
	webinars := 0
	for _, d := range deals {
		if strings.Contains(strings.ToLower(d.Title), "rust") {
			webinars++
		}
	}
	if webinars != 1 {
		t.Errorf("expected exactly one entry for the free webinar, got %d", webinars)
	}
}

// TestCondenseLive hits the real Gemini API; run with GEMINI_LIVE_TEST=1 and a
// key. A screenshot-shaped queue — one sale under four wordings, one $10 promo
// under three, sale-priced books, and one free webinar — must condense to a
// handful of Manning bullets citing only queued ids, with no bullet for the
// sale-priced books. It runs a few times because the model's answers vary.
func TestCondenseLive(t *testing.T) {
	g, live := newLiveGemini(t)

	src := "Manning Publications"
	queued := []store.Deal{
		{ID: 1, Source: src, Title: "Manning Pro Annual Subscription", Price: "$199.99 (was $249.99)", EndsAt: "2026-07-31"},
		{ID: 2, Source: src, Title: "All books (including MEAP)", Price: "50% off", EndsAt: "2026-07-31"},
		{ID: 3, Source: src, Title: "All liveVideos and liveProjects", Price: "$10 each", EndsAt: "2026-07-31"},
		{ID: 4, Source: src, Title: "Books and MEAP Sale", Price: "50% off", EndsAt: "2026-07-31"},
		{ID: 5, Source: src, Title: "liveVideos and liveProjects", Price: "$10 each", EndsAt: "2026-07-31"},
		{ID: 6, Source: src, Title: "Architecting for Autonomy", Price: "$27.99 (eBook, 50% off)", EndsAt: "2026-07-31"},
		{ID: 7, Source: src, Title: "The Rust Journey – Exploring Safe Systems Programming", Price: "Free", EndsAt: "2026-07-31", Description: "Free live webinar exploring Rust and safe systems programming."},
		{ID: 8, Source: src, Title: "Manning Storewide Book Sale", Price: "50% off", EndsAt: "2026-07-31"},
		{ID: 9, Source: src, Title: "Manning liveVideos and liveProjects", Price: "$10 each", EndsAt: "2026-07-31"},
		{ID: 10, Source: src, Title: "Summer Sale Sitewide Book Discount", Price: "50% off", EndsAt: "2026-07-31"},
		{ID: 11, Source: src, Title: "Build a Reasoning Model (From Scratch)", Price: "$23.99 eBook (50% off)", EndsAt: "2026-07-31"},
		{ID: 12, Source: src, Title: "AI Agents and Applications", Price: "$23.99 eBook (50% off)", EndsAt: "2026-07-31"},
		{ID: 13, Source: src, Title: "Build an AI Agent (From Scratch)", Price: "50% off", EndsAt: "2026-07-31"},
	}

	known := map[int64]bool{}
	for _, d := range queued {
		known[d.ID] = true
	}
	for run := range 3 {
		t.Run(fmt.Sprint(run+1), func(t *testing.T) {
			live.answers = nil
			groups, err := g.Condense(ctx, queued, nil)
			if err != nil {
				t.Fatalf("Condense: %v", err)
			}
			t.Logf("got %+v", groups)
			bullets := 0
			sawWebinar := false
			for _, g := range groups {
				for _, b := range g.Bullets {
					bullets++
					if !known[b.DealID] {
						t.Errorf("bullet cites unknown id %d: %+v", b.DealID, b)
					}
					if strings.Contains(strings.ToLower(b.Text), "rust") {
						sawWebinar = true
					}
				}
			}
			if bullets < 2 || bullets > 5 {
				t.Errorf("got %d bullets, want the 13 deals condensed to roughly 3-4", bullets)
			}
			if !sawWebinar {
				t.Errorf("expected a bullet for the free Rust webinar")
			}
			if t.Failed() {
				t.Logf("model said %s", strings.Join(live.answers, "\n"))
			}
		})
	}
}

// TestCondenseLiveRepeats hits the real Gemini API; run with GEMINI_LIVE_TEST=1
// and a key. The deals are Manning's from December 2026, when the digest kept
// announcing its running storewide sale under new names. A sale that was already
// announced must be marked as a repeat, while a deeper one must not. A single
// book is news unless that book was announced, whatever sales were. Each case
// runs a few times because the model's answers vary, which takes about three
// minutes at the free tier's pace.
func TestCondenseLiveRepeats(t *testing.T) {
	g, live := newLiveGemini(t)

	src := "Manning Publications"
	recent := []store.Deal{
		{ID: 482, Source: src, Title: "Grokking Relational Database Design", Price: "$27.49", EndsAt: "2027-01-07"},
		{ID: 478, Source: src, Title: "Countdown to 2027 Mega Sale", EndsAt: "2026-12-28", Description: "Top 20 eBooks, print books, and MEAPs are half off, while liveProjects and liveVideos are $10 each."},
		{ID: 474, Source: src, Title: "Manning December New Releases & Subscriptions Sale", Price: "50% off (Subscriptions $199.99)", EndsAt: "2026-12-27"},
		{ID: 469, Source: src, Title: "Manning Christmas Sale", Price: "50% off books, $10 liveProjects/liveVideos", EndsAt: "2026-12-25"},
	}
	announced := map[int64]bool{}
	for _, d := range recent {
		announced[d.ID] = true
	}
	for _, tc := range []struct {
		name   string
		queued []store.Deal
		want   []int64 // ids reported as new
	}{
		{"renamed sale", []store.Deal{
			{ID: 488, Source: src, Title: "Farewell 2026! Storewide Sale", Price: "50% off books, $10 projects/videos, $199.99 subscriptions", EndsAt: "2027-01-01", Description: "Half off all books, eBooks, MEAPs, and liveAudio audiobooks, plus $10 liveProjects and liveVideos, and $199.99 annual Pro subscriptions."},
		}, nil},
		{"selection of an announced sale", []store.Deal{
			{ID: 446, Source: src, Title: "Save half on select infrastructure titles", Price: "50% off", EndsAt: "2027-01-02", Description: "Save 50% on select infrastructure books and ebooks."},
		}, nil},
		{"announced book again", []store.Deal{
			{ID: 491, Source: src, Title: "Last day: Grokking Relational Database Design", Price: "$27.49 (eBook, 50% off)", EndsAt: "2027-01-07"},
		}, nil},
		{"deeper sale", []store.Deal{
			{ID: 489, Source: src, Title: "New Year Flash Sale", Price: "75% off all books", EndsAt: "2027-01-02"},
		}, []int64{489}},
		{"new book", []store.Deal{
			{ID: 483, Source: src, Title: "Go in Practice, Second Edition", Price: "$27.49 (eBook, 50% off)", EndsAt: "2027-01-07", Description: "Save half on Go in Practice, Second Edition by Nathan Kozyra."},
		}, []int64{483}},
		{"new books", []store.Deal{
			{ID: 481, Source: src, Title: "Natural Language Processing in Action, Second Edition", Price: "$37.49", EndsAt: "2027-01-07"},
			{ID: 483, Source: src, Title: "Go in Practice, Second Edition", Price: "$27.49 (eBook), $29.99 (print book)", EndsAt: "2027-01-07", Description: "Save half on Go in Practice, Second Edition by Nathan Kozyra."},
		}, []int64{481, 483}},
	} {
		for run := range 3 {
			t.Run(fmt.Sprintf("%s/%d", tc.name, run+1), func(t *testing.T) {
				live.answers = nil
				groups, err := g.Condense(ctx, tc.queued, recent)
				if err != nil {
					t.Fatalf("Condense: %v", err)
				}
				var got []int64
				for _, g := range groups {
					for _, b := range g.Bullets {
						// Like the digest, count a repeat of an unknown id as new.
						if !announced[b.Repeats] {
							got = append(got, b.DealID)
						}
					}
				}
				slices.Sort(got)
				if !slices.Equal(got, tc.want) {
					t.Errorf("reported as new = %v, want %v; model said\n%s", got, tc.want, strings.Join(live.answers, "\n"))
				}
			})
		}
	}
}
