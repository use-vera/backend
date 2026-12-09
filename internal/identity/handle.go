package identity

import (
	"strings"

	"github.com/use-vera/backend/internal/apierr"
)

// Names that would let an account pass for Vera itself.
var reservedHandles = map[string]bool{
	"admin": true, "administrator": true, "api": true, "help": true, "me": true,
	"mod": true, "moderator": true, "official": true, "root": true, "security": true,
	"settings": true, "support": true, "system": true, "team": true, "vera": true,
	"veraapp": true, "vera.app": true, "verahq": true,
	// Words the API uses in paths next to a handle.
	"search": true, "deleted": true,
}

// NormalizeHandle lowercases and strips a leading @, the way people type it.
func NormalizeHandle(raw string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
}

// ValidateHandle checks an already-normalized handle: 3 to 24 characters from
// a-z, 0-9, dot and underscore, with no dot at either end and no two in a row.
func ValidateHandle(handle string) error {
	if len(handle) < 3 || len(handle) > 24 {
		return apierr.BadRequest("HANDLE_INVALID", "A handle is 3 to 24 characters.")
	}
	for i := 0; i < len(handle); i++ {
		c := handle[i]
		isLetterOrDigit := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isLetterOrDigit && c != '.' && c != '_' {
			return apierr.BadRequest("HANDLE_INVALID", "Use letters, numbers, dots and underscores only.")
		}
	}
	if strings.HasPrefix(handle, ".") || strings.HasSuffix(handle, ".") || strings.Contains(handle, "..") {
		return apierr.BadRequest("HANDLE_INVALID", "A handle can't start or end with a dot, or have two in a row.")
	}
	if reservedHandles[handle] {
		return apierr.Conflict("HANDLE_TAKEN", "That handle is taken.")
	}
	return nil
}
