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
	"unicode"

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
The DEALS list holds the deals to condense, one per line: id | source | title | price | ends | description.
Omit any deal that is out of scope under these rules:
` + scopeRules + `
Merge deals that describe the same underlying offer into a single bullet — vendors restate one promotion under many wordings.
Omit a product whose only offer is the discount of a broader promotion in the list applied to it (a book at 50% off when the list also has a 50%-off-everything sale); keep products with a genuinely distinct offer, such as a free item, a deeper discount, or a price that no promotion in the list explains.
Each bullet cites the id of one deal that best represents the offer, and states the offer as a short phrase with the price folded in, e.g. "50% off all books", "liveVideos / liveProjects $10 each", "Free webinar: The Rust Journey". For a bundle, name its subject, e.g. "Python books by O'Reilly, $5–$25". Leave end dates out of the text; they are added to each bullet automatically.
Copy prices and facts only from the list; never invent or embellish. Cite only ids from the list.
Group bullets by the deals' source. Return an empty array when every deal was omitted.
Respond only with the JSON array described by the schema.`

// repeatSystemInstruction covers the second half of condensing: which offers
// were announced before. It is a separate call because one prompt doing both
// jobs made the model drop new books over an announced sale, or keep books that
// a queued sale already covered.
const repeatSystemInstruction = `You check whether software deals that are about to be posted in a Slack digest were already announced there. Vendors run the same promotion again and again under new names, and readers do not want to see it twice.
The NEW list holds the offers to check, one per line: number | vendor | deal title | offer. The ANNOUNCED list holds the offers already posted, newest first, one per line: id | source | title | price | ends | description.
Return one entry for every NEW offer, with its number.
Set kind to "single" for one named book, course or webinar, to "bundle" for a bundle, to "subscription" for a subscription, and to "sale" for a discount on several products, including one limited to a topic or a selection, such as "select DevOps titles".
When kind is "single", set product to the name of that book, course or webinar, without its price or format. Otherwise set product to null.
Set repeats to the id of the ANNOUNCED offer from the same vendor that already covers the NEW offer, or to null when none does.
When kind is "single", only an ANNOUNCED entry for that same product covers it, and only if its price was no higher. A sale never does, whatever its discount: a book titled "Grokking Statistics" at 50% off is new even when 50% off all books was announced.
A bundle is covered only by an ANNOUNCED entry for the same bundle, even if it is worded differently.
When kind is "sale" or "subscription", judge by what is discounted and by how much. A new sale name, holiday, wording, or end date does not make it new, and neither does the earlier sale having ended: "Back-to-School Savings" with 40% off courses and $5 ebooks repeats "Spring Sale" with 40% off courses and $5 ebooks. An announced sale covers the same products, or any selection of them, at the same or a smaller discount: 50% off all books covers 50% off select Python titles, whatever topic, author or format the NEW offer is limited to. When several ANNOUNCED entries cover the parts of a sale between them, it is a repeat too; cite the one that covers the most. A bigger discount, a lower price, or products the earlier sales left out are new.
Cite only ids from the ANNOUNCED list.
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
	repeatConfig   *genai.GenerateContentConfig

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
		repeatConfig:   repeatGenConfig(),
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
							"deal_id": {Type: genai.TypeInteger, Description: "id of the deal this bullet represents"},
							"text":    {Type: genai.TypeString, Description: `short offer phrase with the price folded in, e.g. "50% off all books"`},
						},
						Required: []string{"deal_id", "text"},
					}},
				},
				Required: []string{"source", "bullets"},
			},
		},
	}
}

// repeatGenConfig forces a JSON response with one entry per checked offer.
func repeatGenConfig() *genai.GenerateContentConfig {
	return &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(repeatSystemInstruction, genai.RoleUser),
		ResponseMIMEType:  "application/json",
		ResponseSchema: &genai.Schema{
			Type: genai.TypeArray,
			Items: &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"number":  {Type: genai.TypeInteger, Description: "number of the NEW offer"},
					"kind":    {Type: genai.TypeString, Enum: []string{kindSingle, "sale", "bundle", "subscription"}, Description: "what the NEW offer is"},
					"product": {Type: genai.TypeString, Nullable: genai.Ptr(true), Description: "name of the one book, course or webinar on offer; null for any other kind"},
					"repeats": {Type: genai.TypeInteger, Nullable: genai.Ptr(true), Description: "id of the ANNOUNCED offer that already covers this one; null when the offer is new"},
				},
				// Settling the kind first decides which rule applies. Requiring
				// every field makes the model decide each time.
				PropertyOrdering: []string{"number", "kind", "product", "repeats"},
				Required:         []string{"number", "kind", "product", "repeats"},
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

// Condense implements digest.Condenser. One model call turns the queued deals
// into per-source essential bullets that cite queued deal ids. When anything was
// announced recently, a second call marks the bullets that repeat it. Retry
// behavior matches Extract; the caller (digest.Run) validates the cited ids and
// falls back to the plain digest format on any error.
func (g *Gemini) Condense(ctx context.Context, queued, recent []store.Deal) ([]digest.CondensedGroup, error) {
	text, err := g.generateText(ctx, buildCondensePrompt(queued), g.condenseConfig)
	if err != nil {
		return nil, err
	}
	groups, err := parseCondensed(text)
	if err != nil {
		return nil, err
	}
	if err := g.markRepeats(ctx, groups, queued, recent); err != nil {
		return nil, fmt.Errorf("check repeats: %w", err)
	}
	return groups, nil
}

// markRepeats sets Repeats on the bullets in groups that offer something in
// recent again. A bullet the model says nothing about stays new.
//
// The model tends to call a single book a repeat because a storewide sale was
// announced, so that verdict only counts when the book itself was announced.
func (g *Gemini) markRepeats(ctx context.Context, groups []digest.CondensedGroup, queued, recent []store.Deal) error {
	var bullets []*digest.Bullet
	for i := range groups {
		for j := range groups[i].Bullets {
			bullets = append(bullets, &groups[i].Bullets[j])
		}
	}
	if len(bullets) == 0 || len(recent) == 0 {
		return nil
	}
	text, err := g.generateText(ctx, buildRepeatPrompt(bullets, queued, recent), g.repeatConfig)
	if err != nil {
		return err
	}
	verdicts, err := parseRepeats(text)
	if err != nil {
		return err
	}
	for _, v := range verdicts {
		if v.Number < 1 || v.Number > len(bullets) {
			continue
		}
		if v.Kind == kindSingle && !productAnnounced(v.Product, recent) {
			continue
		}
		bullets[v.Number-1].Repeats = v.Repeats
	}
	return nil
}

// productAnnounced reports whether the title of a deal in recent names product,
// ignoring case and punctuation.
func productAnnounced(product string, recent []store.Deal) bool {
	words := func(s string) string {
		return " " + strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}), " ") + " "
	}
	name := words(product)
	for _, d := range recent {
		if strings.Contains(words(d.Title), name) {
			return true
		}
	}
	return false
}

// buildCondensePrompt lists the queued deals in the line format the condense
// instruction documents.
func buildCondensePrompt(queued []store.Deal) string {
	var b strings.Builder
	b.WriteString("DEALS:\n")
	for _, d := range queued {
		writeDealLine(&b, d)
	}
	return b.String()
}

// buildRepeatPrompt lists the condensed bullets, numbered from 1, and the
// announced deals in the line formats the repeat instruction documents.
func buildRepeatPrompt(bullets []*digest.Bullet, queued, recent []store.Deal) string {
	dealByID := make(map[int64]store.Deal, len(queued))
	for _, d := range queued {
		dealByID[d.ID] = d
	}
	var b strings.Builder
	b.WriteString("NEW:\n")
	for i, bullet := range bullets {
		d := dealByID[bullet.DealID]
		fmt.Fprintf(&b, "%d | %s | %s | %s\n", i+1, oneLine(d.Source), oneLine(d.Title), oneLine(bullet.Text))
	}
	b.WriteString("\nANNOUNCED:\n")
	for _, d := range recent {
		writeDealLine(&b, d)
	}
	return b.String()
}

// oneLine flattens newlines inside a field so one deal is always one line.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func writeDealLine(b *strings.Builder, d store.Deal) {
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
			DealID int64  `json:"deal_id"`
			Text   string `json:"text"`
		} `json:"bullets"`
	}
	if err := json.Unmarshal([]byte(text), &wire); err != nil {
		return nil, fmt.Errorf("parse condensed json: %w", err)
	}
	groups := make([]digest.CondensedGroup, 0, len(wire))
	for _, w := range wire {
		g := digest.CondensedGroup{Source: w.Source}
		for _, b := range w.Bullets {
			g.Bullets = append(g.Bullets, digest.Bullet{DealID: b.DealID, Text: b.Text})
		}
		groups = append(groups, g)
	}
	return groups, nil
}

// kindSingle is the repeatVerdict.Kind of one named book, course or webinar.
const kindSingle = "single"

// repeatVerdict is the model's answer for one checked offer. Product and Repeats
// are empty when the model returned null.
type repeatVerdict struct {
	Number  int    `json:"number"`
	Kind    string `json:"kind"`
	Product string `json:"product"`
	Repeats int64  `json:"repeats"`
}

func parseRepeats(text string) ([]repeatVerdict, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	var verdicts []repeatVerdict
	if err := json.Unmarshal([]byte(text), &verdicts); err != nil {
		return nil, fmt.Errorf("parse repeats json: %w", err)
	}
	return verdicts, nil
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
