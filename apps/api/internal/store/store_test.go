package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/db"
	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/store"
)

var ctx = context.Background()

const (
	testInterval = 24 * time.Hour
	testStale    = 5 * time.Minute
)

// openMigrated opens a fresh temporary SQLite database and applies the schema.
// A file (not :memory:) is used so TestMigrateIdempotent can reopen the same
// path; the caller is responsible for closing the returned handle.
func openMigrated(t *testing.T, path string) *sql.DB {
	t.Helper()
	d, err := db.Open("file:" + path)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := db.Migrate(ctx, d); err != nil {
		d.Close()
		t.Fatalf("db.Migrate: %v", err)
	}
	return d
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	d := openMigrated(t, filepath.Join(t.TempDir(), "test.db"))
	t.Cleanup(func() { d.Close() })
	return store.New(d)
}

// fixedClock installs a settable clock on the store and returns a setter.
func fixedClock(s *store.Store, t time.Time) func(time.Time) {
	var mu sync.RWMutex
	cur := t
	s.Now = func() time.Time {
		mu.RLock()
		defer mu.RUnlock()
		return cur
	}
	return func(nt time.Time) {
		mu.Lock()
		defer mu.Unlock()
		cur = nt
	}
}

func mustInsertEmail(t *testing.T, s *store.Store, messageID string) store.Email {
	t.Helper()
	e, isNew, err := s.InsertEmail(ctx, store.Email{
		MessageID: messageID,
		From:      "Humble Bundle <deals@humblebundle.com>",
		Subject:   "Deals",
		BodyText:  "body",
	})
	if err != nil {
		t.Fatalf("InsertEmail: %v", err)
	}
	if !isNew {
		t.Fatalf("expected new email for %s", messageID)
	}
	return e
}

func TestMigrateIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")

	d1 := openMigrated(t, path)
	d1.Close()

	// Re-opening the same file must re-run migrations as a no-op.
	d2 := openMigrated(t, path)
	defer d2.Close()

	// Schema is usable.
	mustInsertEmail(t, store.New(d2), "<a@x>")
}

func TestInsertEmailIdempotent(t *testing.T) {
	s := newStore(t)
	first := mustInsertEmail(t, s, "<dup@x>")

	again, isNew, err := s.InsertEmail(ctx, store.Email{MessageID: "<dup@x>", Subject: "changed", BodyText: "b"})
	if err != nil {
		t.Fatalf("InsertEmail: %v", err)
	}
	if isNew {
		t.Fatal("second insert of same message_id should not be new")
	}
	if again.ID != first.ID {
		t.Errorf("id changed: %d != %d", again.ID, first.ID)
	}
	if again.Subject != "Deals" {
		t.Errorf("existing row was overwritten: subject=%q", again.Subject)
	}
}

func TestSetEmailStatus(t *testing.T) {
	s := newStore(t)
	e := mustInsertEmail(t, s, "<s@x>")

	if err := s.SetEmailStatus(ctx, e.ID, store.StatusExtractFailed, "boom"); err != nil {
		t.Fatalf("SetEmailStatus: %v", err)
	}
	got, err := s.GetEmailByMessageID(ctx, "<s@x>")
	if err != nil {
		t.Fatalf("GetEmailByMessageID: %v", err)
	}
	if got.Status != store.StatusExtractFailed || got.ExtractError != "boom" {
		t.Errorf("status=%q err=%q", got.Status, got.ExtractError)
	}
}

func TestUpsertDealBumpsSeenCountAndCoalesces(t *testing.T) {
	s := newStore(t)
	e := mustInsertEmail(t, s, "<u@x>")
	key := store.DedupeKey("deals@humblebundle.com", "Programming Bundle")
	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

	// First sighting carries a URL but no price.
	d := store.Deal{EmailID: e.ID, DedupeKey: key, Source: "Humble", Title: "Programming Bundle", URL: "https://h/1"}
	if err := s.UpsertDeal(ctx, d, past); err != nil {
		t.Fatalf("UpsertDeal 1: %v", err)
	}
	// Second sighting has no URL (should keep the old one) but adds a price.
	d2 := store.Deal{EmailID: e.ID, DedupeKey: key, Source: "Humble", Title: "Programming Bundle", Price: "$25"}
	if err := s.UpsertDeal(ctx, d2, past); err != nil {
		t.Fatalf("UpsertDeal 2: %v", err)
	}

	got, err := s.GetDealByDedupeKey(ctx, key)
	if err != nil {
		t.Fatalf("GetDealByDedupeKey: %v", err)
	}
	if got.SeenCount != 2 {
		t.Errorf("SeenCount = %d, want 2", got.SeenCount)
	}
	if got.URL != "https://h/1" {
		t.Errorf("URL = %q, want preserved https://h/1", got.URL)
	}
	if got.Price != "$25" {
		t.Errorf("Price = %q, want $25", got.Price)
	}
}

func TestUpsertDealClearEndsAt(t *testing.T) {
	s := newStore(t)
	fixedClock(s, time.Date(2025, 11, 20, 0, 0, 0, 0, time.UTC)) // before the deadline
	e := mustInsertEmail(t, s, "<clr@x>")
	key := store.DedupeKey("deals@humblebundle.com", "MEAP Book")
	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

	seed := store.Deal{EmailID: e.ID, DedupeKey: key, Source: "Manning", Title: "MEAP Book", EndsAt: "2025-11-27"}
	if err := s.UpsertDeal(ctx, seed, past); err != nil {
		t.Fatalf("UpsertDeal seed: %v", err)
	}

	// A plain re-sighting without a deadline preserves the stored one.
	if err := s.UpsertDeal(ctx, store.Deal{EmailID: e.ID, DedupeKey: key, Source: "Manning", Title: "MEAP Book"}, past); err != nil {
		t.Fatalf("UpsertDeal keep: %v", err)
	}
	got, err := s.GetDealByDedupeKey(ctx, key)
	if err != nil {
		t.Fatalf("GetDealByDedupeKey: %v", err)
	}
	if got.EndsAt != "2025-11-27" {
		t.Errorf("EndsAt = %q, want stored 2025-11-27 preserved without ClearEndsAt", got.EndsAt)
	}

	// ClearEndsAt makes the empty deadline overwrite the stored one.
	if err := s.UpsertDeal(ctx, store.Deal{EmailID: e.ID, DedupeKey: key, Source: "Manning", Title: "MEAP Book", ClearEndsAt: true}, past); err != nil {
		t.Fatalf("UpsertDeal clear: %v", err)
	}
	got, err = s.GetDealByDedupeKey(ctx, key)
	if err != nil {
		t.Fatalf("GetDealByDedupeKey: %v", err)
	}
	if got.EndsAt != "" {
		t.Errorf("EndsAt = %q, want cleared", got.EndsAt)
	}
	if got.SeenCount != 3 {
		t.Errorf("SeenCount = %d, want 3", got.SeenCount)
	}
}

// seedPostedDeal inserts a deal at seenAt, posts it in a digest, and returns its key.
func seedPostedDeal(t *testing.T, s *store.Store, set func(time.Time), emailID int64, title string, seenAt time.Time) string {
	t.Helper()
	set(seenAt)
	key := store.DedupeKey("deals@humblebundle.com", title)
	if err := s.UpsertDeal(ctx, store.Deal{EmailID: emailID, DedupeKey: key, Source: "Humble", Title: title}, seenAt); err != nil {
		t.Fatalf("seed UpsertDeal: %v", err)
	}
	row, _ := s.GetDealByDedupeKey(ctx, key)
	id, ok, err := s.ClaimDigest(ctx, testInterval, testStale, true)
	if err != nil || !ok {
		t.Fatalf("seed ClaimDigest: ok=%v err=%v", ok, err)
	}
	if err := s.MarkDigestPosted(ctx, id, []int64{row.ID}, nil); err != nil {
		t.Fatalf("seed MarkDigestPosted: %v", err)
	}
	return key
}

func isPosted(t *testing.T, s *store.Store, key string) bool {
	t.Helper()
	d, err := s.GetDealByDedupeKey(ctx, key)
	if err != nil {
		t.Fatalf("GetDealByDedupeKey: %v", err)
	}
	return d.PostedInDigestID != nil
}

func TestRecentlyPostedDeals(t *testing.T) {
	s := newStore(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	set := fixedClock(s, t0)
	e := mustInsertEmail(t, s, "<rp@x>")

	// One deal posted at T0, one posted a week later, one never posted.
	seedPostedDeal(t, s, set, e.ID, "Old Bundle", t0)
	seedPostedDeal(t, s, set, e.ID, "New Bundle", t0.Add(7*24*time.Hour))
	set(t0.Add(7*24*time.Hour + time.Hour))
	if err := s.UpsertDeal(ctx, store.Deal{
		EmailID: e.ID, DedupeKey: store.DedupeKey("deals@humblebundle.com", "Queued Bundle"),
		Source: "Humble", Title: "Queued Bundle",
	}, t0); err != nil {
		t.Fatalf("UpsertDeal: %v", err)
	}

	// A window opening after T0 sees only the newer posted deal — never the
	// old one or the unposted one.
	got, err := s.RecentlyPostedDeals(ctx, t0.Add(24*time.Hour), 0)
	if err != nil {
		t.Fatalf("RecentlyPostedDeals: %v", err)
	}
	if len(got) != 1 || got[0].Title != "New Bundle" {
		t.Fatalf("RecentlyPostedDeals = %+v, want just New Bundle", got)
	}

	// A window before T0 sees both posted deals, newest digest first, and the
	// limit caps the result.
	got, err = s.RecentlyPostedDeals(ctx, t0.Add(-time.Hour), 0)
	if err != nil {
		t.Fatalf("RecentlyPostedDeals: %v", err)
	}
	if len(got) != 2 || got[0].Title != "New Bundle" || got[1].Title != "Old Bundle" {
		t.Fatalf("RecentlyPostedDeals = %+v, want New then Old", got)
	}
	got, err = s.RecentlyPostedDeals(ctx, t0.Add(-time.Hour), 1)
	if err != nil {
		t.Fatalf("RecentlyPostedDeals limit: %v", err)
	}
	if len(got) != 1 || got[0].Title != "New Bundle" {
		t.Fatalf("RecentlyPostedDeals limit = %+v, want just New Bundle", got)
	}
}

// A sale that keeps coming back under one title is not posted again, so its
// digest gets old while the sale is still running. It must stay in the list, or
// the same sale would be announced again as soon as the vendor renames it.
func TestRecentlyPostedDealsCountsLaterSightings(t *testing.T) {
	s := newStore(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	set := fixedClock(s, t0)
	e := mustInsertEmail(t, s, "<rps@x>")
	day := 24 * time.Hour
	window := 45 * day

	seedPostedDeal(t, s, set, e.ID, "Running Sale", t0)
	seedPostedDeal(t, s, set, e.ID, "Finished Sale", t0)
	seedPostedDeal(t, s, set, e.ID, "New Bundle", t0.Add(20*day))

	seen, err := s.RecentlyPostedDeals(ctx, t0.Add(-day), 0)
	if err != nil {
		t.Fatalf("RecentlyPostedDeals: %v", err)
	}
	set(t0.Add(28 * day))
	for _, d := range seen {
		if d.Title == "Running Sale" {
			if err := s.UpsertDeal(ctx, d, t0.Add(28*day-window)); err != nil {
				t.Fatalf("UpsertDeal: %v", err)
			}
		}
	}

	got, err := s.RecentlyPostedDeals(ctx, t0.Add(56*day-window), 0)
	if err != nil {
		t.Fatalf("RecentlyPostedDeals: %v", err)
	}
	var titles []string
	for _, d := range got {
		titles = append(titles, d.Title)
	}
	if want := []string{"Running Sale", "New Bundle"}; !slices.Equal(titles, want) {
		t.Errorf("RecentlyPostedDeals = %q, want %q", titles, want)
	}
}

func TestUpsertDealRepostWindow(t *testing.T) {
	s := newStore(t)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	set := fixedClock(s, t0)
	e := mustInsertEmail(t, s, "<r@x>")

	// Two independent deals, each first seen and posted at T0.
	staleKey := seedPostedDeal(t, s, set, e.ID, "Stale Bundle", t0)
	freshKey := seedPostedDeal(t, s, set, e.ID, "Fresh Bundle", t0)

	// Re-seen 50 days later. cutoff = now-45d = T0+5d. Old last_seen (T0) < cutoff → re-queue.
	after := t0.Add(50 * 24 * time.Hour)
	set(after)
	if err := s.UpsertDeal(ctx, store.Deal{EmailID: e.ID, DedupeKey: staleKey, Source: "Humble", Title: "Stale Bundle"}, after.Add(-45*24*time.Hour)); err != nil {
		t.Fatalf("UpsertDeal stale: %v", err)
	}
	if isPosted(t, s, staleKey) {
		t.Error("deal unseen past the repost window should be re-queued (posted_in_digest_id NULL)")
	}

	// Re-seen only 10 days later. cutoff = now-45d = T0-35d. Old last_seen (T0) not < cutoff → stays posted.
	within := t0.Add(10 * 24 * time.Hour)
	set(within)
	if err := s.UpsertDeal(ctx, store.Deal{EmailID: e.ID, DedupeKey: freshKey, Source: "Humble", Title: "Fresh Bundle"}, within.Add(-45*24*time.Hour)); err != nil {
		t.Fatalf("UpsertDeal fresh: %v", err)
	}
	if !isPosted(t, s, freshKey) {
		t.Error("deal re-seen within the repost window should stay posted")
	}
}

func TestClaimDigestConcurrentSingleWinner(t *testing.T) {
	s := newStore(t)
	fixedClock(s, time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC))

	const n = 8
	var wins int64
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := s.ClaimDigest(ctx, testInterval, testStale, false)
			if err != nil {
				t.Errorf("ClaimDigest: %v", err)
			}
			if ok {
				atomic.AddInt64(&wins, 1)
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("winners = %d, want exactly 1", wins)
	}
}

func TestClaimDigestStaleTakeover(t *testing.T) {
	s := newStore(t)
	t0 := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	set := fixedClock(s, t0)

	// A claim made 10 minutes ago, never completed (crashed claimant).
	set(t0.Add(-10 * time.Minute))
	if _, ok, err := s.ClaimDigest(ctx, testInterval, testStale, false); err != nil || !ok {
		t.Fatalf("initial claim: ok=%v err=%v", ok, err)
	}

	// Now: the stale claim (>5m old) must not block a fresh claim.
	set(t0)
	if _, ok, err := s.ClaimDigest(ctx, testInterval, testStale, false); err != nil || !ok {
		t.Fatalf("stale claim should not block: ok=%v err=%v", ok, err)
	}
	// But the just-made fresh claim must block the next one.
	if _, ok, err := s.ClaimDigest(ctx, testInterval, testStale, false); err != nil || ok {
		t.Fatalf("fresh claim should block: ok=%v err=%v", ok, err)
	}
}

func TestClaimDigestIntervalSuppressionAndForce(t *testing.T) {
	s := newStore(t)
	t0 := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	set := fixedClock(s, t0)

	// Claim and post a digest at T0.
	id, ok, err := s.ClaimDigest(ctx, testInterval, testStale, false)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	if err := s.MarkDigestPosted(ctx, id, nil, []byte(`{"blocks":[]}`)); err != nil {
		t.Fatalf("MarkDigestPosted: %v", err)
	}

	// 1h later: within the 24h interval → suppressed.
	set(t0.Add(time.Hour))
	if _, ok, _ := s.ClaimDigest(ctx, testInterval, testStale, false); ok {
		t.Fatal("claim within interval should be suppressed")
	}
	// force=true skips the interval check.
	if _, ok, _ := s.ClaimDigest(ctx, testInterval, testStale, true); !ok {
		t.Fatal("force claim should succeed within interval")
	}
	// force still respects a live claim (the one we just forced).
	if _, ok, _ := s.ClaimDigest(ctx, testInterval, testStale, true); ok {
		t.Fatal("force claim should still respect a live claim")
	}
}

func TestClaimDigestIgnoresCyclesThatSentNothing(t *testing.T) {
	// A cycle whose deals were all repeats is booked without a payload. Nothing
	// reached Slack, so it must not hold back the next digest.
	s := newStore(t)
	set := fixedClock(s, time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC))
	id, ok, err := s.ClaimDigest(ctx, testInterval, testStale, false)
	if err != nil || !ok {
		t.Fatalf("ClaimDigest: ok=%v err=%v", ok, err)
	}
	if err := s.MarkDigestPosted(ctx, id, nil, nil); err != nil {
		t.Fatalf("MarkDigestPosted: %v", err)
	}
	set(time.Date(2026, 7, 20, 13, 0, 0, 0, time.UTC))
	if _, ok, err := s.ClaimDigest(ctx, testInterval, testStale, false); err != nil || !ok {
		t.Errorf("claim an hour after a cycle that sent nothing: ok=%v err=%v, want ok", ok, err)
	}
}

func TestFailedAndEmptyDigestsDoNotBlock(t *testing.T) {
	s := newStore(t)
	fixedClock(s, time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC))

	// A failed digest must not block a future claim.
	id, ok, _ := s.ClaimDigest(ctx, testInterval, testStale, false)
	if !ok {
		t.Fatal("first claim failed")
	}
	if err := s.MarkDigestFailed(ctx, id); err != nil {
		t.Fatalf("MarkDigestFailed: %v", err)
	}
	id2, ok, _ := s.ClaimDigest(ctx, testInterval, testStale, false)
	if !ok {
		t.Fatal("claim should succeed after a failed digest")
	}

	// Releasing an empty claim must free the slot again.
	if err := s.DeleteDigest(ctx, id2); err != nil {
		t.Fatalf("DeleteDigest: %v", err)
	}
	if _, ok, _ := s.ClaimDigest(ctx, testInterval, testStale, false); !ok {
		t.Fatal("claim should succeed after releasing an empty claim")
	}
}

func TestUnpostedDealsOrderAndLimit(t *testing.T) {
	s := newStore(t)
	set := fixedClock(s, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	e := mustInsertEmail(t, s, "<o@x>")

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, title := range []string{"First", "Second", "Third"} {
		set(base.Add(time.Duration(i) * time.Hour))
		key := store.DedupeKey("deals@humblebundle.com", title)
		if err := s.UpsertDeal(ctx, store.Deal{EmailID: e.ID, DedupeKey: key, Source: "H", Title: title}, base.Add(-time.Hour)); err != nil {
			t.Fatalf("UpsertDeal %s: %v", title, err)
		}
	}

	all, err := s.UnpostedDeals(ctx, 0)
	if err != nil {
		t.Fatalf("UnpostedDeals: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("got %d deals, want 3", len(all))
	}
	if all[0].Title != "First" || all[2].Title != "Third" {
		t.Errorf("order wrong: %s ... %s", all[0].Title, all[2].Title)
	}
	limited, _ := s.UnpostedDeals(ctx, 2)
	if len(limited) != 2 {
		t.Errorf("limit 2 returned %d", len(limited))
	}
}

func TestMarkDigestPostedStampsAllDeals(t *testing.T) {
	s := newStore(t)
	e := mustInsertEmail(t, s, "<m@x>")

	var ids []int64
	for _, title := range []string{"A", "B", "C"} {
		key := store.DedupeKey("deals@humblebundle.com", title)
		if err := s.UpsertDeal(ctx, store.Deal{EmailID: e.ID, DedupeKey: key, Source: "H", Title: title}, time.Time{}); err != nil {
			t.Fatalf("UpsertDeal %s: %v", title, err)
		}
		d, _ := s.GetDealByDedupeKey(ctx, key)
		ids = append(ids, d.ID)
	}

	id, ok, err := s.ClaimDigest(ctx, testInterval, testStale, false)
	if err != nil || !ok {
		t.Fatalf("ClaimDigest: ok=%v err=%v", ok, err)
	}
	if err := s.MarkDigestPosted(ctx, id, ids, []byte(`{"blocks":[]}`)); err != nil {
		t.Fatalf("MarkDigestPosted: %v", err)
	}
	if left, _ := s.UnpostedDeals(ctx, 0); len(left) != 0 {
		t.Fatalf("all deals should be stamped, %d still unposted", len(left))
	}
}

func TestMarkDigestPostedKeepsPayload(t *testing.T) {
	d := openMigrated(t, filepath.Join(t.TempDir(), "test.db"))
	t.Cleanup(func() { d.Close() })
	s := store.New(d)

	for _, tc := range []struct {
		name    string
		payload []byte
		want    sql.NullString
	}{
		{"sent message", []byte(`{"blocks":[]}`), sql.NullString{String: `{"blocks":[]}`, Valid: true}},
		{"nothing sent", nil, sql.NullString{}},
	} {
		id, ok, err := s.ClaimDigest(ctx, testInterval, testStale, true)
		if err != nil || !ok {
			t.Fatalf("%s: ClaimDigest: ok=%v err=%v", tc.name, ok, err)
		}
		if err := s.MarkDigestPosted(ctx, id, nil, tc.payload); err != nil {
			t.Fatalf("%s: MarkDigestPosted: %v", tc.name, err)
		}
		var got sql.NullString
		if err := d.QueryRowContext(ctx, `SELECT payload FROM digests WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("%s: read payload: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: payload = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestUpsertDealForgetsPassedDeadline(t *testing.T) {
	// An offer sighted again after its stored deadline is running again. Kept,
	// the old date would hide it from every digest as expired.
	s := newStore(t)
	set := fixedClock(s, time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC))
	e := mustInsertEmail(t, s, "<fp@x>")
	key := store.DedupeKey("deals@manning.com", "Half off everything")
	sight := func(endsAt string) string {
		t.Helper()
		d := store.Deal{EmailID: e.ID, DedupeKey: key, Source: "Manning", Title: "Half off everything", EndsAt: endsAt}
		if err := s.UpsertDeal(ctx, d, time.Time{}); err != nil {
			t.Fatalf("UpsertDeal: %v", err)
		}
		got, err := s.GetDealByDedupeKey(ctx, key)
		if err != nil {
			t.Fatalf("GetDealByDedupeKey: %v", err)
		}
		return got.EndsAt
	}

	sight("2026-12-28")
	// 05:00 UTC on the 29th: the 28th is not over on the Pacific coast.
	set(time.Date(2026, 12, 29, 5, 0, 0, 0, time.UTC))
	if got := sight(""); got != "2026-12-28" {
		t.Errorf("during the last day: EndsAt = %q, want 2026-12-28 kept", got)
	}
	set(time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC))
	if got := sight(""); got != "" {
		t.Errorf("after the deadline: EndsAt = %q, want cleared", got)
	}
	if got := sight("2027-01-05"); got != "2027-01-05" {
		t.Errorf("new deadline: EndsAt = %q, want 2027-01-05", got)
	}
}

func TestUpsertDealRefreshTitle(t *testing.T) {
	s := newStore(t)
	e := mustInsertEmail(t, s, "<rt@x>")
	for _, step := range []struct {
		title   string
		refresh bool
		want    string
	}{
		{"First guess", false, "First guess"},
		{"Another guess", false, "First guess"},
		{"Title from the page", true, "Title from the page"},
		{"A later guess", false, "Title from the page"},
	} {
		d := store.Deal{EmailID: e.ID, DedupeKey: "k", Source: "S", Title: step.title, RefreshTitle: step.refresh}
		if err := s.UpsertDeal(ctx, d, time.Time{}); err != nil {
			t.Fatalf("UpsertDeal: %v", err)
		}
		got, err := s.GetDealByDedupeKey(ctx, "k")
		if err != nil {
			t.Fatalf("GetDealByDedupeKey: %v", err)
		}
		if got.Title != step.want {
			t.Errorf("after %q (refresh=%v): Title = %q, want %q", step.title, step.refresh, got.Title, step.want)
		}
	}
}

func TestDedupeKeyByURL(t *testing.T) {
	s := newStore(t)
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	set := fixedClock(s, t0)
	e := mustInsertEmail(t, s, "<du@x>")
	const (
		url  = "https://www.humblebundle.com/books/python-books"
		from = "Humble Bundle <contact@mailer.humblebundle.com>"
	)

	if got, err := s.DedupeKeyByURL(ctx, from, url); err != nil || got != "" {
		t.Fatalf("unknown URL: key=%q err=%v, want empty and no error", got, err)
	}
	// Two rows for one page, left by earlier wordings: the latest one wins.
	for i, key := range []string{"humblebundle.com|python", "humblebundle.com|pythonbooks"} {
		set(t0.Add(time.Duration(i) * time.Hour))
		if err := s.UpsertDeal(ctx, store.Deal{EmailID: e.ID, DedupeKey: key, Source: "Humble", Title: key, URL: url}, time.Time{}); err != nil {
			t.Fatalf("UpsertDeal: %v", err)
		}
	}
	if got, err := s.DedupeKeyByURL(ctx, from, url); err != nil || got != "humblebundle.com|pythonbooks" {
		t.Errorf("DedupeKeyByURL = %q, %v; want the most recently seen key", got, err)
	}
	// Rows from before URLs were canonicalized still carry tracking parameters.
	for i, legacy := range []string{"?hmb_source=email&hmb_medium=x", "/", "/?hmb_source=email"} {
		page := fmt.Sprintf("https://www.humblebundle.com/books/legacy-%d", i)
		key := fmt.Sprintf("humblebundle.com|legacy%d", i)
		if err := s.UpsertDeal(ctx, store.Deal{EmailID: e.ID, DedupeKey: key, Source: "Humble", Title: key, URL: page + legacy}, time.Time{}); err != nil {
			t.Fatalf("UpsertDeal: %v", err)
		}
		if got, err := s.DedupeKeyByURL(ctx, from, page); err != nil || got != key {
			t.Errorf("stored %q: DedupeKeyByURL = %q, %v; want %q", page+legacy, got, err, key)
		}
	}
	if got, err := s.DedupeKeyByURL(ctx, from, "https://www.humblebundle.com/books/legacy"); err != nil || got != "" {
		t.Errorf("address prefix: DedupeKeyByURL = %q, %v; want no match", got, err)
	}
	// Another sender linking to the same page must not reach those rows.
	for _, other := range []string{"x@evil.example", "x@humblebundle.com.evil.example", ""} {
		if got, err := s.DedupeKeyByURL(ctx, other, url); err != nil || got != "" {
			t.Errorf("DedupeKeyByURL(from %q) = %q, %v; want no match", other, got, err)
		}
	}
}

// TestForeignKeysEnforced locks in the behavioral point of db.Open's
// PRAGMA foreign_keys = ON: a deal referencing a non-existent email is rejected.
// Without the PRAGMA (or with a driver that silently ignores it) this insert
// would succeed, so the assertion guards against a future regression.
func TestForeignKeysEnforced(t *testing.T) {
	s := newStore(t)
	err := s.UpsertDeal(ctx, store.Deal{
		EmailID:   999999, // no such email row
		DedupeKey: "orphan|deal",
		Source:    "H",
		Title:     "Orphan",
	}, time.Time{})
	if err == nil {
		t.Fatal("expected a foreign-key violation inserting a deal with a non-existent email_id")
	}
}

func TestDedupeKey(t *testing.T) {
	tests := []struct {
		from, title, want string
	}{
		{"Humble Bundle <deals@humblebundle.com>", "Programming Bundle!", "humblebundle.com|programmingbundle"},
		{"deals@mail.humblebundle.com", "Programming Bundle!", "humblebundle.com|programmingbundle"},
		{"news@example.co.uk", "Weekly  Deals", "example.co.uk|weeklydeals"},
		{"deals@humblebundle.com", "PROGRAMMING bundle", "humblebundle.com|programmingbundle"},
	}
	for _, tt := range tests {
		if got := store.DedupeKey(tt.from, tt.title); got != tt.want {
			t.Errorf("DedupeKey(%q, %q) = %q, want %q", tt.from, tt.title, got, tt.want)
		}
	}
}
