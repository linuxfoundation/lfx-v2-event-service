# Privacy and operational controls

This is how the service keeps the data minimization rules of [requirement-specs.md §9](requirement-specs.md#9-privacy-and-security) ([#16](https://github.com/linuxfoundation/lfx-v2-event-service/issues/16)), what checks them automatically, and what must be confirmed outside this repository before production.

## What the service handles

| Data | Comes from | Goes to | Kept by this service |
| --- | --- | --- | --- |
| Question answers, including accessibility, diversity and allergy answers | The person's submission or edit | Cvent's attendee create or update, in the request only | Never. Not in the state, the webhook queue, the index, logs, traces, metrics or errors. A sensitive answer is never read back from Cvent or prefilled; only the answers of questions configured as reusable are read back, to their owner's edit form ([#14](https://github.com/linuxfoundation/lfx-v2-event-service/issues/14)), and never one whose question's text or code names a sensitive topic, even if it is configured as reusable. A re-registration after a cancellation reuses the cancelled attendee, so every question left unanswered is sent cleared; if Cvent refuses a clear, the questions hidden on edit are still cleared, or failing that those naming a sensitive topic, and only the others may keep the earlier answer; if Cvent refuses those too, any question may. |
| Email | The verified JWT (Heimdall's OIDC contextualizer); the Cvent contact, read when the confirmation email is sent | Cvent's contact lookup and create; the email service, as the confirmation email's recipient | Never. |
| Attendee's email, when someone else registers them | The registrar's submission | The auth service, to find the account (`lfx.auth-service.email_to_username`); Cvent's contact lookup and create | Never. |
| Attendee's details, answers and consents, when someone else registers them | The registrar's submission | Cvent, as the person's own would | As above: never. A contact the attendee already has is changed only to fill a missing name. |
| Who registered the person (`registered_by_hash`), when someone else did | The registrar's JWT | Nowhere else: not Cvent, the index, FGA or logs | Only a keyed hash of their LFID, different for every attempt, in the attendee's attempt; kept and purged with it. |
| Name, company, title, work address | The LFX profile, or the person's edits on the form; the existing Cvent contact, as its lookup returns it | Cvent's contact create or update; the first name, read from Cvent, in the confirmation email's greeting | Never. Cvent's values are held for the request only, to leave out of an update what the contact already holds; they log, print and marshal as `[redacted]`. |
| LFID (principal) | The verified JWT; for an event restricted to named people, `REGISTRATION_ALLOWED_PRINCIPALS`, from a Secret | Cvent's contact `sourceId`; FGA's owner relation | Encrypted in the state (AES-GCM); keyed hashes in state keys and indexes. Plain in FGA messages, which need it. The allowed principals are held in memory only and never logged. |
| Discount code (only when `REGISTRATION_DISCOUNTS_ENABLED` is on) | The person's submission (typed or from a `?code=` link) | Cvent's discount write for the order item, in the request path only; the discount check compares it with the event's discounts, read from Cvent | Sealed in the attempt state (AES-GCM) from the submission until the registration is confirmed, then dropped; an attempt that never confirms keeps it until the state purge (Retention). The fingerprint that guards idempotent replays includes it as a keyed hash. Never logged beyond its last two characters, never in metrics, traces or analytics, and redacted from Cvent request paths in logs. The event's discounts (codes and prices, no person) are cached in process memory for `REGISTRATION_FORM_REUSE`. |
| Confirmation number, reference ID | Cvent; the person's attribution | The person, through status and read endpoints and, the confirmation number, the confirmation email | Encrypted in the state. |
| Cvent contact and attendee IDs | Cvent | Cvent reads | Plain in the state, and in a queued webhook item until it is processed. The attendee ID is also returned to its owner by `GET /events/{event_uid}/registration`, for the wallet pass. They name no one without Cvent credentials. |
| An event's form as Cvent returns it: the event, registration types, admission items, fees, questions and choices | Cvent's form reads | The form response, and the submission check | The latest read per Cvent event, compressed, in the state bucket (`form-reads.<cvent event id>`), reused for `REGISTRATION_FORM_REUSE` (5 minutes) and replaced by the next read. It names no person and holds no answer, so it is neither encrypted nor purged. |
| Bearer token, Cvent client secret and access token, webhook token, state key, Snowflake private key | The request; secrets | Their own checks | Never logged or stored. The Cvent token is held in process memory until it expires. |
| LFX to Cvent event mapping (event IDs and the test flag; no personal data) | Snowflake: the platform's event table, read every 15 minutes with a read-only user whose grant is meant to cover only that table (not yet checked: lfx-self-serve-ops#2465) | Resolve's `not_served` answer, as `event_uid` | In process memory only, replaced on each read. |

## Registering someone else

The attempt is stored as the attendee's, so their access and erasure requests (`Store.Export`, `Store.Erase`) cover registrations made for them. The registrar learns only that the attendee was registered, already is, has no account or cannot be registered here, and can follow the status of the attempt they made: no profile, contact or Cvent data, and no confirmation number. Who registered someone is not kept: `registered_by_hash` is a keyed hash (HMAC, with a key derived from `REGISTRATION_STATE_KEY`) used only to let that person read the status of the attempt they made. It cannot be reversed or used to list what they registered, so there is no registrar export or erasure path. Only the principals in `REGISTRATION_ON_BEHALF_ALLOWED_PRINCIPALS` (from a Secret; held in memory, never logged) may register others, so only they can learn whether an email has an LFX account, bounded by the route's rate limit (5, then one every 30 seconds, per caller and replica).

## Controls by sink

- **Logs.** Fields are IDs, states, error codes, counts and field names, never values. Cvent paths are logged as templates without the query, so a contact lookup by email is never logged. Cvent errors carry only a reason and a status; response bodies, including 207 item messages that may repeat submitted values, are never read into an error. When Cvent refuses a write, the log gets only words from fixed lists: its error codes and targets when listed (any other as `other`), which of the fields the service writes its messages name, and how the body was read; never the messages themselves (`internal/infrastructure/cvent/rejection.go`). Configuration redacts its secrets when logged. An error reply from the email service is logged only when it is one of its known fixed replies. A rejected token is logged by kind of failure only, never the validator's error, which can quote parts of the token. Request baggage is not copied into records (`pkg/log`).
- **Traces.** Server spans are recorded by `otelhttp`. It records the method, the scheme, the status, the protocol, the server address, the path, the client address and the user agent, but no other header and no query string. Before export (`telemetry.RedactingProcessor`):
  - the client address, the user agent and a nonstandard method (`http.request.method_original`) are blanked;
  - the path is kept as a template, with IDs as `{id}` and any segment that is not a word of the service's routes as `{redacted}`.

  The server address is fixed, never the caller's `Host`. A caller's `tracestate` is dropped when the trace context is extracted. Log records are not copied into spans. The Cvent client has no HTTP client instrumentation, so no span records a Cvent URL.
- **Metrics.** Every attribute is bounded: endpoint templates, methods, operations, states, error codes, status codes, outcomes and known message types. The HTTP server metrics carry the fixed server address, not the caller's `Host`.
- **Error responses.** Goa decoding and validation errors become a fixed `invalid_request` message, so a submitted value is never echoed. Other errors use fixed codes and messages; a question is named by its ID only.
- **State (NATS KV).** A record holds IDs, states, timestamps, counters and leases; see the table above for what is encrypted or hashed. The idempotency fingerprint leaves answers out, since a hash of answers could confirm a guess about them. A retried or replayed submission is answered from the state and never resends answers, which the service no longer holds.
- **Webhook queue (JetStream).** The receiver decodes only the message type, its ID and time, and the attendee and event IDs; everything else in Cvent's payload, names and emails included, is dropped before it is queued. A failed item is retried with growing delays for about 30 hours, then removed; there is no dead-letter queue, and nothing is kept of it but a log line naming its subject.
- **Index and FGA.** The registration document holds its UID, event UID, state, ticket IDs and timestamps: no answers, contact details, Cvent IDs or confirmation number. FGA messages carry the LFID as the owner.
- **Confirmation email.** The request to the email service carries the recipient's address, their first name and the registration's confirmation number, event, dates, venue and ticket: never an answer, the profile's other details or an LFID. The email service keeps its own record of each email sent (recipient and subject) under its own retention. The state holds only the email's progress: its claim, tries, whether it may have been sent and how it ended. Logs name the registration and event UIDs only.
- **Request middleware.** Bodies are capped at 1 MiB and never buffered or logged. The request ID put on every log line is always generated here; an incoming `X-Request-ID` is never used, since nothing tells a gateway's ID from a token a caller sent. A response that cannot be written is logged by kind of failure only, since a write error names the client's address and port. Debug payload logging, only with `DEBUG=true`, removes the bearer token and contact details and redacts everything else.

## Retention

- **State records** are purged by the service ([#27](https://github.com/linuxfoundation/lfx-v2-event-service/issues/27)): 90 days after their event ends, 30 days after the last change for a record holding no reservation, and 400 days after the last change for a record whose event cannot be found. A reserved record of an event still open for registration is kept. The bucket keeps one revision and has no TTL; the chart and the service refuse one.
- **A discount code** in an attempt that never confirms stays sealed in its state record until the purge above; it is dropped as soon as the registration is confirmed.
- **Webhook items** are removed once processed or given up (work-queue retention, no max age).
- **Logs, traces and metrics** follow the platform's retention.

## Deployment controls in this chart

- The pod runs as non-root (65532) with a read-only root filesystem, all capabilities dropped, the RuntimeDefault seccomp profile, no privilege escalation and no service-account token.
- The Cvent client secret, the state key, the webhook token, the allowed principals and the Snowflake private key must be set in `app.environment` with `valueFrom.secretKeyRef` only (from ExternalSecrets). The chart refuses to render:
  - a plain value;
  - a ConfigMap or other reference;
  - any of these names in `app.extraEnv`.
- Every API route is authenticated by Heimdall (OIDC) and checked against the owning principal in the service. Only the health checks and the Cvent webhook are not; the webhook's token is checked by the service in constant time.
- The network policy limits ingress to the configured peers and, with `networkPolicy.egress.to`, egress to the listed destinations plus DNS. It is off by default for local development.
- The Cvent base URL and fallback URLs must be https.

## Regression checks

These run in CI with synthetic data:

- `cmd/event-api` privacy test: the production handler stack and container against a fake Cvent, NATS, JWKS and profile service. It drives success (including the confirmation email, through a fake email service), edit, failure, timeout, retry and webhook give-up paths with canary values, also sent as the Host, user agent, HTTP method, query string, client address, baggage, tracestate, request ID and a made-up path, and checks that none appears in logs, spans, metrics, responses, any NATS message (KV writes, queue items, index and FGA messages) or what the state and queue hold. The email service's requests may carry only the recipient's address and first name of all the canaries.
- Unit checks for each control: log records without baggage or span copies (`pkg/log`), client address blanked in exported spans (`pkg/telemetry`), configuration redaction (`internal/infrastructure/config`), answer-free queue items and receiver logs (`internal/webhook`), answer-free index documents (`internal/indexing`) and profile details never logged (`internal/registration`).

## To confirm outside this repository before production

| Control | Owner |
| --- | --- |
| `networkPolicy.enabled: true` with the gateway as ingress peer and egress to NATS, the JWKS endpoint, Cvent (443) and the OTLP collector | Deployed values (ArgoCD) |
| The ExternalSecrets `lfx-v2-event-service-cvent` and `lfx-v2-event-service-registration` exist with the expected keys | Deployed values, secret manager |
| `DEBUG` is never set in a deployed environment: it mounts pprof, whose heap dumps hold requests in memory | Deployed values |
| TLS at the gateway for the API host; encryption of in-cluster hops (NATS, JWKS, Heimdall, OTLP), which are plaintext in the chart's defaults | Platform (lfx-v2-helm, mesh or CNI) |
| Heimdall's default rule for paths this chart routes without a rule of its own (`/events`, `/events/*`, `/_events/*`), and the settings of the body-forwarding middleware | lfx-v2-helm |
| NATS authentication and TLS, JetStream encryption at rest, Kubernetes Secret encryption at rest, Pod Security Admission level | Platform |
| Retention of logs, traces and metrics, and of operational identifiers (LFID, Cvent IDs) | Platform, LF privacy |
| The Cvent webhook uses token authentication and an https URL | Cvent account administrators |
| The email service's retention of its records of sent emails (recipient address and subject), and its allowed from-domains for the configured sender | lfx-v2-email-service owners |

## Approvals

No privacy/legal review is needed for native registration (decided Dec 7, see [registration-contract-decisions.md](registration-contract-decisions.md)): LFX and Cvent are already reviewed systems for this information, and nothing new is collected for the registration itself (amended Dec 22: registering someone else records a keyed hash of who did it, under the retention of the attempt). A discount code, an optional value the person types, is the one new value held, sealed and only until confirmation (table above), and discounts are off by default. Retention was decided Dec 8 ([#27](https://github.com/linuxfoundation/lfx-v2-event-service/issues/27)). No answer is stored, sensitive or not; what remains is the deployment confirmations above.
