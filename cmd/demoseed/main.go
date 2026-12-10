// Command demoseed fills a local database with a believable December for
// demos: hosts, attendees, and events from today to the end of 2026 across
// Lagos, Abuja, Ibadan and Port Harcourt. Events, pictures, RSVPs and
// follows go through the running API, so they're made the way the app makes
// them; people are written straight into the database, since signing in
// needs an inbox.
//
// Pictures come from demo/images: name each file after a category slug
// (music-1.jpg, food-2.png, nightlife.webp…). Each event takes the next
// picture for its first category; one without a match gets the app's poster.
//
//	go run ./cmd/demoseed -reset              # empty the database, then seed
//	go run ./cmd/demoseed -reset -seed=false  # only empty it
//	go run ./cmd/demoseed -base http://localhost:8080
//
// It refuses to run anywhere but development, and -reset only on a database
// on this machine.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	dbfiles "github.com/use-vera/backend/db"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/config"
	"github.com/use-vera/backend/internal/db"
)

func main() {
	base := flag.String("base", "http://localhost:8080", "the running API (without /v2)")
	images := flag.String("images", "demo/images", "folder of pictures named after category slugs")
	reset := flag.Bool("reset", false, "empty the local database and run every migration again first")
	seed := flag.Bool("seed", true, "add the demo after any reset (-seed=false only resets)")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	if cfg.Env != config.Development {
		log.Fatalf("demoseed only runs in development, not %s", cfg.Env)
	}
	ctx := context.Background()
	if *reset {
		resetDatabase(ctx, cfg.DatabaseURL)
	}
	if !*seed {
		return
	}

	pool, err := db.Open(ctx, db.Options{URL: cfg.DatabaseURL, MaxConns: 4, StatementTimeout: 30 * time.Second})
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	tokens := auth.NewTokens(cfg.AccessTokenKey, 2*time.Hour)
	api := client{base: strings.TrimRight(*base, "/") + "/v2"}

	// People: hosts and attendees, signed in without an inbox.
	signIn := func(p demoPerson) string {
		var userID, sessionID string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, full_name, handle, bio, city, terms_accepted_at, last_sign_in_at)
			VALUES ($1, $2, $3, $4, $5, now(), now()) RETURNING id`,
			p.handle+"@demo.vera.invalid", p.name, p.handle, p.bio, p.city).Scan(&userID); err != nil {
			log.Fatalf("creating %s: %v", p.name, err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO sessions (user_id, refresh_hash, device_name, platform, expires_at)
			VALUES ($1, $2, 'demoseed', 'unknown', now() + interval '1 day') RETURNING id`, userID, randomHex(32)).Scan(&sessionID); err != nil {
			log.Fatalf("creating a session for %s: %v", p.name, err)
		}
		token, _, err := tokens.Issue(userID, sessionID)
		if err != nil {
			log.Fatal(err)
		}
		return token
	}
	type signedIn struct {
		id    string
		token string
	}
	idOf := func(token string) string {
		var me struct {
			User struct {
				ID string `json:"id"`
			} `json:"user"`
		}
		api.call("GET", "/me", token, nil, &me)
		return me.User.ID
	}
	var hosts, fans []signedIn
	for _, p := range demoHosts {
		token := signIn(p)
		hosts = append(hosts, signedIn{idOf(token), token})
	}
	for _, p := range demoFans {
		token := signIn(p)
		fans = append(fans, signedIn{idOf(token), token})
	}

	pictures := loadPictures(*images)
	lagos, _ := time.LoadLocation("Africa/Lagos")
	now := time.Now()

	made, withPicture, rsvps := 0, 0, 0
	for i, e := range demoEvents {
		start := time.Date(2026, time.December, e.day, e.hour, e.minute, 0, 0, lagos)
		if !start.After(now.Add(30 * time.Minute)) {
			log.Printf("skipping %q: it would already have started", e.name)
			continue
		}
		host := hosts[e.host]
		place := places[e.place]
		body := map[string]any{
			"name": e.name, "description": e.description,
			"venueName": e.venue, "address": place.address, "city": place.city,
			"latitude": place.lat, "longitude": place.lng, "timezone": "Africa/Lagos",
			"startsAt": start.UTC().Format(time.RFC3339), "endsAt": start.Add(time.Duration(e.hours * float64(time.Hour))).UTC().Format(time.RFC3339),
			"categories": e.categories, "tiers": tiersOf(e.tiers), "publish": true,
		}
		if picture := pictures.next(e.categories[0]); picture != "" {
			if image := api.uploadPicture(host.token, picture); image != "" {
				body["imageUrl"] = image
				withPicture++
			}
		}
		var created struct {
			Event struct{ ID string } `json:"event"`
			Date  struct{ ID string } `json:"date"`
			Tiers []struct {
				ID        string `json:"id"`
				PriceKobo int64  `json:"priceKobo"`
			} `json:"tiers"`
		}
		api.call("POST", "/events", host.token, body, &created)
		made++

		// Free events fill up a little; paid ones need Paystack to sell.
		if len(created.Tiers) > 0 && created.Tiers[0].PriceKobo == 0 {
			going := 4 + (i*7)%17
			for k := 0; k < going && k < len(fans); k++ {
				fan := fans[(i*5+k)%len(fans)]
				api.call("POST", "/events/"+created.Event.ID+"/checkout", fan.token,
					map[string]any{"dateId": created.Date.ID, "tierId": created.Tiers[0].ID}, nil)
				rsvps++
			}
		}
	}

	// Everyone follows a few hosts, so Home has friends going and hosts to follow.
	for i, fan := range fans {
		for j := 0; j < 3; j++ {
			host := hosts[(i+j*5)%len(hosts)]
			api.call("POST", "/people/"+host.id+"/follow", fan.token, nil, nil)
		}
	}

	log.Printf("made %d hosts, %d attendees and %d events (%d with pictures, %d RSVPs)", len(hosts), len(fans), made, withPicture, rsvps)

	// What the app will show someone: the calendar for December and Home.
	var calendar struct {
		Days []struct {
			Events int `json:"events"`
		} `json:"days"`
	}
	api.call("GET", "/discover/calendar?month=2026-12&tz=Africa/Lagos", fans[0].token, nil, &calendar)
	onCalendar := 0
	for _, day := range calendar.Days {
		onCalendar += day.Events
	}
	var home map[string]json.RawMessage
	api.call("GET", "/home?tz=Africa/Lagos", fans[0].token, nil, &home)
	sections := make([]string, 0, len(home))
	for name, raw := range home {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) == nil && len(items) > 0 {
			sections = append(sections, fmt.Sprintf("%s %d", name, len(items)))
		}
	}
	sort.Strings(sections)
	log.Printf("an attendee sees %d events on December's calendar; Home: %s", onCalendar, strings.Join(sections, ", "))
	if len(pictures.byCategory) == 0 {
		log.Printf("no pictures found in %s: add files named after categories (music-1.jpg…) and run again with -reset", *images)
	}
}

// resetDatabase drops everything in the local database and runs every
// migration again, as a fresh install would.
func resetDatabase(ctx context.Context, databaseURL string) {
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		log.Fatalf("reading DATABASE_URL: %v", err)
	}
	if host := parsed.Hostname(); host != "localhost" && host != "127.0.0.1" && host != "::1" {
		log.Fatalf("-reset only empties a database on this machine, not %s", host)
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		log.Fatalf("emptying the database: %v", err)
	}
	goose.SetBaseFS(dbfiles.Migrations)
	if err := goose.SetDialect("postgres"); err != nil {
		log.Fatal(err)
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer sqlDB.Close()
	goose.SetLogger(goose.NopLogger())
	if err := goose.UpContext(ctx, sqlDB, "migrations"); err != nil {
		log.Fatalf("migrating: %v", err)
	}
	migrator, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		log.Fatalf("migrating the job queue: %v", err)
	}
	log.Print("emptied the local database and ran every migration")
}

type tier struct {
	name   string
	naira  int64
	seats  int32
	detail string
}

func tiersOf(tiers []tier) []map[string]any {
	out := make([]map[string]any, 0, len(tiers))
	for _, t := range tiers {
		out = append(out, map[string]any{"name": t.name, "priceKobo": t.naira * 100, "quantity": t.seats, "description": t.detail})
	}
	return out
}

// pictureSet hands out the pictures for each category in turn.
type pictureSet struct {
	byCategory map[string][]string
	used       map[string]int
	all        []string
}

func loadPictures(dir string) *pictureSet {
	set := &pictureSet{byCategory: map[string][]string{}, used: map[string]int{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return set
	}
	for _, entry := range entries {
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if entry.IsDir() || (ext != ".jpg" && ext != ".jpeg" && ext != ".png" && ext != ".webp" && ext != ".heic") {
			continue
		}
		stem := strings.TrimSuffix(strings.ToLower(entry.Name()), ext)
		category := strings.TrimRight(stem, "0123456789-_ ")
		path := filepath.Join(dir, entry.Name())
		set.byCategory[category] = append(set.byCategory[category], path)
		set.all = append(set.all, path)
	}
	for _, files := range set.byCategory {
		sort.Strings(files)
	}
	return set
}

func (s *pictureSet) next(category string) string {
	files := s.byCategory[category]
	if len(files) == 0 {
		return ""
	}
	file := files[s.used[category]%len(files)]
	s.used[category]++
	return file
}

type client struct{ base string }

// call stops the seed on anything but success: a half-made demo is worse
// than none.
func (c client) call(method, path, token string, body, out any) {
	var reader io.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, c.base+path, reader)
	if err != nil {
		log.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		log.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode >= 300 {
		log.Fatalf("%s %s: %d %s", method, path, response.StatusCode, raw)
	}
	if out != nil {
		var envelope struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &envelope); err == nil && len(envelope.Data) > 0 {
			raw = envelope.Data
		}
		if err := json.Unmarshal(raw, out); err != nil {
			log.Fatalf("%s %s: reading the answer: %v", method, path, err)
		}
	}
}

// uploadPicture sends a file the way the app does: a signed permission from
// v2, then straight to Cloudinary. It answers the picture's address.
func (c client) uploadPicture(token, path string) string {
	var permission struct {
		URL    string            `json:"url"`
		Fields map[string]string `json:"fields"`
	}
	c.call("POST", "/uploads", token, map[string]string{"purpose": "event_image", "kind": "image"}, &permission)

	file, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("reading %s: %v", path, err)
	}
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	for name, value := range permission.Fields {
		_ = writer.WriteField(name, value)
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filepath.Base(path)))
	header.Set("Content-Type", "application/octet-stream")
	part, _ := writer.CreatePart(header)
	_, _ = part.Write(file)
	_ = writer.Close()

	response, err := http.Post(permission.URL, writer.FormDataContentType(), &form)
	if err != nil {
		log.Printf("uploading %s: %v (the event goes without it)", filepath.Base(path), err)
		return ""
	}
	defer response.Body.Close()
	var result struct {
		SecureURL string `json:"secure_url"`
		Error     struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(response.Body).Decode(&result)
	if response.StatusCode >= 300 || result.SecureURL == "" {
		log.Printf("uploading %s: %d %s (the event goes without it)", filepath.Base(path), response.StatusCode, result.Error.Message)
		return ""
	}
	return result.SecureURL
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		log.Fatal(err)
	}
	return hex.EncodeToString(b)
}
