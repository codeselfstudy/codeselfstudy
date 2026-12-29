package expiry

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// Humble Bundle's pages carry no schema.org data. They are built with Next.js,
// which ships the page's data as JSON text inside inline scripts of the form
//
//	self.__next_f.push([1,"…"])
//
// A single bundle's page has a "bundlePage" object in that text holding the
// exact title, end date and price tiers. Listing pages, and the pages of
// bundles that have ended, have none.
const (
	flightPrefix  = "self.__next_f.push("
	flightSuffix  = ")"
	bundlePageKey = `"bundlePage":`

	// maxBundleRecords bounds how many bundlePage objects are tried. A real
	// page has one. Each failed try can scan the rest of the page, so an
	// unbounded loop over a page stuffed with broken records would take
	// quadratic time.
	maxBundleRecords = 3
)

// MineHumbleBundle reads the full record of a Humble bundle from its page:
// title, end date and price. pageURL is the address the page was served from.
// Anything but a Humble bundle page yields an empty Result, so another site
// cannot pass its own data off as Humble's.
func MineHumbleBundle(pageURL string, page []byte) Result {
	if _, ok := HumbleBundleURL(pageURL); !ok {
		return Result{}
	}
	doc, err := html.Parse(bytes.NewReader(page))
	if err != nil {
		return Result{}
	}
	var flight strings.Builder
	for n := range doc.Descendants() {
		if n.Type == html.ElementNode && n.Data == "script" && n.FirstChild != nil {
			flight.WriteString(flightText(n.FirstChild.Data))
		}
	}
	return bundleRecord(flight.String())
}

// flightText returns the page-data text one Next.js inline script carries, or
// "" when the script is something else.
func flightText(script string) string {
	script = strings.TrimSuffix(strings.TrimSpace(script), ";")
	args, ok := strings.CutPrefix(script, flightPrefix)
	if !ok {
		return ""
	}
	args, ok = strings.CutSuffix(args, flightSuffix)
	if !ok {
		return ""
	}
	var parts []any
	if err := json.Unmarshal([]byte(args), &parts); err != nil || len(parts) < 2 {
		return ""
	}
	text, _ := parts[1].(string)
	return text
}

// bundleRecord reads the bundle described by a Humble bundle page's data text.
// The Result is empty (no Title) when the text describes no single bundle.
func bundleRecord(flight string) Result {
	for tries := 0; tries < maxBundleRecords; {
		_, after, ok := strings.Cut(flight, bundlePageKey)
		if !ok {
			return Result{}
		}
		flight = after
		if !strings.HasPrefix(after, "{") {
			continue // a reference to a record elsewhere, or null
		}
		tries++

		// Decode stops at the end of the object, so the rest of the page data
		// does not matter. Any field can instead be a "$…" string pointing
		// elsewhere in the data, so none is assumed to have its usual type.
		var bundle map[string]any
		if err := json.NewDecoder(strings.NewReader(after)).Decode(&bundle); err != nil {
			continue
		}
		title, _ := bundle["title"].(string)
		title = strings.Join(strings.Fields(title), " ")
		if title == "" || strings.HasPrefix(title, "$") {
			continue
		}
		endDate, _ := bundle["endDate"].(string)
		return Result{
			Title:  title,
			EndsAt: normalizeDate(endDate),
			Price:  tierPrice(bundle["tiers"]),
		}
	}
	return Result{}
}

// tierPrice renders a bundle's price tiers as "$5–$25": the cheapest tier up to
// the one that unlocks everything. A single tier renders as one price.
func tierPrice(tiers any) string {
	list, _ := tiers.([]any)
	var low, high float64
	var currency any
	for _, t := range list {
		tier, _ := t.(map[string]any)
		price, _ := tier["price"].(map[string]any)
		amount, _ := price["amount"].(float64)
		if amount <= 0 {
			continue
		}
		if low == 0 || amount < low {
			low = amount
		}
		if amount > high {
			high = amount
		}
		currency = price["currencyCode"]
	}
	from, to := renderPrice(low, currency, false), renderPrice(high, currency, false)
	if from == to {
		return from
	}
	return from + "–" + to
}

// humbleSections are the first path segments under which Humble publishes
// single-bundle pages, as in /books/<slug>.
var humbleSections = map[string]bool{"books": true, "software": true, "games": true}

// HumbleBundleURL reports whether raw is the page of one Humble bundle, and if
// so returns it in canonical form (no query, fragment or trailing slash). Every
// email about a bundle links to the same address, however its title is worded,
// so the canonical URL identifies the bundle.
func HumbleBundleURL(raw string) (canonical string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	if host := strings.ToLower(u.Hostname()); host != "humblebundle.com" && host != "www.humblebundle.com" {
		return "", false
	}
	section, slug, _ := strings.Cut(strings.Trim(u.Path, "/"), "/")
	if !humbleSections[section] || slug == "" || strings.Contains(slug, "/") {
		return "", false
	}
	return "https://www.humblebundle.com/" + section + "/" + url.PathEscape(slug), true
}
