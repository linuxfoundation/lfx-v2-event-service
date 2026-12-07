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
| `CVENT_BACKGROUND_REQUESTS_PER_SECOND`                                         | `1`                                  | Pace of each replica's background Cvent reads (reconciliation, contact checks), separate from the calls of people registering.               |
| `CVENT_CLIENT_ID`, `CVENT_CLIENT_SECRET`                                       | unset                                | Cvent OAuth client credentials. Provide them from a Kubernetes secret managed by ExternalSecrets, never as plain values.                     |
| `REGISTRATION_ENABLED`                                                         | `false`                              | Global switch for native registration. When `true`, the Cvent settings above are required.                                                   |
| `EVENT_REGISTRATION_CONFIG`                                                    | `{}`                                 | Per-event settings as JSON, keyed by LFX event UID; see `eventRegistration` in the chart's `values.yaml`.                                    |
| `REGISTRATION_STATE_BUCKET`                                                    | `event-registrations`                | NATS KV bucket of registration attempt state, provisioned by the chart. The service does not start without it while registration is enabled. |
| `REGISTRATION_STATE_KEY`                                                       | unset                                | 32 random bytes, base64 encoded, protecting identity in that state. Required when registration is enabled; provide it from a secret. Changing it makes existing state unreadable. |

An event can be registered for natively only when `REGISTRATION_ENABLED` is `true` and the event is configured with `enabled: true`, its Cvent event ID and at least one approved ticket. Each ticket declares its `eligibility`: `public` tickets may be offered to any signed-in user, and `entitled` tickets are never offered until an approved entitlement verifier exists. Approving a ticket does not make it free. When the form opens and again at submission, the service reads Cvent and offers a public ticket only when all of the following hold:

- the event status is `Active`;
- the registration type is open and has a registration path;
- every active fee on the admission item is exactly zero in one currency.

A missing or ambiguous fee is never taken for zero. The supported question types are one-line text, comment box (multi-line text), single choice and multi choice; an event with any other type, such as a file upload or matrix, offers no native path. A `fallback_url` is offered only when configured.

## API

`GET /events/{event_uid}/registration-form` returns the event's live form to any signed-in user (Heimdall JWT): the public tickets that pass the checks above, with their fee in integer minor units, and the event's questions as Cvent returns them. Optional values such as a question's `tag` or `code`, or a choice's `id`, are included only when Cvent supplies them. Each question's `required` flag comes from the event's required-question configuration (below), never from Cvent's tags or wording. Applicability and display order are not exposed by Cvent's API and are not inferred, so the form does not reproduce Cvent's conditional rules. Every request reads Cvent; nothing is cached. Concurrent opens of the same event share the one read in flight, and the next open reads again. Because each read spends the account-wide Cvent budget, each principal may open forms 5 times in a burst, then once every 6 seconds, per replica.

`form_revision` is an opaque digest of the questions and choices and of which questions the configuration requires, so a change to either asks the client to reload. At submission the service reads them again and refuses a different revision with `form_changed` before writing to Cvent, then checks each answer against the current question: one value for text and single-choice questions, distinct values for multi-choice questions, and choice answers given as the choice text. A question the configuration requires and the submission leaves unanswered is refused with `400 invalid_request` naming its question ID, before anything is recorded or written to Cvent; other questions may be left unanswered.

Cvent's API does not say which questions are required, so each enabled event must carry a `questions` configuration (`{}` for none). The `lf-standard` template names the custom questions LF-run events require: `industry`, `job_function`, `areas_of_interest` and `shirt_size`, all choice questions. Cvent question IDs differ between events, so the event maps each slot to its own question ID in `slots`, may opt slots out with `not_required`, and lists its other required question IDs in `required`; questions are named by ID, never by label. Contact details come from the LFX profile, not the form. If a configured question is no longer on the live Cvent form, or a slot's question is no longer a choice question, the event is not offered (`registration_unavailable`, reason `form_config_mismatch`) until the configuration is brought back in line. Only the Attendee registration type is configured for the pilot, so Cvent's conditional branches (such as an access code for Media) do not apply.

Errors have a stable `code` and a safe `message`:

| Status | `code`                     | Client action                                                                                                                             |
|--------|----------------------------|-------------------------------------------------------------------------------------------------------------------------------------------|
| 401    | `unauthorized`             | Sign in.                                                                                                                                  |
| 404    | `not_found`                | The event does not offer native registration (switched off, not configured or not enabled).                                               |
| 409    | `registration_unavailable` | Not registrable natively right now; `reason` is `event_closed`, `unsupported_question`, `form_config_mismatch` or `no_eligible_ticket`. Offer `fallback_url` if present. |
| 429    | `rate_limited`             | Wait for the `Retry-After` seconds, then retry.                                                                                           |
| 503    | `upstream_unavailable`     | Cvent could not be read completely; retry. No stale or partial form is served.                                                            |

`POST /events/{event_uid}/registrations` registers the signed-in user. The body carries the chosen `registration_type_id` and `admission_item_id`, the `form_revision`, the `answers` and optional `attribution`; the caller sends a new `Idempotency-Key` header per submission. Identity comes from the token only: the person's email finds their Cvent contacts and their LFID is the contact's `sourceId`. The service:

1. returns the attempt already recorded for the `Idempotency-Key`, without reading or writing Cvent;
2. checks the submission against a fresh read, as above, and records the attempt, or returns the attempt that already holds the person's reservation for the event;
3. looks up every Cvent contact with the email or with the LFID as `sourceId` (so a contact created before an email change is found). If any has a registration for the event that is not cancelled, the attempt is rejected with `already_registered`: a registration found by email alone is neither linked to the person nor duplicated. The contact whose `sourceId` is the LFID is used; a contact matched by email alone is never reused, so one with the LFID is created. A new contact gets the person's name, company, job title and work address from their LFX profile, read from the platform auth service (`lfx.auth-service.user_metadata.read` over NATS) just before it is created; an existing contact is reused as it is, never filled or overwritten from LFX. Cvent refuses to register a contact without a first and last name, so a new contact needs the profile's given and family name within Cvent's limits (first name 30, last name 50); without them the attempt is rejected with `profile_incomplete` before anything is written to Cvent. Other missing profile fields, and other values longer than Cvent's field allows (company and title 100, address lines and city 40, postal code 25), are left out, never truncated, and do not block the registration; if Cvent refuses the contact's values (`400` or `422`, so nothing was created), it is created once more, under the same lock, with email, LFID and name only. An existing contact with the LFID but without a first or last name is not registered (`contact_incomplete`), since Cvent would refuse it and it is never filled from LFX. A create whose outcome is unknown is never sent again. The country is sent as its ISO 3166-1 alpha-2 code and a US state as its two-letter code, mapped from the labels the LFX profile form stores; a country or region that does not map is left out, never sent as free text. When the profile cannot be read, the attempt is rejected with `upstream_unavailable` before anything is written to Cvent, so the person can submit again. Profile details are used for that request only: never stored or logged. It is created under a per-person lock in the state bucket, after listing (and checking) the contacts again, so attempts for two events cannot both create one. The lock records the create before it is sent; if its outcome stays unknown, no other contact is created for the person until the contact turns up or an operator clears it, and attempts meanwhile are rejected with `contact_outcome_unknown`. Cvent may still be processing such a create, so neither elapsed time nor empty lookups clear it. Every replica checks for it in the background every 5 minutes, looking the contact up by LFID at most every 20 minutes (the lock keeps the LFID sealed for this): a contact found resolves it. After 3 such lookups (by checks or attempts) miss it, an error `contact create needs attention` is logged once with the lock key (`contact_lock`, a keyed hash that names no person); an operator who has confirmed in Cvent that no contact with the LFID exists deletes it (`nats kv del <state bucket> <contact_lock>`). Several contacts with the LFID need an operator (`failed_needs_attention`, `contact_ambiguous`);
4. records `creating_in_cvent`, then sends the attendee create once, with `sendEmail: false`, and records the result even if the caller has gone away. A create whose outcome is unknown is recorded as `outcome_unknown` and is never sent again.

Answers are sent to Cvent in that one request and are never stored or logged. `attribution` keeps only `utm_*` keys, `ref` and common ad click IDs, compacted into Cvent's `referenceId` as sorted `key=value` pairs joined by `|`, at most 100 characters (`lfx` when empty). New submissions are limited to 3 per principal in a burst, then one every 30 seconds, per replica; replays are not limited.

A recorded attempt is returned as `{"registration_uid", "status", "error_code", "next_action", "fallback_url"}`: `200` once `confirmed`, `202` while the outcome is pending, uncertain or needs attention, and `422` with `code: registration_rejected` when nothing was created. `next_action` says what the client should do (see the status endpoint below). Reconciliation (below) confirms it later. Errors before an attempt is recorded:

| Status | `code`                     | Client action                                                                                                       |
|--------|----------------------------|---------------------------------------------------------------------------------------------------------------------|
| 400    | `invalid_request`          | Fix the request; the message names at most a question ID. Missing headers, malformed JSON, schema violations and bodies over 1 MiB get this error too, with a generic message. |
| 401    | `unauthorized`             | Sign in.                                                                                                            |
| 403    | `forbidden`                | The ticket is not offered to this user, or the token has no email.                                                  |
| 404    | `not_found`                | The event does not offer native registration.                                                                       |
| 409    | `form_changed`             | Reload the form and submit again.                                                                                   |
| 409    | `registration_unavailable` | `reason` is `event_closed`, `unsupported_question`, `form_config_mismatch`, `no_eligible_ticket` or `ticket_unavailable`. Offer `fallback_url` if present. |
| 409    | `idempotency_conflict`     | The key was used for a different submission; use a new key.                                                         |
| 429    | `rate_limited`             | Wait for the `Retry-After` seconds, then retry.                                                                     |
| 503    | `upstream_unavailable`     | Cvent or the state store is unavailable; retry with the same key, which returns the attempt if one was recorded.   |

`GET /registrations/{registration_uid}/status` returns `{"registration_uid", "event_uid", "status", "error_code", "next_action", "fallback_url", "confirmation_number"}` to the person who made the attempt; anyone else gets `403 forbidden`. It reads only the service's own records, never Cvent, so it can be polled, works while Cvent is down and keeps working after the event is switched off. It never contains answers. `confirmation_number` is included only while the status is `confirmed`; it admits the person at check-in, so clients must not log or share it. Every response of the service is sent with `Cache-Control: no-store`, so neither it nor a stale status is kept in a browser or proxy cache.

| `status`                                                      | `next_action`                                                                                                                                         |
|---------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------|
| `started`, `creating_in_cvent`, `awaiting_confirmation`, `outcome_unknown`, `failed_needs_attention` | `check_status`: the outcome is still being established, by the service or an operator. Show that it is being checked and read the status again later. |
| `confirmed`, `cancelled`                                      | `none`. A `cancelled` registration, now recorded when it is cancelled in Cvent, releases the reservation: the client may offer to register again. |
| `rejected` with `profile_incomplete`                          | `use_fallback`: the LFX profile has no given or family name Cvent accepts; send them to `fallback_url`, whose form asks for it, or ask them to complete their LFX profile and submit again. |
| `rejected` with `contact_incomplete`                          | `use_fallback`: the person's Cvent contact has no first or last name, and LFX never updates existing contacts, so completing the LFX profile does not help; send them to `fallback_url`. |
| `rejected` with `already_registered`                          | `use_fallback`: Cvent has a registration for the email that is not linked to the person; send them to `fallback_url` when present.                    |
| `rejected` with `contact_outcome_unknown`                     | `retry_later`: nothing was created, but new submissions are refused until an earlier Cvent contact create is resolved.                               |
| `rejected` with any other code                                | `submit_again`: nothing was created; a new submission with a new `Idempotency-Key` may succeed.                                                       |

Status errors: `400 invalid_request` for a malformed UID, `401 unauthorized`, `403 forbidden` for someone else's attempt, `404 not_found` for an unknown attempt or while native registration is off, and `503 upstream_unavailable` when the state store cannot be read.

## Reconciliation

A create only records the attendee ID Cvent returned (`awaiting_confirmation`) or that the outcome is unknown (`outcome_unknown`); reconciliation, which runs on every replica and never writes to Cvent, establishes the rest. Each attempt whose outcome is still being established is marked in the state bucket and looked at every 15 seconds, following its own backoff from when it entered its state (30 s, 1 min, 2, 5, 10, 20 and 30 min, then hourly); a compare-and-set claim lets one replica run each due pass and holds the attempt for 2 minutes, across the state changes the pass makes; everything a pass records needs that lease, so a pass that outlived it cannot undo what a newer one decided. Every attempt is also scanned within 5 minutes of start (a random delay, so replicas do not scan together) and daily, apart from the 15-second loop: it compares confirmed attempts with Cvent, looks again at escalated ones and finds an attempt whose mark was lost (its next pass writes the mark again). A record that cannot be read is skipped and the scan is retried after 5 minutes.

- `creating_in_cvent` for 5 minutes means the request stopped before recording the create's outcome: it becomes `outcome_unknown` (`create_outcome_unknown`).
- `outcome_unknown`: the live attendees of the recorded contact on the event are listed. Before the create no live attendee existed for any of the person's contacts, so exactly one found that carries the `referenceId` the create sent (recorded with the attempt) is the attempt's and it moves to `awaiting_confirmation`; several are `attendee_ambiguous`, and one with another reference, which may have been made in Cvent directly, is `attendee_unmatched` (`reference_unknown` for an attempt recorded before references were kept, which cannot be matched). None found keeps it `outcome_unknown`: the create is never sent again.
- `awaiting_confirmation`: the attendee is read by ID, falling back to the contact's attendees while Cvent answers `404` just after the create. Its orders are read whatever its status, so a charge is escalated at once. It is confirmed only when it belongs to the event and contact, is `Accepted`, has a confirmation number and every open order shows nothing ordered, paid or due; no order at all is an unknown balance, not a zero one. The confirmation number is stored encrypted.
- `confirmed` attempts are read daily while their event is configured, until a week after it ends; one cancelled in Cvent is recorded `cancelled`, which releases the reservation and forgets the confirmation number. A read that fails or finds nothing changes nothing.

An attendee for another event or contact, not carrying the create's reference, cancelled before confirmation, or with any amount charged becomes `failed_needs_attention` at once (`attendee_mismatch`, `attendee_unmatched`, `reference_unknown`, `attendee_cancelled`, `balance_not_zero`; a charge also logs that native registration must be switched off for the event). Otherwise an attempt that 8 passes in one state read from Cvent without settling (about two hours) becomes `failed_needs_attention` with the reason (`create_outcome_unknown`, `attendee_not_found`, `attendee_unverified`, `attendee_not_accepted`, `balance_unknown`, `confirmation_missing`, `event_not_configured`). Passes that cannot read Cvent or the state store never count towards that; a pass that gets data it cannot read (for example orders without readable amounts) does, as that is not an outage. Escalated attempts with one of those reasons are looked at again daily and confirmed if Cvent now settles them. Each escalation logs `registration needs attention` with the attempt's UID and code. Attempts are reconciled after their event is switched off, as long as it stays configured, and while `REGISTRATION_ENABLED` is false, as long as the Cvent credentials and the state key are configured; new submissions stay disabled. Without a state bucket there is nothing to reconcile; any other failure to open it stops startup, so the pod is restarted rather than left running without reconciliation.

Background reads use their own Cvent client, paced by `CVENT_BACKGROUND_REQUESTS_PER_SECOND`, so they cannot crowd out people registering. A run stops after 3 failed passes in a row (the next one retries), each pass is bounded to a minute, and when Cvent reports the daily quota exhausted to either reconciliation or the contact checks, both pause their reads until midnight UTC. On shutdown both loops are stopped before the NATS connection is closed.

## Observability

The service exports OpenTelemetry metrics when `OTEL_METRICS_EXPORTER=otlp` (see `pkg/telemetry`). Their attributes are fixed sets (endpoint templates with IDs replaced, methods, status codes, operations, states and safe error codes); no principal, email, event, answer or token reaches them.

| Metric | Type | Attributes | What it shows |
|---|---|---|---|
| `cvent.requests` | counter | `cvent.endpoint`, `http.request.method`, `http.response.status_code` (`0` when no response arrived), `operation` | Every Cvent request, including token requests and every 429, which all count toward the account's usage. |
| `cvent.request.duration` | histogram (s) | `cvent.endpoint`, `http.request.method`, `operation` | Cvent latency. |
| `cvent.rate_limited` | counter | `cvent.endpoint`, `cvent.limit` (`per_second` or `daily`) | Cvent 429s by kind; `daily` means the account's daily quota is used up. |
| `registration.cvent_calls` | histogram | `operation` (`form_open`, `submission`, `reconcile_pass`, `contact_check`) | Cvent requests per operation. A form open that joined a read in flight costs 0. Form opens without a submission are the abandoned forms. |
| `registration.attempts` | counter | `state`, `error_code` | Attempts reaching a state: new submissions as they return, and reconciliation as it confirms or escalates. |
| `registration.needs_attention` | counter | `error_code` | Registrations and contact creates an operator must look at. |

`operation` is `other` for Cvent requests outside these operations. Cvent's responses carry no quota-remaining or reset headers (checked in the sandbox, Dec 7), so the daily quota is taken to reset at midnight UTC.

Recommended alerts:

- any increase of `registration.needs_attention`: an operator follows the escalation (see Reconciliation);
- any `cvent.rate_limited` with `cvent.limit="daily"`: the account's daily quota is used up, background work pauses until midnight UTC and registrations fail with `upstream_unavailable` until then;
- a sustained rate of `cvent.rate_limited` with `cvent.limit="per_second"`: the replicas together, or other integrations on the account, exceed its per-second limit; lower `CVENT_REQUESTS_PER_SECOND`;
- a rise of `registration.attempts` with `error_code="upstream_unavailable"`.

## Registration attempt state

Each registration attempt is recorded in NATS KV before anything is written to Cvent, without question answers or raw request or Cvent bodies. Each person has one reservation record per event; claiming it, replaying an idempotency key and every state change are compare-and-set updates of that one record, so concurrent requests and replicas cannot start two attendee creates through this service. Idempotency keys are scoped to the person and event; a reused key with a different ticket, form revision or reference is a conflict, and answers are never compared. A `started` attempt holds the reservation for a two-minute lease and must record `creating_in_cvent` before the attendee POST; after that, an expired lease never frees the reservation while the outcome is uncertain. Only `rejected` and `cancelled` attempts release it. Registrations made directly in Cvent or by other integrations are outside this guarantee.

The bucket also holds a short-lived contact lock per person while their Cvent contact is created; it is removed after use and expires after a minute if its holder dies. After a contact create whose outcome is unknown, the lock's record of it is kept: its key is a keyed hash of the LFID, and it holds the time of the create, the times of up to 3 lookups that missed the contact, whether an operator was asked, and the LFID encrypted with the service key (for the background check). It is kept until a lookup finds the contact, made by a later attempt or by the background check, or an operator deletes it; it has no maximum age until #27 sets one. KV keys contain keyed hashes, not the principal, event or idempotency key; the principal, confirmation number and the attribution sent to Cvent (`referenceId`, kept to recognise the attendee of an uncertain create) are encrypted with a key derived from `REGISTRATION_STATE_KEY`. Records do not expire until a retention period is approved ([#27](https://github.com/linuxfoundation/lfx-v2-event-service/issues/27)). For access and erasure requests, `Store.Export` returns a person's attempts for one event and `Store.Erase` purges them; erasure is refused while an attempt still holds the reservation, so cancel the Cvent registration first. `Store.ExportContactCreate` and `Store.EraseContactCreate` do the same for the person's contact lock record; erasing it lifts the block on creating another contact, so check Cvent for a contact with the LFID first. `Store.Erase` is refused (`ErrContactCreateUnresolved`) while that record exists, so an erasure is never reported complete while it still holds the principal.

For local development, run NATS with JetStream locally (for example `nats-server -js -p 4222`) and set `NATS_URL=nats://localhost:4222`. With native registration enabled, create the state bucket first (`nats kv add event-registrations --history 1`). Leave native registration disabled unless you use non-production Cvent credentials; never use real attendee data.
