// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package profile

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// connect returns a connection to a fresh NATS server and, when reply is set,
// answers profile reads with it.
func connect(t *testing.T, reply string) (*nats.Conn, *[]string) {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(5*time.Second))
	t.Cleanup(srv.Shutdown)
	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	asked := &[]string{}
	if reply != "" {
		sub, err := nc.Subscribe(constants.AuthUserMetadataSubject, func(m *nats.Msg) {
			*asked = append(*asked, string(m.Data))
			_ = m.Respond([]byte(reply))
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
		require.NoError(t, nc.Flush())
	}
	return nc, asked
}

func TestProfileIsReadByUsername(t *testing.T) {
	nc, asked := connect(t, `{"success": true, "data": {"name": "Jane Doe", "given_name": " Jane ",
		"family_name": "Doe", "job_title": "Engineer", "organization": "Acme", "address": "1 Main St",
		"city": "Springfield", "state_province": "California", "postal_code": "90210",
		"country": "United States", "t_shirt_size": "L"}}`)

	p, err := NewReader(nc).Profile(context.Background(), "jdoe")

	require.NoError(t, err)
	assert.Equal(t, []string{"jdoe"}, *asked)
	assert.Equal(t, Profile{GivenName: "Jane", FamilyName: "Doe", JobTitle: "Engineer", Organization: "Acme",
		Address: "1 Main St", City: "Springfield", StateProvince: "California", PostalCode: "90210",
		Country: "United States"}, p)
}

func TestProfileReadFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		reply       string
		unavailable bool
	}{
		"user not found":    {reply: `{"success": false, "error": "user not found"}`},
		"refused otherwise": {reply: `{"success": false, "error": "invalid token"}`, unavailable: true},
		"unreadable":        {reply: `not json`, unavailable: true},
		"no success field":  {reply: `{"data": {}}`, unavailable: true},
		"nobody answers":    {unavailable: true},
	} {
		t.Run(name, func(t *testing.T) {
			nc, _ := connect(t, tc.reply)

			p, err := NewReader(nc).Profile(context.Background(), "jdoe")

			if tc.unavailable {
				assert.ErrorIs(t, err, ErrUnavailable)
				assert.NotContains(t, err.Error(), "jdoe", "errors do not name the person")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, Profile{}, p, "a person not found has an empty profile")
		})
	}
}

func TestUsernameIsLookedUpByEmail(t *testing.T) {
	for name, tc := range map[string]struct {
		reply    string
		username string
		err      error
	}{
		"found":               {reply: "jdoe", username: "jdoe"},
		"no account":          {reply: `{"success": false, "error": "user not found"}`, err: ErrNoAccount},
		"refused otherwise":   {reply: `{"success": false, "error": "auth_service_unavailable"}`, err: ErrUnavailable},
		"unreadable":          {reply: `{`, err: ErrUnavailable},
		"empty":               {reply: " ", err: ErrUnavailable},
		"unsafe for an owner": {reply: "user:*", err: ErrUnavailable},
		"nobody answers":      {err: ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			nc, _ := connect(t, "")
			var asked string
			if tc.reply != "" {
				_, err := nc.Subscribe(constants.AuthEmailToUsernameSubject, func(m *nats.Msg) {
					asked = string(m.Data)
					_ = m.Respond([]byte(tc.reply))
				})
				require.NoError(t, err)
				require.NoError(t, nc.Flush())
			}

			username, err := NewReader(nc).Username(context.Background(), "jdoe@example.com")

			assert.Equal(t, tc.username, username)
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err)
				assert.NotContains(t, err.Error(), "jdoe", "errors do not name the person")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "jdoe@example.com", asked)
		})
	}
}

func TestCountryAndRegionCodes(t *testing.T) {
	for name, tc := range map[string]struct {
		profile Profile
		country string
		region  string
	}{
		"US label and state":    {Profile{Country: "United States", StateProvince: "California"}, "US", "CA"},
		"codes as entered":      {Profile{Country: "us", StateProvince: "ca"}, "US", "CA"},
		"apostrophe in label":   {Profile{Country: "Cote d'Ivoire"}, "CI", ""},
		"region outside the US": {Profile{Country: "Germany", StateProvince: "Bavaria"}, "DE", ""},
		"unknown country":       {Profile{Country: "Narnia", StateProvince: "California"}, "", ""},
		"unknown US state":      {Profile{Country: "United States", StateProvince: "Atlantis"}, "US", ""},
		"empty":                 {Profile{}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.country, tc.profile.CountryCode())
			assert.Equal(t, tc.region, tc.profile.RegionCode(), "Cvent takes codes; a name is never sent as one")
		})
	}
}

func TestKnownCodes(t *testing.T) {
	assert.True(t, IsCountryCode("US"))
	assert.True(t, IsCountryCode("JP"))
	assert.False(t, IsCountryCode("us"), "codes are upper case, as Cvent requires")
	assert.False(t, IsCountryCode("United States"))
	assert.False(t, IsCountryCode(""))
	assert.True(t, IsUSStateCode("CA"))
	assert.False(t, IsUSStateCode("California"))
	assert.False(t, IsUSStateCode("ZZ"))
}
