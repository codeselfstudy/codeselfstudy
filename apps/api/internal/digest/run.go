package digest

import (
	"context"
	"fmt"
	"time"

	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/expiry"
	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/store"
)

// Run posts a digest of unposted deals to Slack, at most once per interval.
//
// Deals whose deadline has passed are left out (see dropExpired).
//
// It atomically claims the digest slot (see store.ClaimDigest); if another caller
// holds a live claim or a digest was posted within interval (unless force), it
// returns posted=false with no error. An empty deal set releases the claim so it
// does not suppress the next interval. On a successful Slack post the shown deals
// and the digest row are marked posted; on a failed post the digest is marked
// failed and the deals stay queued for a later attempt (the error is returned).
//
// With a non-nil condenser the shown deals are condensed to per-source
// essentials first. Condensation is strictly best-effort: on any condenser
// failure the digest posts in the plain per-deal format and Run reports the
// condense error alongside posted=true so the caller can log it. When the
// condenser finds nothing new to say (every queued offer is equivalent to one
// announced or seen again within repostAfter), nothing posts to Slack, but the deals are still
// marked posted so they stop re-queueing — the digest row then records a postless
// cycle, which does not use up the interval, and Run returns posted=false.
//
// A repeated offer counts as announced again each time it is dropped, so a
// promotion that never pauses for repostAfter is announced once and then stays
// quiet. That matches how store.UpsertDeal treats a deal under one title.
//
// Residual limitation: if the Slack post succeeds but marking the digest posted
// fails every retry, Run returns (true, err) with the row still "claimed". Once
// staleWindow elapses a later run can re-post the same deals (a duplicate, never
// a loss). The retry below shrinks that window to a transient-DB-error edge case.
func Run(ctx context.Context, s *store.Store, poster WebhookPoster, interval, staleWindow, repostAfter time.Duration, force bool, condenser Condenser) (posted bool, err error) {
	digestID, ok, err := s.ClaimDigest(ctx, interval, staleWindow, force)
	if err != nil {
		return false, fmt.Errorf("claim digest: %w", err)
	}
	if !ok {
		return false, nil
	}

	// Load all unposted deals so we can report overflow accurately; only the first
	// MaxDealsPerDigest are shown and marked posted this round.
	deals, err := s.UnpostedDeals(ctx, 0)
	if err != nil {
		_ = s.DeleteDigest(ctx, digestID)
		return false, fmt.Errorf("load unposted deals: %w", err)
	}
	// One clock reading decides both which deals are open and how their deadlines
	// render. Condensing takes a while, and a deal must not expire in between and
	// go out with its deadline missing.
	now := s.Now()
	deals = dropExpired(deals, now)
	if len(deals) == 0 {
		if err := s.DeleteDigest(ctx, digestID); err != nil {
			return false, fmt.Errorf("release empty claim: %w", err)
		}
		return false, nil
	}

	shown := deals
	if len(shown) > MaxDealsPerDigest {
		shown = shown[:MaxDealsPerDigest]
	}

	var body []byte
	var condenseErr error
	allSuppressed := false
	if condenser != nil {
		groups, cerr := condenseDeals(ctx, s, condenser, shown, repostAfter)
		switch {
		case cerr != nil:
			condenseErr = cerr // post uncondensed; surfaced to the caller for logging
		case countBullets(groups) == 0:
			allSuppressed = true
		default:
			if body, cerr = buildCondensedBlocks(groups, shown, len(deals)-len(shown), now); cerr != nil {
				body, condenseErr = nil, cerr
			}
		}
	}
	if body == nil && !allSuppressed {
		body, err = BuildBlocks(deals, now)
		if err != nil {
			_ = s.DeleteDigest(ctx, digestID)
			return false, fmt.Errorf("build blocks: %w", err)
		}
	}

	if !allSuppressed {
		if err := poster.Post(ctx, body); err != nil {
			if ferr := s.MarkDigestFailed(ctx, digestID); ferr != nil {
				return false, fmt.Errorf("post failed (%v) and mark failed: %w", err, ferr)
			}
			return false, fmt.Errorf("post digest: %w", err)
		}
	}

	ids := make([]int64, len(shown))
	for i, d := range shown {
		ids[i] = d.ID
	}
	// The post already succeeded, so retry the bookkeeping write a few times
	// before giving up — a transient DB blip here would otherwise risk a
	// duplicate digest on the next run (see the doc comment). An all-suppressed
	// cycle books the same way: the deals are consumed even though nothing was
	// sent.
	const markAttempts = 3
	for attempt := 1; ; attempt++ {
		if err := s.MarkDigestPosted(ctx, digestID, ids, body); err == nil {
			return !allSuppressed, condenseErr
		} else if attempt == markAttempts {
			return !allSuppressed, fmt.Errorf("posted to slack but failed to mark digest posted after %d attempts: %w", markAttempts, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// dropExpired returns the deals still open at now. Ingest already rejects a
// deadline that was impossible on the day the email was sent, so a stored date
// that has passed by posting time means the offer really ended while queued.
//
// Dropped deals are not marked posted: they were never announced, so they must
// not suppress a later announcement. They stay in the queue unseen, and return
// if the vendor extends or repeats the offer (see store.UpsertDeal).
func dropExpired(deals []store.Deal, now time.Time) []store.Deal {
	var open []store.Deal
	for _, d := range deals {
		if !expiry.Expired(d.EndsAt, now) {
			open = append(open, d)
		}
	}
	return open
}
