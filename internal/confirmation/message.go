// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package confirmation

import (
	htmltemplate "html/template"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// details is what the email says. It holds personal data (the first name and
// confirmation number): it is rendered and sent, never logged.
type details struct {
	FirstName          string
	EventName          string
	Dates              string
	Venue              []string
	Ticket             string
	ConfirmationNumber string
	MyEventsURL        string
}

func newDetails(event *cvent.Event, attendee *cvent.Attendee, confirmationNumber, myEvents string) details {
	d := details{
		FirstName:          strings.TrimSpace(attendee.FirstName),
		EventName:          oneLine(event.Name),
		Dates:              eventDates(event),
		Ticket:             attendee.TicketName(),
		ConfirmationNumber: confirmationNumber,
		MyEventsURL:        myEvents,
	}
	for _, line := range []string{event.Venue.Name, event.Venue.Address1, event.Venue.City} {
		if line = strings.TrimSpace(line); line != "" {
			d.Venue = append(d.Venue, line)
		}
	}
	return d
}

// eventDates shows the event's days in its own time zone, or in UTC when it
// has none Go knows. Empty when Cvent gave no readable start.
func eventDates(e *cvent.Event) string {
	// No time zone loads as UTC.
	loc, err := time.LoadLocation(e.Timezone)
	if err != nil {
		loc = time.UTC
	}
	start, err := time.Parse(time.RFC3339, e.StartDate)
	if err != nil {
		return ""
	}
	start = start.In(loc)
	const day = "Monday, January 2, 2006"
	end, err := time.Parse(time.RFC3339, e.EndDate)
	if err != nil {
		return start.Format(day)
	}
	end = end.In(loc)
	if end.Format(time.DateOnly) <= start.Format(time.DateOnly) {
		return start.Format(day)
	}
	return start.Format(day) + " – " + end.Format(day)
}

// oneLine joins s's words with single spaces, so a name cannot break the
// subject header.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func (d details) subject() string {
	if d.EventName == "" {
		return "Your event registration is confirmed"
	}
	return "Your registration for " + d.EventName + " is confirmed"
}

const textBody = `{{if .FirstName}}Hi {{.FirstName}},{{else}}Hello,{{end}}

Your registration{{if .EventName}} for {{.EventName}}{{end}} is confirmed.
{{if .Dates}}
Dates: {{.Dates}}{{end}}{{if .Venue}}
Venue: {{range $i, $l := .Venue}}{{if $i}}, {{end}}{{$l}}{{end}}{{end}}{{if .Ticket}}
Ticket: {{.Ticket}}{{end}}
Confirmation number: {{.ConfirmationNumber}}

See your registration in My Events: {{.MyEventsURL}}

You are receiving this email because you registered for this event on LFX.
`

// htmlBody follows the layout of LF's own event confirmation emails: a white
// 700px card on a light grey page, full-width blue section bars, bold labels
// and rounded buttons. It uses only inline styles and tables, which email
// clients keep, and no images, so nothing is blocked or fetched.
const htmlBody = `<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"></head>
<body style="margin: 0; padding: 0; background-color: #eff0f2;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background-color: #eff0f2;">
<tr><td align="center" style="padding: 0;">
<table role="presentation" width="700" cellpadding="0" cellspacing="0" border="0" style="width: 100%; max-width: 700px; background-color: #ffffff; font-family: Arial, Helvetica, sans-serif; font-size: 14px; line-height: 1.5; color: #000000;">
<tr><td align="center" style="padding: 24px 20px 12px; font-size: 22px; font-weight: bold; color: #003764; letter-spacing: 1px;">THE LINUX FOUNDATION</td></tr>
<tr><td style="padding: 12px 20px;">
<p style="margin: 0 0 12px;">{{if .FirstName}}Hi {{.FirstName}},{{else}}Hello,{{end}}</p>
<p style="margin: 0;">Thank you for registering{{if .EventName}} for <strong>{{.EventName}}</strong>{{end}}. Your registration is confirmed.</p>
</td></tr>
<tr><td align="center" style="padding: 8px 20px; background-color: #0077cc; color: #ffffff; font-size: 16px; font-weight: bold;">EVENT DETAILS</td></tr>
<tr><td style="padding: 16px 20px;">
{{- if .EventName}}<strong>Event:</strong> {{.EventName}}<br>{{end}}
{{- if .Dates}}<strong>Dates:</strong> {{.Dates}}<br>{{end}}
{{- if .Venue}}<strong>Venue:</strong> {{range $i, $l := .Venue}}{{if $i}}, {{end}}{{$l}}{{end}}<br>{{end}}
</td></tr>
<tr><td align="center" style="padding: 8px 20px; background-color: #0077cc; color: #ffffff; font-size: 16px; font-weight: bold;">REGISTRATION DETAILS</td></tr>
<tr><td style="padding: 16px 20px;">
{{- if .Ticket}}<strong>Ticket:</strong> {{.Ticket}}<br>{{end}}
<strong>Confirmation number:</strong> {{.ConfirmationNumber}}
</td></tr>
<tr><td align="center" style="padding: 4px 20px 24px;">
<a href="{{.MyEventsURL}}" style="display: inline-block; padding: 10px 20px; background-color: #06789a; border: 1px solid #000000; border-radius: 10px; color: #ffffff; font-size: 14px; font-weight: bold; text-decoration: none;">SEE YOUR REGISTRATION IN MY EVENTS</a>
</td></tr>
<tr><td style="padding: 16px 20px 24px; border-top: 1px solid #eff0f2; font-size: 12px; color: #666666;">You are receiving this email because you registered for this event on LFX.</td></tr>
</table>
</td></tr>
</table>
</body>
</html>
`

var (
	textTemplate = texttemplate.Must(texttemplate.New("text").Parse(textBody))
	htmlTemplate = htmltemplate.Must(htmltemplate.New("html").Parse(htmlBody))
)

// render returns the email's text and HTML bodies.
func (d details) render() (text, html string, err error) {
	var t, h strings.Builder
	if err := textTemplate.Execute(&t, d); err != nil {
		return "", "", err
	}
	if err := htmlTemplate.Execute(&h, d); err != nil {
		return "", "", err
	}
	return t.String(), h.String(), nil
}
