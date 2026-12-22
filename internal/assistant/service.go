// Package assistant is Vera, the in-app planner. She finds events, answers
// questions about them and shows them as cards. She only reads: she never
// buys, holds or watches anything, and her replies are checked before
// anyone sees them, so she can't name an event that doesn't exist or claim
// to have done something she can't.
package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/assistant/assistantdb"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/cursor"
)

const (
	maxQuestion = 1000
	maxReply    = 1500
	maxBusy     = 60
	// The last few lines of the conversation go to the model with each question.
	historyForModel = 10
	// Model calls per reply: enough to search, look closer and answer.
	maxRounds = 5
	// Database reads her tools may make per reply. With taking the message,
	// reading the history and saving the reply, a question stays within the
	// eight queries a write may use.
	maxToolReads = 4
	// Search near the person within this distance.
	nearRadiusM = 50000
	// The longest a reply may take, all model calls included.
	replyBudget = 80 * time.Second
)

var lagos = mustZone("Africa/Lagos")

func mustZone(name string) *time.Location {
	zone, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return zone
}

type Service struct {
	pool       *pgxpool.Pool
	queries    *assistantdb.Queries
	model      Model
	weather    *Weather
	dailyLimit int
	now        func() time.Time
}

// NewService needs a model; weather may be nil.
func NewService(pool *pgxpool.Pool, model Model, weather *Weather, dailyLimit int) *Service {
	return &Service{pool: pool, queries: assistantdb.New(pool), model: model, weather: weather, dailyLimit: dailyLimit, now: time.Now}
}

// SetClock is for tests.
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// lagosDay is the date the daily limit counts in.
func lagosDay(now time.Time) time.Time {
	local := now.In(lagos)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
}

// weekStart is Monday 00:00 in Lagos: where "this week's" spending starts.
func weekStart(now time.Time) time.Time {
	local := now.In(lagos)
	sinceMonday := (int(local.Weekday()) + 6) % 7
	return time.Date(local.Year(), local.Month(), local.Day()-sinceMonday, 0, 0, 0, 0, lagos)
}

// ---- settings ----

// Sees is what she may use, one switch per row of "what Vera can see".
type Sees struct {
	Location  bool `json:"location"`
	Weather   bool `json:"weather"`
	Following bool `json:"following"`
	Calendar  bool `json:"calendar"`
	Budget    bool `json:"budget"`
}

type Usage struct {
	Used      int `json:"used"`
	Limit     int `json:"limit"`
	Remaining int `json:"remaining"`
	// Unlimited people have no daily limit; ignore Limit and Remaining.
	Unlimited bool `json:"unlimited"`
}

type Settings struct {
	Enabled          bool   `json:"enabled"`
	Sees             Sees   `json:"sees"`
	WeeklyBudgetKobo *int64 `json:"weeklyBudgetKobo"`
	Usage            Usage  `json:"usage"`
}

func (s *Service) usage(used int, unlimited bool) Usage {
	return Usage{Used: used, Limit: s.dailyLimit, Remaining: max(0, s.dailyLimit-used), Unlimited: unlimited}
}

var errNoUser = apierr.Unauthorized("Sign in to continue.")

func (s *Service) Settings(ctx context.Context, viewer auth.Principal) (Settings, error) {
	row, err := s.queries.AssistantSettings(ctx, assistantdb.AssistantSettingsParams{Day: lagosDay(s.now()), UserID: viewer.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Settings{}, errNoUser
	}
	if err != nil {
		return Settings{}, err
	}
	return Settings{
		Enabled:          row.Enabled,
		Sees:             Sees{Location: row.SeesLocation, Weather: row.SeesWeather, Following: row.SeesFollowing, Calendar: row.SeesCalendar, Budget: row.SeesBudget},
		WeeklyBudgetKobo: row.WeeklyBudgetKobo, Usage: s.usage(int(row.UsedToday), row.Unlimited),
	}, nil
}

// SettingsPatch changes only what's set. Budget changes the weekly budget
// when SetBudget is true; a nil budget then clears it.
type SettingsPatch struct {
	Enabled                                        *bool
	Location, Weather, Following, Calendar, Budget *bool
	SetBudget                                      bool
	WeeklyBudgetKobo                               *int64
}

const maxWeeklyBudgetKobo = 100_000_000_000

func (s *Service) UpdateSettings(ctx context.Context, viewer auth.Principal, patch SettingsPatch) (Settings, error) {
	if patch.SetBudget && patch.WeeklyBudgetKobo != nil {
		if b := *patch.WeeklyBudgetKobo; b < 0 || b > maxWeeklyBudgetKobo || b%100 != 0 {
			return Settings{}, invalid("weeklyBudgetKobo", "Set a budget in whole naira, up to ₦1,000,000,000.")
		}
	}
	row, err := s.queries.UpdateAssistantSettings(ctx, assistantdb.UpdateAssistantSettingsParams{
		Enabled: patch.Enabled, SeesLocation: patch.Location, SeesWeather: patch.Weather, SeesFollowing: patch.Following,
		SeesCalendar: patch.Calendar, SeesBudget: patch.Budget, SetBudget: patch.SetBudget, WeeklyBudgetKobo: patch.WeeklyBudgetKobo,
		UserID: viewer.UserID, Day: lagosDay(s.now()),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Settings{}, errNoUser
	}
	if err != nil {
		return Settings{}, err
	}
	return Settings{
		Enabled:          row.Enabled,
		Sees:             Sees{Location: row.SeesLocation, Weather: row.SeesWeather, Following: row.SeesFollowing, Calendar: row.SeesCalendar, Budget: row.SeesBudget},
		WeeklyBudgetKobo: row.WeeklyBudgetKobo, Usage: s.usage(int(row.UsedToday), row.Unlimited),
	}, nil
}

// ---- the conversation ----

// Pick is an event card under a reply, as it was when she gave it.
type Pick struct {
	EventID             string    `json:"eventId"`
	DateID              string    `json:"dateId"`
	Name                string    `json:"name"`
	ImageURL            string    `json:"imageUrl"`
	StartsAt            time.Time `json:"startsAt"`
	EndsAt              time.Time `json:"endsAt"`
	Live                bool      `json:"live"`
	Place               string    `json:"place"`
	IsPaid              bool      `json:"isPaid"`
	PriceFromKobo       int64     `json:"priceFromKobo"`
	Why                 string    `json:"why"`
	ClashesWithCalendar bool      `json:"clashesWithCalendar"`
}

type Message struct {
	ID        string    `json:"id"`
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	Picks     []Pick    `json:"picks"`
	Inputs    []string  `json:"inputs"`
	CreatedAt time.Time `json:"createdAt"`
}

func message(id, role, content string, picksJSON []byte, inputs []string, at time.Time) Message {
	m := Message{ID: id, Role: role, Content: content, Picks: []Pick{}, Inputs: inputs, CreatedAt: at}
	_ = json.Unmarshal(picksJSON, &m.Picks) // written by us; a bad row shows no cards rather than failing the list
	if m.Picks == nil {
		m.Picks = []Pick{}
	}
	if m.Inputs == nil {
		m.Inputs = []string{}
	}
	return m
}

type MessagePage struct {
	Items      []Message `json:"items"`
	NextCursor *string   `json:"nextCursor"`
}

// Messages lists the conversation, newest first. One query.
func (s *Service) Messages(ctx context.Context, viewer auth.Principal, rawCursor string, limit int32) (MessagePage, error) {
	beforeAt, beforeID, err := cursor.Decode(rawCursor)
	if err != nil {
		return MessagePage{}, err
	}
	rows, err := s.queries.AssistantMessagesPage(ctx, assistantdb.AssistantMessagesPageParams{
		UserID: viewer.UserID, BeforeAt: beforeAt, BeforeID: beforeID, RowLimit: limit + 1,
	})
	if err != nil {
		return MessagePage{}, err
	}
	page := MessagePage{Items: []Message{}}
	for i, row := range rows {
		if i == int(limit) {
			next := cursor.Encode(rows[i-1].CreatedAt, rows[i-1].ID)
			page.NextCursor = &next
			break
		}
		page.Items = append(page.Items, message(row.ID, row.Role, row.Content, row.Picks, row.Inputs, row.CreatedAt))
	}
	return page, nil
}

func (s *Service) Clear(ctx context.Context, viewer auth.Principal) error {
	return s.queries.ClearAssistantMessages(ctx, viewer.UserID)
}

// Point is where the person is, roughly. Only used when they allow it.
type Point struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// Span is a busy time from the person's calendar. Only the times: the phone
// never sends what the appointment is, and they're never stored.
type Span struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

type Question struct {
	Text     string
	Location *Point
	Busy     []Span
	Zone     *time.Location
}

type Answer struct {
	UserMessage Message `json:"userMessage"`
	Message     Message `json:"message"`
	Usage       Usage   `json:"usage"`
}

func invalid(field, message string) error {
	return apierr.BadRequest("VALIDATION_FAILED", message).WithDetails(map[string]string{"field": field})
}

func (q *Question) validate() error {
	q.Text = strings.TrimSpace(q.Text)
	if q.Text == "" || utf8.RuneCountInString(q.Text) > maxQuestion {
		return invalid("text", fmt.Sprintf("Ask in 1 to %d characters.", maxQuestion))
	}
	if q.Location != nil && (q.Location.Latitude < -90 || q.Location.Latitude > 90 || q.Location.Longitude < -180 || q.Location.Longitude > 180) {
		return invalid("location", "That location isn't a real place.")
	}
	if len(q.Busy) > maxBusy {
		return invalid("busy", fmt.Sprintf("Send at most %d busy times.", maxBusy))
	}
	for _, span := range q.Busy {
		if !span.End.After(span.Start) {
			return invalid("busy", "Each busy time must end after it starts.")
		}
	}
	if q.Zone == nil {
		q.Zone = lagos
	}
	return nil
}

// Ask answers one question. It takes one message from today's allowance
// first, and gives it back if no answer comes.
func (s *Service) Ask(ctx context.Context, viewer auth.Principal, q Question) (answer Answer, err error) {
	if err := q.validate(); err != nil {
		return Answer{}, err
	}
	now := s.now()
	day := lagosDay(now)
	claimed, err := s.queries.ClaimAssistantMessage(ctx, assistantdb.ClaimAssistantMessageParams{
		Day: day, UserID: viewer.UserID, DailyLimit: int32(s.dailyLimit), WeekStart: weekStart(now), // #nosec G115 -- config caps it
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Answer{}, s.whyNot(ctx, viewer)
	}
	if err != nil {
		return Answer{}, err
	}
	// Give the message back only when the model never answered: once it has
	// worked on the question (or the asker hung up), it has cost what a
	// message costs, so dropping the connection can't make questions free.
	answered := 0
	asked := ctx
	defer func() {
		if err != nil && answered == 0 && asked.Err() == nil {
			_ = s.queries.ReleaseAssistantMessage(context.WithoutCancel(asked), assistantdb.ReleaseAssistantMessageParams{UserID: viewer.UserID, Day: day})
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, replyBudget)
	defer cancel()

	history, err := s.queries.AssistantMessagesPage(ctx, assistantdb.AssistantMessagesPageParams{UserID: viewer.UserID, RowLimit: historyForModel})
	if err != nil {
		return Answer{}, err
	}
	// Oldest first, for the model.
	for i, j := 0, len(history)-1; i < j; i, j = i+1, j-1 {
		history[i], history[j] = history[j], history[i]
	}
	hidden, err := s.hiddenEvents(ctx, viewer, history)
	if err != nil {
		return Answer{}, err
	}

	t := &turn{
		service: s, viewer: viewer, now: now, zone: q.Zone, city: claimed.City,
		useFollowing: claimed.SeesFollowing, seen: map[string]*found{}, history: history, hidden: hidden, answered: &answered,
	}
	if claimed.SeesLocation && q.Location != nil {
		t.near = q.Location
	}
	if claimed.SeesCalendar {
		t.busy = q.Busy
	}
	contextLines, inputs := t.context(ctx, claimed)

	reply, picks, err := t.run(ctx, q.Text, contextLines)
	if err != nil {
		return Answer{}, err
	}
	if t.awayFromEvents {
		inputs = t.elsewhere(inputs)
	}
	if picks == nil {
		picks = []Pick{}
	}
	picksJSON, err := json.Marshal(picks)
	if err != nil {
		return Answer{}, err
	}
	rows, err := s.queries.SaveAssistantExchange(ctx, assistantdb.SaveAssistantExchangeParams{
		UserID: viewer.UserID, Question: q.Text, AskedAt: now, Reply: reply, Picks: picksJSON, Inputs: inputs,
	})
	if err != nil {
		return Answer{}, err
	}
	for _, row := range rows {
		m := message(row.ID, row.Role, row.Content, row.Picks, row.Inputs, row.CreatedAt)
		if row.Role == "user" {
			answer.UserMessage = m
		} else {
			answer.Message = m
		}
	}
	answer.Usage = s.usage(int(claimed.UsageCount), claimed.Unlimited)
	return answer, nil
}

// hiddenEvents are events from earlier cards whose host is now blocked
// either way. Only asked when there are earlier cards.
func (s *Service) hiddenEvents(ctx context.Context, viewer auth.Principal, history []assistantdb.AssistantMessagesPageRow) (map[string]bool, error) {
	var ids []string
	for _, past := range history {
		for _, pick := range message(past.ID, past.Role, past.Content, past.Picks, past.Inputs, past.CreatedAt).Picks {
			ids = append(ids, pick.EventID)
		}
	}
	hidden := map[string]bool{}
	if len(ids) == 0 {
		return hidden, nil
	}
	rows, err := s.queries.AssistantHiddenEvents(ctx, assistantdb.AssistantHiddenEventsParams{EventIds: ids, ViewerID: viewer.UserID})
	for _, id := range rows {
		hidden[id] = true
	}
	return hidden, err
}

// whyNot says why a message couldn't be taken: she's off, or today's are used.
func (s *Service) whyNot(ctx context.Context, viewer auth.Principal) error {
	settings, err := s.Settings(ctx, viewer)
	if err != nil {
		return err
	}
	if !settings.Enabled {
		return apierr.New(http.StatusForbidden, "ASSISTANT_OFF", "Vera is turned off. Turn her back on in settings.")
	}
	return apierr.New(http.StatusTooManyRequests, "ASSISTANT_DAILY_LIMIT",
		fmt.Sprintf("That's your %d messages with Vera for today. She'll be back tomorrow.", s.dailyLimit))
}
