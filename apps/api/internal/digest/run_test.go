package digest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/db"
	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/store"
)

var ctx = context.Background()

const (
	interval    = 24 * time.Hour
	stale       = store.DefaultStaleWindow
	repostAfter = 45 * 24 * time.Hour
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	d, err := db.Open("file:" + filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	if err := db.Migrate(ctx, d); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	return store.New(d)
}

func seedEmail(t *testing.T, s *store.Store, mid string) int64 {
	t.Helper()
	e, _, err := s.InsertEmail(ctx, store.Email{MessageID: mid, From: "deals@humblebundle.com", BodyText: "b"})
	if err != nil {
		t.Fatalf("InsertEmail: %v", err)
	}
	return e.ID
}

func addDeal(t *testing.T, s *store.Store, emailID int64, title string) {
	t.Helper()
	key := store.DedupeKey("deals@humblebundle.com", title)
	d := store.Deal{EmailID: emailID, DedupeKey: key, Source: "Humble", Title: title, URL: "https://h/" + key}
	if err := s.UpsertDeal(ctx, d, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("UpsertDeal: %v", err)
	}
}

func addDeals(t *testing.T, s *store.Store, emailID int64, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		addDeal(t, s, emailID, fmt.Sprintf("Deal%d", i))
	}
}

type fakePoster struct {
	mu       sync.Mutex
	payloads [][]byte
	err      error
}

func (f *fakePoster) Post(_ context.Context, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.payloads = append(f.payloads, append([]byte(nil), payload...))
	return nil
}

func (f *fakePoster) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.payloads)
}

func TestRunHappyPath(t *testing.T) {
	s := newStore(t)
	id := seedEmail(t, s, "<h@x>")
	addDeals(t, s, id, 2)
	fp := &fakePoster{}

	posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !posted {
		t.Fatal("expected posted=true")
	}
	if fp.count() != 1 {
		t.Fatalf("poster called %d times, want 1", fp.count())
	}
	if left, _ := s.UnpostedDeals(ctx, 0); len(left) != 0 {
		t.Errorf("%d deals still unposted after digest", len(left))
	}
}

func TestRunPostFailureKeepsDealsQueued(t *testing.T) {
	s := newStore(t)
	id := seedEmail(t, s, "<f@x>")
	addDeals(t, s, id, 2)
	fp := &fakePoster{err: errors.New("slack down")}

	posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, nil)
	if err == nil {
		t.Fatal("expected error on post failure")
	}
	if posted {
		t.Fatal("expected posted=false")
	}
	if left, _ := s.UnpostedDeals(ctx, 0); len(left) != 2 {
		t.Errorf("deals should stay queued, got %d unposted", len(left))
	}
	// A failed digest must not suppress the next attempt.
	fp2 := &fakePoster{}
	posted, err = Run(ctx, s, fp2, interval, stale, repostAfter, false, nil)
	if err != nil || !posted {
		t.Fatalf("retry after failure: posted=%v err=%v", posted, err)
	}
}

func TestRunEmptyReleasesClaim(t *testing.T) {
	s := newStore(t)
	fp := &fakePoster{}

	posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if posted {
		t.Fatal("expected posted=false for empty digest")
	}
	if fp.count() != 0 {
		t.Errorf("poster should not be called for empty digest")
	}
	// The empty claim must have been released: a fresh claim can be won.
	if _, ok, _ := s.ClaimDigest(ctx, interval, stale, false); !ok {
		t.Error("empty run did not release its claim")
	}
}

func TestRunOverflowMarksOnlyShown(t *testing.T) {
	s := newStore(t)
	id := seedEmail(t, s, "<o@x>")
	addDeals(t, s, id, MaxDealsPerDigest+1)
	fp := &fakePoster{}

	posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, nil)
	if err != nil || !posted {
		t.Fatalf("Run: posted=%v err=%v", posted, err)
	}
	left, _ := s.UnpostedDeals(ctx, 0)
	if len(left) != 1 {
		t.Errorf("expected 1 deal left queued, got %d", len(left))
	}
}

func TestRunSuppressedThenForce(t *testing.T) {
	s := newStore(t)
	id := seedEmail(t, s, "<s@x>")
	addDeals(t, s, id, 2)
	fp := &fakePoster{}

	if posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, nil); err != nil || !posted {
		t.Fatalf("first run: posted=%v err=%v", posted, err)
	}

	// A new deal arrives within the interval.
	addDeal(t, s, id, "Latecomer")

	// Non-force is suppressed (a digest was posted < interval ago).
	if posted, _ := Run(ctx, s, fp, interval, stale, repostAfter, false, nil); posted {
		t.Fatal("expected suppression within interval")
	}
	if fp.count() != 1 {
		t.Fatalf("poster called %d times, want 1", fp.count())
	}
	// Force posts the new deal despite the interval.
	if posted, err := Run(ctx, s, fp, interval, stale, repostAfter, true, nil); err != nil || !posted {
		t.Fatalf("force run: posted=%v err=%v", posted, err)
	}
	if fp.count() != 2 {
		t.Errorf("poster called %d times after force, want 2", fp.count())
	}
}

// fakeCondenser returns canned groups (or an error), and records what it saw.
type fakeCondenser struct {
	mu     sync.Mutex
	groups []CondensedGroup
	err    error
	queued []store.Deal
	recent []store.Deal
	calls  int
}

func (f *fakeCondenser) Condense(_ context.Context, queued, recent []store.Deal) ([]CondensedGroup, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.queued = queued
	f.recent = recent
	return f.groups, f.err
}

func TestRunCondensedDigest(t *testing.T) {
	// With a condenser, the digest posts per-source bullets: bold source name,
	// "• <url|text>" lines linked via the cited deal's stored URL, and all
	// queued deals — including ones condensed away — marked posted.
	s := newStore(t)
	id := seedEmail(t, s, "<cd@x>")
	addDeals(t, s, id, 4)
	queued, _ := s.UnpostedDeals(ctx, 0)
	fp := &fakePoster{}
	fc := &fakeCondenser{groups: []CondensedGroup{{
		Source: "Humble",
		Bullets: []Bullet{
			{DealID: queued[0].ID, Text: "50% off all books"},
			{DealID: queued[3].ID, Text: "Free webinar: The Rust Journey"},
		},
	}}}

	posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, fc)
	if err != nil || !posted {
		t.Fatalf("Run: posted=%v err=%v", posted, err)
	}
	if fp.count() != 1 {
		t.Fatalf("poster called %d times, want 1", fp.count())
	}
	got := string(fp.payloads[0])
	for _, want := range []string{
		"2 new deals", // header counts bullets, not consumed deals
		"*Humble*",
		"• ",
		// The bullet links deal 0's stored URL (its "|" percent-encoded for
		// Slack link syntax) with the condensed text as the label.
		"https://h/humblebundle.com%7Cdeal0|50% off all books",
		"Free webinar: The Rust Journey",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("payload missing %q:\n%s", want, got)
		}
	}
	if left, _ := s.UnpostedDeals(ctx, 0); len(left) != 0 {
		t.Errorf("%d deals still unposted — condensed-away deals must be consumed", len(left))
	}
}

func TestRunCondenserSeesRecentDeals(t *testing.T) {
	// The condenser gets recently-posted deals as already-announced context.
	s := newStore(t)
	id := seedEmail(t, s, "<cr@x>")
	addDeals(t, s, id, 1)
	fp := &fakePoster{}
	if posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, nil); err != nil || !posted {
		t.Fatalf("seed run: posted=%v err=%v", posted, err)
	}

	addDeal(t, s, id, "Latecomer")
	fc := &fakeCondenser{} // no groups: everything suppressed
	posted, err := Run(ctx, s, fp, interval, stale, repostAfter, true, fc)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if posted {
		t.Fatal("expected posted=false when the condenser returns no bullets")
	}
	if fp.count() != 1 {
		t.Fatalf("poster called %d times, want 1 (suppressed cycle must not post)", fp.count())
	}
	if len(fc.recent) != 1 || fc.recent[0].Title != "Deal0" {
		t.Errorf("condenser recent = %+v, want the previously posted Deal0", fc.recent)
	}
	if len(fc.queued) != 1 || fc.queued[0].Title != "Latecomer" {
		t.Errorf("condenser queued = %+v, want just Latecomer", fc.queued)
	}
	// The suppressed deal is consumed: nothing left to re-announce.
	if left, _ := s.UnpostedDeals(ctx, 0); len(left) != 0 {
		t.Errorf("%d deals still unposted after suppressed cycle", len(left))
	}
}

func TestRunCondenserErrorFallsBack(t *testing.T) {
	// A condenser failure must not lose the digest: the plain format posts and
	// the error is surfaced alongside posted=true for logging.
	s := newStore(t)
	id := seedEmail(t, s, "<ce@x>")
	addDeals(t, s, id, 2)
	fp := &fakePoster{}
	fc := &fakeCondenser{err: errors.New("model down")}

	posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, fc)
	if !posted {
		t.Fatal("expected posted=true via fallback")
	}
	if err == nil || !strings.Contains(err.Error(), "model down") {
		t.Errorf("err = %v, want the condense failure surfaced", err)
	}
	if fp.count() != 1 {
		t.Fatalf("poster called %d times, want 1", fp.count())
	}
	if got := string(fp.payloads[0]); !strings.Contains(got, "2 new deals") || strings.Contains(got, "• ") {
		t.Errorf("fallback payload should be the plain per-deal format:\n%s", got)
	}
}

func TestSanitizeGroupsDropsRepeats(t *testing.T) {
	queued := []store.Deal{{ID: 1}, {ID: 2}}
	got := sanitizeGroups([]CondensedGroup{
		{Source: "A", Bullets: []Bullet{
			{DealID: 1, Text: "50% off all books"},
			{DealID: 1, Text: "50% off all books"}, // exact repeat: dropped
			{DealID: 1, Text: "liveProjects $10"},  // same id, new text: kept (facets share the umbrella link)
			{DealID: 2, Text: "  Free webinar  "},  // kept, trimmed
		}},
		// Cross-group repeat of the trimmed (id, text) pair: dropped, emptying
		// the group.
		{Source: "B", Bullets: []Bullet{{DealID: 2, Text: "Free webinar"}}},
	}, queued, nil)
	want := []CondensedGroup{{Source: "A", Bullets: []Bullet{
		{DealID: 1, Text: "50% off all books"},
		{DealID: 1, Text: "liveProjects $10"},
		{DealID: 2, Text: "Free webinar"},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sanitizeGroups = %+v, want %+v", got, want)
	}
}

func TestSanitizeGroupsDropsAnnounced(t *testing.T) {
	queued := []store.Deal{{ID: 10}, {ID: 11}, {ID: 12}}
	recent := []store.Deal{{ID: 1}}
	got := sanitizeGroups([]CondensedGroup{
		{Source: "A", Bullets: []Bullet{
			{DealID: 10, Text: "50% off all books", Repeats: 1},  // already announced: dropped
			{DealID: 11, Text: "Free webinar"},                   // new: kept
			{DealID: 12, Text: "liveProjects $10", Repeats: 999}, // no such announcement: kept as new
		}},
		{Source: "B", Bullets: []Bullet{{DealID: 10, Text: "Half off books", Repeats: 1}}}, // emptied: group dropped
	}, queued, recent)
	want := []CondensedGroup{{Source: "A", Bullets: []Bullet{
		{DealID: 11, Text: "Free webinar"},
		{DealID: 12, Text: "liveProjects $10"},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sanitizeGroups = %+v, want %+v", got, want)
	}
}

// repeatCondenser marks every queued deal whose price matches an announced
// deal's as a repeat of it, standing in for the model's judgment.
type repeatCondenser struct{}

func (repeatCondenser) Condense(_ context.Context, queued, recent []store.Deal) ([]CondensedGroup, error) {
	g := CondensedGroup{Source: "Manning"}
	for _, q := range queued {
		b := Bullet{DealID: q.ID, Text: q.Title}
		for _, r := range recent {
			if r.Price == q.Price {
				b.Repeats = r.ID
				break
			}
		}
		g.Bullets = append(g.Bullets, b)
	}
	return []CondensedGroup{g}, nil
}

func TestRunRenamedSaleNotRepeated(t *testing.T) {
	// Manning runs the same storewide sale every week or two under a new name.
	// Only the first one posts; the later ones are consumed silently, and do not
	// use up the interval for a new offer that arrives right after.
	s := newStore(t)
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := t0
	s.Now = func() time.Time { return now }
	id := seedEmail(t, s, "<rs@x>")
	add := func(title, price string) {
		t.Helper()
		d := store.Deal{EmailID: id, DedupeKey: store.DedupeKey("news@manning.com", title), Source: "Manning", Title: title, Price: price}
		if err := s.UpsertDeal(ctx, d, now.Add(-repostAfter)); err != nil {
			t.Fatalf("UpsertDeal: %v", err)
		}
	}
	fp := &fakePoster{}
	run := func() bool {
		t.Helper()
		posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, repeatCondenser{})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		return posted
	}

	add("Cyber Monday Sale", "50% off")
	if !run() {
		t.Fatal("the first sale should post")
	}
	for _, sale := range []struct {
		title string
		days  int
	}{{"Christmas Sale", 14}, {"Farewell 2026! Storewide Sale", 28}, {"Winter Sale", 56}} {
		now = t0.Add(time.Duration(sale.days) * 24 * time.Hour)
		add(sale.title, "50% off")
		if run() {
			t.Errorf("%s posted again on day %d", sale.title, sale.days)
		}
	}

	now = now.Add(time.Hour)
	add("Go in Practice", "$27.49")
	if !run() {
		t.Error("a new offer should post an hour after a cycle that sent nothing")
	}

	// Gone for longer than the window, the sale is news again.
	now = now.Add(repostAfter + 24*time.Hour)
	add("Spring Sale", "50% off")
	if !run() {
		t.Error("a sale unseen for longer than the repost window should post")
	}
}

func TestRunCondenserUnknownIDDropped(t *testing.T) {
	// Bullets citing ids outside the queued set are the model inventing —
	// dropped; a group left empty disappears. Here that empties everything, so
	// nothing posts.
	s := newStore(t)
	id := seedEmail(t, s, "<cu@x>")
	addDeals(t, s, id, 1)
	fp := &fakePoster{}
	fc := &fakeCondenser{groups: []CondensedGroup{{
		Source:  "Humble",
		Bullets: []Bullet{{DealID: 99999, Text: "invented offer"}, {DealID: 0, Text: "   "}},
	}}}

	posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, fc)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if posted || fp.count() != 0 {
		t.Fatalf("posted=%v count=%d, want no post when every bullet is invalid", posted, fp.count())
	}
	if left, _ := s.UnpostedDeals(ctx, 0); len(left) != 0 {
		t.Errorf("%d deals still unposted", len(left))
	}
}

func TestRunConcurrentSingleWinner(t *testing.T) {
	s := newStore(t)
	id := seedEmail(t, s, "<c@x>")
	addDeals(t, s, id, 3)
	fp := &fakePoster{}

	var wins int64
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, nil)
			if err != nil {
				t.Errorf("Run: %v", err)
			}
			if posted {
				atomic.AddInt64(&wins, 1)
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("winners = %d, want 1", wins)
	}
	if fp.count() != 1 {
		t.Fatalf("poster called %d times, want 1", fp.count())
	}
}

// addDealEnding queues a deal with a deadline.
func addDealEnding(t *testing.T, s *store.Store, emailID int64, title, endsAt string) {
	t.Helper()
	d := store.Deal{
		EmailID: emailID, DedupeKey: store.DedupeKey("deals@humblebundle.com", title),
		Source: "Humble", Title: title, URL: "https://h/" + title, EndsAt: endsAt,
	}
	if err := s.UpsertDeal(ctx, d, time.Time{}); err != nil {
		t.Fatalf("UpsertDeal: %v", err)
	}
}

func TestRunDropsExpiredDeals(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	id := seedEmail(t, s, "<ex@x>")
	addDealEnding(t, s, id, "Over", "2026-12-27")
	addDealEnding(t, s, id, "Running", "2027-01-18")
	addDealEnding(t, s, id, "Undated", "")
	now = time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)

	fp := &fakePoster{}
	fc := &fakeCondenser{err: errors.New("model down")} // fall back to the plain format
	if posted, _ := Run(ctx, s, fp, interval, stale, repostAfter, false, fc); !posted {
		t.Fatal("expected posted=true")
	}
	if len(fc.queued) != 2 {
		t.Errorf("condenser saw %d deals, want 2 without the expired one", len(fc.queued))
	}
	got := string(fp.payloads[0])
	if strings.Contains(got, "Over") || !strings.Contains(got, "Running") || !strings.Contains(got, "Undated") {
		t.Errorf("want only the open deals posted:\n%s", got)
	}
	// Never announced, so never marked posted: marking it would make the
	// condenser suppress a later announcement of the same offer.
	left, _ := s.UnpostedDeals(ctx, 0)
	if len(left) != 1 || left[0].Title != "Over" {
		t.Errorf("unposted = %+v, want just the expired deal", left)
	}

	// Only the expired deal is left: nothing posts, and the claim is released.
	if posted, err := Run(ctx, s, fp, interval, stale, repostAfter, true, nil); err != nil || posted {
		t.Fatalf("expired-only run: posted=%v err=%v, want no post", posted, err)
	}
	if fp.count() != 1 {
		t.Errorf("poster called %d times, want 1", fp.count())
	}

	// The vendor extends it, and it is announced after all.
	addDealEnding(t, s, id, "Over", "2027-01-02")
	if posted, err := Run(ctx, s, fp, interval, stale, repostAfter, true, nil); err != nil || !posted {
		t.Fatalf("extended run: posted=%v err=%v, want a post", posted, err)
	}
}

// slowCondenser moves the clock while it condenses, as a real model call does.
type slowCondenser struct {
	fakeCondenser
	onCondense func()
}

func (c *slowCondenser) Condense(ctx context.Context, queued, recent []store.Deal) ([]CondensedGroup, error) {
	c.onCondense()
	return c.fakeCondenser.Condense(ctx, queued, recent)
}

func TestRunDeadlinePassingMidRunStillShown(t *testing.T) {
	// The deal is open when the run starts and its last day ends while the
	// condenser works. It goes out with its deadline, not without one.
	s := newStore(t)
	now := time.Date(2026, 12, 29, 7, 59, 59, 0, time.UTC) // a second before midnight on the Pacific coast
	s.Now = func() time.Time { return now }
	addDealEnding(t, s, seedEmail(t, s, "<mid@x>"), "Python", "2026-12-28")
	queued, _ := s.UnpostedDeals(ctx, 0)
	fc := &slowCondenser{
		fakeCondenser: fakeCondenser{groups: []CondensedGroup{{Source: "Humble", Bullets: []Bullet{{DealID: queued[0].ID, Text: "Python books"}}}}},
		onCondense:    func() { now = now.Add(5 * time.Second) },
	}
	fp := &fakePoster{}
	if posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, fc); err != nil || !posted {
		t.Fatalf("Run: posted=%v err=%v", posted, err)
	}
	if got := string(fp.payloads[0]); !strings.Contains(got, "ends 2026-12-28") {
		t.Errorf("payload lost the deadline:\n%s", got)
	}
}

func TestRunCondensedShowsDeadlines(t *testing.T) {
	s := newStore(t)
	s.Now = func() time.Time { return time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC) }
	id := seedEmail(t, s, "<cd2@x>")
	addDealEnding(t, s, id, "Python", "2027-01-18")
	addDealEnding(t, s, id, "Undated", "")
	queued, _ := s.UnpostedDeals(ctx, 0)
	byTitle := map[string]int64{}
	for _, d := range queued {
		byTitle[d.Title] = d.ID
	}
	fp := &fakePoster{}
	fc := &fakeCondenser{groups: []CondensedGroup{{Source: "Humble", Bullets: []Bullet{
		{DealID: byTitle["Python"], Text: "Python books, $5–$25"},
		{DealID: byTitle["Undated"], Text: "Free webinar"},
	}}}}

	if posted, err := Run(ctx, s, fp, interval, stale, repostAfter, false, fc); err != nil || !posted {
		t.Fatalf("Run: posted=%v err=%v", posted, err)
	}
	var msg struct {
		Blocks []struct {
			Type string `json:"type"`
			Text struct {
				Text string `json:"text"`
			} `json:"text"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(fp.payloads[0], &msg); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	want := "*Humble*\n• <https://h/Python|Python books, $5–$25> · ends 2027-01-18\n• <https://h/Undated|Free webinar>"
	if got := msg.Blocks[1].Text.Text; got != want {
		t.Errorf("section = %q, want %q", got, want)
	}
}
