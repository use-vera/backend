// Package pages is an event's own landing page: a theme and a list of
// blocks the organizer arranges on the web, served at vera.tickets/<slug>.
package pages

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/use-vera/backend/internal/apierr"
)

// Every block's props are checked field by field. The first backend stored
// whatever arrived, so a page could carry any URL or any amount of text into
// every visitor's browser; here an unknown field, a too-long string or an
// image off Vera's host is refused.

type kind int

const (
	kindText kind = iota
	kindBool
	kindInt
	kindImage
	kindToken
	kindItems
)

type field struct {
	kind     kind
	max      int              // text: characters; int: largest; items: how many
	min      int              // int: smallest
	children map[string]field // items: each item's fields
}

func text(max int) field { return field{kind: kindText, max: max} }
func boolean() field     { return field{kind: kindBool} }
func image() field       { return field{kind: kindImage} }
func token() field       { return field{kind: kindToken} }
func number(min, max int) field {
	return field{kind: kindInt, min: min, max: max}
}
func items(max int, children map[string]field) field {
	return field{kind: kindItems, max: max, children: children}
}

const headingLen = 120

// The blocks the web renders, and what each may carry. Bound blocks (tickets,
// venue, countdown, progress, phase, organizer, reviews, resale) read the
// event itself, so their props are presentation only.
var blockSpecs = map[string]map[string]field{
	"hero":      {"eyebrow": text(60), "headline": text(140), "body": text(600), "ctaLabel": text(40), "imageUrl": image()},
	"text":      {"heading": text(headingLen), "body": text(5000)},
	"lineup":    {"heading": text(headingLen), "items": items(40, map[string]field{"name": text(80), "time": text(40), "imageUrl": image()})},
	"faq":       {"heading": text(headingLen), "items": items(30, map[string]field{"question": text(200), "answer": text(1500)})},
	"sponsors":  {"heading": text(headingLen), "items": items(30, map[string]field{"name": text(80), "imageUrl": image()})},
	"tickets":   {"heading": text(headingLen), "layout": token(), "showSoldOut": boolean(), "showRemaining": boolean()},
	"venue":     {"heading": text(headingLen), "showMap": boolean()},
	"countdown": {"heading": text(headingLen), "showDate": boolean()},
	"progress":  {"heading": text(headingLen), "style": token(), "showCount": boolean()},
	"phase":     {},
	"organizer": {"heading": text(headingLen), "body": text(600)},
	"reviews":   {"heading": text(headingLen), "limit": number(1, 6)},
	"resale":    {"heading": text(headingLen)},
	"footer":    {},
}

// Sections a published page can't do without: one sells, one carries the terms.
var lockedBlocks = []string{"tickets", "footer"}

const maxBlocks = 40

var (
	blockID   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
	tokenLike = regexp.MustCompile(`^[a-z]{1,20}$`)
	hexColour = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
)

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

// Block is one section of a page.
type Block struct {
	ID    string         `json:"id"`
	Type  string         `json:"type"`
	Props map[string]any `json:"props"`
}

// isVeraImage allows only pictures uploaded through Vera.
func isVeraImage(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Scheme == "https" && parsed.Host == "res.cloudinary.com" && len(raw) <= 600
}

func checkValue(path string, spec field, value any) (any, error) {
	switch spec.kind {
	case kindText, kindImage, kindToken:
		s, ok := value.(string)
		if !ok {
			return nil, invalid(path, "That should be text.")
		}
		s = strings.TrimSpace(s)
		if strings.ContainsRune(s, 0) {
			return nil, invalid(path, "That contains a character we can't store.")
		}
		switch spec.kind {
		case kindText:
			if utf8.RuneCountInString(s) > spec.max {
				return nil, invalid(path, fmt.Sprintf("Keep this to %d characters.", spec.max))
			}
		case kindImage:
			if s != "" && !isVeraImage(s) {
				return nil, invalid(path, "Upload pictures through Vera.")
			}
		case kindToken:
			if !tokenLike.MatchString(s) {
				return nil, invalid(path, "That option isn't one we know.")
			}
		}
		return s, nil
	case kindBool:
		b, ok := value.(bool)
		if !ok {
			return nil, invalid(path, "That should be true or false.")
		}
		return b, nil
	case kindInt:
		n, ok := value.(float64)
		if !ok || n != float64(int(n)) || int(n) < spec.min || int(n) > spec.max {
			return nil, invalid(path, fmt.Sprintf("Pick a whole number from %d to %d.", spec.min, spec.max))
		}
		return int(n), nil
	case kindItems:
		list, ok := value.([]any)
		if !ok {
			return nil, invalid(path, "That should be a list.")
		}
		if len(list) > spec.max {
			return nil, invalid(path, fmt.Sprintf("Up to %d of these.", spec.max))
		}
		out := make([]any, 0, len(list))
		for i, item := range list {
			props, ok := item.(map[string]any)
			if !ok {
				return nil, invalid(path, "Each entry should be an object.")
			}
			cleaned, err := checkProps(fmt.Sprintf("%s[%d]", path, i), spec.children, props)
			if err != nil {
				return nil, err
			}
			out = append(out, cleaned)
		}
		return out, nil
	}
	return nil, invalid(path, "That isn't allowed.")
}

func checkProps(path string, spec map[string]field, props map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(props))
	for key, value := range props {
		fieldSpec, known := spec[key]
		if !known {
			return nil, invalid(path+"."+key, "That section doesn't have a "+key+".")
		}
		if value == nil {
			continue
		}
		cleaned, err := checkValue(path+"."+key, fieldSpec, value)
		if err != nil {
			return nil, err
		}
		out[key] = cleaned
	}
	return out, nil
}

// checkBlocks validates a whole page's blocks and returns them cleaned.
func checkBlocks(raw []Block) ([]Block, error) {
	if len(raw) > maxBlocks {
		return nil, invalid("blocks", "A page can have up to 40 sections.")
	}
	ids := map[string]bool{}
	out := make([]Block, 0, len(raw))
	for i, block := range raw {
		path := fmt.Sprintf("blocks[%d]", i)
		if !blockID.MatchString(block.ID) || ids[block.ID] {
			return nil, invalid(path+".id", "Each section needs its own short id.")
		}
		ids[block.ID] = true
		spec, known := blockSpecs[block.Type]
		if !known {
			return nil, invalid(path+".type", "That kind of section doesn't exist.")
		}
		props, err := checkProps(path+".props", spec, block.Props)
		if err != nil {
			return nil, err
		}
		out = append(out, Block{ID: block.ID, Type: block.Type, Props: props})
	}
	return out, nil
}

func hasLockedBlocks(blocks []Block) bool {
	for _, required := range lockedBlocks {
		found := false
		for _, block := range blocks {
			if block.Type == required {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// ---- theme and SEO ----

type Theme struct {
	Preset string `json:"preset"`
	Accent string `json:"accent,omitempty"`
	Font   string `json:"font,omitempty"`
}

var (
	presets = map[string]bool{"paper": true, "midnight": true, "ink": true, "sun": true, "noir": true, "forest": true,
		"plum": true, "ocean": true, "bloom": true, "slate": true, "sand": true, "mint": true}
	fonts = map[string]bool{"gilroy": true, "editorial": true, "poster": true, "brutal": true, "soft": true, "club": true,
		"modern": true, "classic": true, "condensed": true, "quirky": true, "statement": true, "humanist": true}
	// Fonts from before they became pairings, renamed on the way in.
	legacyFonts = map[string]string{"serif": "classic", "grotesk": "modern"}
)

// mergeTheme applies the fields sent over the current theme.
func mergeTheme(current Theme, in *Theme) (Theme, error) {
	if current.Preset == "" {
		current.Preset = "paper"
	}
	if current.Font == "" {
		current.Font = "gilroy"
	}
	if in == nil {
		return current, nil
	}
	if in.Preset != "" {
		if !presets[in.Preset] {
			return Theme{}, invalid("theme.preset", "That theme doesn't exist.")
		}
		current.Preset = in.Preset
	}
	if in.Accent != "" {
		if !hexColour.MatchString(in.Accent) {
			return Theme{}, invalid("theme.accent", "Send the accent as a colour like #FF5A1F.")
		}
		current.Accent = in.Accent
	}
	if in.Font != "" {
		font := in.Font
		if renamed, ok := legacyFonts[font]; ok {
			font = renamed
		}
		if !fonts[font] {
			return Theme{}, invalid("theme.font", "That type pairing doesn't exist.")
		}
		current.Font = font
	}
	return current, nil
}

type SEO struct {
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
	ImageURL    *string `json:"imageUrl,omitempty"`
	Indexable   *bool   `json:"indexable,omitempty"`
}

func mergeSEO(current SEO, in *SEO) (SEO, error) {
	if in == nil {
		return current, nil
	}
	check := func(name string, value *string, max int) (*string, error) {
		if value == nil {
			return nil, nil
		}
		v := strings.TrimSpace(*value)
		if utf8.RuneCountInString(v) > max || strings.ContainsRune(v, 0) {
			return nil, invalid("seo."+name, fmt.Sprintf("Keep this to %d characters.", max))
		}
		return &v, nil
	}
	var err error
	var title, description *string
	if title, err = check("title", in.Title, 120); err != nil {
		return SEO{}, err
	}
	if description, err = check("description", in.Description, 300); err != nil {
		return SEO{}, err
	}
	if title != nil {
		current.Title = title
	}
	if description != nil {
		current.Description = description
	}
	if in.ImageURL != nil {
		image := strings.TrimSpace(*in.ImageURL)
		if image != "" && !isVeraImage(image) {
			return SEO{}, invalid("seo.imageUrl", "Upload pictures through Vera.")
		}
		current.ImageURL = &image
	}
	if in.Indexable != nil {
		current.Indexable = in.Indexable
	}
	return current, nil
}

func decode[T any](raw []byte, out *T) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}
