# Phase 1 registration contract decisions

Tracking issue: [#2](https://github.com/linuxfoundation/lfx-v2-event-service/issues/2).
This is a working decision log, not a production approval or an implemented
API. The baseline is the Dec 6, 2026
[requirements specification](requirement-specs.md). Where older designs or
issues differ, do not treat them as approval to change that baseline.

## Baseline for discussions

- Cvent is authoritative for event configuration, registrations and check-in.
  The event service reads the registration form live; event and registration
  search reads use the LFX indexer and query service.
- Phase 1 supports signed-in users and approved, eligible $0 tickets. Paid
  tickets, codes and automatic member pricing are out of scope; guest
  registration is not established Phase 1 scope. Existing event-site Register
  buttons remain on Cvent.
- Read questions again at submission. Do not infer requiredness or
  applicability from tags, question text or absent API fields. Required
  questions come from the LFX-owned per-event configuration instead (#32).
- Send answer-bearing create and update requests synchronously, with answers
  in transient memory only. Do not persist or replay answers in background
  work. Accessibility, diversity and allergy answers are asked fresh and sent
  only to Cvent.
- Create with `sendEmail: false`. Production is blocked until the LFX
  confirmation-email contract and operational delivery are ready; do not
  silently switch on Cvent email.
- Entitlement and registration ownership require approved trusted sources.
  Free price and email match alone do not establish eligibility or ownership.

## Decisions recorded

| Decision | Approver and date | Tracking |
|----------|-------------------|----------|
| Cvent's API exposes no required or conditional question rules, so required questions come from an LFX-owned configuration: an `lf-standard` template plus per-event overrides and event-specific questions, by Cvent question ID. The LFX event service team owns the template and the per-event configurations and keeps them in sync with each event's Cvent form. | Nirav, Dec 7, 2026 (Slack) | [#32](https://github.com/linuxfoundation/lfx-v2-event-service/issues/32) |
| A new Cvent contact's name, company, job title and work address come from the person's LFX profile, read from the platform auth service (`lfx.auth-service.user_metadata.read`), not from the registration form. **Amended Dec 8 (Manish):** the profile only prefills these on the form; the person confirms or edits them, and the submitted values are used. | Nirav, Dec 7, 2026 (Slack) | [#31](https://github.com/linuxfoundation/lfx-v2-event-service/issues/31) |
| An existing Cvent contact matched by LFID is reused as it is and never overwritten from LFX: Cvent often holds more accurate address and title data. A one-time import of Cvent data into LFX profiles, or choosing the newer value, is a separate effort for the profile owners. **Amended Dec 8:** Cvent's newer values may be shown in the prefill (Manish), and the fields the person changes on the form update the existing contact, a confirmed edit by the person rather than an overwrite from LFX (Lewis Ojile). Still no bulk import into LFX in Phase 1. | Nirav, Dec 7, 2026 (Slack) | [#31](https://github.com/linuxfoundation/lfx-v2-event-service/issues/31) |
| The LFX-owned required-question configuration replaces accepting the missing-answer risk for the pilot: native registration enforces the configured required questions instead of relying on Cvent's API, which does not enforce them. | Nirav, Dec 7, 2026 | [#32](https://github.com/linuxfoundation/lfx-v2-event-service/issues/32) |
| An incomplete LFX profile does not block registration: the fields present are sent. Amended Dec 7 after the sandbox showed Cvent refuses to register a contact without a first and last name: those two are required (`profile_incomplete`, before any Cvent write), every other field stays optional. | Lewis Ojile, Dec 7, 2026 | [#31](https://github.com/linuxfoundation/lfx-v2-event-service/issues/31) |
| The pilot event is not chosen yet and does not block development. | Lewis Ojile, Dec 7, 2026 | [#18](https://github.com/linuxfoundation/lfx-v2-event-service/issues/18) |
| No privacy/legal review is needed for native registration: LFX and Cvent are already reviewed systems for this information, and nothing new is collected. Consent blocks are therefore not part of the required-question configuration. Implementation decisions are made by the event service team using its judgment, recorded here, with everyone kept informed. **Amended Dec 8 (Manish):** consent is still shown: it is read per event, like the questions, never hardcoded. | Nirav, Dec 7, 2026 (Slack) | [#2](https://github.com/linuxfoundation/lfx-v2-event-service/issues/2) |
| Observability for #15: OpenTelemetry metrics count every Cvent request (429s included) by endpoint template, method, status and operation, 429s by kind (per-second or daily), Cvent calls per form open, submission, reconciliation pass and contact check, attempt outcomes and needs-attention escalations, with no identifiers in attributes; recommended alerts are in the README. Cvent sends no quota-remaining or reset headers (sandbox, Dec 7), so the daily reset is taken as midnight UTC. Each replica is paced by `CVENT_REQUESTS_PER_SECOND`, to be set so all replicas together stay within the account's per-second limit; LF's tier and the other integrations sharing it are recorded in the Cvent account findings below. | Lewis Ojile, Dec 7, 2026 | [#15](https://github.com/linuxfoundation/lfx-v2-event-service/issues/15) |
| Cvent account findings (scan of LF repositories, Dec 7, [#15](https://github.com/linuxfoundation/lfx-v2-event-service/issues/15#issuecomment-7496161097)). Limits: LF's account is on Cvent's **Premium** tier, recently upgraded from Standard (confirmed by Lewis Ojile, Dec 7). Per [Cvent's API reference](https://developers-eur.cvent.com/documentation), Premium allows 500,000 calls a day and 25 a second; Standard allows 15,000 a day and 10 a second. A secondary source lists the limits as per account. [Cvent's rate-limit guide](https://developers.cvent.com/docs/rest-api/guides/handling-rate-limits) confirms that every 429 counts, that "Limit Exceeded" means the daily quota, that the quota resets at midnight UTC, and the backoff in use. Other REST callers, by environment-variable names only: `lfx-pet-cventwebhook` (a Lambda making a few GETs per registration webhook, up to 5 at once, under `CVENT_WEBHOOKS_CVENT_API_*`) and `lfx-cvent-tools` (a Lambda on `EventModified` webhooks plus CLI tools, under `CVENT_API_*`). Both retry 429s 3 times with no 429-specific handling, so the shared pause does not stop them. The lfx-self-serve read client (8/s) is being replaced by this service. `crowd.dev` (Snowflake), `cvent-sfdc-sync` (SOAP, abandoned) and `lfx-pet-events-integration` (webhook consumer) use no REST budget. Budget: each replica runs two clients. Keep replicas × (`CVENT_REQUESTS_PER_SECOND` + `CVENT_BACKGROUND_REQUESTS_PER_SECOND`) at or below 20/s, which reserves about 5/s of the 25/s limit for the Lambdas. Size it for the most replicas that can run, including during a rollout. The defaults (5 + 1) fit up to 3 replicas; 4 replicas can use 4 + 1. At about 6 calls per registration, the daily quota is far beyond expected registration volume. Still open for a Cvent account admin or Cvent support: whether the account's apps share one quota, and which headers a 429 carries. | Lewis Ojile, Dec 7, 2026 | [#15](https://github.com/linuxfoundation/lfx-v2-event-service/issues/15) |
| Required-question configuration design: template slots mapped per event to Cvent question IDs (IDs differ between events); an enabled event must state its configuration, `{}` meaning none; every `lf-standard` slot must be a choice question; a configured question missing from the live form, or a slot that became free text, makes the event unavailable rather than guessing. | Lewis Ojile, Dec 7, 2026 | [#32](https://github.com/linuxfoundation/lfx-v2-event-service/issues/32) |
| Contact details on the form: name, company, job title and work address are prefilled from the person's LFX profile, and the person confirms or edits them before submitting (the Dec 4 call). Where the person's Cvent contact holds a newer value, the form may show it. Phase 1 does no bulk import of Cvent data into LFX. | Manish Dixit, Dec 8, 2026 (Slack) | [#31](https://github.com/linuxfoundation/lfx-v2-event-service/issues/31) |
| Edits to an existing Cvent contact: when the person changes a prefilled field, only the fields they changed are updated on their existing Cvent contact (matched by LFID). Unchanged fields are never written, so Cvent's other data stays as it is. | Lewis Ojile, Dec 8, 2026 | [#31](https://github.com/linuxfoundation/lfx-v2-event-service/issues/31) |
| Cvent budget for Phase 1: the pilot is a few small events, far below the Premium quota, so no further limiting is needed. Cvent calls are logged per registration to get real numbers. | Manish Dixit, Dec 8, 2026 (Slack) | [#15](https://github.com/linuxfoundation/lfx-v2-event-service/issues/15) |
| Consent (code of conduct, photo release, communication opt-ins) is read per event, like the questions, and never hardcoded. | Manish Dixit, Dec 8, 2026 (Slack) | [#32](https://github.com/linuxfoundation/lfx-v2-event-service/issues/32) |
| An endpoint returns the person's accepted registration for an event (confirmation number, ticket, status) for My Events and the wallet pass ([#13](https://github.com/linuxfoundation/lfx-v2-event-service/issues/13), [#17](https://github.com/linuxfoundation/lfx-v2-event-service/issues/17), linuxfoundation/lfx-self-serve#6661). It finds the person's registration by matching the LFID on the contact's `sourceId` first, then the person's verified email, the same rule as the interim lookup in lfx-self-serve#6661. This verified-email match applies to that read only. | Manish Dixit, Dec 8, 2026 (Slack) | [#13](https://github.com/linuxfoundation/lfx-v2-event-service/issues/13) |

## Decisions and evidence still needed

All entries below are **open**. The named groups are parties to consult, not
confirmed individual owners. Record the decision, approver, date and evidence
in the tracking issue before enabling the affected capability.

| Topic                              | Consult                             | Decision or evidence needed                                                                                                                                                                                                                       | Gate                                                                |
|------------------------------------|-------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------|
| Frontend API                       | Event service and self-serve owners | Agree generated Goa/OpenAPI types and error envelopes, optional fields, versioning, bounded UTM data, configured fallback and client behavior for pending/unknown outcomes. Verify the form and ticket data needed by the screens.                | Before frontend/backend contract is finalized                       |
| Principal and authorization        | Identity and platform owners        | Verify actual Heimdall claims, owner checks, trusted Cvent-to-LFID linking, confirmation-number access and cross-system duplicate handling. Email alone is not ownership proof for creating or linking registrations; for reading a person's accepted registration, a verified email is accepted after the LFID match (Dec 8, see Decisions recorded).                                                                   | Before protected routes or external-registration access are enabled |
| Index, FGA and messaging           | Indexer, FGA and NATS owners        | Agree minimized event and registration schemas, subjects, object types/relations, delivery and convergence semantics, KV policies and CAS, and durable work contracts.                                                                            | Before the affected integration is enabled                          |
| Required and conditional questions | Cvent and events team               | Decided Dec 7: Cvent's API exposes no required or conditional rules, and an LFX-owned configuration replaces accepting the missing-answer risk (see Decisions recorded, [#32](https://github.com/linuxfoundation/lfx-v2-event-service/issues/32)). Implemented in #32: an enabled event must have a `questions` configuration; the `lf-standard` template's slots (industry, job function, areas of interest, shirt size) are mapped to each event's Cvent question IDs, with `not_required` opt-outs and event-specific `required` IDs; missing required answers are refused with `400 invalid_request`; drift makes the event unavailable (`form_config_mismatch`). Still needed before the pilot: the pilot event's configuration. Tags are not an approved rule source. | Pilot/production                                                    |
| Ticket entitlement                 | Events and eligibility owners       | Identify an authoritative source and server-side enforcement for each entitled ticket. Keep any type without a verified source disabled.                                                                                                          | Before the affected ticket is offered                               |
| Privacy and retention              | Privacy/legal and operations        | Decided Dec 7: no privacy/legal review is needed (see Decisions recorded). Still open: retention and protection of operational identifiers ([#27](https://github.com/linuxfoundation/lfx-v2-event-service/issues/27)). Sensitive answers are never stored.                                                     | Pilot/production                                                    |
| Confirmation email                 | Manish and events team              | Name the LFX sender/owner and agree content, delivery, retry and monitoring; verify it is operational.                                                                                                                                            | Production                                                          |
| Pilot and operations               | Events team, Cvent and operations   | Select pilot and owners; confirm LF account behavior, credentials, tier and shared capacity (Premium tier confirmed; callers found; whether the apps share one quota still to be confirmed with Cvent: see Decisions recorded), webhook settings, monitoring, on-call response and rollback. Validate sandbox observations in LF's account.                                          | Pilot/production                                                    |
| Edit and cancellation              | Events team and Cvent               | Verify update and cancellation semantics, read-back, ambiguous outcomes, already-cancelled behavior and email effects; agree UX.                                                                                                                  | Before each respective route is enabled                             |
| External-registration backfill     | Platform and events owners          | Decide how to discover Cvent registrations when webhooks are missed. Daily reconciliation of LFX attempts alone does not provide this guarantee.                                                                                                  | Before promising external-registration completeness                 |
| Wallet and check-in                | Wallet, events and platform owners  | Agree pass ownership and data contract, confirmation-number access, signing/issuer setup and pilot QR, OnArrival and badge configuration.                                                                                                         | Before pass access and pilot check-in                               |
| PostgreSQL/Snowflake               | Nirav and David                     | Decide separately whether either is needed; neither is an assumed Phase 1 implementation prerequisite.                                                                                                                                            | Separate decision                                                   |

## Provisional choices in the form endpoint

[#6](https://github.com/linuxfoundation/lfx-v2-event-service/issues/6)
implements `GET /events/{event_uid}/registration-form` and the submit-time
form checks with the choices below. They are **open** until the parties above
confirm them; changing one is a contract change for the client.

| Choice                         | Implemented behavior                                                                                                                                                                                   | Consult                             |
|--------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------|
| Form read authorization        | Any authenticated Heimdall principal (OIDC only, no anonymous access). No OpenFGA relation is checked because none is agreed; only `public` tickets are offered.                                        | Identity and platform owners        |
| Not native by configuration    | `404 not_found`, the same response whether the global switch is off or the event is not configured or not enabled.                                                                                     | Event service and self-serve owners |
| Not registrable right now      | `409 registration_unavailable` with `reason` (`event_closed`, `unsupported_question`, `form_config_mismatch`, `no_eligible_ticket`) and `fallback_url` only when one is configured.                                           | Event service and self-serve owners |
| Choice answer values           | The choice text, matched exactly against the fresh choices; Cvent accepts text and rejects IDs. Free text for an "Other" choice is not supported, because its Cvent behavior has not been verified. | Event service, self-serve and Cvent |
| Answer value bound             | At most 2,000 characters per value, non-blank. Cvent's own limits have not been verified.                                                                                                             | Events team and Cvent               |
| Form read rate limit           | `429 rate_limited` with `Retry-After` after a burst of 5 reads per principal, then 1 every 6 seconds, per replica. Concurrent reads of one event share the read in flight; nothing is kept after it, so this is not a question cache. Cross-replica quota coordination is #15. | Event service and operations        |
| Form revision input            | Question ID, text, type, tag, code and choices (ID and text), ignoring Cvent's order and ID letter case, plus the IDs of the questions the configuration requires, sorted and lower-cased (`form-revision/v2`), so a change to the required set alone returns `form_changed`. Ticket availability and fees are checked separately at submission, not through the revision. | Event service and self-serve owners |

## Provisional choices in the attempt state

[#7](https://github.com/linuxfoundation/lfx-v2-event-service/issues/7)
records registration attempts in NATS KV with the choices below. They are
**open** until the parties above confirm them.

| Choice                       | Implemented behavior                                                                                                                                                                                                      | Consult                          |
|------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------------------------------|
| Identity protection          | KV keys use HMAC-SHA256 of principal, event and idempotency key. The principal, confirmation number and the `referenceId` sent to Cvent (attribution, which can hold ad click IDs) are AES-256-GCM encrypted, bound to their record. Both keys derive (HKDF) from `REGISTRATION_STATE_KEY`; rotation is not supported yet. | Privacy/legal and platform owners |
| Retention                    | No expiry: the chart and the service refuse a bucket TTL, which would expire attempt pointers separately from their records. Records and pointers need a coordinated expiry once operations and privacy approve a period ([#27](https://github.com/linuxfoundation/lfx-v2-event-service/issues/27)). Open for the same decision: a maximum age for a contact-lock record of an unresolved contact create (which holds the sealed LFID), especially once an operator was asked, or sign-off that it is exempt until resolved. Expiring a record also releases its reservation. KV history is 1. | Privacy/legal and operations     |
| Access and erasure           | `Store.Export` returns a person's attempts for one event, decrypted. `Store.Erase` purges that record, its history and every pointer to it, but is refused while an attempt holds the reservation: a possible Cvent attendee is cancelled first, so erasure never enables a duplicate create. `Store.ExportContactCreate` and `Store.EraseContactCreate` cover the person's contact lock record, which can outlive any attempt while a contact create's outcome is unknown; erasing it lifts the block on another contact create, so `Store.Erase` is refused while that record exists rather than reporting erasure complete. None is exposed through an API or operator command yet ([#27](https://github.com/linuxfoundation/lfx-v2-event-service/issues/27)). | Privacy/legal and operations     |
| Abandoned attempts           | A `started` attempt whose 2-minute lease expired before `creating_in_cvent` is closed as `rejected` with `abandoned_before_create` when another attempt supersedes it.                                                    | Event service owners             |
| Replay fingerprint           | Registration type, admission item, form revision and reference ID, as a keyed hash. Answers are not fingerprinted, so a replay with different answers returns the original attempt.                                     | Event service and self-serve owners |
| Record bound                 | At most 20 attempts per person and event; the oldest released (`rejected`, `cancelled`) attempts are dropped first, and their idempotency keys are forgotten.                                                           | Event service owners             |
| Reservation scope            | One reservation per principal and event through this service. Registrations made directly in Cvent or by other integrations are not prevented.                                                                         | Events team and platform owners  |

## Provisional choices in the create endpoint

[#8](https://github.com/linuxfoundation/lfx-v2-event-service/issues/8)
implements `POST /events/{event_uid}/registrations` with the choices below.
They are **open** until the parties above confirm them.

| Choice                         | Implemented behavior                                                                                                                                                                                                                                        | Consult                                         |
|--------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------|
| Contact identity               | Only a Cvent contact whose `sourceId` equals the LFID username (exact match) is used, following the Dec 2 amendment to lfx-self-serve#6524. A contact matched by email alone is never reused; a new contact with the LFID as `sourceId` is created instead. Several contacts with the LFID become `failed_needs_attention` (`contact_ambiguous`). | Identity and platform owners, events team       |
| Contact creation lock          | The contact is created under a per-person lock in the state bucket (keyed hash of the LFID, 1-minute expiry, released after use), after listing contacts again and checking the attempt's lease. Before the create is sent, the lock is renewed and records it; the create must end 10 seconds before the renewed lock expires. If the outcome stays unknown, or the holder dies, the record is kept: no other contact is created for the person until the contact turns up or an operator deletes the lock key (attempts meanwhile are rejected with `contact_outcome_unknown` and log the lock key). Uncertainty is never turned into a new create (requirement specs, step 5). A background check on every replica looks the contact up by `sourceId` (the lock keeps the LFID sealed while the outcome is unknown), at most every 20 minutes; a contact found resolves the create. After 3 spaced lookups miss it, an operator is asked once (an error log with the lock key). The lookup count and spacing are provisional until Cvent's contact-list lag is measured. So concurrent or retried attempts, for any event, cannot both create one. Every lookup lists the contacts with the email and those with the LFID as `sourceId` (Cvent's contacts filter supports `sourceId eq`), so a contact created before an email change is found, and every one is checked for a registration on the event. This assumes Cvent's contact list shows a new contact at once, which is not yet verified. | Event service owners and Cvent                  |
| Existing Cvent registration    | If any contact with the email has a registration for the event that is not `Cancelled`, the attempt is rejected with `already_registered`: nothing is created and no access is granted. The client offers the Cvent fallback.                                    | Events team and identity owners                 |
| Contact name                   | New contacts are created with email and `sourceId` only (`firstName`/`lastName` are left out, not sent blank), because the token carries no name and client-supplied identity is not accepted. Since [#31](https://github.com/linuxfoundation/lfx-v2-event-service/issues/31), new contacts also get first and last name, company, title and work address from the LFX profile (auth service `user_metadata.read`, by username), as decided Dec 7; missing fields are left out. The country is sent as an ISO alpha-2 `countryCode` and a US state as `regionCode`, mapped from the profile form's own lists; values that do not map are left out, and other regions are not sent. The first address line break splits `address1` and `address2`. If the profile cannot be read, the attempt is rejected with `upstream_unavailable` before any Cvent write. Cvent refuses to register a contact without a first and last name (sandbox, Dec 7), so a new contact needs the profile's given and family name within their limits, or the attempt is rejected with `profile_incomplete` before any Cvent write; an existing contact with the LFID but no first or last name is rejected with `contact_incomplete` (it is never filled from LFX); both tell the client `use_fallback`. If Cvent refuses the contact's other values (`400` or `422`, for example a value longer than its field allows), it is created once more with email, LFID and name only. Verified in the sandbox (Dec 7): Cvent stores `sourceId`, company, title and the work address with its codes, and refuses (does not truncate) values over first name 30, last name 50, company and title 100, `address1`/`address2` and city 40, postal code 25 and `sourceId` 120, and unknown region codes. A profile value over its limit is left out and the rest sent, never truncated, as decided Dec 7. | Events team and Cvent                           |
| Attribution                    | Optional `attribution` map; only `utm_*`, `ref` and common ad click IDs are kept, compacted into `referenceId` as sorted `key=value` pairs joined by `\|`, at most 100 characters, `lfx` when empty (as in lfx-self-serve#6565).                                | Event service, self-serve owners and data team  |
| Status codes                   | A recorded attempt returns `200` when `confirmed`, `202` otherwise, and `422 registration_rejected` when `rejected`. A different key while another attempt holds the reservation returns that attempt. All `409` errors share one shape, distinguished by `code`. | Event service and self-serve owners             |
| Failures before the create     | After the claim, a Cvent read or contact write failure rejects the attempt (`upstream_unavailable`, `cvent_rejected`, `contact_outcome_unknown`, `profile_incomplete`, `contact_incomplete`) so the person can retry with a new key at once, instead of waiting for the 2-minute lease.                     | Event service owners                            |
| Submission rate limit          | `429 rate_limited` after a burst of 3 new submissions per principal, then 1 every 30 seconds, per replica. Replays are not limited.                                                                                                                         | Event service and operations                    |

## Provisional choices in the status endpoint

[#10](https://github.com/linuxfoundation/lfx-v2-event-service/issues/10)
implements `GET /registrations/{registration_uid}/status` with the choices
below. They are **open** until the parties above confirm them.

| Choice                       | Implemented behavior                                                                                                                                                                         | Consult                             |
|------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------|
| Owner check                  | Only the principal that made the attempt may read it, checked by the service against the JWT; Heimdall allows any signed-in user through, as no OpenFGA relation for registrations is agreed. | Identity and platform owners        |
| Someone else's attempt       | `403 forbidden`, following the requirements' mapping for authorization failures. Attempt UIDs are random UUIDs, so this reveals only that a guessed UID exists. `404` would hide even that. | Identity and platform owners        |
| Confirmation number          | Returned to the owner only while the status is `confirmed`, never logged. Wider access (wallet pass, event staff) is part of the open confirmation-number decision above.                 | Identity, wallet and events owners  |
| Client guidance              | Every attempt response (status, and create's `200`, `202` and `422`) carries `next_action`: `none`, `check_status`, `submit_again`, `retry_later` or `use_fallback`, with `fallback_url` for `use_fallback` when configured. | Event service and self-serve owners |
| Polling                      | Not rate limited: status reads only the state store, never Cvent.                                                                                                                           | Event service and operations        |
| Gateway route                | The HTTPRoute now also sends `/registrations/` on the shared API host to this service; no other LFX service is known to use that prefix.                                                    | Platform owners                     |

## Provisional choices in reconciliation

[#9](https://github.com/linuxfoundation/lfx-v2-event-service/issues/9)
confirms and reconciles attempts with the choices below. They are **open**
until the parties above confirm them.

| Choice                          | Implemented behavior                                                                                                                                                                                                                       | Consult                           |
|---------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-----------------------------------|
| Zero balance evidence           | Confirmed only when every open order shows nothing ordered, paid or due. No order at all is an unknown balance and escalates (`balance_unknown`). Verified in the sandbox (Dec 7): with an active $0 fee item on the admission item, which the service requires before offering a ticket, Cvent creates one order showing 0 ordered, paid and due, and a full register → reconcile run confirmed the registration within 30 seconds. An event with no fee item at all creates no order, but such an event is never offered (`fee_unknown`). | Events team and Cvent             |
| Charged registration            | Any amount ordered, paid or due becomes `failed_needs_attention` (`balance_not_zero`) at once, with an error log saying native registration must be switched off for the event. The switch-off itself, and any cancellation, are manual until an operations procedure is agreed. | Events team and operations        |
| Escalation timing               | Unsettled outcomes are passed over with backoff (30 s to hourly) and escalate after 8 passes in one state that read Cvent without settling, about two hours; passes that cannot read Cvent or the store never count. Escalations Cvent may still settle are looked at daily and confirmed if it does. | Event service owners and operations |
| Uncertain create recovery       | The recorded contact's live attendees on the event are listed; exactly one carrying the `referenceId` the create sent (stored with the attempt; it holds only attribution) is the attempt's, since no live attendee existed before the create. One with another reference escalates as `attendee_unmatched`, and one found for an attempt recorded before references were kept as `reference_unknown` (an operator matches it); several as `attendee_ambiguous`. None found is never turned into a new create; it escalates as `create_outcome_unknown`. Verified in the sandbox (Dec 7): Cvent returns `referenceId` exactly as sent.           | Event service owners              |
| Switched off                    | Reconciliation and contact checks keep running while `REGISTRATION_ENABLED` is false if the Cvent credentials, state key and bucket are configured, so recorded attempts still settle; new submissions stay disabled. | Event service owners and operations |
| Interrupted create              | An attempt left `creating_in_cvent` for 5 minutes is taken as interrupted and recovered as an uncertain create.                                                                                                                             | Event service owners              |
| Cancellation made in Cvent      | Confirmed attempts are read daily while their event is configured, until a week after it ends; a cancelled attendee is recorded `cancelled`, releasing the reservation and forgetting the confirmation number. Other Cvent changes are not compared.                                                                                         | Events team                       |
| Cvent request budget            | Background reads use their own client at `CVENT_BACKGROUND_REQUESTS_PER_SECOND` (default 1 per replica), stop a run after 3 failed passes in a row (attempts with no pass due do not count either way) and, when Cvent reports the daily quota exhausted to any client, every client of every replica stops calling Cvent until midnight UTC (shared through `cvent-quota.paused-until` in the state bucket, which an operator can delete to lift it; #15). Account-wide quota sharing is [#15](https://github.com/linuxfoundation/lfx-v2-event-service/issues/15). | Event service owners and operations |
| Operator resolution             | **Open.** `failed_needs_attention` keeps the person's reservation, so they cannot register natively for the event, and the status tells the client to `check_status`. No operator command or procedure exists yet to confirm, release or cancel such an attempt; one is needed before the pilot, with the client guidance to match. | Event service owners, operations and self-serve owners |
| Alerting                        | Escalations are error logs (`registration needs attention`, with UID and code). They are also counted by the `registration.needs_attention` metric. The README's Observability section lists the metrics and recommended alerts ([#15](https://github.com/linuxfoundation/lfx-v2-event-service/issues/15)); alert rules are configured in the monitoring platform.                                             | Operations                        |
| Publication                     | Nothing is published to the index or FGA yet; that is [#12](https://github.com/linuxfoundation/lfx-v2-event-service/issues/12).                                                                                                          | Indexer and FGA owners            |

## Frontend contract review

The target routes and minimum JSON examples are described in the Dec 6
requirements baseline; their precise Goa schema, optionality and client
integration are still to be agreed. The review should cover:

1. A live form with an opaque revision, eligible ticket identifiers and
   integer-minor-unit fee, plus available question and choice data. Do not
   fabricate ticket descriptions, required indicators, ordering or
   applicability to match a mockup.
2. Authenticated create using a caller-generated `Idempotency-Key`, the chosen
   ticket, form revision and answer arrays. Identity comes from the session.
   The same key recovers the attempt without replaying its answers.
3. Answer-free status with explicit pending and uncertain states, a safe error
   code when relevant, and the confirmation number only once confirmed and
   authorized. A `202` or a Cvent create response is not confirmation.
4. Stable client handling for invalid requests, forbidden access, changed
   forms, unavailable dependencies and recorded rejection. A fallback must
   be configured and verified, not invented.
5. Edit and cancellation controls remain gated until their individual
   contracts are verified. Test the $0 Ticket -> Your details -> Done flow,
   including reload, uncertainty, authorization and pass access.

The existing self-serve issues need owner review against this baseline:

- [Ticket step](https://github.com/linuxfoundation/lfx-self-serve/issues/6531)
  describes automatic member pricing and email-based registration lookup.
- [Your details](https://github.com/linuxfoundation/lfx-self-serve/issues/6532)
  describes inferred requiredness and reuse of accessibility answers.
- [Create](https://github.com/linuxfoundation/lfx-self-serve/issues/6533)
  describes background retry after Cvent failures.
- [My Events](https://github.com/linuxfoundation/lfx-self-serve/issues/6535)
  describes linking by email.

These are documented discrepancies to resolve with those owners, not new
implementation decisions. The
[interface design](https://claude.ai/artifact/LiAiV3G8eCMjr8T63HyegM)
also includes paid checkout, a registering-someone-else link and saved
sensitive-answer switches that must not be assumed to be Phase 1 scope.

## Sequencing

Separate decisions needed to design or enable a particular integration from
pilot/production approvals. For example, identity claims and messaging
contracts affect infrastructure work, while email operations and risk
acceptance gate rollout. Work with fakes or behind disabled features can be
prepared without pretending the corresponding decision is resolved. Issue
dependencies and acceptance criteria remain authoritative until their owners
agree to change them.
