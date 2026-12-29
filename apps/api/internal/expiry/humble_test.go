package expiry

import (
	"encoding/json"
	"testing"
	"time"
)

// flightScript wraps page data the way Next.js inlines it.
func flightScript(text string) string {
	args, _ := json.Marshal([]any{1, text})
	return "<script>self.__next_f.push(" + string(args) + ")</script>"
}

// bundleData is the bundle record of a real Humble page, cut down to the
// neighbours that matter: an unrelated date before it and data after it.
const bundleData = `f:["$","section",null,{"note":"ends on %endDate","children":["$","$L73",null,{"bundlePage":{` +
	`"slug":"python-books","title":"Humble Tech Book Bundle: Python  by O'Reilly ","headline":"$undefined",` +
	`"keyExpirationDate":"2027-12-28T19:00:00.000Z","endDate":"2027-01-18T19:00:00.000Z",` +
	`"tiers":[{"price":{"amount":15,"currencyCode":"USD"}},{"price":{"amount":5,"currencyCode":"USD"}},{"price":{"amount":25,"currencyCode":"USD"}}]` +
	`},"other":{"endDate":"2030-01-01T00:00:00.000Z"}}]}]`

func TestMineHumbleBundlePage(t *testing.T) {
	want := Result{Title: "Humble Tech Book Bundle: Python by O'Reilly", EndsAt: "2027-01-18", Price: "$5–$25"}

	if got := Mine(page(flightScript(bundleData))); got != want {
		t.Errorf("Mine = %+v, want %+v", got, want)
	}

	// Next.js may split the data across scripts at any point, and mixes in
	// pushes that carry none.
	cut := len(bundleData) / 2
	split := `<script>(self.__next_f=self.__next_f||[]).push([0])</script><script>self.__next_f.push([0]);</script>` +
		flightScript(bundleData[:cut]) + flightScript(bundleData[cut:])
	if got := Mine(page(split)); got != want {
		t.Errorf("Mine(split) = %+v, want %+v", got, want)
	}

	// The bundle's own record beats generic markup on the same page.
	jsonLD := `<script type="application/ld+json">{"priceValidUntil":"2026-08-01","price":"99","priceCurrency":"USD"}</script>`
	if got := Mine(page(jsonLD + flightScript(bundleData))); got != want {
		t.Errorf("Mine(with JSON-LD) = %+v, want %+v", got, want)
	}
}

func TestMineHumbleUnusableData(t *testing.T) {
	cases := []struct {
		name, data string
		want       Result
	}{
		{"listing page has no bundle", `{"tiles":[{"endDate":"2026-12-29T19:00:00.000Z"}]}`, Result{}},
		{"bundle is a reference", `{"bundlePage":"$f:props:bundle"}`, Result{}},
		{"title is a reference", `{"bundlePage":{"title":"$undefined","endDate":"2027-01-18T19:00:00.000Z"}}`, Result{}},
		{"data cut off mid-object", bundleData[:len(bundleData)/2], Result{}},
		{
			"missing date and tiers leave those fields empty",
			`{"bundlePage":{"title":"T","endDate":"$undefined","tiers":"$f:tiers"}}`,
			Result{Title: "T"},
		},
		{
			"one tier renders as one price",
			`{"bundlePage":{"title":"T","tiers":[{"price":{"amount":12.5,"currencyCode":"EUR"}},{"price":"$undefined"}]}}`,
			Result{Title: "T", Price: "€12.50"},
		},
		{
			"a reference is skipped for a later full record",
			`{"bundlePage":"$f:props"},{"bundlePage":{"title":"T"}}`,
			Result{Title: "T"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Mine(page(flightScript(tc.data))); got != tc.want {
				t.Errorf("Mine = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestHumbleBundleURL(t *testing.T) {
	const canonical = "https://www.humblebundle.com/books/python-books"
	cases := []struct{ in, want string }{
		{canonical, canonical},
		{"http://humblebundle.com/books/python-books/?hmb_source=x#top", canonical},
		{"https://www.humblebundle.com/software/unity-tools", "https://www.humblebundle.com/software/unity-tools"},
		{"https://www.humblebundle.com/books", ""},
		{"https://www.humblebundle.com/store/some-game", ""},
		{"https://www.humblebundle.com/books/a/b", ""},
		{"https://promo.humblebundle.com/books/python-books", ""},
		{"https://humblebundle.com.evil.example/books/python-books", ""},
		{"ftp://www.humblebundle.com/books/python-books", ""},
		{"", ""},
	}
	for _, tc := range cases {
		got, ok := HumbleBundleURL(tc.in)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("HumbleBundleURL(%q) = %q, %v; want %q", tc.in, got, ok, tc.want)
		}
	}
}

func TestExpired(t *testing.T) {
	// 05:00 UTC on the 29th is still the evening of the 28th for the vendors.
	evening := time.Date(2026, 12, 29, 5, 0, 0, 0, time.UTC)
	morning := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name, in string
		now      time.Time
		want     bool
	}{
		{"last day still running on the Pacific coast", "2026-12-28", evening, false},
		{"over once that day ends there", "2026-12-28", morning, true},
		{"future", "2027-01-18", morning, false},
		{"empty never expires", "", morning, false},
		{"unparseable never expires", "while supplies last", morning, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Expired(tc.in, tc.now); got != tc.want {
				t.Errorf("Expired(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
	if got := Today(evening); got != "2026-12-28" {
		t.Errorf("Today = %q, want 2026-12-28", got)
	}
}
