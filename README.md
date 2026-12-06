# LFX V2 Event Service

LFX V2 Event Service

## Service Setup

**Delete this section after working through the template PRs:**

- [ ] [Merge the OpenTofu PR](https://github.com/linuxfoundation/lfx-v2-opentofu/pull/297) to create service accounts used in the ArgoCD PR
- [ ] [Merge the ArgoCD PR](https://github.com/linuxfoundation/lfx-v2-argocd/pull/2233) to deploy the new service
- [ ] [Merge the Backstage Config PR](https://github.com/linuxfoundation/lfx-backstage/pull/100) to sync the service into Backstage


## Getting Started

1. Regenerate the Goa API code after changing anything in `design/`:

   ```bash
   make apigen
   ```

   Commit the resulting `gen/` directory along with your other changes; the container build compiles it as committed.
2. Implement your service logic in `internal/service/service.go` and wire any dependencies in `internal/container/container.go`.

## Configuration

The service reads its configuration from environment variables; the Helm chart sets them from `values.yaml`. The service exits at startup if the configuration is invalid.

| Variable                                                                       | Default                              | Purpose                                                                                                                                      |
|--------------------------------------------------------------------------------|--------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------|
| `PORT`, `HOST`, `DEBUG`                                                        | `8080`, `0.0.0.0`, `false`           | HTTP listener and debug logging.                                                                                                             |
| `JWKS_URL`, `JWT_AUDIENCE`, `JWT_ISSUER`                                       | Heimdall defaults                    | Validation of the Heimdall-issued JWT.                                                                                                       |
| `JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL`, `JWT_AUTH_DISABLED_MOCK_LOCAL_EMAIL` | unset                                | Local development only: skip JWT validation and authenticate every request as this principal. Rejected while native registration is enabled. |
| `NATS_URL`, `NATS_TIMEOUT`, `NATS_MAX_RECONNECT`, `NATS_RECONNECT_WAIT`        | `nats://nats:4222`, `10s`, `-1` (unlimited), `2s` | NATS connection. `/readyz` fails while NATS is unavailable; if reconnection gives up, the service exits so Kubernetes restarts it.                                                                                  |
| `CVENT_BASE_URL`, `CVENT_TIMEOUT`                                              | unset, `10s`                         | Regional Cvent API base (https, including `/ea`, for example `https://api-platform.cvent.com/ea`) of LF's account and per-request timeout.     |
| `CVENT_REQUESTS_PER_SECOND`                                                    | `5`                                  | Pace of Cvent calls per replica. Cvent's limit is account-wide and shared by every replica and integration; size this against LF's tier.     |
| `CVENT_CLIENT_ID`, `CVENT_CLIENT_SECRET`                                       | unset                                | Cvent OAuth client credentials. Provide them from a Kubernetes secret managed by ExternalSecrets, never as plain values.                     |
| `REGISTRATION_ENABLED`                                                         | `false`                              | Global switch for native registration. When `true`, the Cvent settings above are required.                                                   |
| `EVENT_REGISTRATION_CONFIG`                                                    | `{}`                                 | Per-event settings as JSON, keyed by LFX event UID; see `eventRegistration` in the chart's `values.yaml`.                                    |

An event can be registered for natively only when `REGISTRATION_ENABLED` is `true` and the event is configured with `enabled: true`, its Cvent event ID and at least one approved ticket. Each ticket declares its `eligibility`: `public` tickets may be offered to any signed-in user, and `entitled` tickets are never offered until an approved entitlement verifier exists. Approving a ticket does not make it free. When the form opens and again at submission, the service reads Cvent and offers a public ticket only when all of the following hold:

- the event status is `Active`;
- the registration type is open and has a registration path;
- every active fee on the admission item is exactly zero in one currency.

A missing or ambiguous fee is never taken for zero. An event with a question type the service does not support offers no native path. A `fallback_url` is offered only when configured.

## API

`GET /events/{event_uid}/registration-form` returns the event's live form to any signed-in user (Heimdall JWT): the public tickets that pass the checks above, with their fee in integer minor units, and the event's questions as Cvent returns them. Optional values such as a question's `tag` or `code`, or a choice's `id`, are included only when Cvent supplies them. Requiredness, applicability and display order are not exposed by Cvent's API and are not inferred, so the form does not reproduce every Cvent form rule. Every request reads Cvent; nothing is cached. Concurrent opens of the same event share the one read in flight, and the next open reads again. Because each read spends the account-wide Cvent budget, each principal may open forms 5 times in a burst, then once every 6 seconds, per replica.

`form_revision` is an opaque digest of the questions and choices. At submission the service reads them again and refuses a different revision with `form_changed` before writing to Cvent, then checks each answer against the current question: one value for text and single-choice questions, distinct values for multi-choice questions, and choice answers given as the choice text. An unanswered question is not rejected, because no source says which questions are required.

Errors have a stable `code` and a safe `message`:

| Status | `code`                     | Client action                                                                                                                             |
|--------|----------------------------|-------------------------------------------------------------------------------------------------------------------------------------------|
| 401    | `unauthorized`             | Sign in.                                                                                                                                  |
| 404    | `not_found`                | The event does not offer native registration (switched off, not configured or not enabled).                                               |
| 409    | `registration_unavailable` | Not registrable natively right now; `reason` is `event_closed`, `unsupported_question` or `no_eligible_ticket`. Offer `fallback_url` if present. |
| 429    | `rate_limited`             | Wait for the `Retry-After` seconds, then retry.                                                                                           |
| 503    | `upstream_unavailable`     | Cvent could not be read completely; retry. No stale or partial form is served.                                                            |

For local development, run NATS locally (for example `nats-server -p 4222`) and set `NATS_URL=nats://localhost:4222`. Leave native registration disabled unless you use non-production Cvent credentials; never use real attendee data.
