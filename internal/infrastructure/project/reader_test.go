// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package project

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

const (
	child  = "451efe4e-9322-4b58-97f5-c8e57b5b99f4"
	parent = "7cad5a8d-19d0-41a4-81a6-043453daf9ee"
)

// requester answers each "subject data" request; an absent one times out.
type requester struct {
	replies map[string]string
	asked   []string
}

func (r *requester) RequestWithContext(_ context.Context, subject string, data []byte) (*nats.Msg, error) {
	key := subject + " " + string(data)
	r.asked = append(r.asked, key)
	reply, ok := r.replies[key]
	if !ok {
		return nil, context.DeadlineExceeded
	}
	return &nats.Msg{Data: []byte(reply)}, nil
}

func check(uid string) string {
	return constants.AccessCheckSubject + " project:" + uid + "#viewer@user:_anonymous"
}

func allowed(uid string, ok string) string {
	return "project:" + uid + "#viewer@user:_anonymous\t" + ok
}

func publicReplies() map[string]string {
	return map[string]string{
		check(child): allowed(child, "true"),
		constants.ProjectGetNameSubject + " " + child:      "Test Project",
		constants.ProjectGetLogoSubject + " " + child:      "https://example.com/logo.png",
		constants.ProjectGetParentUIDSubject + " " + child: parent,
		check(parent): allowed(parent, "true"),
		constants.ProjectGetNameSubject + " " + parent: "Parent Foundation",
	}
}

func TestHostOfAPublicProject(t *testing.T) {
	host, ok := NewReader(&requester{replies: publicReplies()}).Host(context.Background(), child)
	assert.True(t, ok)
	assert.Equal(t, Host{Name: "Test Project", LogoURL: "https://example.com/logo.png", Parent: "Parent Foundation"}, host)
}

// Anything but a plain "true" for the project omits the host, and nothing
// about the project is read.
func TestHostFailsClosed(t *testing.T) {
	for name, reply := range map[string]*string{
		"not public":      ptr(allowed(child, "false")),
		"timeout":         nil,
		"empty":           ptr(""),
		"error text":      ptr("failed to extract check requests"),
		"another object":  ptr(allowed(parent, "true")),
		"missing verdict": ptr("project:" + child + "#viewer@user:_anonymous"),
	} {
		t.Run(name, func(t *testing.T) {
			replies := publicReplies()
			delete(replies, check(child))
			if reply != nil {
				replies[check(child)] = *reply
			}
			nc := &requester{replies: replies}
			_, ok := NewReader(nc).Host(context.Background(), child)
			assert.False(t, ok)
			assert.Equal(t, []string{check(child)}, nc.asked)
		})
	}
}

// The parent is checked on its own: a public project under a parent that is
// not public, or cannot be checked, shows no parent name.
func TestParentNeedsItsOwnPublicCheck(t *testing.T) {
	for name, reply := range map[string]*string{"not public": ptr(allowed(parent, "false")), "timeout": nil} {
		t.Run(name, func(t *testing.T) {
			replies := publicReplies()
			delete(replies, check(parent))
			if reply != nil {
				replies[check(parent)] = *reply
			}
			nc := &requester{replies: replies}
			host, ok := NewReader(nc).Host(context.Background(), child)
			assert.True(t, ok)
			assert.Empty(t, host.Parent)
			assert.Equal(t, "Test Project", host.Name)
			assert.False(t, slices.Contains(nc.asked, constants.ProjectGetNameSubject+" "+parent))
		})
	}
}

func TestHostFieldsThatCannotBeReadAreOmitted(t *testing.T) {
	replies := publicReplies()
	replies[constants.ProjectGetLogoSubject+" "+child] = `{"code":"not_found"}`
	delete(replies, constants.ProjectGetParentUIDSubject+" "+child)
	host, ok := NewReader(&requester{replies: replies}).Host(context.Background(), child)
	assert.True(t, ok)
	assert.Equal(t, Host{Name: "Test Project"}, host)

	replies[constants.ProjectGetNameSubject+" "+child] = `{"code":"internal"}`
	_, ok = NewReader(&requester{replies: replies}).Host(context.Background(), child)
	assert.False(t, ok, "no name, no host")

	nc := &requester{replies: publicReplies()}
	_, ok = NewReader(nc).Host(context.Background(), "x\nproject:"+child)
	assert.False(t, ok)
	assert.Empty(t, nc.asked, "only a project UID is put in a check")
}

func ptr(s string) *string { return &s }

func TestAProjectIsFoundByItsSalesforceID(t *testing.T) {
	const uid = "451efe4e-9322-4b58-97f5-c8e57b5b99f4"
	const sfid = "a0941000002wBjEAAU"
	for name, tc := range map[string]struct {
		sfid, reply string
		notPublic   bool
		fails       bool
	}{
		"mapped":     {sfid: sfid, reply: uid},
		"not mapped": {sfid: sfid, reply: "", notPublic: true, fails: true},
		"deleted":    {sfid: sfid, reply: "error: mapping_tombstoned", notPublic: true, fails: true},
		"error":      {sfid: sfid, reply: "error: connection timeout", fails: true},
		"bad ID":     {sfid: "x.y", reply: uid, notPublic: true, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			nc := &requester{replies: map[string]string{"lfx.lookup_v1_mapping project.sfid." + tc.sfid: tc.reply}}
			got, err := NewReader(nc).UIDForSFID(t.Context(), tc.sfid)
			assert.Equal(t, tc.fails, err != nil, "%v", err)
			assert.Equal(t, tc.notPublic, errors.Is(err, ErrNotPublic), "%v", err)
			if !tc.fails {
				assert.Equal(t, uid, got)
			}
		})
	}
	_, err := NewReader(&requester{}).UIDForSFID(t.Context(), sfid)
	assert.Error(t, err, "no reply")
	assert.NotErrorIs(t, err, ErrNotPublic)
}
