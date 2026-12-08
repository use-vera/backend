package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/use-vera/backend/internal/apierr"
)

type envelope struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Code    string          `json:"code"`
	Data    json.RawMessage `json:"data"`
}

func decode(t *testing.T, recorder *httptest.ResponseRecorder) envelope {
	t.Helper()
	var body envelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, recorder.Body.String())
	}
	return body
}

func TestInternalErrorsNeverReachTheClient(t *testing.T) {
	recorder := httptest.NewRecorder()
	Error(recorder, httptest.NewRequest(http.MethodGet, "/", nil),
		errors.New(`pq: relation "users" does not exist at /srv/app/internal/users/store.go:41`))

	body := decode(t, recorder)
	if recorder.Code != http.StatusInternalServerError || body.Code != "INTERNAL" {
		t.Fatalf("got %d %+v", recorder.Code, body)
	}
	if strings.Contains(recorder.Body.String(), "users") || strings.Contains(recorder.Body.String(), ".go") {
		t.Fatalf("internal detail leaked: %s", recorder.Body.String())
	}
}

func TestAPIErrorsKeepTheirStatusCodeAndMessage(t *testing.T) {
	recorder := httptest.NewRecorder()
	Error(recorder, httptest.NewRequest(http.MethodGet, "/", nil), apierr.TooManyRequests(30))

	body := decode(t, recorder)
	if recorder.Code != http.StatusTooManyRequests || body.Code != "RATE_LIMITED" || body.Success {
		t.Fatalf("got %d %+v", recorder.Code, body)
	}
	if recorder.Header().Get("Retry-After") != "30" {
		t.Fatalf("Retry-After = %q", recorder.Header().Get("Retry-After"))
	}
}

func TestDecodeJSONIsStrict(t *testing.T) {
	type input struct {
		Name string `json:"name"`
	}
	cases := map[string]struct {
		body string
		code string
	}{
		"unknown field":   {`{"name":"a","isAdmin":true}`, "UNKNOWN_FIELD"},
		"wrong type":      {`{"name":5}`, "INVALID_BODY"},
		"not json":        {`{name}`, "INVALID_BODY"},
		"empty":           {``, "INVALID_BODY"},
		"two objects":     {`{"name":"a"}{"name":"b"}`, "INVALID_BODY"},
		"over size limit": {`{"name":"` + strings.Repeat("x", 200) + `"}`, "BODY_TOO_LARGE"},
	}
	for label, tc := range cases {
		t.Run(label, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			request.Header.Set("Content-Type", "application/json")
			request.Body = http.MaxBytesReader(httptest.NewRecorder(), request.Body, 100)

			var dst input
			apiError, ok := apierr.From(DecodeJSON(request, &dst))
			if !ok || apiError.Code != tc.code {
				t.Fatalf("got %+v, want code %s", apiError, tc.code)
			}
		})
	}

	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"ada"}`))
	var dst input
	if err := DecodeJSON(request, &dst); err != nil || dst.Name != "ada" {
		t.Fatalf("valid body: %v %+v", err, dst)
	}
}

func clientIPFor(hops int, remoteAddr string, forwarded ...string) string {
	var got string
	handler := ClientAddress(hops)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = ClientIP(r.Context())
	}))
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = remoteAddr
	for _, value := range forwarded {
		request.Header.Add("X-Forwarded-For", value)
	}
	handler.ServeHTTP(httptest.NewRecorder(), request)
	return got
}

func TestClientAddressCannotBeSpoofed(t *testing.T) {
	// No proxy configured: the header is the caller's own claim and is ignored.
	if got := clientIPFor(0, "203.0.113.7:4000", "1.2.3.4"); got != "203.0.113.7" {
		t.Fatalf("no proxies: got %s", got)
	}
	// One proxy: it appended the real address; anything the caller put first is ignored.
	if got := clientIPFor(1, "10.0.0.1:4000", "1.2.3.4, 198.51.100.9"); got != "198.51.100.9" {
		t.Fatalf("one proxy: got %s", got)
	}
	// Two proxies: the entry two from the right, across repeated headers.
	if got := clientIPFor(2, "10.0.0.1:4000", "1.2.3.4", "198.51.100.9, 10.0.0.2"); got != "198.51.100.9" {
		t.Fatalf("two proxies: got %s", got)
	}
	// A chain shorter than expected, or a non-address, falls back to the socket.
	if got := clientIPFor(2, "10.0.0.1:4000", "198.51.100.9"); got != "10.0.0.1" {
		t.Fatalf("short chain: got %s", got)
	}
	if got := clientIPFor(1, "10.0.0.1:4000", "not-an-ip"); got != "10.0.0.1" {
		t.Fatalf("garbage: got %s", got)
	}
}

func TestCORSAllowsOnlyListedOrigins(t *testing.T) {
	handler := CORS([]string{"https://vera.app"})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	call := func(method, origin string, preflight bool) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "/", nil)
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		if preflight {
			request.Header.Set("Access-Control-Request-Method", "POST")
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}

	if got := call(http.MethodGet, "https://vera.app", false).Header().Get("Access-Control-Allow-Origin"); got != "https://vera.app" {
		t.Fatalf("listed origin: got %q", got)
	}
	for _, origin := range []string{"https://evil.example", "https://vera.app.evil.example", "http://vera.app", "null"} {
		if got := call(http.MethodGet, origin, false).Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("%s must not be allowed, got %q", origin, got)
		}
		if code := call(http.MethodOptions, origin, true).Code; code != http.StatusForbidden {
			t.Fatalf("preflight from %s: got %d", origin, code)
		}
	}
	if got := call(http.MethodGet, "https://vera.app", false).Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("credentials must never be allowed, got %q", got)
	}
	// The mobile app sends no Origin and is not affected.
	if code := call(http.MethodGet, "", false).Code; code != http.StatusOK {
		t.Fatalf("no origin: got %d", code)
	}
}

func TestRecoverHidesPanics(t *testing.T) {
	handler := Recover(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("secret database password is hunter2")
	}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

	if recorder.Code != http.StatusInternalServerError || strings.Contains(recorder.Body.String(), "hunter2") {
		t.Fatalf("got %d %s", recorder.Code, recorder.Body.String())
	}
}
