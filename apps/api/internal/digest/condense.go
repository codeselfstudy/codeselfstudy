package digest

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/store"
)

const (
	// maxRecentForCondense caps the already-announced list fed to the model so
	// the prompt stays bounded. The default 45-day repost window held about 120
	// deals in December 2026.
	maxRecentForCondense = 250

	// condenseTimeout bounds the model calls together. Past it the digest posts
	// in the uncondensed format rather than stall the posting path.
	condenseTimeout = 20 * time.Second
)

// Bullet is one line of a condensed digest. DealID cites the queued deal the
// line is about — that deal's stored URL becomes the link — and Text is the
// short offer description ("50% off all books"). Repeats is the id of the
// already-announced deal that this one offers again, or 0 for a new offer; Run
// drops the bullets that repeat one.
type Bullet struct {
	DealID  int64
	Text    string
	Repeats int64
}

// CondensedGroup is one source's bullets.
type CondensedGroup struct {
	Source  string
	Bullets []Bullet
}

// Condenser condenses a batch of queued deals into per-source essentials:
// equivalent rewordings merge into one bullet, products merely carrying an
// umbrella discount drop, and offers equivalent to something in recent
// (already announced) are omitted or carry that deal's id in Bullet.Repeats.
// Implementations must cite only deal ids from queued and must not invent
// prices or dates; Run drops any bullet citing an unknown id.
type Condenser interface {
	Condense(ctx context.Context, queued, recent []store.Deal) ([]CondensedGroup, error)
}

// condenseDeals loads the deals announced within repostAfter, or announced
// before that and seen again since, and runs the condenser over the queued deals
// with them as context, returning sanitized groups. Vendors run one promotion again and again under new names, which the
// title-based dedupe key cannot match, so this comparison is what keeps it from
// being posted every time.
func condenseDeals(ctx context.Context, s *store.Store, c Condenser, queued []store.Deal, repostAfter time.Duration) ([]CondensedGroup, error) {
	cctx, cancel := context.WithTimeout(ctx, condenseTimeout)
	defer cancel()
	recent, err := s.RecentlyPostedDeals(cctx, s.Now().Add(-repostAfter), maxRecentForCondense)
	if err != nil {
		return nil, fmt.Errorf("load recent deals: %w", err)
	}
	groups, err := c.Condense(cctx, queued, recent)
	if err != nil {
		return nil, fmt.Errorf("condense: %w", err)
	}
	return sanitizeGroups(groups, queued, recent), nil
}

// sanitizeGroups enforces the Condenser contract on model output: bullets must
// cite a queued deal, carry text, and not repeat an (id, text) pair already
// emitted. Offending bullets are dropped, as are groups left empty. A repeated
// id with *different* text is allowed — several facets of one promotion can
// legitimately share the umbrella deal's link.
//
// Bullets that repeat a deal in recent are dropped too. A Repeats id that is not
// in recent proves nothing, so that bullet is kept as new.
func sanitizeGroups(groups []CondensedGroup, queued, recent []store.Deal) []CondensedGroup {
	known := make(map[int64]bool, len(queued))
	for _, d := range queued {
		known[d.ID] = true
	}
	announced := make(map[int64]bool, len(recent))
	for _, d := range recent {
		announced[d.ID] = true
	}
	seen := make(map[Bullet]bool)
	var out []CondensedGroup
	for _, g := range groups {
		var bullets []Bullet
		for _, b := range g.Bullets {
			if announced[b.Repeats] {
				continue
			}
			b.Repeats = 0
			b.Text = strings.TrimSpace(b.Text)
			if !known[b.DealID] || b.Text == "" || seen[b] {
				continue
			}
			seen[b] = true
			bullets = append(bullets, b)
		}
		if len(bullets) > 0 {
			out = append(out, CondensedGroup{Source: g.Source, Bullets: bullets})
		}
	}
	return out
}

// countBullets returns the total bullets across groups.
func countBullets(groups []CondensedGroup) int {
	n := 0
	for _, g := range groups {
		n += len(g.Bullets)
	}
	return n
}
