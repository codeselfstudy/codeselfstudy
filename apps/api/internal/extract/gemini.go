package extract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/digest"
	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/mailparse"
	"github.com/codeselfstudy/codeselfstudy/apps/api/internal/store"
)

// maxPromptChars caps the email body sent to Gemini. Deals live at the top of
// newsletters; the rest is unsubscribe/footer sludge that only costs tokens.
const maxPromptChars = 16000

// scopeRules decides which offers belong in the digest. Extraction and
// condensing share it: extraction sometimes has only a link address to judge
// by, so the condenser applies the same rules again once the deal's real title
// is known.
const scopeRules = `A deal is a discounted or time-limited offer whose subject is software or software development: developer tools and software/app licenses, programming and technical books or ebooks, and online courses on software or programming.
Include an offer only when it is about software or software development. Exclude everything else, even when discounted: video games and game bundles, comics, tabletop/RPG material, 3D-printing (STL) files, music, sound and sample libraries, photo and video editing packs, stock photos, fonts and clip art, and books or courses on non-technical topics. Being sold as "software" does not make these qualify.
Making games is software development: include courses, books, tools, code and asset bundles for building games in an engine such as Unity, Unreal or Godot. Games to play are not.
For a bundle that mixes software titles with unrelated ones, include it only if it is primarily about software.`

const systemInstruction = `You extract software deals from newsletter emails for a software developer.
` + scopeRules + `
Return one entry per bundle or offer — never one entry per item inside a bundle.
When one promotion spans several product categories or tiers — a sitewide or storewide sale covering books, subscriptions, and other products — return a single entry describing the whole promotion, not one entry per category or tier. Do not return a separate entry for a product whose only offer is that broader promotion's discount applied to it (a featured book at the sale's own percentage); a product gets its own entry only when its offer is genuinely distinct, such as a free item, a deeper discount, or a price the promotion does not explain. Never return an entry whose offer merely restates a piece of another entry's broader promotion.
Links are printed as numbered placeholders, "[link 3]" or "[link 3: example.com/books/go]" with the link's address. Set link to the number of the placeholder printed next to that offer if one is present.
Some newsletters are made of images, so the only text for an offer may be its link's address, such as "/books/learn-go-by-example-press-books". Then take the title from the words in that address, use only those words, and leave the other fields null. Skip links that lead to a home page, a category listing, a social profile, or account and support pages.
The prompt's Date line is the day the email was sent. When a deadline omits the year, resolve it against that date so the deadline is on or after it: "ends November 27" in an email dated 2026-07-26 means 2026-11-27.
Copy prices, promo codes, and deadlines only from the email's own text; never invent, infer, or embellish them. Leave a field null when the email does not state it.
If the email has no software deals (receipts, shipping notices, account or security alerts, plain content newsletters, or only non-software offers), return an empty array.
Respond only with the JSON array described by the schema.`

const condenseSystemInstruction = `You condense a list of software deals into the essential offers for a Slack digest, grouped by vendor.
The QUEUED list holds the deals to condense, one per line: id | source | title | price | ends | description. The ANNOUNCED list holds the offers already posted, newest first, in the same format.
Work in two steps.

Step 1: choose the offers. Use only the QUEUED list in this step and ignore ANNOUNCED.
Omit any QUEUED entry that is out of scope under these rules:
` + scopeRules + `
Merge queued entries that describe the same underlying offer into a single bullet — vendors restate one promotion under many wordings.
Omit a product when another QUEUED entry is a broader promotion that already gives it the same discount (a book at 50% off while a 50%-off-everything sale is also in QUEUED); keep products with a genuinely distinct offer, such as a free item, a deeper discount, or a price the promotion does not explain. Never omit a product because of a sale in ANNOUNCED.
Every offer that remains gets a bullet.

Step 2: mark the repeats. Vendors run the same promotion again and again under new names, and readers do not want to see it twice. Compare each bullet with the ANNOUNCED offers of the same vendor, and set repeats to the id of the one that already covers it, or to null when none does. Return a repeated offer with repeats set rather than leaving it out; it is dropped before posting.
For one named product, such as a single book, course, bundle or webinar, only an ANNOUNCED entry for that same product covers it. A sale never does, whatever its discount: a book titled "Grokking Statistics" at 50% off is new even when 50% off all books was announced.
For a sale on many products, judge by what is discounted and by how much. A new sale name, holiday, wording, or end date does not make it new, and neither does the earlier sale having ended: "Back-to-School Savings" with 40% off courses and $5 ebooks repeats "Spring Sale" with 40% off courses and $5 ebooks. An announced sale covers the same products, or a selection of them, at the same or a smaller discount: 50% off everything covers 50% off Python titles. A bigger discount, a lower price, or products the earlier sale left out are new. When only part of a sale is new, state just that part and set repeats to null.

Each bullet cites the id of one QUEUED deal that best represents the offer, and states the offer as a short phrase with the price folded in, e.g. "50% off all books", "liveVideos / liveProjects $10 each", "Free webinar: The Rust Journey". For a bundle, name its subject, e.g. "Python books by O'Reilly, $5–$25". Leave end dates out of the text; they are added to each bullet automatically.
Copy prices and facts only from the lists; never invent or embellish. Cite only ids from the QUEUED list in deal_id, and only ids from the ANNOUNCED list in repeats.
Group bullets by the deals' source. Return an empty array when every QUEUED entry was omitted.
Respond only with the JSON array described by the schema.`

const enrichSystemInstruction = `You read the text of one deal's landing page and report two facts about the current offer: when it ends and what it costs.
The Deal line names the offer the page is for. The Date line is the reference day.
Report an end date only when the page states one for the current offer (a sale end, a "price valid until", countdown copy). When it omits the year, resolve it against the Date line so the deadline is on or after that day.
Report a price only when the page states one for the current offer; keep it short and free-form, e.g. "$25" or "pay what you want".
Copy values only from the page's own text; never invent, infer, or embellish them. Set a field null when the page does not state it.
Respond only with the JSON object described by the schema.`

// endsAtDescription asks for the bare day, which is all the digest shows. A time
// or a conversion to UTC can also move "midnight PT" onto the wrong day.
const endsAtDescription = "the end date as stated, as YYYY-MM-DD with no time and no time zone conversion; a missing year resolves against the Date line, never before it"

// defaultRetryDelays is the backoff schedule between attempts (jitter is added).
// With the default MaxAttempts=3 only the first two are used; the third is
// headroom for a higher MaxAttempts (backoff clamps to the last entry).
var defaultRetryDelays = []time.Duration{2 * time.Second, 8 * time.Second, 20 * time.Second}

// Gemini is an Extractor (plus PageEnricher and digest.Condenser) backed by
// the Gemini API.
type Gemini struct {
	client         *genai.Client
	model          string
	genConfig      *genai.GenerateContentConfig
	enrichConfig   *genai.GenerateContentConfig
	condenseConfig *genai.GenerateContentConfig

	// MaxAttempts is the total number of attempts (including the first) on
	// retriable errors. RetryDelays is the base backoff before each retry.
	MaxAttempts int
	RetryDelays []time.Duration
}

// NewGemini builds a Gemini extractor. baseURL overrides the API endpoint (used
// by tests to point at an httptest server); pass "" for the real API.
func NewGemini(ctx context.Context, apiKey, model, baseURL string) (*Gemini, error) {
	cfg := &genai.ClientConfig{APIKey: apiKey, Backend: genai.BackendGeminiAPI}
	if baseURL != "" {
		cfg.HTTPOptions = genai.HTTPOptions{BaseURL: baseURL}
	}
	client, err := genai.NewClient(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("new gemini client: %w", err)
	}
	return &Gemini{
		client:         client,
		model:          model,
		genConfig:      dealGenConfig(),
		enrichConfig:   enrichGenConfig(),
		condenseConfig: condenseGenConfig(),
		MaxAttempts:    3,
		RetryDelays:    defaultRetryDelays,
	}, nil
}

// dealGenConfig forces a JSON response conforming to the deal schema.
func dealGenConfig() *genai.GenerateContentConfig {
	return &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(systemInstruction, genai.RoleUser),
		ResponseMIMEType:  "application/json",
		ResponseSchema: &genai.Schema{
			Type: genai.TypeArray,
			Items: &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"source":      {Type: genai.TypeString, Description: "vendor or newsletter name"},
					"title":       {Type: genai.TypeString},
					"link":        {Type: genai.TypeInteger, Nullable: genai.Ptr(true), Description: "number of the [link N] placeholder printed next to the offer"},
					"price":       {Type: genai.TypeString, Nullable: genai.Ptr(true), Description: `free-form, e.g. "$25 (96% off)", "pay what you want"`},
					"ends_at":     {Type: genai.TypeString, Nullable: genai.Ptr(true), Description: endsAtDescription},
					"description": {Type: genai.TypeString, Nullable: genai.Ptr(true), Description: "one short sentence"},
				},
				Required: []string{"source", "title"},
			},
		},
	}
}

// condenseGenConfig forces a JSON response conforming to the condensed-groups
// schema (see digest.CondensedGroup).
func condenseGenConfig() *genai.GenerateContentConfig {
	return &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(condenseSystemInstruction, genai.RoleUser),
		ResponseMIMEType:  "application/json",
		ResponseSchema: &genai.Schema{
			Type: genai.TypeArray,
			Items: &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"source": {Type: genai.TypeString, Description: "vendor name shared by this group's bullets"},
					"bullets": {Type: genai.TypeArray, Items: &genai.Schema{
						Type: genai.TypeObject,
						Properties: map[string]*genai.Schema{
							"deal_id": {Type: genai.TypeInteger, Description: "id of the QUEUED deal this bullet represents"},
							"text":    {Type: genai.TypeString, Description: `short offer phrase with the price folded in, e.g. "50% off all books"`},
							"repeats": {Type: genai.TypeInteger, Nullable: genai.Ptr(true), Description: "id of the ANNOUNCED offer that already covers this one; null when the offer is new"},
						},
						// Stating the offer first gives the model its own summary to
						// compare. Requiring repeats makes it decide every time.
						PropertyOrdering: []string{"deal_id", "text", "repeats"},
						Required:         []string{"deal_id", "text", "repeats"},
					}},
				},
				Required: []string{"source", "bullets"},
			},
		},
	}
}

// enrichGenConfig forces a JSON object conforming to the Enrichment schema.
func enrichGenConfig() *genai.GenerateContentConfig {
	return &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(enrichSystemInstruction, genai.RoleUser),
		ResponseMIMEType:  "application/json",
		ResponseSchema: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"ends_at": {Type: genai.TypeString, Nullable: genai.Ptr(true), Description: endsAtDescription},
				"price":   {Type: genai.TypeString, Nullable: genai.Ptr(true), Description: `free-form, e.g. "$25", "pay what you want"`},
			},
		},
	}
}

// Extract implements Extractor. It retries retriable errors (HTTP 429 / 5xx and
// network errors) with backoff; a malformed response is not retried.
func (g *Gemini) Extract(ctx context.Context, e mailparse.Email) ([]Deal, error) {
	prompt, links := buildUserPrompt(e)
	text, err := g.generateText(ctx, prompt, g.genConfig)
	if err != nil {
		return nil, err
	}
	return parseDeals(text, links)
}

// EnrichFromPage implements PageEnricher: one model call over the deal page's
// text, returning only what the page states (empty fields otherwise). Retry
// behavior matches Extract.
func (g *Gemini) EnrichFromPage(ctx context.Context, title, pageText string, sentAt *time.Time) (Enrichment, error) {
	text, err := g.generateText(ctx, buildEnrichPrompt(title, pageText, sentAt), g.enrichConfig)
	if err != nil {
		return Enrichment{}, err
	}
	return parseEnrichment(text)
}

// Condense implements digest.Condenser: one model call over the queued deals,
// with the recently-announced ones as suppression context, returning per-source
// essential bullets that cite queued deal ids. Retry behavior matches Extract;
// the caller (digest.Run) validates the cited ids and falls back to the plain
// digest format on any error.
func (g *Gemini) Condense(ctx context.Context, queued, recent []store.Deal) ([]digest.CondensedGroup, error) {
	text, err := g.generateText(ctx, buildCondensePrompt(queued, recent), g.condenseConfig)
	if err != nil {
		return nil, err
	}
	return parseCondensed(text)
}

// buildCondensePrompt lists both deal sets in the line format the condense
// instruction documents. Newlines inside fields are flattened so one deal is
// always one line.
func buildCondensePrompt(queued, recent []store.Deal) string {
	var b strings.Builder
	b.WriteString("QUEUED:\n")
	for _, d := range queued {
		writeDealLine(&b, d)
	}
	b.WriteString("\nANNOUNCED:\n")
	for _, d := range recent {
		writeDealLine(&b, d)
	}
	return b.String()
}

func writeDealLine(b *strings.Builder, d store.Deal) {
	oneLine := func(s string) string {
		return strings.Join(strings.Fields(s), " ")
	}
	fmt.Fprintf(b, "%d | %s | %s | %s | %s | %s\n",
		d.ID, oneLine(d.Source), oneLine(d.Title), oneLine(d.Price), d.EndsAt, oneLine(d.Description))
}

func parseCondensed(text string) ([]digest.CondensedGroup, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	var wire []struct {
		Source  string `json:"source"`
		Bullets []struct {
			DealID  int64  `json:"deal_id"`
			Text    string `json:"text"`
			Repeats int64  `json:"repeats"`
		} `json:"bullets"`
	}
	if err := json.Unmarshal([]byte(text), &wire); err != nil {
		return nil, fmt.Errorf("parse condensed json: %w", err)
	}
	groups := make([]digest.CondensedGroup, 0, len(wire))
	for _, w := range wire {
		g := digest.CondensedGroup{Source: w.Source}
		for _, b := range w.Bullets {
			g.Bullets = append(g.Bullets, digest.Bullet{DealID: b.DealID, Text: b.Text, Repeats: b.Repeats})
		}
		groups = append(groups, g)
	}
	return groups, nil
}

// generateText calls the model with retries on retriable errors (HTTP 429 /
// 5xx and network errors) and returns the raw response text; parsing it is the
// caller's concern, so a malformed response is never retried.
func (g *Gemini) generateText(ctx context.Context, prompt string, cfg *genai.GenerateContentConfig) (string, error) {
	var lastErr error
	for attempt := 0; attempt < g.MaxAttempts; attempt++ {
		if attempt > 0 {
			if err := sleepCtx(ctx, g.backoff(attempt)); err != nil {
				return "", err
			}
		}
		resp, err := g.client.Models.GenerateContent(ctx, g.model, genai.Text(prompt), cfg)
		if err != nil {
			if isRetriable(err) {
				lastErr = err
				continue
			}
			return "", fmt.Errorf("gemini generate: %w", err)
		}
		return resp.Text(), nil
	}
	return "", fmt.Errorf("gemini generate failed after %d attempts: %w", g.MaxAttempts, lastErr)
}

// buildUserPrompt renders the email for the model, with its links shortened to
// numbered placeholders before the length cap applies, and returns the URLs
// those numbers stand for (see shortenLinks).
func buildUserPrompt(e mailparse.Email) (prompt string, links []string) {
	body, links := shortenLinks(e.Text)
	if r := []rune(body); len(r) > maxPromptChars {
		body = string(r[:maxPromptChars])
	}
	// The Date line anchors yearless deadlines (see systemInstruction). Kept in
	// the sender's own zone: that is the calendar the deadline was written
	// against.
	date := ""
	if e.SentAt != nil {
		date = fmt.Sprintf("Date: %s\n", e.SentAt.Format("2006-01-02"))
	}
	return fmt.Sprintf("%sFrom: %s\nSubject: %s\n\n%s", date, e.From, e.Subject, body), links
}

// buildEnrichPrompt mirrors buildUserPrompt for the page-enrichment call: the
// Date line anchors yearless deadlines, the Deal line names the offer, and the
// page text is capped the same way the email body is.
func buildEnrichPrompt(title, pageText string, sentAt *time.Time) string {
	if r := []rune(pageText); len(r) > maxPromptChars {
		pageText = string(r[:maxPromptChars])
	}
	date := ""
	if sentAt != nil {
		date = fmt.Sprintf("Date: %s\n", sentAt.Format("2006-01-02"))
	}
	return fmt.Sprintf("%sDeal: %s\n\n%s", date, title, pageText)
}

func parseEnrichment(text string) (Enrichment, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Enrichment{}, nil
	}
	var en Enrichment
	if err := json.Unmarshal([]byte(text), &en); err != nil {
		return Enrichment{}, fmt.Errorf("parse enrichment json: %w", err)
	}
	return en, nil
}

// parseDeals decodes the model's deal array. Each deal cites its link by
// number; links holds the URLs those numbers stand for, and a number outside
// it leaves the URL empty.
func parseDeals(text string, links []string) ([]Deal, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return []Deal{}, nil
	}
	var wire []struct {
		Deal
		Link int `json:"link"`
	}
	if err := json.Unmarshal([]byte(text), &wire); err != nil {
		return nil, fmt.Errorf("parse deals json: %w", err)
	}
	deals := make([]Deal, 0, len(wire))
	for _, w := range wire {
		d := w.Deal
		d.URL = ""
		if w.Link >= 1 && w.Link <= len(links) {
			d.URL = links[w.Link-1]
		}
		deals = append(deals, d)
	}
	return deals, nil
}

// backoff returns the base delay for the given attempt (1-indexed retry) plus
// jitter of up to a quarter of the base.
func (g *Gemini) backoff(attempt int) time.Duration {
	delays := g.RetryDelays
	if len(delays) == 0 {
		delays = defaultRetryDelays
	}
	idx := attempt - 1
	if idx >= len(delays) {
		idx = len(delays) - 1
	}
	base := delays[idx]
	if base <= 0 {
		return 0
	}
	return base + time.Duration(rand.Int64N(int64(base)/4+1))
}

func isRetriable(err error) bool {
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code == 429 || apiErr.Code >= 500
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
