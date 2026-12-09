package pages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/audit"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/events"
	"github.com/use-vera/backend/internal/pages/pagesdb"
)

// Addresses the web's own routes use. A page can never take one, or
// vera.tickets/events would stop being the events list.
var reservedSlugs = map[string]bool{
	"about": true, "account": true, "admin": true, "api": true, "auth": true, "blog": true, "checkout": true,
	"contact": true, "developers": true, "download": true, "events": true, "faq": true, "for-organizers": true,
	"help": true, "how-it-works": true, "legal": true, "login": true, "logout": true, "organizer": true, "p": true,
	"press": true, "pricing": true, "privacy": true, "register": true, "resale": true, "search": true,
	"settings": true, "signin": true, "signup": true, "support": true, "terms": true, "tickets": true,
	"vera": true, "www": true, "discover": true, "map": true, "home": true, "people": true, "me": true,
}

var (
	slugPattern  = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	slugJunk     = regexp.MustCompile(`[^a-z0-9\s-]`)
	slugSpaces   = regexp.MustCompile(`[\s-]+`)
	errPageNone  = apierr.New(404, "PAGE_NOT_FOUND", "We couldn't find that page.")
	errNotHost   = apierr.Forbidden("Only the event's organizer can edit its page.")
	errEventGone = apierr.New(404, "EVENT_NOT_FOUND", "We couldn't find that event.")
	errSlugTaken = apierr.Conflict("SLUG_TAKEN", "That address is taken.")
	// Addresses one event may ever take.
	maxSlugsPerEvent = 5
	errSlugLocked    = apierr.Conflict("SLUG_RESERVED", "That address is reserved.")
)

// toSlug turns a name into an address: "Lagos Jazz Night!" becomes "lagos-jazz-night".
func toSlug(value string) string {
	s := slugJunk.ReplaceAllString(strings.ToLower(strings.TrimSpace(value)), "")
	s = strings.Trim(slugSpaces.ReplaceAllString(s, "-"), "-")
	if len(s) > 60 {
		s = strings.TrimRight(s[:60], "-")
	}
	return s
}

func checkSlug(slug string) error {
	switch {
	case !slugPattern.MatchString(slug):
		return apierr.BadRequest("SLUG_INVALID", "Use lowercase letters, numbers and hyphens only.")
	case len(slug) < 3:
		return apierr.BadRequest("SLUG_INVALID", "That address is too short.")
	case reservedSlugs[slug]:
		return errSlugLocked
	}
	return nil
}

type Service struct {
	pool    *pgxpool.Pool
	queries *pagesdb.Queries
	events  *events.Service
}

func NewService(pool *pgxpool.Pool, eventsService *events.Service) *Service {
	return &Service{pool: pool, queries: pagesdb.New(pool), events: eventsService}
}

// Page is what the builder edits.
type Page struct {
	Slug          string     `json:"slug"`
	PreviousSlugs []string   `json:"previousSlugs"`
	Status        string     `json:"status"`
	Theme         Theme      `json:"theme"`
	Blocks        []Block    `json:"blocks"`
	SEO           SEO        `json:"seo"`
	PublishedAt   *time.Time `json:"publishedAt"`
	UpdatedAt     *time.Time `json:"updatedAt"`
}

// Editor is the builder's starting point: the page, or, before there is
// one, a first draft that already says something and a suggested address.
type Editor struct {
	Page          *Page   `json:"page"`
	SuggestedSlug string  `json:"suggestedSlug"`
	StarterBlocks []Block `json:"starterBlocks"`
}

func starterBlocks(name, description, image string) []Block {
	return []Block{
		{ID: "hero", Type: "hero", Props: map[string]any{"headline": name, "ctaLabel": "Get tickets", "imageUrl": image}},
		{ID: "about", Type: "text", Props: map[string]any{"heading": "About this event", "body": description}},
		{ID: "tickets", Type: "tickets", Props: map[string]any{"heading": "Tickets", "layout": "list", "showSoldOut": true, "showRemaining": true}},
		{ID: "venue", Type: "venue", Props: map[string]any{"heading": "Getting there", "showMap": true}},
		{ID: "footer", Type: "footer", Props: map[string]any{}},
	}
}

// load reads an event and its page for its organizer.
func (s *Service) load(ctx context.Context, queries *pagesdb.Queries, organizer auth.Principal, eventID string) (pagesdb.PageForEditorRow, error) {
	row, err := queries.PageForEditor(ctx, eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, errEventGone
	}
	if err != nil {
		return row, err
	}
	if row.OrganizerID != organizer.UserID {
		// A draft event doesn't exist for anyone else; a live one does, but isn't theirs.
		if row.EventStatus == "draft" {
			return row, errEventGone
		}
		return row, errNotHost
	}
	return row, nil
}

func pageOf(row pagesdb.PageForEditorRow) (*Page, error) {
	if row.PageStatus == nil {
		return nil, nil
	}
	page := &Page{Slug: row.Slug, PreviousSlugs: row.PreviousSlugs, Status: *row.PageStatus, PublishedAt: row.PublishedAt, UpdatedAt: row.UpdatedAt, Blocks: []Block{}}
	if page.PreviousSlugs == nil {
		page.PreviousSlugs = []string{}
	}
	if err := decode(row.Theme, &page.Theme); err != nil {
		return nil, fmt.Errorf("pages: reading theme: %w", err)
	}
	if err := decode(row.Blocks, &page.Blocks); err != nil {
		return nil, fmt.Errorf("pages: reading blocks: %w", err)
	}
	if err := decode(row.Seo, &page.SEO); err != nil {
		return nil, fmt.Errorf("pages: reading seo: %w", err)
	}
	return page, nil
}

func (s *Service) Editor(ctx context.Context, organizer auth.Principal, eventID string) (Editor, error) {
	row, err := s.load(ctx, s.queries, organizer, eventID)
	if err != nil {
		return Editor{}, err
	}
	page, err := pageOf(row)
	if err != nil {
		return Editor{}, err
	}
	editor := Editor{Page: page, SuggestedSlug: toSlug(row.Name)}
	if page == nil {
		editor.StarterBlocks = starterBlocks(row.Name, row.Description, row.ImageUrl)
	}
	return editor, nil
}

type SlugCheck struct {
	Slug      string `json:"slug"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// CheckSlug says whether an address can be used for this event's page.
func (s *Service) CheckSlug(ctx context.Context, organizer auth.Principal, eventID, raw string) (SlugCheck, error) {
	if _, err := s.load(ctx, s.queries, organizer, eventID); err != nil {
		return SlugCheck{}, err
	}
	slug := toSlug(raw)
	if err := checkSlug(slug); err != nil {
		return SlugCheck{Slug: slug, Reason: err.Error()}, nil
	}
	owner, err := s.queries.SlugOwner(ctx, slug)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return SlugCheck{Slug: slug, Available: true}, nil
	case err != nil:
		return SlugCheck{}, err
	case owner == eventID:
		return SlugCheck{Slug: slug, Available: true}, nil
	}
	return SlugCheck{Slug: slug, Reason: errSlugTaken.Error()}, nil
}

// SaveInput holds what the builder sends; anything left out is kept.
type SaveInput struct {
	Slug   *string  `json:"slug"`
	Theme  *Theme   `json:"theme"`
	Blocks *[]Block `json:"blocks"`
	SEO    *SEO     `json:"seo"`
}

// Save creates the page or updates it, in one call: a builder saves
// constantly, and the client shouldn't have to track whether a page exists.
// A new address is claimed for good; the old one keeps working.
func (s *Service) Save(ctx context.Context, organizer auth.Principal, eventID string, in SaveInput) (*Page, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	row, err := s.load(ctx, queries, organizer, eventID)
	if err != nil {
		return nil, err
	}
	current, err := pageOf(row)
	if err != nil {
		return nil, err
	}
	if current == nil {
		current = &Page{Blocks: starterBlocks(row.Name, row.Description, row.ImageUrl)}
	}

	slug := current.Slug
	if in.Slug != nil {
		slug = toSlug(*in.Slug)
	}
	if slug == "" {
		slug = toSlug(row.Name)
		if len(slug) < 3 {
			slug = "event-" + eventID[:8]
		}
	}
	if slug != current.Slug {
		if err := checkSlug(slug); err != nil {
			return nil, err
		}
		// Every address an event takes stays its own, so an event may take
		// only a few: one draft can't sit on hundreds of names.
		reused := slices.ContainsFunc(row.PreviousSlugs, func(old string) bool { return strings.EqualFold(old, slug) })
		taken := len(row.PreviousSlugs)
		if current.Slug != "" {
			taken++
		}
		if !reused && taken >= maxSlugsPerEvent {
			return nil, apierr.Conflict("TOO_MANY_ADDRESSES", fmt.Sprintf("An event can use up to %d addresses. Go back to one it has used.", maxSlugsPerEvent))
		}
		owner, err := queries.ClaimSlug(ctx, pagesdb.ClaimSlugParams{Slug: slug, EventID: eventID})
		if err != nil {
			return nil, err
		}
		if owner != eventID {
			return nil, errSlugTaken
		}
	}

	theme, err := mergeTheme(current.Theme, in.Theme)
	if err != nil {
		return nil, err
	}
	seo, err := mergeSEO(current.SEO, in.SEO)
	if err != nil {
		return nil, err
	}
	blocks := current.Blocks
	if in.Blocks != nil {
		if blocks, err = checkBlocks(*in.Blocks); err != nil {
			return nil, err
		}
	}
	if current.Status == "published" && !hasLockedBlocks(blocks) {
		return nil, apierr.BadRequest("BLOCKS_REQUIRED", "A live page needs its tickets and footer sections.")
	}

	themeJSON, _ := json.Marshal(theme)
	blocksJSON, _ := json.Marshal(blocks)
	seoJSON, _ := json.Marshal(seo)
	if _, err := queries.SavePage(ctx, pagesdb.SavePageParams{EventID: eventID, Slug: slug, Theme: themeJSON, Blocks: blocksJSON, Seo: seoJSON}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	editor, err := s.Editor(ctx, organizer, eventID)
	return editor.Page, err
}

// SetStatus publishes a page or takes it down. Publishing needs the
// tickets and footer sections.
func (s *Service) SetStatus(ctx context.Context, organizer auth.Principal, eventID string, publish bool) (*Page, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	queries := s.queries.WithTx(tx)

	row, err := s.load(ctx, queries, organizer, eventID)
	if err != nil {
		return nil, err
	}
	page, err := pageOf(row)
	if err != nil {
		return nil, err
	}
	if page == nil {
		return nil, apierr.New(404, "PAGE_NOT_FOUND", "This event has no page yet.")
	}
	status := "draft"
	if publish {
		if !hasLockedBlocks(page.Blocks) {
			return nil, apierr.BadRequest("BLOCKS_REQUIRED", "Add the tickets and footer sections before publishing.")
		}
		status = "published"
	}
	if _, err := queries.SetPageStatus(ctx, pagesdb.SetPageStatusParams{EventID: eventID, Status: status}); err != nil {
		return nil, err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		ActorID: organizer.UserID, Action: "event.page_" + status, SubjectType: "event", SubjectID: eventID,
		Metadata: map[string]any{"slug": page.Slug},
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	editor, err := s.Editor(ctx, organizer, eventID)
	return editor.Page, err
}

// Public is what vera.tickets/<slug> shows: the page's design and the
// event page for one of its dates.
type Public struct {
	// CanonicalSlug is the page's current address. Redirected is true when
	// it was reached through an old one, so the browser can fix its URL.
	CanonicalSlug string      `json:"canonicalSlug"`
	Redirected    bool        `json:"redirected"`
	Preview       bool        `json:"preview"`
	Theme         Theme       `json:"theme"`
	SEO           SEO         `json:"seo"`
	Blocks        []Block     `json:"blocks"`
	Event         events.Page `json:"event"`
}

// PublicPage loads a page by any address it has had. A page that isn't
// published only shows to its organizer, as a preview.
func (s *Service) PublicPage(ctx context.Context, viewerID, rawSlug, dateID string) (Public, error) {
	slug := toSlug(rawSlug)
	if slug == "" {
		return Public{}, errPageNone
	}
	row, err := s.queries.PublicPage(ctx, slug)
	if errors.Is(err, pgx.ErrNoRows) {
		return Public{}, errPageNone
	}
	if err != nil {
		return Public{}, err
	}
	preview := row.Status != "published"
	if preview && row.OrganizerID != viewerID {
		return Public{}, errPageNone
	}
	public := Public{CanonicalSlug: row.Slug, Redirected: row.Slug != slug, Preview: preview, Blocks: []Block{}}
	if err := decode(row.Theme, &public.Theme); err != nil {
		return Public{}, fmt.Errorf("pages: reading theme: %w", err)
	}
	if err := decode(row.Blocks, &public.Blocks); err != nil {
		return Public{}, fmt.Errorf("pages: reading blocks: %w", err)
	}
	if err := decode(row.Seo, &public.SEO); err != nil {
		return Public{}, fmt.Errorf("pages: reading seo: %w", err)
	}
	// The event's own rules apply: a draft event takes its page down with it.
	public.Event, err = s.events.Page(ctx, viewerID, row.EventID, dateID)
	if err != nil {
		var apiErr *apierr.Error
		if errors.As(err, &apiErr) && apiErr.Status == 404 && apiErr.Code == "EVENT_NOT_FOUND" {
			return Public{}, errPageNone
		}
		return Public{}, err
	}
	return public, nil
}
