// Package cursor encodes keyset-pagination positions for list endpoints.
//
// A cursor is the sort time and id of the last row on a page, so pages stay
// right while rows are added and removed between requests. It is opaque to
// clients and carries nothing they couldn't already see.
package cursor

import (
	"encoding/base64"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/use-vera/backend/internal/apierr"
)

var (
	ErrInvalid = apierr.BadRequest("CURSOR_INVALID", "That page link has expired. Start from the top.")
	uuidLike   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

func Encode(at time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + id))
}

// Decode returns nils for an empty cursor (the first page).
func Decode(raw string) (*time.Time, *string, error) {
	if raw == "" {
		return nil, nil, nil
	}
	if len(raw) > 200 {
		return nil, nil, ErrInvalid
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, nil, ErrInvalid
	}
	stamp, id, found := strings.Cut(string(decoded), "|")
	at, parseErr := time.Parse(time.RFC3339Nano, stamp)
	if !found || parseErr != nil || !uuidLike.MatchString(id) {
		return nil, nil, ErrInvalid
	}
	return &at, &id, nil
}

// EncodeRanked adds a leading number to the position, for lists sorted by
// something before time (cheapest first).
func EncodeRanked(rank int64, at time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(rank, 10) + "|" + at.UTC().Format(time.RFC3339Nano) + "|" + id))
}

// DecodeRanked reads a cursor from EncodeRanked. An empty one is the first page.
func DecodeRanked(raw string) (int64, *time.Time, *string, error) {
	if raw == "" {
		return 0, nil, nil, nil
	}
	if len(raw) > 200 {
		return 0, nil, nil, ErrInvalid
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, nil, nil, ErrInvalid
	}
	rankText, rest, found := strings.Cut(string(decoded), "|")
	if !found {
		return 0, nil, nil, ErrInvalid
	}
	rank, err := strconv.ParseInt(rankText, 10, 64)
	if err != nil {
		return 0, nil, nil, ErrInvalid
	}
	at, id, err := Decode(base64.RawURLEncoding.EncodeToString([]byte(rest)))
	return rank, at, id, err
}
