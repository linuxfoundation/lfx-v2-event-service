# LFX v2 event service: backend requirements

*Implementation baseline, Dec 6, 2026. This document supersedes older caching, sensitive-answer, email and event-site-link proposals in the local knowledge documents. It records confirmed decisions separately from proposals and release blockers; do not turn an open question into a claimed decision.*

## 1. Purpose and implementation status

Build the Phase 1 backend for native LFX registration on Cvent events. Cvent is the source of truth for event configuration, attendees, registration status and check-in. The event service is the only new LFX component that calls Cvent. Event and registration search reads go through the LFX indexer and query service; registration-form reads go through the event service to Cvent.

The [lfx-v2-event-service repository](https://github.com/linuxfoundation/lfx-v2-event-service) already exists. Its `main` branch was inspected on Dec 6: it is a Go/Goa scaffold with health endpoints, a Helm chart and no implemented Cvent registration flow. Extend that repository; do not create another service. Its `design/design.go`, `internal/service`, `internal/container`, `cmd/event-api`, chart and `Makefile` are the starting points. Use its Goa generation, build, lint, test, health, logging and deployment conventions. The [committee service](https://github.com/linuxfoundation/lfx-v2-committee-service) is prior art for Heimdall, OpenFGA, NATS KV and documented indexer/FGA contracts; it does not establish a policy allowing storage of sensitive answers.

This specification supports implementation, but **does not authorize production rollout** while the gates in section 13 remain open. In particular, the default required-answer behavior has a known validation gap; stakeholder acceptance of this risk for the pilot is still pending (see section 13). Do not claim Cvent or LFX validates required questions until a reliable rule source is approved and implemented.

## 2. Decisions, scope and non-goals

### Decisions

1. **Live question reads:** When the registration page opens, read current questions and choices from Cvent. Fetch the current question definitions again at submission. Phase 1 has **no question cache, refresh-on-webhook, scheduled question sync or question polling**. Measure real Cvent calls and revisit caching or the Cvent tier if traffic warrants it.
2. **Required-question default:** Until the events team decides otherwise, use Cvent's current API behavior. Do not invent required flags, treat tags named `required` as authoritative, or reject solely because no required-rule source exists. This means a registration can be accepted with a missing required answer; expose and track this risk before the pilot. Changing to an approved rule source is a later explicit change, not an implicit tag convention.
3. **Sensitive answers:** Accessibility, diversity and allergy answers are asked fresh, sent to Cvent only and not stored in LFX pending legal review. Do not prefill or copy them into profiles, logs, traces, durable queues, KV, search, events or analytics. Other sensitive fields and legal handling remain subject to review. A user submission itself is the immediate input for sending answers to Cvent; no general permission to reuse prior answers is implied.
4. **Processing approach:** For Phase 1, send answer-bearing Cvent create/update requests synchronously in the authenticated request, holding answers only in transient request/process memory. A background worker may perform answer-free read-back, reconciliation and publication, but must never persist or replay answers. This is a conservative implementation choice to satisfy the no-storage requirement; the existing spec's durable worker-with-answers design is superseded. It is not asserted to be an LF-wide synchronous-processing standard.
5. **Email:** Create LFX-path attendees with `sendEmail: false`, as directed by Manish. Production rollout is blocked until an LFX confirmation-email owner and delivery contract are confirmed and operational. Do not silently enable Cvent confirmation email as a fallback.
6. **Audience and tickets:** Start with signed-in LFX users discovering events in LFX, including quick LFID creation through the existing identity experience. Support approved, eligible $0 public or entitled tickets only. Paid types and codes go to Cvent. Do not infer entitlement from a free price or a client-supplied claim.
7. **Event-site buttons:** Existing event-site Register buttons continue to point to Cvent in Phase 1. Linking them to LFX deep links is later work; LFX deep links may still be used within LFX.

### In scope

- Read event registration form data on demand; submit free registrations; read status; edit and cancel when the respective safe contracts are available.
- Receive authenticated Cvent webhooks, reconcile LFX-created registration attempts daily, and publish event and registration projections and authorization relationships using agreed platform contracts.
- Show My Events and support wallet passes for Cvent registrants, subject to reliable identity linking and the existing LFX wallet/pass contracts.
- $0 entitled types only after their authoritative eligibility source and enforcement contract are approved.

### Out of scope

- Stripe, paid registrations, automatic member pricing and any discount code that leaves a price above $0. Member pricing remains code-based on Cvent; it is not implemented in the LFX flow. Amended Dec 21 (lfx-self-serve#6555): a person-entered Cvent discount code that brings a paid ticket to exactly $0 is registered natively, behind `REGISTRATION_DISCOUNTS_ENABLED`; see the README's Discount codes.
- Question caching, polling, or syncing question definitions to OpenSearch; adding a Luma backend; Org/Foundation lenses; storing sensitive answers in LFX; file-upload and matrix questions; a new PostgreSQL/Snowflake pipeline in this iteration.
- Guest registration is **not established as Phase 1 scope**. The guest-question sandbox test below is evidence about Cvent behavior, not a requirement to build guest registration.

## 3. Evidence and limits

| Observation | Evidence and limits |
| --- | --- |
| Question changes and webhooks | Dec 4 personal sandbox: changing the event title produced Event Modified; adding/editing questions did not produce any webhook within three minutes per test. The event `lastModified` did not change; the question's did. Confirm in LF's Cvent account; absence within the observation window is not proof no delayed message can ever arrive. |
| Required answer | Dec 6 personal sandbox: a guest question was visibly required on Cvent's form. A guest with its answer and a guest without it were both `Accepted`; read-back showed the control answer and no answer on the other guest. This does not prove all question types or regular registrants behave identically. |
| Invalid answer and 207 | An answer with a nonexistent question ID was rejected inside a `207` response with item status `400`; read-back found no attendee for that test contact. Parse each item's result. A prior multi-item batch returned a generic error; don't assume batch failure identifies every item's final state. |
| Question tags | The API returned `tag: "required"` for a manually tagged question. The UI did not offer that tag for a second question in the test event, and creating another tag with the same name was rejected. Tags support cross-event reporting/integrations and webhook question data; they are not proven required flags. A `required-1`, `required-2` convention is a **proposal only**, with maintenance and existing-tag conflicts. |
| Question metadata | The sandbox's `GET /ea/event-questions` response did not contain a required flag. Existing research also reports no authoritative public-type, required, registration-path or show-if metadata in the examined API responses. Ask Cvent about other APIs; absence from the examined response is not proof that no such API exists. |
| Existing proof of concept | Earlier notes report answer creation, read-back, duplicate handling and OnArrival check-in on a separate test event. Confirm behavior and integration contracts in LF's account rather than extrapolating from a personal sandbox. |

## 4. Platform components and boundaries

| Component | Required behavior |
| --- | --- |
| Goa HTTP API | Authenticated registration, form, status, edit and cancellation endpoints; authenticated Cvent webhook endpoint; health endpoints. |
| Cvent client | OAuth client credentials, shared token coordination, pagination, correct filter quoting, bounded timeouts, rate-limit handling and per-item 207 parsing. Keep Cvent transport models behind an interface. |
| Registration service | Read current forms and fees, authenticate and authorize, handle idempotency, send transient answers to Cvent, and persist answer-free operation state. |
| Reconciliation worker | Recover uncertain create/read-back outcomes without answer replay; perform daily comparison of LFX attempts with Cvent; repair missed downstream publications. |
| Webhook receiver | Authenticate first; durably record the minimum answer-free work before acknowledging; process asynchronously and idempotently. |
| Indexer and FGA publishers | Publish only agreed event/registration projections and access relationships. Follow the actual deployed LFX contracts, document schemas and delivery semantics in the service repo, and handle publication failures explicitly. |
| Configuration | Server-side event enablement, approved public/entitled ticket mappings and operator configuration. Question tags are not requiredness rules by default. |

Use NATS KV for durable operational state and a NATS/JetStream-backed durable work mechanism consistent with the deployed LFX platform. Validate bucket policies, CAS semantics and message delivery contracts against the target environment; the scaffold does not yet wire them. KV is not a question cache. Use Heimdall authentication and OpenFGA authorization consistent with the deployed LFX model; verify actual principal claims and downstream contracts before enabling a route. Do not invent an identity claim, NATS subject or OpenFGA relation.

## 5. Registration-form contract

### Read

`GET /events/{event_uid}/registration-form`

1. Authenticate and authorize the caller; check both server-side registration enablement flags and event configuration.
2. Resolve the LFX event UID to the corresponding Cvent event. Fetch current event questions, each question's choices where applicable, registration types, admission items and fee data. Follow pagination; reject an incomplete upstream result rather than returning a partial form as complete.
3. Return only ticket types the server is configured and authorized to offer. A type is not eligible just because its price is $0. For a type requiring entitlement, evaluate the approved authoritative entitlement source; if unavailable or not yet implemented, do not offer it.
4. Return question IDs, text, type, choices and observed tag/code when available, plus ticket data and a form revision. Do not invent `required`, show-if, path applicability or ordering information from the observed API. If an approved configuration supplies these later, distinguish it from raw Cvent data.
5. The form revision is an opaque digest of the canonicalized, relevant fetched question/choice data and any approved configuration affecting the form. It contains no answers or identity. Compute it from a complete, stable ordering; the same data must produce the same revision across replicas. It is not a cache or proof that hidden Cvent settings have not changed.
6. Do not return or offer a native path known to require unsupported question types or unimplemented eligibility checks. Return a clear, configured Cvent fallback where available. Do not construct an unverified fallback URL.

If Cvent fails, returns an incomplete response, or rate-limits the request, surface a retryable upstream error; never serve stale form data. The form response does not imply a guarantee that every Cvent form rule is represented.

### Submit-time validation

Before creating an attendee, fetch the current questions/choices and recompute the form revision. If it differs from the submitted revision, return a structured `form_changed` error asking the client to reload. This detects changes in the fetched representation, **not** a change to an invisible Cvent required/show-if setting. Validate payload shape, duplicate question IDs, question ownership, supported answer type and available choices against the fresh data. Never claim these checks validate whether an unanswered question was required.

Check the selected type, registration path, admission item, availability and fee using current authoritative Cvent data and server-side eligibility configuration. Only proceed when the selected ticket's applicable current fee is conclusively exactly zero; missing or ambiguous fee information is not zero. Unknown entitlement, unavailable data, closed/sold-out tickets and paid types must not create an attendee.

Question applicability is a known gap. Do not infer it from question text, question tags or unverified links. Until the events team defines a reliable source, preserve Cvent's API behavior for missing required answers and make the limitation visible to pilot owners. If Cvent offers an authoritative validation API, evaluate it and change this contract only after confirmation and approval.

## 6. API contract

These are the target service contracts, not claims that the scaffold already implements them. Define exact Goa types and error envelopes in the service repository; keep clients consistent with generated OpenAPI.

| Method and route | Contract |
| --- | --- |
| `GET /events/{event_uid}/registration-form` | Live, uncached form read as in section 5. |
| `POST /events/{event_uid}/registrations` | Requires an authenticated identity and caller-generated `Idempotency-Key`. Body includes selected type/admission item, `form_revision`, question IDs and values, and optional bounded UTM data; identity comes from the authenticated session, never user-supplied name/email/LFID. Send answer-bearing create synchronously. Return an attempt ID and status once the operation is durably recorded; do not represent an unknown Cvent outcome as successful. |
| `GET /registrations/{registration_uid}/status` | Owner-authorized read of answer-free status, safe failure code and, once confirmed and authorized, the confirmation number. Never return answers. |
| `PUT /registrations/{registration_uid}` | Owner-authorized edit. Fetch current form and validate the same known constraints; transmit edited answers synchronously without persisting them. Gate until edit semantics and the Cvent update contract are verified. |
| `DELETE /registrations/{registration_uid}` | Owner-authorized idempotent cancel. Gate until Cvent cancellation effects, confirmation and error handling are verified. |
| `GET /webhooks/cvent` | Cvent endpoint validation. Apply the configured and verified authentication policy; return the response Cvent requires. |
| `POST /webhooks/cvent` | Authenticate, validate and durably enqueue minimized work, then acknowledge within Cvent's 10-second limit. If durable handoff fails, return a non-2xx error and alert; Cvent does not generally retry. |
| `GET /livez`, `GET /readyz` | Retain existing scaffold semantics; readiness includes the dependencies required to accept work. |

Use structured errors with stable machine-readable codes and a safe message. At minimum: `400 invalid_request` for malformed/invalid answers, `409 form_changed` for a revision mismatch, `403 forbidden` for authorization/eligibility failure, and `503 upstream_unavailable` for unavailable required dependencies. Use the repository's existing conventions for other Goa error mappings. The client must be told whether to reload, retry, check status or use the Cvent fallback; don't leak Cvent bodies containing answers or personal information.

For create, a Cvent response accepted for processing is not confirmation. Return `202 Accepted` with `{"registration_uid":"...","status":"..."}` when an attempt exists but its Cvent outcome/read-back is pending or uncertain; status must make uncertainty explicit. Validation failures discovered before an attempt/create return their error immediately. If Cvent definitively rejects a recorded attempt, return a structured `422` with its identifier, `rejected` status and a safe error code. Once an attempt is recorded, return its identifier even when the outcome is uncertain; if the request/response itself is lost, the same idempotency key must recover the same attempt. An already-confirmed replay returns the same registration identity/status without creating another attendee. Exact timeout budgets must fit the gateway and Cvent behavior and be configured, not assumed.

### Minimum JSON shapes

These are target LFX-facing shapes; Cvent's own payloads remain behind the adapter. IDs are opaque strings. A form response includes only authoritatively priced and eligible tickets; monetary amounts use integer minor units, never floating point:

```json
{
  "event_uid": "event-uid",
  "form_revision": "opaque-revision",
  "tickets": [
    {
      "registration_type_id": "type-id",
      "admission_item_id": "item-id",
      "name": "Attendee",
      "fee": { "amount_minor": 0, "currency": "USD" }
    }
  ],
  "questions": [
    {
      "id": "question-id",
      "text": "Question text",
      "type": "OpenEndedTextOneLine",
      "tag": "example-tag",
      "choices": []
    }
  ]
}
```

`tag` and choice identifiers are present only when Cvent provides them; a choice contains its ID when available and display text. A known-free ticket without a registration type uses a nullable `registration_type_id` only if that specific Cvent path is verified. Do not expose a fabricated currency, fee, required flag or applicability value. Filtering and displaying the form must not silently claim that the returned questions reproduce all Cvent form logic.

The create request uses the returned IDs and revision. Values are arrays of strings: one value for single-valued questions and multiple for multi-select; do not log or persist the values. The client may supply optional, bounded UTM data separately; it never supplies identity.

```json
{
  "registration_type_id": "type-id",
  "admission_item_id": "item-id",
  "form_revision": "opaque-revision",
  "answers": [
    { "question_id": "question-id", "values": ["answer"] }
  ]
}
```

Status returns `registration_uid` and one of the states in section 7; include a safe `error_code` when applicable and `confirmation_number` only after confirmed and authorized. It contains no answers. Define the precise schema and optionality in Goa, with backwards-compatible client handling for future approved rule metadata.

## 7. Create, concurrency and recovery

### Durable state

Persist only the minimum operation metadata: registration/attempt UID, LFX event UID, authenticated principal or protected identity reference, idempotency key/hash, normalized state, timestamps, selected ticket identifiers, Cvent contact/attendee IDs when known, safe error codes, upstream-operation phase and publication/reconciliation progress. Store no question answers or raw request bodies. Protect identity and confirmation numbers using existing LF data policies; never put them in logs. Specify TTL and retention with operations/privacy before launch.

The idempotency key is scoped to the authenticated principal and event. Persist a canonical request fingerprint that excludes raw answers and sensitive values; do not store a deterministic hash of sensitive answers as a substitute for storing them. Reuse of a key must never trigger a second create. If a replay differs in detectable non-sensitive fields, return a conflict; for a different answer payload, do not claim equality can be verified without retaining a fingerprint. Require the caller to use a new key for an intentional new operation, while enforcing the per-person/event duplicate guard.

Use a persistent per-person/event reservation with atomic create/CAS and a recoverable operation state. An expiring lock by itself cannot prevent an old worker or timed-out request from completing a Cvent write after another replica starts; never release an uncertain create for a fresh create merely because a lease expired. The guard covers concurrent requests through this service; it cannot by itself guarantee uniqueness against simultaneous registrations made independently in Cvent or other integrations.

### Create sequence

1. Authenticate, authorize and look up the idempotency key before fetching a fresh form. A recorded replay with matching detectable non-sensitive fields returns the existing attempt even if Cvent is down or the form has since changed; conflicting detectable fields return a conflict. Do not resubmit its answers.
2. For a new operation, validate the payload, fetch the fresh form, check the form revision and confirm the exact current $0 fee and eligibility. Atomically claim/recover the idempotency record and per-person/event reservation before any Cvent write. If a prior create is in progress or uncertain, return its status; do not initiate another Cvent create. NATS KV CAS is per key, not a multi-key transaction: use a single atomic reservation record or a documented crash-safe recovery protocol, and test partial-claim recovery.
3. Look up **all** Cvent contacts with the authenticated email, and check attendees for the event across those contacts. Use the approved identity-linking rules before associating an existing Cvent attendee with an LFID; an email match alone is not proof of ownership. Ambiguous matches require review, not automatic creation or access grants. If a contact is not found, create one with the approved LFID `sourceId`; record the resulting ID before continuing. Recover uncertain contact creation by lookup before considering another write.
4. Before sending the attendee POST, durably mark the attempt as `creating_in_cvent`. Submit one attendee per Cvent call with the selected event/contact/admission item, approved registration type/path, `status: Accepted`, transient `answers`, compact UTM `referenceId` within Cvent's limit and `sendEmail: false`. Send choice values in Cvent's required text format, not choice IDs. Parse the individual result even on HTTP 207.
5. If Cvent definitively rejects the create, record `rejected` with a safe code. If a timeout, disconnect or other ambiguous response occurs, record `outcome_unknown`; **never blindly repeat a write**. Reconcile by querying Cvent using recorded IDs and verified event/contact/reference data. If existence cannot be established confidently, retain the reservation and escalate; do not convert uncertainty into a new create.
6. If Cvent supplies an attendee ID, persist it and return/poll `awaiting_confirmation` as needed. Read back the attendee; a short-lived 404 is possible, so use bounded backoff and the approved event/contact lookup fallback.
7. Confirm only after verifying `Accepted` and an authoritative zero amount due, including reading order data where needed. A missing balance is not zero. If nonzero or inconsistent, do not confirm; attempt cancellation only using a verified safe contract, alert and disable the native event path according to the agreed operations procedure.
8. Publish approved, answer-free index and FGA messages. Record delivery/reconciliation state; do not claim immediate index or FGA convergence. Confirmation-email delivery is separately gated by section 13.

### States and user-visible outcomes

`started -> creating_in_cvent -> awaiting_confirmation -> confirmed`

- `rejected`: definitive validation/Cvent rejection; surface a safe reason and whether a fresh user submission is appropriate.
- `outcome_unknown`: Cvent may have created the attendee; keep the reservation, reconcile and show that the result is being checked. No answer replay.
- `failed_needs_attention`: automated recovery cannot establish a safe result; alert an operator and preserve evidence.
- `cancelled`: Cvent cancellation confirmed.

Read-only recovery can resume after a process crash. If the process crashes before the Cvent create begins and no answers are available, do not reconstruct them from KV or an event: ask the user to start a new submission after confirming it is safe. Sensitive answers are transient even on retry. Do not mark an attempt confirmed merely because the create returned a 2xx or 207.

## 8. Edit, cancel, external registrations and webhooks

- **Edit:** Apply the same authorization, fresh form/fee checks where relevant, and answer privacy. A request that may have reached Cvent must be read back before any retry; if current state cannot resolve the outcome, surface uncertainty. Do not persist answers for a background retry. Keep disabled until the verified Cvent behavior and UX contract exist.
- **Cancel:** Verify ownership, send the Cvent cancellation, read back its final state and publish the resulting projection. An ambiguous timeout is reconciled, not blindly replayed. Define and test cancellation emails and already-cancelled behavior before enabling.
- **External registrations:** Cvent remains authoritative. Process relevant accepted, modified, cancelled and check-in events for registrations made both in LFX and on Cvent. Link to an LFID and grant access only through an approved trusted identity-matching contract; email match alone is insufficient. Wallet-pass and My Events access for every registrant remains a goal, not permission to expose unverified records.
- **Webhook security:** Verify the configured Cvent static authorization token in constant time or use the explicitly approved OAuth mode; reject unauthenticated requests. Cvent does not provide a signature in the documented static-token mode. Confirm GET validation authentication with the actual configuration. Enforce size limits and avoid raw payload logging.
- **Durable handoff:** Before 2xx, persist/ack an answer-free work item containing only the identifiers, type and ordering/deduplication data required to re-read Cvent. Do not enqueue raw webhook answers. If Cvent's payload lacks a usable identifier, fail explicitly and alert rather than silently acknowledge.
- **Ordering:** Delivery can be duplicated, delayed or out of order. Re-read authoritative current Cvent state or compare reliable source revisions before applying changes; stale events must not overwrite newer state. Deduplicate using verified Cvent event identifiers where available; do not assume one exists.
- **Reconcile:** Daily, inspect LFX-created attempts, recover read-backs/uncertain operations, compare Cvent status and retry answer-free publications. This is not a scheduled question sync and does not guarantee discovery of all external Cvent registrations when their webhook was missed. Confirm an external-registration backfill strategy separately.

## 9. Privacy and security

- No answers, tokens, authorization headers, attendee email addresses, other personal data or raw Cvent response bodies in logs, traces, metric labels, alerts, error responses, index documents or durable messages. Use request/attempt IDs and aggregate counters instead.
- No question answers in attempt records or background payloads. In particular, sensitive answers must not be stored in LFX or copied into profiles. Do not reuse sensitive answers from a previous registration. Review every error, retry, proxy, tracing and dead-letter path for accidental capture.
- Authenticate every protected route and authorize reads, writes, status and cancellation against the owning principal. Verify Cvent webhook authentication separately. Use HTTPS/TLS and platform network policies. Secrets come from the approved secret manager/ExternalSecrets, not source or Helm values.
- Never infer permission to access a Cvent registration from matching email alone. No client-supplied identity or entitlement claims are authoritative. Apply data minimization to webhook payloads and index projections.
- Encrypt sensitive data in transit; confirm platform-specific protection and retention of operational identifiers before production. Ensure in-memory request data is not retained by queues or observability middleware.

## 10. Cvent client, quotas and observability

- Use the configured regional Cvent host and OAuth client credentials; do not hardcode sandbox values. Share/refresh tokens safely across replicas. Use typed Cvent responses, bounded request timeouts, pagination and correctly escaped filters. Distinguish item-level errors in 207 responses from HTTP-level success.
- Record aggregate Cvent requests by endpoint category, HTTP status, 429 type and registration stage. Measure calls per registration **and per form open**, including abandoned forms and submit-time validation, plus latency and quota remaining/reset where available. Do not use answers, names, email, tokens or other personal data as metric labels.
- Cvent limits are account-wide and shared only by integrations using the same account. Verify LF's actual tier, remaining capacity and other consumers; prior documentation lists Standard 15,000/day, 10/second and Premium 500,000/day, 25/second, but these are not a substitute for checking LF's current tier. Avoid assuming current traffic is safely below quota.
- For safely retryable reads after a per-second 429, use Cvent's documented backoff: start at two seconds plus 1–1,000 ms jitter, increase up to 16 seconds and stop after five attempts. For daily quota exhaustion, stop nonessential calls until the reported reset and alert. Every 429 counts toward usage. Coordinate throttling across replicas according to the platform's actual shared-quota capabilities.
- Never automatically replay a create/update just because the HTTP request timed out or received a retryable response. First establish whether it took effect; if uncertain, reconcile and hold the reservation.

## 11. Platform contracts and deployment

- Generate Goa code using the existing service repository's `make apigen`; follow its current generated-code and CI conventions. Implement in the existing service/container structure. Preserve `/livez`, `/readyz`, request IDs, structured logging and tracing with the redaction requirements above.
- Use the existing Helm chart and deployment conventions. Add only necessary configuration for Cvent credentials, region, timeouts, rate limiting, event enablement, NATS and operational gates. Provision credentials through approved secrets infrastructure. Document local setup without real secrets or real attendee data.
- Define and agree the event and `event_registration` indexer schemas, NATS subjects, data minimization, FGA object types/relations and delivery semantics with their service owners before enabling integration. Follow the deployed indexer and fga-sync contracts rather than assuming a fire-and-forget publish means delivery or authorization convergence. Implement recoverable publication and reconciliation with observability.
- Coordinate OpenFGA model changes in `lfx-v2-helm`, deployment/secrets in `lfx-v2-argocd`, and the BFF/client integration in `lfx-self-serve`. Event-site Register buttons remain unchanged in Phase 1.

## 12. Acceptance tests

Automated tests must use fakes or an isolated sandbox, never LF production events. Cover at least:

1. Every form open reads Cvent, including a changed question without a webhook; no question cache or poller exists. Pagination and partial upstream failures are handled without returning a successful partial form.
2. Requiredness is **not inferred** from a tag, question text or missing API field. Test the current default explicitly: a missing answer for a question whose requiredness is unknown is not rejected solely on a guessed rule. Document that this leaves a risk; add stricter tests only after the events team approves a rule source.
3. Form-revision mismatch returns `form_changed` before any attendee write. Invalid question IDs/choice values and a paid, missing, ambiguous or changed fee never reach Cvent create.
4. Confirm a 207 containing an item-level error is not treated as successful; verify accepted create with subsequent delayed 404/read-back and zero-balance confirmation.
5. Same-key retries and concurrent submissions recover the same attempt; different keys for the same person/event do not trigger duplicate service-side creates. Simulate process death before/after the Cvent POST, a timeout after Cvent accepted, a lost HTTP response and a lease expiry. No uncertain write is blindly replayed. Explicitly test the limit of guarantees against external Cvent writers.
6. No answer appears in persisted attempts, queue payloads, logs, traces, metrics, errors or index/FGA messages, including retry and dead-letter paths. A retry requiring lost answers asks the user to resubmit after safe reconciliation.
7. A webhook with invalid auth is rejected; a valid webhook is acknowledged only after durable handoff; duplicates and out-of-order events do not revert current state. Test broker failure and the no-retry alert path.
8. Cvent 429/backoff behavior, daily quota handling and call counts cover form opens, abandoned forms and registration submissions without personal data.
9. Unauthorized users cannot read/edit/cancel another person's registration; an email-only match does not grant ownership. Unapproved entitled types are not offered.
10. Production enablement is blocked while email delivery, required-answer risk acceptance and other section 13 gates are unresolved. Run the existing repository's targeted tests, generation/build and lint checks as applicable.

## 13. Release gates and open decisions

| Gate or question | Owner / next action |
| --- | --- |
| Required-question correctness | Ask Cvent whether an authoritative API exposes per-event/path required and conditional rules or supports pre-validation. Confirm regular-registrant behavior in LF's account. Events team and stakeholders must explicitly accept the current missing-answer risk for the pilot or approve an alternative before rollout. `required-1` tags are a proposal, not an approved contract. |
| Confirmation email | Manish and events team: name the LFX sender/owner, delivery and retry contract, content and operational monitoring. Keep Cvent `sendEmail: false`; do not enable native registrations for production until a confirmed replacement is ready. |
| Entitled tickets | Confirm the authoritative eligibility source and server-side verification for each approved category. Keep types disabled when verification is unavailable. |
| LF privacy/legal | Confirm handling of sensitive and other personal answers, transient processing, identity references, retention, observability and consent. No sensitive-answer storage pending approval. |
| Identity and access | Agree trusted mapping for existing Cvent registrants, authorization relations, FGA/index contracts, confirmation-number access and cross-system duplicates with platform owners. |
| Pilot and operations | Select pilot event and its approved ticket/form configuration; confirm Cvent account/tier, webhook configuration, rate limits, dashboards, response ownership and rollback. Validate sandbox findings in LF's Cvent account. |
| Edit/cancel and external backfill | Confirm Cvent API and email effects for edit/cancel; decide how to recover external registrations missed by webhooks. Keep unverified paths gated. |
| Wallet and check-in | Agree pass ownership and data contract; verify QR/OnArrival compatibility and relevant Cvent badge settings for the pilot. |
| Snowflake/PostgreSQL | Nirav and David to decide separately; neither is a prerequisite implementation assumption in this spec. |

Phase 1 is done only when the approved pilot can register an eligible LFID user for an authoritative $0 ticket, return a verified confirmation, deliver the agreed confirmation email and pass, scan at OnArrival, and pass the privacy, reconciliation, access-control and operational checks above. Record residual risks and stakeholder acceptance; a green sandbox test alone is not a production approval.
