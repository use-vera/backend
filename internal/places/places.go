// Package places looks addresses up for hosts creating events, through
// OpenStreetMap's geocoder (Nominatim). The phone never talks to it: a
// host's typing reaches OSM from Vera's server, with the identifying
// User-Agent OSM's usage policy asks for, at most one request a second
// (their limit), and answers cached for an hour.
package places

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/use-vera/backend/internal/apierr"
)

const (
	defaultBaseURL = "https://nominatim.openstreetmap.org"
	cacheFor       = time.Hour
	cacheMax       = 1000
	// OSM's policy: an absolute maximum of one request per second.
	spacing = time.Second
)

var (
	errUnavailable = apierr.New(502, "ADDRESS_LOOKUP_UNAVAILABLE", "Address lookup isn't working right now. Try again shortly.")
	countryCodes   = regexp.MustCompile(`^[a-z]{2}(,[a-z]{2})*$`)
	stateSuffix    = regexp.MustCompile(`(?i)\s+state$`)
)

// Place is an address with its coordinates.
type Place struct {
	Label     string  `json:"label"`
	Name      string  `json:"name"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	City      string  `json:"city"`
	State     string  `json:"state"`
	Country   string  `json:"country"`
}

type Service struct {
	baseURL   string
	userAgent string
	http      *http.Client

	mu       sync.Mutex
	cache    map[string]cached
	nextCall time.Time
}

type cached struct {
	body    []byte
	expires time.Time
}

func NewService(baseURL, userAgent string) *Service {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Service{
		baseURL: strings.TrimRight(baseURL, "/"), userAgent: userAgent,
		http:  &http.Client{Timeout: 8 * time.Second},
		cache: map[string]cached{},
	}
}

// Search finds places matching what a host typed, optionally within some
// countries ("ng" or "ng,gh").
func (s *Service) Search(ctx context.Context, query, countries string) ([]Place, error) {
	query = strings.TrimSpace(query)
	if len([]rune(query)) < 2 || len([]rune(query)) > 200 || strings.ContainsRune(query, 0) {
		return nil, apierr.BadRequest("VALIDATION_FAILED", "Type 2 to 200 characters.").WithDetails(map[string]string{"field": "q"})
	}
	params := url.Values{"q": {query}, "limit": {"6"}}
	if countries = strings.ToLower(strings.TrimSpace(countries)); countries != "" {
		if !countryCodes.MatchString(countries) {
			return nil, apierr.BadRequest("VALIDATION_FAILED", "Countries are two-letter codes, like ng.").WithDetails(map[string]string{"field": "country"})
		}
		params.Set("countrycodes", countries)
	}
	var raw []osmPlace
	if err := s.call(ctx, "/search", params, &raw); err != nil {
		return nil, err
	}
	out := make([]Place, 0, len(raw))
	for _, place := range raw {
		if converted, ok := place.toPlace(); ok {
			out = append(out, converted)
		}
	}
	return out, nil
}

// Reverse names the place at a point (a dropped pin, or "use my location").
func (s *Service) Reverse(ctx context.Context, latitude, longitude float64) (*Place, error) {
	if latitude < -90 || latitude > 90 || longitude < -180 || longitude > 180 {
		return nil, apierr.BadRequest("VALIDATION_FAILED", "That point isn't on the map.")
	}
	params := url.Values{
		"lat": {strconv.FormatFloat(latitude, 'f', 6, 64)},
		"lon": {strconv.FormatFloat(longitude, 'f', 6, 64)},
	}
	var raw osmPlace
	if err := s.call(ctx, "/reverse", params, &raw); err != nil {
		return nil, err
	}
	place, ok := raw.toPlace()
	if !ok {
		return nil, nil
	}
	return &place, nil
}

func (s *Service) call(ctx context.Context, path string, params url.Values, out any) error {
	params.Set("format", "jsonv2")
	params.Set("addressdetails", "1")
	target := s.baseURL + path + "?" + params.Encode()

	if body, ok := s.fromCache(target); ok {
		return json.Unmarshal(body, out)
	}
	if err := s.wait(ctx); err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", s.userAgent)
	request.Header.Set("Accept", "application/json")
	response, err := s.http.Do(request)
	if err != nil {
		return errUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return errUnavailable
	}
	if err := json.Unmarshal(body, out); err != nil {
		return errUnavailable
	}
	s.store(target, body)
	return nil
}

// wait keeps calls to OSM at least a second apart across every request
// this server handles.
func (s *Service) wait(ctx context.Context) error {
	s.mu.Lock()
	now := time.Now()
	at := s.nextCall
	if at.Before(now) {
		at = now
	}
	s.nextCall = at.Add(spacing)
	s.mu.Unlock()

	delay := time.Until(at)
	if delay <= 0 {
		return nil
	}
	if delay > 5*time.Second {
		return apierr.New(429, "RATE_LIMITED", "Lots of people are looking addresses up. Try again in a few seconds.")
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Service) fromCache(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hit, ok := s.cache[key]
	if !ok || time.Now().After(hit.expires) {
		delete(s.cache, key)
		return nil, false
	}
	return hit.body, true
}

func (s *Service) store(key string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cache) >= cacheMax {
		// Drop expired answers first; if none are, drop any one.
		now := time.Now()
		for k, v := range s.cache {
			if now.After(v.expires) {
				delete(s.cache, k)
			}
		}
		for k := range s.cache {
			if len(s.cache) < cacheMax {
				break
			}
			delete(s.cache, k)
		}
	}
	s.cache[key] = cached{body: body, expires: time.Now().Add(cacheFor)}
}

type osmPlace struct {
	Lat         string `json:"lat"`
	Lon         string `json:"lon"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Address     struct {
		Road    string `json:"road"`
		Suburb  string `json:"suburb"`
		City    string `json:"city"`
		Town    string `json:"town"`
		Village string `json:"village"`
		State   string `json:"state"`
		Region  string `json:"region"`
		Country string `json:"country"`
	} `json:"address"`
}

func (p osmPlace) toPlace() (Place, bool) {
	latitude, errLat := strconv.ParseFloat(p.Lat, 64)
	longitude, errLon := strconv.ParseFloat(p.Lon, 64)
	if errors.Join(errLat, errLon) != nil {
		return Place{}, false
	}
	city := firstOf(p.Address.City, p.Address.Town, p.Address.Village)
	name := p.Name
	if name == "" {
		name = joinNonEmpty(p.Address.Road, p.Address.Suburb, city)
	}
	if name == "" {
		name = p.DisplayName
	}
	if name == "" {
		name = fmt.Sprintf("%.5f, %.5f", latitude, longitude)
	}
	return Place{
		Label: p.DisplayName, Name: name, Latitude: latitude, Longitude: longitude, City: city,
		State: stateSuffix.ReplaceAllString(firstOf(p.Address.State, p.Address.Region), ""), Country: p.Address.Country,
	}, true
}

func firstOf(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func joinNonEmpty(values ...string) string {
	kept := values[:0:0]
	for _, value := range values {
		if value != "" {
			kept = append(kept, value)
		}
	}
	return strings.Join(kept, ", ")
}
