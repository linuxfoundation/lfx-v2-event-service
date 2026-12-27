// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package confirmation

import (
	htmltemplate "html/template"
	"strings"
	texttemplate "text/template"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// Share is what the email sharing a company code says (#168). It holds the
// code, in the register link, and the sender's words: it is rendered and
// sent, never logged.
type Share struct {
	CompanyName, SenderName, Message string
	// Discount is the discount as words, such as "100% off".
	Discount  string
	ExpiresOn string
	// RegisterURL is the registration page with the code.
	RegisterURL string
	Code        string
}

type shareDetails struct {
	Share
	EventName, Dates string
}

const shareTextBody = `Hello,

{{.SenderName}} at {{.CompanyName}} has shared a registration code with you{{if .EventName}} for {{.EventName}}{{end}}.
{{if .Dates}}
Dates: {{.Dates}}{{end}}
Discount: {{.Discount}}
Code: {{.Code}}
Expires: {{.ExpiresOn}}
{{if .Message}}
Message from {{.SenderName}}:
{{.Message}}
{{end}}
Register: {{.RegisterURL}}

Sign in with your LFID, or create one with this address.

You are receiving this email because someone at {{.CompanyName}} shared this code with you on LFX.
`

const shareHTMLBody = htmlStart + `<p style="margin: 0 0 12px;">Hello,</p>
<p style="margin: 0;">{{.SenderName}} at {{.CompanyName}} has shared a registration code with you{{if .EventName}} for <strong>{{.EventName}}</strong>{{end}}.</p>
</td></tr>
<tr><td style="padding: 16px 20px;">
{{- if .Dates}}<strong>Dates:</strong> {{.Dates}}<br>{{end}}
<strong>Discount:</strong> {{.Discount}}<br>
<strong>Code:</strong> {{.Code}}<br>
<strong>Expires:</strong> {{.ExpiresOn}}
</td></tr>
{{if .Message}}<tr><td style="padding: 0 20px 16px;"><strong>Message from {{.SenderName}}:</strong><br><span style="white-space: pre-wrap;">{{.Message}}</span></td></tr>
{{end}}<tr><td align="center" style="padding: 4px 20px 16px;">
<a href="{{.RegisterURL}}" style="display: inline-block; padding: 10px 20px; background-color: #06789a; border: 1px solid #000000; border-radius: 10px; color: #ffffff; font-size: 14px; font-weight: bold; text-decoration: none;">REGISTER</a>
<p style="margin: 12px 0 0;">Sign in with your LFID, or create one with this address.</p>
</td></tr>
<tr><td style="padding: 16px 20px 24px; border-top: 1px solid #eff0f2; font-size: 12px; color: #666666;">You are receiving this email because someone at {{.CompanyName}} shared this code with you on LFX.</td></tr>
` + htmlClose

var (
	shareTextTemplate = texttemplate.Must(texttemplate.New("share-text").Parse(shareTextBody))
	shareHTMLTemplate = htmltemplate.Must(htmltemplate.New("share-html").Parse(shareHTMLBody))
)

// ShareMessage renders the email sharing a code for event, without its
// recipient and sender addresses.
func ShareMessage(event *cvent.Event, s Share) (Message, error) {
	d := shareDetails{Share: s, EventName: oneLine(event.Name), Dates: eventDates(event)}
	d.SenderName, d.CompanyName = oneLine(s.SenderName), oneLine(s.CompanyName)
	var text, html strings.Builder
	if err := shareTextTemplate.Execute(&text, d); err != nil {
		return Message{}, err
	}
	if err := shareHTMLTemplate.Execute(&html, d); err != nil {
		return Message{}, err
	}
	subject := "A registration code from " + d.CompanyName
	if d.EventName != "" {
		subject += " for " + d.EventName
	}
	return Message{Subject: subject, Text: text.String(), HTML: html.String()}, nil
}
