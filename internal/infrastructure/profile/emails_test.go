// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package profile

import (
	"context"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
)

type emailsReply string

func (r emailsReply) RequestWithContext(context.Context, string, []byte) (*nats.Msg, error) {
	return &nats.Msg{Data: []byte(r)}, nil
}

func TestVerifiedEmails(t *testing.T) {
	for name, tc := range map[string]struct {
		reply string
		want  []string
		fails bool
	}{
		"only verified ones": {reply: `{"success":true,"data":{"primary_email":"p@example.com","alternate_emails":[` +
			`{"email":"a@example.com","verified":true},{"email":"b@example.com","verified":false}]}}`,
			want: []string{"a@example.com"}},
		"no such user": {reply: `{"success":false,"error":"user not found"}`},
		"failure":      {reply: `{"success":false,"error":"boom"}`, fails: true},
		"unreadable":   {reply: `nope`, fails: true},
	} {
		got, err := NewReader(emailsReply(tc.reply)).VerifiedEmails(context.Background(), "jdoe")
		assert.Equal(t, tc.want, got, name)
		assert.Equal(t, tc.fails, err != nil, name)
	}
}
