// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package member

import (
	"context"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

type fakeRequester struct{ reply string }

func (f fakeRequester) RequestWithContext(_ context.Context, subject string, data []byte) (*nats.Msg, error) {
	if subject != constants.MemberB2BOrgLookupSubject || string(data) != `{"id":"0014100000Te2QKAAZ"}` {
		return nil, nats.ErrNoResponders
	}
	return &nats.Msg{Data: []byte(f.reply)}, nil
}

func TestCompany(t *testing.T) {
	const id = "0014100000Te2QKAAZ"
	for name, tc := range map[string]struct {
		reply string
		name  string
		want  []string
		fails bool
	}{
		"domains": {reply: `{"id":"` + id + `","primary_domain":"WWW.Example.com","domain_aliases":["example.org","example.com"]}`,
			want: []string{"example.com", "example.org"}},
		"named": {reply: `{"id":"` + id + `","name":" Example Corp ","primary_domain":"example.com"}`,
			name: "Example Corp", want: []string{"example.com"}},
		"none":        {reply: `{"id":"` + id + `"}`},
		"error":       {reply: `{"error":"b2b org not found"}`, fails: true},
		"another org": {reply: `{"id":"0014100000Te2QLAAZ","primary_domain":"example.com"}`, fails: true},
		"unreadable":  {reply: `nope`, fails: true},
	} {
		company, got, err := NewReader(fakeRequester{tc.reply}).Company(context.Background(), id)
		assert.Equal(t, tc.name, company, name)
		assert.Equal(t, tc.want, got, name)
		assert.Equal(t, tc.fails, err != nil, name)
	}
}
