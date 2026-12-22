package assistant

import (
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/use-vera/backend/internal/apierr"
)

var (
	apiUnavailable = apierr.New(http.StatusServiceUnavailable, "ASSISTANT_UNAVAILABLE", "Vera can't think right now. Try again in a minute.")
	uuidLike       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// ---- when ----

var whenValues = []string{"now", "tonight", "tomorrow", "weekend", "week", "next_week", "month", "next_month", "all"}

type window struct {
	from, to time.Time
	live     bool
}

const (
	// A night out runs past midnight: "tonight" lasts until 6am.
	nightEndsAt = 6
	yearAhead   = 365 * 24 * time.Hour
)

func dayStart(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// windowFor turns what the model asked for into times in the person's
// zone. Anything it doesn't recognise means "all".
func windowFor(when string, now time.Time, zone *time.Location) window {
	local := now.In(zone)
	today := dayStart(local)
	switch when {
	case "now":
		return window{from: now, to: now.Add(time.Second), live: true}
	case "tonight":
		end := today.Add(nightEndsAt * time.Hour)
		if !end.After(local) {
			end = end.AddDate(0, 0, 1)
		}
		return window{from: now, to: end}
	case "tomorrow":
		return window{from: today.AddDate(0, 0, 1), to: today.AddDate(0, 0, 2).Add(nightEndsAt * time.Hour)}
	case "weekend":
		toFriday := (int(time.Friday) - int(local.Weekday()) + 7) % 7
		switch local.Weekday() {
		case time.Saturday:
			toFriday = -1
		case time.Sunday:
			toFriday = -2
		}
		friday := today.AddDate(0, 0, toFriday)
		return window{from: later(friday, now), to: friday.AddDate(0, 0, 3).Add(nightEndsAt * time.Hour)}
	case "week":
		return window{from: now, to: now.AddDate(0, 0, 7)}
	case "next_week":
		monday := today.AddDate(0, 0, 7-(int(local.Weekday())+6)%7)
		return window{from: monday, to: monday.AddDate(0, 0, 7)}
	case "month":
		return window{from: now, to: now.AddDate(0, 0, 30)}
	case "next_month":
		first := time.Date(local.Year(), local.Month()+1, 1, 0, 0, 0, 0, local.Location())
		return window{from: first, to: first.AddDate(0, 1, 0)}
	default:
		return window{from: now, to: now.Add(yearAhead)}
	}
}

// saidWhen are the plain phrases for a window. Longer ones come first, so
// "next weekend" (which no window covers) isn't read as "next week".
var saidWhen = regexp.MustCompile(`(?i)\b(?:next weekend|(right now|tonight|tomorrow|this weekend|the weekend|this week|next week|next month))\b`)

// whenAsked is the window a question names outright, or "" when it names
// none, or more than one ("not this weekend, next week").
func whenAsked(question string) string {
	said := saidWhen.FindAllStringSubmatch(question, -1)
	if len(said) != 1 {
		return ""
	}
	switch strings.ToLower(said[0][1]) {
	case "right now":
		return "now"
	case "tonight":
		return "tonight"
	case "tomorrow":
		return "tomorrow"
	case "this weekend", "the weekend":
		return "weekend"
	case "this week":
		return "week"
	case "next week":
		return "next_week"
	case "next month":
		return "next_month"
	default:
		return ""
	}
}

// ---- keeping replies grounded ----

var (
	// Notes small models copy from earlier turns: "(Showed: …)", "(Held: …)".
	copiedNote = regexp.MustCompile(`(?i)\s*\((?:showed|shown|held|holding|watching|picks?|saved|booked)\s*:[^)]*\)`)
	mdLink     = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	webAddress = regexp.MustCompile(`(?i)\(?\bhttps?://\S+\)?`)
	// Phone and account numbers, and web addresses without http: hosts
	// write event descriptions, and their words must not become Vera telling
	// people where to send money.
	longNumber = regexp.MustCompile(`\+?\d(?:[\s-]?\d){7,}`)
	bareDomain = regexp.MustCompile(`(?i)\b(?:[a-z0-9-]+\.)+(?:com|ng|net|org|io|co|app|xyz|info|biz|me|link|shop|store|online|site)\b(?:/[\w\-/]*)?`)
	rawID      = regexp.MustCompile(`(?i)\(?\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b\)?`)
	emphasis   = regexp.MustCompile(`\*\*|__`)
	listMarker = regexp.MustCompile(`(?m)^\s*(?:[-*•]|\d+[.)])\s+`)
	spaceDot   = regexp.MustCompile(`[ \t]+([,.])`)
	spaces     = regexp.MustCompile(`[ \t]{2,}`)
	quoted     = regexp.MustCompile(`["“]([^"”]{3,80})["”]`)
	sentence   = regexp.MustCompile(`[^.!?]+[.!?]*\s*`)

	// "I've held…", "I'm watching…", "your tickets are reserved": things she can't do.
	claim = regexp.MustCompile(`(?i)\b(?:i(?:'ve| have)|i(?:'m| am)|i'll|i will|vera has)\s+(?:now\s+|just\s+|already\s+)?` +
		`(?:held|hold|holding|reserved|reserve|booked|book|bought|buy|purchased|saved|set up|watching|added)\b` +
		`|\b(?:tickets?|spots?|seats?)\s+(?:are|is|have been|has been)\s+(?:held|reserved|booked|saved|bought)\b`)
)

// cleanReply leaves plain text: the app shows words and cards, so markdown
// links become their words, and web addresses and ids (which lead nowhere)
// go.
func cleanReply(text string) string {
	text = copiedNote.ReplaceAllString(text, "")
	text = mdLink.ReplaceAllString(text, "$1")
	text = webAddress.ReplaceAllString(text, "")
	text = rawID.ReplaceAllString(text, "")
	text = longNumber.ReplaceAllString(text, "")
	text = bareDomain.ReplaceAllString(text, "")
	text = emphasis.ReplaceAllString(text, "")
	text = listMarker.ReplaceAllString(text, "")
	text = spaceDot.ReplaceAllString(text, "$1")
	text = spaces.ReplaceAllString(text, " ")
	return strings.TrimSpace(text)
}

// asksToFind is a request for events, which needs a search every time.
var asksToFind = regexp.MustCompile(`(?i)\b(?:find|search|look(?:ing)? for|recommend|suggest)\b`)

// withoutList keeps the opening line of a reply that goes on to list events:
// the cards under it already show them, with their real details.
func withoutList(text string) string {
	first, rest, _ := strings.Cut(text, "\n")
	if strings.Count(strings.TrimSpace(rest), "\n") == 0 {
		return text
	}
	first = strings.TrimSpace(first)
	if strings.HasSuffix(first, ":") {
		first = strings.TrimSuffix(first, ":") + "."
	}
	return first
}

func claimsDone(text string) bool { return claim.MatchString(text) }

// withoutClaims drops each sentence that claims something was done.
func withoutClaims(text string) string {
	var kept []string
	for _, s := range sentence.FindAllString(text, -1) {
		if !claimsDone(s) {
			kept = append(kept, strings.TrimSpace(s))
		}
	}
	return strings.TrimSpace(strings.Join(kept, " "))
}

func normalise(name string) string {
	name = strings.NewReplacer("‘", "'", "’", "'", "`", "'", "“", `"`, "”", `"`).Replace(strings.ToLower(name))
	return strings.Join(strings.Fields(name), " ")
}

// sameEvent allows "Prayer Night" for "Prayer Night 22": models drop numbers and suffixes.
func sameEvent(said, known string) bool {
	return said == known || (len(said) >= 5 && strings.Contains(known, said)) || (len(known) >= 5 && strings.Contains(said, known))
}

func quotedNames(text string) []string {
	var names []string
	for _, m := range quoted.FindAllStringSubmatch(text, -1) {
		names = append(names, normalise(m[1]))
	}
	return names
}

// known is every event she may name in this reply: what her tools found
// now, and what she showed in earlier replies (so "what time are those?"
// still gets cards). Keyed by normalised name.
func (t *turn) known() map[string]Pick {
	out := map[string]Pick{}
	for _, past := range t.history {
		for _, pick := range message(past.ID, past.Role, past.Content, past.Picks, past.Inputs, past.CreatedAt).Picks {
			if !t.hidden[pick.EventID] {
				out[normalise(pick.Name)] = pick
			}
		}
	}
	for _, id := range t.order {
		f := t.seen[id]
		out[normalise(f.pick.Name)] = f.pick
	}
	return out
}

// unknownNames are quoted names in a reply that match nothing she found.
func (t *turn) unknownNames(text string) []string {
	known := t.known()
	var unknown []string
	for _, said := range quotedNames(text) {
		match := false
		for name := range known {
			if sameEvent(said, name) {
				match = true
				break
			}
		}
		if !match {
			unknown = append(unknown, said)
		}
	}
	return unknown
}

// cards are the events under a reply: each one the reply names, in the
// order it names them, then the ones she picked, then (if she named and
// picked nothing) the top of what she found.
func (t *turn) cards(reply string) []Pick {
	known := t.known()
	picked := map[string]Pick{}
	for _, p := range t.picks {
		picked[p.EventID] = p
	}
	haystack := normalise(reply)
	saidNames := quotedNames(reply)
	type mention struct {
		at   int
		pick Pick
	}
	var mentions []mention
	for name, pick := range known {
		at := -1
		if len(name) >= 3 {
			at = strings.Index(haystack, name)
		}
		if at < 0 {
			for _, said := range saidNames {
				if sameEvent(said, name) {
					at = strings.Index(haystack, said)
					break
				}
			}
		}
		if at >= 0 {
			mentions = append(mentions, mention{at, pick})
		}
	}
	sort.SliceStable(mentions, func(i, j int) bool { return mentions[i].at < mentions[j].at })

	var cards []Pick
	add := func(p Pick) {
		for _, c := range cards {
			if c.EventID == p.EventID {
				return
			}
		}
		cards = append(cards, p)
	}
	for _, m := range mentions {
		p := m.pick
		if chosen, ok := picked[p.EventID]; ok {
			p = chosen
		} else if f, ok := t.seen[p.EventID]; ok {
			p.Why = t.why(f, "")
		}
		add(t.refresh(p))
	}
	for _, p := range t.picks {
		add(p)
	}
	if len(cards) == 0 {
		for _, id := range t.order {
			if len(cards) == maxPicks {
				break
			}
			f := t.seen[id]
			p := f.pick
			p.Why = t.why(f, "")
			add(p)
		}
	}
	if len(cards) > maxCards {
		cards = cards[:maxCards]
	}
	return cards
}

// refresh marks an earlier card live if its event has started since.
func (t *turn) refresh(p Pick) Pick {
	if !p.StartsAt.After(t.now) && p.EndsAt.After(t.now) && !p.Live {
		p.Live = true
		p.Why = "Live now · ends " + clock(p.EndsAt, t.zone)
	}
	return p
}
