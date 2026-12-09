package mail

import (
	"bytes"
	"fmt"
	"html/template"
)

// A plain, readable layout. The full Vera email design from the first
// backend is ported with the notifications milestone.
var layout = template.Must(template.New("layout").Parse(`<!doctype html>
<html><body style="margin:0;background:#F5F3EF;font-family:-apple-system,Segoe UI,Helvetica,Arial,sans-serif;color:#16150F">
<div style="max-width:480px;margin:0 auto;padding:40px 24px">
<p style="font-size:22px;font-weight:800;margin:0 0 32px">vera</p>
<p style="font-size:26px;font-weight:800;line-height:1.1;margin:0 0 16px">{{.Heading}}</p>
<p style="font-size:16px;line-height:1.5;margin:0 0 24px">{{.Body}}</p>
{{if .Code}}<p style="font-size:36px;font-weight:800;letter-spacing:6px;background:#16150F;color:#F5F3EF;border-radius:16px;padding:20px;text-align:center;margin:0 0 24px">{{.Code}}</p>{{end}}
<p style="font-size:13px;line-height:1.5;color:#7A786C;margin:0">{{.Footnote}}</p>
</div></body></html>`))

type layoutData struct {
	Heading, Body, Code, Footnote string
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
