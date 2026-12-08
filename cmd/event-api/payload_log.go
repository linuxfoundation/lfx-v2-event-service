// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"

	"goa.design/clue/debug"

	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
)

// redactedPayload formats payloads and results for debug logging. Payloads
// can carry the caller's token or registration answers, which must never be
// logged, so only types known to be safe are logged, and without credentials.
// Any other type is redacted until it is reviewed and added here.
func redactedPayload(ctx context.Context, v any) string {
	switch v := v.(type) {
	case *svc.GetRegistrationFormPayload:
		if v == nil {
			return debug.FormatJSON(ctx, v)
		}
		safe := *v
		safe.BearerToken = nil
		return debug.FormatJSON(ctx, &safe)
	case *svc.RegistrationForm:
		if v == nil {
			return debug.FormatJSON(ctx, v)
		}
		// The form is Cvent event data, apart from the person's contact
		// details, which are personal data.
		safe := *v
		safe.Contact = nil
		return debug.FormatJSON(ctx, &safe)
	case []byte:
		// Health results.
		return debug.FormatJSON(ctx, v)
	default:
		return "<redacted>"
	}
}
