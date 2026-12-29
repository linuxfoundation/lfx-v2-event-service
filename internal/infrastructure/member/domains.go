// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package member reads organizations from the platform member service.
package member

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// readTimeout bounds one organization read.
const readTimeout = 10 * time.Second

// ErrUnavailable means the organization could not be read.
var ErrUnavailable = errors.New("member service unavailable")

// Requester sends a NATS request and waits for its reply.
type Requester interface {
	RequestWithContext(ctx context.Context, subject string, data []byte) (*nats.Msg, error)
}

// Reader reads organizations from the member service over NATS.
type Reader struct {
	nc Requester
}

// NewReader returns a Reader that sends its requests on nc.
func NewReader(nc Requester) *Reader { return &Reader{nc: nc} }

// Company returns the company's name and its email domains, lowercased and
// without a leading "www.". The name is empty, and there are no domains, when
// the organization has none or the member service does not send them.
func (r *Reader) Company(ctx context.Context, companyUID string) (string, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	data, err := json.Marshal(map[string]string{"id": companyUID})
	if err != nil {
		return "", nil, err
	}
	msg, err := r.nc.RequestWithContext(ctx, constants.MemberB2BOrgLookupSubject, data)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	var reply struct {
		ID            string   `json:"id"`
		Name          string   `json:"name"`
		PrimaryDomain string   `json:"primary_domain"`
		DomainAliases []string `json:"domain_aliases"`
		Error         string   `json:"error"`
	}
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return "", nil, fmt.Errorf("%w: unreadable reply", ErrUnavailable)
	}
	if reply.Error != "" || reply.ID != companyUID {
		return "", nil, fmt.Errorf("%w: organization not read", ErrUnavailable)
	}
	var out []string
	for _, domain := range append([]string{reply.PrimaryDomain}, reply.DomainAliases...) {
		domain = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(domain)), "www.")
		if domain != "" && !slices.Contains(out, domain) {
			out = append(out, domain)
		}
	}
	return strings.TrimSpace(reply.Name), out, nil
}
