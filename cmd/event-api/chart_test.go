// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
)

// render renders the chart with the given --set values.
func render(t *testing.T, set ...string) string {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is required to check the chart in CI")
		}
		t.Skip("helm is not installed")
	}
	args := []string{"template", "test", "../../charts/lfx-v2-event-service"}
	for _, s := range set {
		args = append(args, "--set", s)
	}
	out, err := exec.Command(helm, args...).CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

// companyCodeRoutes are the served company code routes, as rules write them.
func companyCodeRoutes(t *testing.T) map[string]string {
	t.Helper()
	server := svcsvr.New(&svc.Endpoints{}, goahttp.NewMuxer(), goahttp.RequestDecoder,
		goahttp.ResponseEncoder, nil, nil)
	routes := map[string]string{}
	for _, m := range server.Mounts {
		if !strings.Contains(m.Pattern, "company-codes") && !strings.Contains(m.Pattern, "company-shares") &&
			!strings.HasSuffix(m.Pattern, "/shares") {
			continue
		}
		path := strings.NewReplacer("{", ":", "}", "").Replace(m.Pattern)
		routes[m.Verb+" "+path] = path
	}
	require.Len(t, routes, 12)
	return routes
}

// rules splits a rendered ruleset into one text per rule.
func rules(rendered string) []string {
	return strings.Split(rendered, "- id: ")[1:]
}

// ruleFor returns the rule matching the method and path, or "".
func ruleFor(rendered, method, path string) string {
	for _, rule := range rules(rendered) {
		if strings.Contains(rule, "- path: "+path+"\n") && strings.Contains(rule, "- "+method+"\n") {
			return rule
		}
	}
	return ""
}

// Every route needs its own Heimdall rule, or the gateway refuses it (#141).
func TestChartCompanyCodeRules(t *testing.T) {
	on := render(t, "companyCodes.enabled=true")
	for route, path := range companyCodeRoutes(t) {
		method, _, _ := strings.Cut(route, " ")
		rule := ruleFor(on, method, path)
		require.NotEmpty(t, rule, "no rule for %s", route)
		// A person's own codes need no relation: the service answers only
		// those shared with their verified addresses.
		if path == "/me/company-codes" {
			assert.Contains(t, rule, "authenticator: oidc", route)
			assert.NotContains(t, rule, "anonymous", route)
			continue
		}
		assert.Contains(t, rule, "authorizer: openfga_check", route)
		assert.NotContains(t, rule, "allow_all", route)
		if strings.Contains(path, ":company_uid") {
			relation := "writer"
			if route == "GET "+path && (strings.HasSuffix(path, "/shares") || strings.Contains(path, "company-shares")) {
				relation = "auditor"
			}
			assert.Contains(t, rule, "relation: "+relation, route)
			assert.Contains(t, rule, `object: "b2b_org:{{- .Request.URL.Captures.company_uid -}}"`, route)
		} else {
			assert.Contains(t, rule, `relation: "member"`, route)
			assert.Contains(t, rule, `object: "team:events"`, route)
		}
	}
	assert.Contains(t, on, "bucket: event-company-codes")

	other := render(t, "companyCodes.enabled=true", "companyCodes.issuer.object=team:other")
	assert.Contains(t, other, `object: "team:other"`)

	// The gateway sends /me/company-codes here only while codes are on.
	assert.Contains(t, on, "value: /me/company-codes")

	off := render(t, "eventRegistration.enabled=true")
	assert.NotContains(t, off, "/me/company-codes")
	assert.NotContains(t, off, "company-codes/")
	assert.NotContains(t, off, "/company-codes")
	assert.NotContains(t, off, "/company-shares")
	assert.NotContains(t, off, "/shares")
	assert.NotContains(t, off, "bucket: event-company-codes")
}

// The event list has its own rule, on the exact path, for signed-in users.
func TestChartEventListRule(t *testing.T) {
	rule := ruleFor(render(t), "GET", "/events")
	require.NotEmpty(t, rule)
	assert.Contains(t, rule, "events:list")
	assert.Contains(t, rule, "authenticator: oidc")
	assert.Contains(t, rule, "authorizer: allow_all")
}

// The public event needs no signed-in user.
func TestChartPublicEventRule(t *testing.T) {
	rule := ruleFor(render(t), "GET", "/events/:slug/public")
	require.NotEmpty(t, rule)
	assert.Contains(t, rule, "authenticator: anonymous_authenticator")
	assert.Contains(t, rule, "authorizer: allow_all")
}
