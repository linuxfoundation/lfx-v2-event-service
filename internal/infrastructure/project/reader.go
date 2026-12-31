// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package project reads what an anonymous visitor may be told about an LFX
// project.
package project

import (
	"context"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// requestTimeout bounds one request.
const requestTimeout = 5 * time.Second

// uidPattern is a project UID. Nothing else is written into an access check,
// whose lines are separated by newlines.
var uidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// sfidPattern is a Salesforce ID, the only thing written into a mapping key.
var sfidPattern = regexp.MustCompile(`^[A-Za-z0-9]{15,18}$`)

// Requester sends a NATS request and waits for its reply.
type Requester interface {
	RequestWithContext(ctx context.Context, subject string, data []byte) (*nats.Msg, error)
}

// Host is the public face of the project an event belongs to.
type Host struct {
	Name    string
	LogoURL string
	Parent  string
}

// Reader reads projects from the project service, and who may see them from
// fga-sync, over NATS.
type Reader struct {
	nc Requester
}

// NewReader returns a Reader that sends its requests on nc.
func NewReader(nc Requester) *Reader { return &Reader{nc: nc} }

// Host returns the project's name, logo and parent name, and false unless an
// anonymous visitor may see the project. The parent is checked separately.
// Every failure omits what it was reading.
func (r *Reader) Host(ctx context.Context, projectUID string) (Host, bool) {
	if !r.public(ctx, projectUID) {
		return Host{}, false
	}
	host := Host{Name: r.attribute(ctx, constants.ProjectGetNameSubject, projectUID)}
	if host.Name == "" {
		return Host{}, false
	}
	logo := r.attribute(ctx, constants.ProjectGetLogoSubject, projectUID)
	if u, err := url.Parse(logo); err == nil && u.Scheme == "https" && u.Host != "" {
		host.LogoURL = logo
	}
	parent := r.attribute(ctx, constants.ProjectGetParentUIDSubject, projectUID)
	if r.public(ctx, parent) {
		host.Parent = r.attribute(ctx, constants.ProjectGetNameSubject, parent)
	}
	return host, true
}

// UIDForSFID returns the UID of the project with the Salesforce ID, false
// when it has none or it cannot be read.
func (r *Reader) UIDForSFID(ctx context.Context, sfid string) (string, bool) {
	if !sfidPattern.MatchString(sfid) {
		return "", false
	}
	reply, ok := r.request(ctx, constants.V1MappingSubject, "project.sfid."+sfid)
	reply = strings.TrimSpace(reply)
	// An unknown ID answers empty and a failure "error: ...".
	if !ok || !uidPattern.MatchString(reply) {
		return "", false
	}
	return reply, true
}

// public reports whether the anonymous user may view the project. The project
// service publishes that grant only for a project it holds as public.
func (r *Reader) public(ctx context.Context, projectUID string) bool {
	if !uidPattern.MatchString(projectUID) {
		return false
	}
	check := "project:" + projectUID + "#viewer@user:" + constants.AnonymousPrincipal
	reply, ok := r.request(ctx, constants.AccessCheckSubject, check)
	if !ok {
		return false
	}
	for _, line := range strings.Split(reply, "\n") {
		if line == check+"\ttrue" {
			return true
		}
	}
	return false
}

// attribute reads one project attribute; empty when it cannot be read.
func (r *Reader) attribute(ctx context.Context, subject, projectUID string) string {
	reply, ok := r.request(ctx, subject, projectUID)
	// An error reply is a JSON object, which no attribute starts with.
	reply = strings.TrimSpace(reply)
	if !ok || strings.HasPrefix(reply, "{") {
		return ""
	}
	return reply
}

func (r *Reader) request(ctx context.Context, subject, data string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	msg, err := r.nc.RequestWithContext(ctx, subject, []byte(data))
	if err != nil {
		slog.WarnContext(ctx, "project not read", "subject", subject, "error", err)
		return "", false
	}
	return string(msg.Data), true
}
