// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package profile

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// VerifiedEmails returns the verified email addresses linked to an LFX
// username, none when there is no such user. The primary address is not
// marked verified by the reply, so it counts only when it is listed as such.
func (r *Reader) VerifiedEmails(ctx context.Context, username string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	data, err := json.Marshal(map[string]any{"user": map[string]string{"auth_token": username}})
	if err != nil {
		return nil, err
	}
	msg, err := r.nc.RequestWithContext(ctx, constants.AuthUserEmailsSubject, data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	var reply struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
		Data    struct {
			AlternateEmails []struct {
				Email    string `json:"email"`
				Verified bool   `json:"verified"`
			} `json:"alternate_emails"`
		} `json:"data"`
	}
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return nil, fmt.Errorf("%w: unreadable reply", ErrUnavailable)
	}
	if !reply.Success {
		if reply.Error == "user not found" {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: emails not read", ErrUnavailable)
	}
	var out []string
	for _, e := range reply.Data.AlternateEmails {
		if e.Verified && e.Email != "" {
			out = append(out, e.Email)
		}
	}
	return out, nil
}
