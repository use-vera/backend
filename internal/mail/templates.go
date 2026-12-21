package mail

import (
	"bytes"
	"fmt"
	"html/template"
	"strings"

	"rsc.io/qr"
)

// A plain, readable layout. The full Vera email design from the first
// backend is ported with the notifications milestone.
var layout = template.Must(template.New("layout").Parse(`<!doctype html>
<html><body style="margin:0;background:#F5F3EF;font-family:-apple-system,Segoe UI,Helvetica,Arial,sans-serif;color:#16150F">
<div style="max-width:480px;margin:0 auto;padding:40px 24px">
<p style="font-size:22px;font-weight:800;margin:0 0 32px">vera</p>
<p style="font-size:26px;font-weight:800;line-height:1.1;margin:0 0 16px">{{.Heading}}</p>
<p style="font-size:16px;line-height:1.5;margin:0 0 24px;white-space:pre-line">{{.Body}}</p>
{{if .Code}}<p style="font-size:36px;font-weight:800;letter-spacing:6px;background:#16150F;color:#F5F3EF;border-radius:16px;padding:20px;text-align:center;margin:0 0 24px">{{.Code}}</p>{{end}}
{{if .Figures}}<table role="presentation" width="100%" cellspacing="0" cellpadding="0" style="margin:0 0 24px">{{range .Figures}}<tr>
<td style="padding:12px 0;border-top:1px solid #E1DDD1;font-size:15px;color:#7A786C">{{.Label}}</td>
<td align="right" style="padding:12px 0;border-top:1px solid #E1DDD1;font-size:18px;font-weight:800">{{.Value}}</td>
</tr>{{end}}</table>{{end}}
{{range .Tickets}}<div style="background:#FFFFFF;border-radius:24px;padding:24px;text-align:center;margin:0 0 16px">
<img src="{{.Image}}" width="240" height="240" alt="Entry code {{.Code}}" style="display:block;margin:0 auto 12px">
<p style="font-size:22px;font-weight:800;margin:0 0 4px;color:#16150F">{{.Code}}</p>
<p style="font-size:14px;line-height:1.5;margin:0;color:#7A786C">{{.Label}}</p>
</div>{{end}}
<p style="font-size:13px;line-height:1.5;color:#7A786C;margin:0">{{.Footnote}}</p>
</div></body></html>`))

type layoutData struct {
	Heading, Body, Code, Footnote string
	Tickets                       []layoutTicket
	Figures                       []layoutFigure
}

type layoutFigure struct{ Label, Value string }

type layoutTicket struct {
	// Image is a cid: address, which html/template would otherwise drop.
	Image       template.URL
	Code, Label string
}

func render(to, subject string, data layoutData, text string) Message {
	var html bytes.Buffer
	if err := layout.Execute(&html, data); err != nil {
		// The template is fixed at build time; failing here is a programming error.
		panic(fmt.Sprintf("mail: rendering layout: %v", err))
	}
	return Message{To: to, Subject: subject, HTML: html.String(), Text: text}
}

// SignInCode is the email carrying a one-time sign-in code.
func SignInCode(to, code string, minutes int) Message {
	footnote := fmt.Sprintf("It works for %d minutes and can be used once. If you didn't ask for it, you can ignore this email.", minutes)
	return render(to, fmt.Sprintf("%s is your Vera code", code),
		layoutData{Heading: "your sign-in code.", Body: "Enter this code in Vera to sign in.", Code: code, Footnote: footnote},
		fmt.Sprintf("Your Vera sign-in code is %s.\n\n%s", code, footnote))
}

// EmailChangeCode goes to the new address, proving the person can read it.
func EmailChangeCode(to, code string, minutes int) Message {
	footnote := fmt.Sprintf("It works for %d minutes. If you didn't ask to use this address on Vera, ignore this email and nothing changes.", minutes)
	return render(to, fmt.Sprintf("%s is your Vera code", code),
		layoutData{Heading: "confirm your new email.", Body: "Enter this code in Vera to start signing in with this address.", Code: code, Footnote: footnote},
		fmt.Sprintf("Your code to confirm this email on Vera is %s.\n\n%s", code, footnote))
}

// EmailChangeCurrentCode goes to the address someone is moving away from:
// the change needs this code too, so it can't happen without the inbox
// that signs in today.
func EmailChangeCurrentCode(to, newEmail, code string, minutes int) Message {
	body := fmt.Sprintf("Someone asked to change your Vera sign-in email to %s. Enter this code in Vera to allow it.", newEmail)
	footnote := fmt.Sprintf("It works for %d minutes. If this wasn't you, don't share the code: sign out your other devices in Settings.", minutes)
	return render(to, fmt.Sprintf("%s is your code to change your Vera email", code),
		layoutData{Heading: "changing your email.", Body: body, Code: code, Footnote: footnote},
		body+"\n\nYour code is "+code+".\n\n"+footnote)
}

// EmailChanged tells the old address, so a takeover can't happen quietly.
func EmailChanged(to, newEmail string) Message {
	body := fmt.Sprintf("Your Vera account now signs in with %s.", newEmail)
	footnote := "If this wasn't you, reply to this email straight away and we'll lock the account."
	return render(to, "Your Vera email was changed",
		layoutData{Heading: "your email changed.", Body: body, Footnote: footnote},
		body+"\n\n"+footnote)
}

// AccountDeletionCode confirms it's really the account holder deleting.
func AccountDeletionCode(to, code string, minutes int) Message {
	footnote := fmt.Sprintf("It works for %d minutes. If you didn't ask to delete your account, ignore this email and sign out your other devices in Settings.", minutes)
	return render(to, fmt.Sprintf("%s is your code to delete your Vera account", code),
		layoutData{Heading: "deleting your account.", Body: "Enter this code in Vera to delete your account. This can't be undone.", Code: code, Footnote: footnote},
		fmt.Sprintf("Your code to delete your Vera account is %s.\n\n%s", code, footnote))
}

// AccountDeletionStarted confirms the deletion went through.
func AccountDeletionStarted(to string, eraseWithinDays int) Message {
	body := fmt.Sprintf("Your profile is gone and you've been signed out everywhere. Everything else you made on Vera is erased within %d days.", eraseWithinDays)
	footnote := "Receipts for tickets and payments are kept because the law requires it, without your name or email on them."
	return render(to, "Your Vera account is deleted",
		layoutData{Heading: "your account is deleted.", Body: body, Footnote: footnote},
		body+"\n\n"+footnote)
}

// PayoutAccountCode confirms it's the account holder changing where their
// money is paid out.
func PayoutAccountCode(to, code string, minutes int) Message {
	footnote := fmt.Sprintf("It works for %d minutes. If you didn't ask for it, someone may be in your account: sign out your other devices in Settings and reply to this email.", minutes)
	return render(to, fmt.Sprintf("%s is your code to change your payout account", code),
		layoutData{Heading: "your payout account.", Body: "Enter this code in Vera to set the bank account your money is paid into.", Code: code, Footnote: footnote},
		fmt.Sprintf("Your code to change your Vera payout account is %s.\n\n%s", code, footnote))
}

// PayoutAccountChanged tells the account holder their payout account changed.
func PayoutAccountChanged(to, bankName, last4 string, holdHours int) Message {
	body := fmt.Sprintf("Your money will now be paid into your %s account ending %s. Withdrawals open again in %d hours.", bankName, last4, holdHours)
	footnote := "If this wasn't you, reply to this email straight away and we'll freeze your wallet."
	return render(to, "Your Vera payout account changed",
		layoutData{Heading: "payout account changed.", Body: body, Footnote: footnote},
		body+"\n\n"+footnote)
}

// Welcome is sent once, when onboarding is finished.
func Welcome(to, firstName string) Message {
	heading := "welcome to vera."
	if firstName != "" {
		heading = fmt.Sprintf("welcome to vera, %s.", firstName)
	}
	body := "Find what's on near you, get your tickets in one place, and see who else is going."
	return render(to, "Welcome to Vera",
		layoutData{Heading: heading, Body: body, Footnote: "You're getting this because you just joined Vera."},
		heading+"\n\n"+body)
}

// Naira formats kobo for people: ₦5,000 or ₦5,000.50.
func Naira(kobo int64) string {
	naira, rest := kobo/100, kobo%100
	digits := fmt.Sprintf("%d", naira)
	var out []byte
	for i, d := range []byte(digits) {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, d)
	}
	if rest != 0 {
		return fmt.Sprintf("₦%s.%02d", out, rest)
	}
	return "₦" + string(out)
}

// ReceiptLine is one line of a receipt.
type ReceiptLine struct {
	Label      string
	AmountKobo int64
}

// Receipt confirms a purchase or an upgrade.
func Receipt(to, eventName, when, where string, lines []ReceiptLine, totalKobo int64, reference string) Message {
	var text strings.Builder
	for _, line := range lines {
		fmt.Fprintf(&text, "%s: %s\n", line.Label, Naira(line.AmountKobo))
	}
	fmt.Fprintf(&text, "Total: %s\n", Naira(totalKobo))
	if reference != "" {
		fmt.Fprintf(&text, "Payment reference: %s\n", reference)
	}
	body := fmt.Sprintf("%s, %s. %s", eventName, when, where)
	return render(to, "Your tickets for "+eventName,
		layoutData{Heading: "you're going.", Body: body + "\n\n" + text.String(), Footnote: "Your tickets are in the Vera app, under Tickets. Keep this email as your receipt."},
		"You're going to "+body+"\n\n"+text.String()+"\nYour tickets are in the Vera app, under Tickets.")
}

// TicketCode is one ticket in the email sent before a date starts.
type TicketCode struct {
	// Code is what the holder reads out; Barcode is what the QR holds.
	Code, Barcode, TierName, AttendeeName string
}

// TicketCodes carries someone's entry codes shortly before the doors, for
// when they can't open the app. The door scans these like the ones in it.
func TicketCodes(to, eventName, when, where string, tickets []TicketCode) (Message, error) {
	heading, subject, stops := "your way in.", "Your ticket for "+eventName, "it stops working"
	intro := "Show this code at the door if you can't open the Vera app."
	if len(tickets) > 1 {
		subject = "Your tickets for " + eventName
		intro = "Show these codes at the door if you can't open the Vera app. Each one lets one person in."
		stops = "its code stops working"
	}
	body := fmt.Sprintf("%s, %s. %s\n\n%s", eventName, when, where, intro)
	footnote := "Anyone with a code can use it to get in, so don't share this email. If you send or resell a ticket, " + stops + "."

	data := layoutData{Heading: heading, Body: body, Footnote: footnote}
	images := make([]InlineImage, 0, len(tickets))
	text := body + "\n"
	for i, ticket := range tickets {
		code, err := qr.Encode(ticket.Barcode, qr.M)
		if err != nil {
			return Message{}, fmt.Errorf("mail: drawing an entry code: %w", err)
		}
		code.Scale = 8
		label := ticket.TierName
		if ticket.AttendeeName != "" {
			label += " · " + ticket.AttendeeName
		}
		id := fmt.Sprintf("ticket-%d", i+1)
		images = append(images, InlineImage{ID: id, PNG: code.PNG()})
		data.Tickets = append(data.Tickets, layoutTicket{Image: template.URL("cid:" + id), Code: ticket.Code, Label: label}) // #nosec G203 -- our own id
		text += fmt.Sprintf("\n%s: %s", label, ticket.Code)
	}
	message := render(to, subject, data, text+"\n\n"+footnote)
	message.Inline = images
	return message, nil
}

// BidAccepted tells a bidder the seller took their offer and how long
// they have to pay.
func BidAccepted(to, eventName, amount, until string) Message {
	body := fmt.Sprintf("The seller accepted your %s offer for %s. Pay in Vera before %s and the ticket is yours; after that it goes back on sale.", amount, eventName, until)
	return render(to, "Your offer for "+eventName+" was accepted",
		layoutData{Heading: "your offer was accepted.", Body: body, Footnote: "You're getting this because you made an offer on a resale ticket."},
		body)
}

// TicketOffered tells someone without a Vera account that a friend sent
// them a ticket. Signing up with this address is how they take it.
func TicketOffered(to, senderName, eventName, when string) Message {
	body := fmt.Sprintf("%s sent you a ticket for %s on %s. Get Vera and sign in with this email address to accept it. The offer stays open for 3 days.", senderName, eventName, when)
	return render(to, senderName+" sent you a ticket for "+eventName,
		layoutData{Heading: "you've got a ticket.", Body: body, Footnote: "You're getting this because someone sent a ticket to this address on Vera. If you don't want it, ignore this email and it goes back to them."},
		body)
}

// WaitlistOpen tells someone on a waitlist that seats came back.
func WaitlistOpen(to, eventName, when string) Message {
	body := fmt.Sprintf("Seats for %s on %s are available again. They go to whoever buys first.", eventName, when)
	return render(to, "Tickets are back for "+eventName,
		layoutData{Heading: "tickets are back.", Body: body, Footnote: "You're getting this because you joined the waitlist on Vera."},
		body)
}

// EventUpdate tells ticket holders what changed, or what the organizer said.
func EventUpdate(to, eventName, heading, message string) Message {
	return render(to, eventName+": "+heading,
		layoutData{Heading: strings.ToLower(heading) + ".", Body: message, Footnote: "You're getting this because you have tickets for " + eventName + " on Vera."},
		message)
}

// PurchaseRefunded tells a buyer the organizer refunded their purchase.
func PurchaseRefunded(to, eventName, when, amount string, tickets int) Message {
	seats := "Your ticket"
	if tickets > 1 {
		seats = fmt.Sprintf("Your %d tickets", tickets)
	}
	body := fmt.Sprintf("The organizer of %s (%s) refunded your purchase. %s no longer work.", eventName, when, seats)
	if amount != "" {
		body += " " + amount + " is on its way back to the card or account you paid with; banks usually take a few days."
	}
	return render(to, "Refunded: "+eventName,
		layoutData{Heading: "you've been refunded.", Body: body, Footnote: "You're getting this because you bought tickets for " + eventName + " on Vera."},
		body)
}

// BannerWaiting asks Vera's team to look at a banner before it runs.
func BannerWaiting(to, eventName, organizer, firstDay, link string) Message {
	body := fmt.Sprintf("%s paid for a banner for %s. It starts %s, and won't show until someone approves it.", organizer, eventName, firstDay)
	if link != "" {
		body += "\n\nLook at it here: " + link
	}
	return render(to, "A banner to approve: "+eventName,
		layoutData{Heading: "a banner is waiting.", Body: body, Footnote: "You're getting this because you're on the Vera team."},
		body)
}

// AdReport is how an ad did, for the email when its run ends.
type AdReport struct {
	Event, Ran, Spent, Sales                        string
	Impressions, Clicks, Visits, Purchases, Tickets int64
}

// AdResults sends an organizer how their ad did.
func AdResults(to string, r AdReport) Message {
	rate := "0%"
	if r.Impressions > 0 {
		rate = fmt.Sprintf("%.1f%%", float64(r.Clicks)/float64(r.Impressions)*100)
	}
	figures := []layoutFigure{
		{"Impressions", Count(r.Impressions)}, {"Clicks", Count(r.Clicks)}, {"Click-through rate", rate},
		{"Event page visits", Count(r.Visits)}, {"Ticket purchases", Count(r.Purchases)}, {"Tickets sold", Count(r.Tickets)},
		{"Sales from it", r.Sales}, {"You spent", r.Spent},
	}
	body := fmt.Sprintf("Your promotion for %s ran %s. Here's what it did.", r.Event, r.Ran)
	footnote := "A purchase counts when someone came through your promotion in the 7 days before they bought. Open Promotions in Vera to see it day by day."
	lines := make([]string, 0, len(figures))
	for _, f := range figures {
		lines = append(lines, f.Label+": "+f.Value)
	}
	return render(to, "How your promotion for "+r.Event+" did",
		layoutData{Heading: "your promotion's results.", Body: body, Figures: figures, Footnote: footnote},
		body+"\n\n"+strings.Join(lines, "\n")+"\n\n"+footnote)
}

// Count is a number with its thousands marked: 12,480.
func Count(n int64) string { return strings.TrimPrefix(Naira(n*100), "₦") }

// StallInvitation tells a vendor an organiser wants them at an event.
func StallInvitation(to, eventName, stallName, cost, note, payBy string) Message {
	body := fmt.Sprintf("The organiser of %s would like you to take a %s stall. %s Open Vera to accept or decline by %s.", eventName, stallName, cost, payBy)
	if note != "" {
		body += "\n\nTheir note: " + note
	}
	return render(to, "You're invited to sell at "+eventName,
		layoutData{Heading: "you're invited to sell.", Body: body, Footnote: "You're getting this because you have a shop on Vera."},
		body)
}

// StallReminder tells a vendor the date to accept or pay by is close.
func StallReminder(to, title, message string) Message {
	return render(to, title,
		layoutData{Heading: "your stall is waiting.", Body: title + ". " + message, Footnote: "You're getting this because you have a shop on Vera."},
		title+". "+message)
}
