// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Command smoke calls every endpoint of the event service once and reports
// what each answered.
//
// Against a deployment, give its base URL, an LFX event UID configured for
// native registration there, and a bearer token Heimdall accepts:
//
//	SMOKE_TOKEN=... go run ./scripts/smoke -base https://lfx-api.dev.example.org -event <uid>
//
// Without -write it only reads: the form, the person's registration and the
// webhook checks. The health checks run only with -local, since a deployment
// serves them inside the cluster, not on its public route. With -write it registers the token's
// person, edits and cancels the registration, so use a test account and a
// test event only. Give the webhook token with SMOKE_WEBHOOK_TOKEN to check
// the webhook endpoints. Give -link-code, the event's Cvent web link code,
// to resolve it by, and -unserved, the Cvent event ID of an Active event not
// configured there, to check it resolves as not_served.
//
// With -local it starts the built service itself (-binary) against sandbox
// Cvent, with credentials read from -vars, an embedded NATS, and fake JWKS,
// profile, email and indexer services, and signs its own tokens for a fake
// @example.com person. -local implies -write.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
)

func main() {
	os.Exit(smoke())
}

// smoke runs the checks and returns the exit code, so that the local stack is
// stopped before the program exits.
func smoke() int {
	base := flag.String("base", "", "base URL of the event service (not with -local)")
	event := flag.String("event", "", "LFX event UID configured for native registration (not with -local)")
	write := flag.Bool("write", false, "register, edit and cancel as the token's person")
	local := flag.Bool("local", false, "start the service locally against sandbox Cvent")
	binary := flag.String("binary", "bin/lfx-v2-event-service", "service binary, with -local")
	vars := flag.String("vars", "bin/.vars", "sandbox Cvent credentials file, with -local")
	linkCode := flag.String("link-code", "", "the event's Cvent web link code, to resolve it by (set with -local)")
	unserved := flag.String("unserved", "", "Cvent event ID of an Active event not configured, to resolve as not_served")
	editQuestion := flag.String("edit-question", "",
		"ID of a one-line text question to edit (default: the first); Cvent may refuse free text for a question with a format rule")
	flag.Parse()

	r := &runner{base: strings.TrimRight(*base, "/"), event: *event, write: *write,
		linkCode: *linkCode, unserved: *unserved, editQuestion: *editQuestion,
		token: os.Getenv("SMOKE_TOKEN"), webhookToken: os.Getenv("SMOKE_WEBHOOK_TOKEN"),
		client: &http.Client{Timeout: 60 * time.Second}}
	if *local {
		st, err := startLocal(*binary, *vars)
		if err != nil {
			fmt.Fprintln(os.Stderr, "local stack:", err)
			return 2
		}
		defer st.stop()
		r.base, r.event, r.token, r.webhookToken, r.write, r.local = st.base, st.eventUID, st.token, st.webhookToken, true, st
		if r.linkCode == "" {
			r.linkCode = sandboxLinkCode
		}
		fmt.Printf("service logs: %s\n", st.logPath)
	}
	if r.base == "" || r.event == "" {
		fmt.Fprintln(os.Stderr, "give -base and -event, or -local")
		return 2
	}
	r.run()
	if !r.report() {
		return 1
	}
	return 0
}

type result struct {
	endpoint, check, got string
	ok                   bool
	skipped              bool
}

type runner struct {
	base, event, token, webhookToken string
	linkCode, unserved, editQuestion string
	write                            bool
	client                           *http.Client
	local                            *stack
	results                          []result
}

func (r *runner) add(endpoint, check string, ok bool, got string) {
	r.results = append(r.results, result{endpoint: endpoint, check: check, ok: ok, got: got})
}

func (r *runner) skip(endpoint, why string) {
	r.results = append(r.results, result{endpoint: endpoint, check: why, skipped: true, ok: true})
}

// call sends a request and decodes a JSON reply into a map, when there is one.
func (r *runner) call(method, path, token string, body any, headers map[string]string) (int, map[string]any, string) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, rd)
	if err != nil {
		return 0, nil, err.Error()
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := r.client.Do(req)
	if err != nil {
		return 0, nil, err.Error()
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return res.StatusCode, m, strings.TrimSpace(string(raw))
}

func (r *runner) run() {
	ev := "/events/" + r.event
	if r.local != nil {
		code, _, _ := r.call(http.MethodGet, "/livez", "", nil, nil)
		r.add("GET /livez", "200", code == 200, fmt.Sprint(code))
		code, _, raw := r.call(http.MethodGet, "/readyz", "", nil, nil)
		r.add("GET /readyz", "200 (NATS up)", code == 200, fmt.Sprint(code, " ", short(raw)))
	} else {
		// A deployment's route serves only the API: Kubernetes probes the
		// health endpoints inside the cluster.
		r.skip("GET /livez, GET /readyz", "not on a deployment's public route")
	}

	code, _, _ := r.call(http.MethodGet, ev+"/registration-form", "", nil, nil)
	r.add("GET /events/{event_uid}/registration-form", "401 without a token", code == 401, fmt.Sprint(code))
	if r.token == "" {
		r.skip("(authenticated endpoints)", "no SMOKE_TOKEN given")
		r.webhooks()
		return
	}
	code, form, raw := r.call(http.MethodGet, ev+"/registration-form", r.token, nil, nil)
	tickets, _ := form["tickets"].([]any)
	r.add("GET /events/{event_uid}/registration-form", "200 with a ticket", code == 200 && len(tickets) > 0,
		fmt.Sprintf("%d, %d tickets, %d questions, contact prefill %v", code, len(tickets), len(list(form, "questions")),
			form["contact"] != nil)+errText(code, raw))

	r.resolve()

	code, _, raw = r.call(http.MethodGet, ev+"/registration", r.token, nil, nil)
	r.add("GET /events/{event_uid}/registration", "404 or 200 before registering", code == 404 || code == 200,
		fmt.Sprint(code)+errText(code, raw))

	r.webhooks()
	if !r.write {
		r.skip("POST /events/{event_uid}/registrations", "read-only run (give -write)")
		return
	}
	if code != 404 {
		r.skip("POST /events/{event_uid}/registrations", "the person is already registered for this event")
		return
	}
	if len(tickets) == 0 {
		r.skip("POST /events/{event_uid}/registrations", "no ticket offered")
		return
	}
	uid := r.register(ev, form, tickets[0].(map[string]any))
	if uid == "" {
		return
	}
	reg := "/registrations/" + uid
	confirmed := r.waitStatus(reg, "confirmed", 4*time.Minute)
	if !confirmed {
		return
	}
	code, mine, raw := r.call(http.MethodGet, ev+"/registration", r.token, nil, nil)
	r.add("GET /events/{event_uid}/registration", "200 Accepted with a confirmation number",
		code == 200 && mine["status"] == "Accepted" && mine["confirmation_number"] != "",
		fmt.Sprint(code, " ", mine["status"], " ", mine["event_name"])+errText(code, raw))

	r.edit(reg)

	code, c, raw := r.call(http.MethodDelete, reg, r.token, nil, nil)
	r.add("DELETE /registrations/{registration_uid}", "200 or 202", code == 200 || code == 202,
		fmt.Sprint(code, " ", c["status"], " ", c["next_action"])+errText(code, raw))
	if code == 200 || code == 202 {
		r.waitStatus(reg, "cancelled", 4*time.Minute)
	}
	if r.local != nil {
		r.local.checkSideEffects(r)
	}
}

func (r *runner) register(ev string, form, ticket map[string]any) string {
	body := map[string]any{
		"registration_type_id": ticket["registration_type_id"],
		"admission_item_id":    ticket["admission_item_id"],
		"form_revision":        form["form_revision"],
		"answers":              requiredAnswers(form),
	}
	if contact, ok := form["contact"].(map[string]any); ok {
		body["contact"] = contact
	}
	key := map[string]string{"Idempotency-Key": uuid.NewString()}
	path := ev + "/registrations"
	code, res, raw := r.call(http.MethodPost, path, r.token, body, key)
	uid, _ := res["registration_uid"].(string)
	r.add("POST /events/{event_uid}/registrations", "200 or 202 with a registration UID",
		(code == 200 || code == 202) && uid != "", fmt.Sprint(code, " ", res["status"], " ", res["next_action"])+errText(code, raw))
	if uid == "" {
		return ""
	}
	code, again, _ := r.call(http.MethodPost, path, r.token, body, key)
	r.add("POST /events/{event_uid}/registrations", "same key replayed: same registration",
		(code == 200 || code == 202) && again["registration_uid"] == uid, fmt.Sprint(code))
	return uid
}

// requiredAnswers answers each required question with its first choice, or
// a fixed text.
func requiredAnswers(form map[string]any) []map[string]any {
	out := []map[string]any{}
	for _, q := range list(form, "questions") {
		q := q.(map[string]any)
		if q["required"] != true {
			continue
		}
		value := "smoke test"
		if choices := list(q, "choices"); len(choices) > 0 {
			value, _ = choices[0].(map[string]any)["text"].(string)
		}
		out = append(out, map[string]any{"question_id": q["id"], "values": []string{value}})
	}
	return out
}

func (r *runner) waitStatus(reg, want string, limit time.Duration) bool {
	start := time.Now()
	var last string
	for time.Since(start) < limit {
		code, st, raw := r.call(http.MethodGet, reg+"/status", r.token, nil, nil)
		if code != 200 {
			r.add("GET /registrations/{registration_uid}/status", "200", false, fmt.Sprint(code)+errText(code, raw))
			return false
		}
		last = fmt.Sprint(st["status"], " ", st["next_action"], " ", st["error_code"])
		if st["status"] == want {
			r.add("GET /registrations/{registration_uid}/status", want,
				true, fmt.Sprintf("%s after %s", want, time.Since(start).Round(time.Second)))
			return true
		}
		if st["status"] == "rejected" || st["status"] == "failed_needs_attention" {
			break
		}
		time.Sleep(5 * time.Second)
	}
	r.add("GET /registrations/{registration_uid}/status", want, false,
		fmt.Sprintf("%s after %s", last, time.Since(start).Round(time.Second)))
	return false
}

func (r *runner) edit(reg string) {
	code, form, raw := r.call(http.MethodGet, reg+"/form", r.token, nil, nil)
	r.add("GET /registrations/{registration_uid}/form", "200", code == 200,
		fmt.Sprintf("%d, %d questions, %d answers shown, %d hidden", code, len(list(form, "questions")),
			len(list(form, "answers")), len(list(form, "hidden_answers")))+errText(code, raw))
	if code != 200 {
		return
	}
	var qid string
	for _, q := range list(form, "questions") {
		if q := q.(map[string]any); q["type"] == "OpenEndedTextOneLine" &&
			(r.editQuestion == "" || strings.EqualFold(fmt.Sprint(q["id"]), r.editQuestion)) {
			qid, _ = q["id"].(string)
			break
		}
	}
	if qid == "" && r.editQuestion != "" {
		r.add("PUT /registrations/{registration_uid}", "-edit-question is a one-line text question of the form", false,
			"not on the form")
		return
	}
	if qid == "" {
		r.skip("PUT /registrations/{registration_uid}", "no one-line text question to edit")
		return
	}
	body := map[string]any{"form_revision": form["form_revision"],
		"answers": []map[string]any{{"question_id": qid, "values": []string{"smoke edit " + time.Now().UTC().Format(time.RFC3339)}}}}
	code, res, raw := r.call(http.MethodPut, reg, r.token, body, nil)
	r.add("PUT /registrations/{registration_uid}", "200 confirmed", code == 200 && res["status"] == "confirmed",
		fmt.Sprint(code, " ", res["status"], " ", res["next_action"])+errText(code, raw))
}

// resolve finds the event by its configured key, then by the Cvent event
// the service returns for it, and expects the same event both times.
func (r *runner) resolve() {
	const name = "GET /events/resolve"
	code, byKey, raw := r.call(http.MethodGet, "/events/resolve?"+url.Values{"slug": {r.event}}.Encode(), r.token, nil, nil)
	uid, _ := byKey["event_uid"].(string)
	r.add(name, "200 by the event's key", code == 200 && uid != "", fmt.Sprintf("%d, event_uid %s", code, uid)+errText(code, raw))
	cventID, _ := byKey["cvent_event_id"].(string)
	if code != 200 || cventID == "" {
		r.skip(name+" by Cvent event ID", "no Cvent event returned")
		return
	}
	code, byID, raw := r.call(http.MethodGet, "/events/resolve?"+url.Values{"cvent_event_id": {cventID}}.Encode(), r.token, nil, nil)
	again, _ := byID["event_uid"].(string)
	r.add(name, "200 by its Cvent event ID, the same event", code == 200 && again == uid,
		fmt.Sprintf("%d, event_uid %s", code, again)+errText(code, raw))

	if r.linkCode == "" {
		r.skip(name+" by link code", "no -link-code given")
	} else {
		code, byCode, raw := r.call(http.MethodGet, "/events/resolve?"+url.Values{"link_code": {r.linkCode}}.Encode(), r.token, nil, nil)
		again, _ := byCode["event_uid"].(string)
		r.add(name, "200 by its link code, the same event", code == 200 && again == uid,
			fmt.Sprintf("%d, event_uid %s", code, again)+errText(code, raw))
	}
	code, unknown, _ := r.call(http.MethodGet, "/events/resolve?"+url.Values{"link_code": {"zz0smoke0zz"}}.Encode(), r.token, nil, nil)
	r.add(name, "404 not_found for an unknown link code", code == 404 && unknown["code"] == "not_found",
		fmt.Sprint(code, " ", unknown["code"]))
	if r.unserved == "" {
		r.skip(name+" not_served", "no -unserved given")
		return
	}
	code, other, raw := r.call(http.MethodGet, "/events/resolve?"+url.Values{"cvent_event_id": {r.unserved}}.Encode(), r.token, nil, nil)
	link, _ := other["registration_url"].(string)
	r.add(name, "404 not_served with a registration URL for an Active event not configured",
		code == 404 && other["code"] == "not_served" && strings.HasPrefix(link, "https://"),
		fmt.Sprint(code, " ", other["code"], " ", link)+errText(code, raw))
}

func (r *runner) webhooks() {
	if r.webhookToken == "" {
		code, _, _ := r.call(http.MethodGet, "/webhooks/cvent", "", nil, nil)
		r.add("GET /webhooks/cvent", "404 while no webhook token is set, or 401", code == 404 || code == 401,
			fmt.Sprint(code, " (no SMOKE_WEBHOOK_TOKEN given)"))
		r.skip("POST /webhooks/cvent", "no SMOKE_WEBHOOK_TOKEN given")
		return
	}
	auth := map[string]string{"Authorization": r.webhookToken}
	wrong := map[string]string{"Authorization": "smoke-wrong-token-" + uuid.NewString()}
	code, _, _ := r.call(http.MethodGet, "/webhooks/cvent", "", nil, auth)
	r.add("GET /webhooks/cvent", "200 with the token", code == 200, fmt.Sprint(code))
	code, _, _ = r.call(http.MethodGet, "/webhooks/cvent", "", nil, wrong)
	r.add("GET /webhooks/cvent", "401 with a wrong token", code == 401, fmt.Sprint(code))

	msgID := uuid.NewString()
	ignored := map[string]any{"eventType": "SmokeTest", "messageStub": msgID, "messageTime": time.Now().UTC().Format(time.RFC3339)}
	// LF's live Cvent account posts to the configured URL itself.
	code, _, raw := r.call(http.MethodPost, "/webhooks/cvent", "", ignored, auth)
	r.add("POST /webhooks/cvent", "200 for a message it ignores", code == 200, fmt.Sprint(code)+errText(code, raw))
	code, _, _ = r.call(http.MethodPost, "/webhooks/cvent", "", ignored, wrong)
	r.add("POST /webhooks/cvent", "401 with a wrong token", code == 401, fmt.Sprint(code))
	code, _, raw = r.call(http.MethodPost, "/webhooks/cvent/SmokeTest/"+msgID, "", ignored, auth)
	r.add("POST /webhooks/cvent/{*route}", "200 for a message it ignores", code == 200, fmt.Sprint(code)+errText(code, raw))
	code, _, _ = r.call(http.MethodPost, "/webhooks/cvent/InviteeOrGuestAccepted/"+msgID, "",
		map[string]any{"eventType": "InviteeOrGuestAccepted", "message": []map[string]string{{}}}, auth)
	r.add("POST /webhooks/cvent/{*route}", "422 for a registration message without IDs", code == 422, fmt.Sprint(code))
}

func (r *runner) report() bool {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "RESULT\tENDPOINT\tEXPECTED\tGOT")
	ok := true
	for _, res := range r.results {
		mark := "PASS"
		switch {
		case res.skipped:
			mark = "SKIP"
		case !res.ok:
			mark, ok = "FAIL", false
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", mark, res.endpoint, res.check, res.got)
	}
	_ = w.Flush()
	return ok
}

func list(m map[string]any, key string) []any {
	l, _ := m[key].([]any)
	return l
}

func errText(code int, raw string) string {
	if code >= 200 && code < 300 {
		return ""
	}
	return " " + short(raw)
}

func short(s string) string {
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
}
