// Package cursor encodes keyset-pagination positions for list endpoints.
//
// A cursor is the sort time and id of the last row on a page, so pages stay
// right while rows are added and removed between requests. It is opaque to
// clients and carries nothing they couldn't already see.
package cursor

import (
	"encoding/base64"
	"regexp"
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
