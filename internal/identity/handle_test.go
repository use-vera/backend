package identity

import "testing"

func TestHandleRules(t *testing.T) {
	for _, handle := range []string{"ada", "ada.lagos", "ada_obi", "a1b2c3", "x.y_z", "abcdefghijklmnopqrstuvwx"} {
		if err := ValidateHandle(handle); err != nil {
			t.Errorf("%q should be allowed: %v", handle, err)
		}
	}
	for _, handle := range []string{
		"ab", "abcdefghijklmnopqrstuvwxy", ".ada", "ada.", "ada..b", "ada!", "ada obi", "Ada", "adá", "ada-obi", "",
		"admin", "vera", "support", "vera.app",
	} {
		if err := ValidateHandle(handle); err == nil {
			t.Errorf("%q should be refused", handle)
		}
	}
}

func TestNormalizeHandle(t *testing.T) {
	for raw, want := range map[string]string{"@Ada.Lagos": "ada.lagos", "  ADA  ": "ada", "ada": "ada"} {
		if got := NormalizeHandle(raw); got != want {
			t.Errorf("NormalizeHandle(%q) = %q, want %q", raw, got, want)
		}
	}
}
