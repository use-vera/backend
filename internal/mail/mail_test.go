package mail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTicketCodesGoToResendAsInlinePictures(t *testing.T) {
	message, err := TicketCodes("fan@example.com", "Rooftop <Live>", "Sat 26 Dec, 8:00pm", "12 Marina",
		[]TicketCode{{Code: "ABCD2345", Barcode: "signed.payload", TierName: "VIP", AttendeeName: "Tobi"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(message.HTML, "<Live>") {
		t.Fatal("the event's name wasn't escaped")
	}
	var sent struct {
		Attachments []struct {
			Filename  string `json:"filename"`
			Content   string `json:"content"`
			ContentID string `json:"content_id"`
		} `json:"attachments"`
	}
	mailer := NewResendMailer("key", "Vera <hi@example.com>")
	mailer.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	if err := mailer.Send(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if len(sent.Attachments) != 1 || sent.Attachments[0].ContentID != "ticket-1" || !strings.Contains(message.HTML, `src="cid:ticket-1"`) {
		t.Fatalf("attachments: %+v", sent.Attachments)
	}
	raw, err := base64.StdEncoding.DecodeString(sent.Attachments[0].Content)
	if err != nil || !strings.HasPrefix(string(raw), "\x89PNG") {
		t.Fatalf("the attachment isn't a base64 PNG (%v)", err)
	}
}
