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
		Ticket:             strings.TrimSpace(attendee.AdmissionItemName),
		ConfirmationNumber: confirmationNumber,
		MyEventsURL:        myEvents,
	}
	if d.Ticket == "" {
		d.Ticket = strings.TrimSpace(attendee.RegistrationTypeName)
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

const htmlBody = `<!DOCTYPE html>
<html lang="en">
<body style="font-family: Arial, Helvetica, sans-serif; color: #1f2937; line-height: 1.5;">
<p>{{if .FirstName}}Hi {{.FirstName}},{{else}}Hello,{{end}}</p>
<p>Your registration{{if .EventName}} for <strong>{{.EventName}}</strong>{{end}} is confirmed.</p>
<table role="presentation" style="border-collapse: collapse;">
{{- if .Dates}}
<tr><td style="padding: 4px 16px 4px 0; color: #6b7280;">Dates</td><td>{{.Dates}}</td></tr>
{{- end}}{{if .Venue}}
<tr><td style="padding: 4px 16px 4px 0; color: #6b7280; vertical-align: top;">Venue</td><td>{{range $i, $l := .Venue}}{{if $i}}<br>{{end}}{{$l}}{{end}}</td></tr>
{{- end}}{{if .Ticket}}
<tr><td style="padding: 4px 16px 4px 0; color: #6b7280;">Ticket</td><td>{{.Ticket}}</td></tr>
{{- end}}
<tr><td style="padding: 4px 16px 4px 0; color: #6b7280;">Confirmation number</td><td><strong>{{.ConfirmationNumber}}</strong></td></tr>
</table>
<p><a href="{{.MyEventsURL}}">See your registration in My Events</a></p>
<p style="font-size: 12px; color: #6b7280;">You are receiving this email because you registered for this event on LFX.</p>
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
