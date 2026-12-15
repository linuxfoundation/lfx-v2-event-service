// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	goahttp "goa.design/goa/v3/http"
	goa "goa.design/goa/v3/pkg"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// errorBody is an error response body. Goa sets the status of a designed
// error itself, so status only matters for the others. ResponseEncoder
// encodes body in its place.
type errorBody struct {
	body   any
	status int
}

func (e errorBody) StatusCode() int { return e.status }

// ResponseEncoder is goahttp.ResponseEncoder that encodes the generated body
// of an ErrorFormatter response, so an error keeps its designed shape in every
// negotiated content type.
func ResponseEncoder(ctx context.Context, w http.ResponseWriter) goahttp.Encoder {
	enc := goahttp.ResponseEncoder(ctx, w)
	return goahttp.EncodingFunc(func(v any) error {
		if e, ok := v.(errorBody); ok {
			v = e.body
		}
		return enc.Encode(v)
	})
}

// ErrorFormatter renders every error response. A designed error keeps its
// designed body. An error raised before a method runs, such as a missing
// header, a malformed body or a failed validation, becomes the designed
// invalid_request error: Goa's own messages can quote submitted values, such
// as answers, so they are never returned. Its responses must be encoded with
// ResponseEncoder.
func ErrorFormatter(ctx context.Context, err error) goahttp.Statuser {
	if body, ok := designedBody(err); ok {
		return errorBody{body: body}
	}
	var se *goa.ServiceError
	if errors.As(err, &se) && !se.Fault && !se.Timeout {
		body, _ := designedBody(&svc.BadRequestError{Code: "invalid_request",
			Message: "The request is malformed or misses a required value."})
		return errorBody{body: body, status: http.StatusBadRequest}
	}
	slog.ErrorContext(ctx, "unexpected error response", log.ErrKey, err)
	body, _ := designedBody(&svc.InternalServerError{Code: "internal_error", Message: "An unexpected error occurred."})
	return errorBody{body: body, status: http.StatusInternalServerError}
}

// designedBody returns the generated response body of a designed error. The
// bodies of one error type are the same for every method.
func designedBody(err error) (any, bool) {
	switch e := err.(type) {
	case *svc.BadRequestError:
		return svcsvr.NewCreateRegistrationBadRequestResponseBody(e), true
	case *svc.ConflictError:
		return svcsvr.NewCreateRegistrationConflictResponseBody(e), true
	case *svc.ForbiddenError:
		return svcsvr.NewCreateRegistrationForbiddenResponseBody(e), true
	case *svc.RegistrationRejectedError:
		return svcsvr.NewCreateRegistrationRegistrationRejectedResponseBody(e), true
	case *svc.InternalServerError:
		return svcsvr.NewGetRegistrationFormInternalServerErrorResponseBody(e), true
	case *svc.NotFoundError:
		return svcsvr.NewGetRegistrationFormNotFoundResponseBody(e), true
	case *svc.RateLimitedError:
		return svcsvr.NewGetRegistrationFormRateLimitedResponseBody(e), true
	case *svc.RegistrationUnavailableError:
		return svcsvr.NewGetRegistrationFormRegistrationUnavailableResponseBody(e), true
	case *svc.UnauthorizedError:
		return svcsvr.NewGetRegistrationFormUnauthorizedResponseBody(e), true
	case *svc.UpstreamUnavailableError:
		return svcsvr.NewGetRegistrationFormUpstreamUnavailableResponseBody(e), true
	case *svc.ServiceUnavailableError:
		return svcsvr.NewReadyzServiceUnavailableResponseBody(e), true
	case *svc.PayloadTooLargeError:
		return svcsvr.NewReceiveCventWebhookPayloadTooLargeResponseBody(e), true
	case *svc.UnprocessableError:
		return svcsvr.NewReceiveCventWebhookUnprocessableResponseBody(e), true
	case *svc.EventNotServedError:
		return svcsvr.NewResolveEventNotServedResponseBody(e), true
	}
	return nil, false
}

// cventFailed logs a Cvent call that failed a request. A refusal of the
// service's own credentials is logged at ERROR, since only an operator can
// fix it; any other failure may pass, so it is a WARN.
func cventFailed(ctx context.Context, msg string, err error, attrs ...any) {
	attrs = append(attrs, log.ErrKey, err)
	if registration.AccessDenied(err) {
		slog.ErrorContext(ctx, msg, append(attrs, "error_code", registration.CodeCventAccessDenied)...)
		return
	}
	slog.WarnContext(ctx, msg, attrs...)
}
