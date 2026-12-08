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
