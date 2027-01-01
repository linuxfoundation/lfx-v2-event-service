# LFX V2 Event Service

The LFX V2 Event Service lets a signed-in LFX user register for a free event, see their registration, change their answers and cancel, all inside LFX, while [Cvent](https://www.cvent.com/) stays the system of record for every attendee. It is the backend for native event registration in LFX Self Serve (Phase 1, [#1](https://github.com/linuxfoundation/lfx-v2-event-service/issues/1)).

**Contents**

- [Overview](#overview)
- [Architecture and technical guide](#architecture-and-technical-guide)
- [Frontend integration guide](#frontend-integration-guide)
- [Development](#development)
- Reference: [Configuration](#configuration), [API](#api), [Reconciliation](#reconciliation), [Cvent webhooks](#cvent-webhooks), [Registrations made on Cvent](#registrations-made-on-cvent), [Index and FGA publication](#index-and-fga-publication), [Confirmation email](#confirmation-email), [Smoke test](#smoke-test), [Observability](#observability), [Privacy](#privacy), [Registration attempt state](#registration-attempt-state)
- Decisions: [docs/registration-contract-decisions.md](docs/registration-contract-decisions.md). Privacy controls: [docs/privacy.md](docs/privacy.md).

## Overview

### What it does

LF events are run in Cvent. Before this service, registering meant leaving LFX for a Cvent page. The service puts that flow behind an LFX API:

| A person can | Through | What the service does |
| --- | --- | --- |
| Find the event's `event_uid` | `GET /events/resolve` | Answers from its configuration, and each configured event's Cvent link code read once a day: the `event_uid` for a Cvent event ID, the code of a `register.linuxfoundation.org/d/<code>` link, or a slug. An event of the Cvent account not configured here is answered `404 not_served` with its Cvent registration page, and its LFX event ID when the platform's event table maps it. |
| See what registration the event offers | `GET /events/{event_uid}/settings` | Answers from its configuration, without calling Cvent: whether native registration and the registration lookup are on for the event, and the event's details. |
| List a project's events | `GET /events?project_uid=<uid>` | Answers from its configuration and cached event details, without calling Cvent: the project's enabled events, with their names, dates and venues. |
| See an event's registration form | `GET /events/{event_uid}/registration-form` | Reads the event's live form from Cvent: open, free tickets, questions and consents, plus contact details prefilled from their LFX profile. |
| Register | `POST /events/{event_uid}/registrations` | Checks the answers against the live form, finds or creates their Cvent contact, creates the attendee once, and confirms it with Cvent. |
| Register someone else | `POST /events/{event_uid}/registrations/on-behalf` | Finds the attendee's LFX account by email and registers them with the details the caller enters. The registration is the attendee's. |
| Follow the registration | `GET /registrations/{registration_uid}/status` | Answers from its own records: pending, confirmed, rejected or cancelled, and what the client should do next. |
| See their registration (My Events, wallet pass) | `GET /events/{event_uid}/registration` | Finds their accepted registration in Cvent, wherever it was made, with its confirmation number and attendee ID. |
| Change their answers | `GET` and `PUT /registrations/{registration_uid}`… | Shows the current answers that may be shown, and updates Cvent. |
| Cancel | `DELETE /registrations/{registration_uid}` | Cancels the attendee in Cvent and records it once Cvent shows it. |

In the background it confirms registrations whose outcome is uncertain, follows Cvent's webhooks, links registrations made on Cvent's own site to LFX users, publishes registrations to the LFX index, sends the LFX confirmation email and purges old state.

### Principles

- **Cvent is the system of record.** The service never shows a registration as confirmed until Cvent shows it, and never invents data Cvent does not provide, such as which questions are required.
- **Free registration only.** Phase 1 registers only tickets whose fee is exactly zero in Cvent. A paid ticket can be listed on the form with its price, but it is bought on Cvent; an event with no free ticket, or a form the service cannot reproduce, goes to the event's Cvent page (`fallback_url`).
- **No answers are kept.** Answers go to Cvent in the request that sends them and are never stored or logged. Accessibility, diversity and allergy answers are never read back or prefilled.
- **At most one registration per person and event.** A per-person reservation, idempotency keys and compare-and-set state make double-clicks, retries, crashes and several replicas safe.
- **Uncertainty is explicit.** A Cvent write whose outcome is unknown is never repeated blindly; it is reconciled, and the client is told to check back.

### Scope

In Phase 1: free tickets that LF approves per event, the questions Cvent's API exposes (one-line and multi-line text, single and multiple choice, consent), edit of answers, cancellation, and [registering someone else](#register-someone-else) who has an LFX account. Behind `REGISTRATION_DISCOUNTS_ENABLED` (off by default; see [Discount codes](#discount-codes)), a discount code the person enters that brings a paid ticket to $0 is registered for here too. Out of scope: payments, any code that leaves a price above $0 (bought on Cvent), automatic member codes and member pricing, Cvent's conditional question logic, and sessions. Open decisions, owners and release gates are tracked in [#2](https://github.com/linuxfoundation/lfx-v2-event-service/issues/2) and the [decisions log](docs/registration-contract-decisions.md); the pilot is [#18](https://github.com/linuxfoundation/lfx-v2-event-service/issues/18).

## Architecture and technical guide

### Components

```mermaid
flowchart LR
    UI["LFX Self Serve"] -->|HTTPS + LFX token| GW["API gateway (Traefik)"]
    GW --> HD["Heimdall: authenticates, issues a JWT"]
    HD --> API["Event service API"]
    Cvent -->|webhooks, token auth| GW2["API gateway (no Heimdall)"] --> API
    API <-->|REST, OAuth2 client credentials| Cvent[("Cvent")]
    API <-->|KV state, work queue| NATS[("NATS JetStream")]
    API -->|user_metadata.read| AUTH["Auth service (LFX profile)"]
    API -->|index request/reply| IDX["Indexer + OpenFGA"]
    API -->|send_email| MAIL["Email service"]
```

- **API** (`cmd/event-api`, `internal/service`, `gen/`): the HTTP endpoints, generated from the Goa design in `design/`. Every response carries `Cache-Control: no-store`, except a found [public event](docs/api-contracts.md#get-eventsslugpublic).
- **Authentication** (`internal/infrastructure/auth`): Heimdall authenticates the person (OIDC) and forwards a signed JWT; the service validates it against Heimdall's JWKS. The principal is the LFID; the email is present only when the identity provider verified it. Ownership of a registration is checked by the service, against the principal.
- **Registration logic** (`internal/registration`): forms, submission, contacts, edit, cancel, the registration lookup, reconciliation and webhook processing.
- **Cvent client** (`internal/infrastructure/cvent`): typed REST calls, OAuth2 token caching, pacing per replica, retries of safe reads, and a daily-quota pause shared by all replicas.
- **State** (`internal/attempts`): the answer-free record of each registration attempt in a NATS KV bucket, with compare-and-set updates, plus the marks that drive background work.
- **Background workers**: reconciliation (with the daily sync of missed webhooks), the webhook consumer, index publishing, the confirmation email sender and retention, on every replica; each item is claimed by one replica at a time.
- **Configuration** (`internal/infrastructure/config`): environment variables, including the per-event settings (`EVENT_REGISTRATION_CONFIG`).

### A registration, end to end

```mermaid
sequenceDiagram
    participant UI as Self Serve
    participant S as Event service
    participant KV as NATS KV
    participant C as Cvent
    UI->>S: GET /events/{uid}/registration-form
    S->>C: event, registration types, admission items, questions
    S-->>UI: tickets, questions, form_revision, contact prefill
    UI->>S: POST /events/{uid}/registrations (Idempotency-Key)
    S->>C: re-read form, check answers
    S->>KV: record attempt, claim the person's reservation
    S->>C: find or create the contact
    S->>KV: creating_in_cvent
    S->>C: create attendee (sendEmail false)
    S->>KV: awaiting_confirmation (or outcome_unknown)
    S-->>UI: 202, next_action check_status
    loop reconciliation
        S->>C: attendee, orders
        S->>KV: confirmed (or needs attention)
    end
    UI->>S: GET /registrations/{uid}/status
    S-->>UI: confirmed, confirmation_number
```

### Registration states

```mermaid
stateDiagram-v2
    [*] --> started: submission accepted
    started --> rejected: nothing created in Cvent
    started --> creating_in_cvent: create about to be sent
    creating_in_cvent --> awaiting_confirmation: Cvent returned the attendee
    creating_in_cvent --> outcome_unknown: no answer, or stopped mid-create
    outcome_unknown --> awaiting_confirmation: reconciliation finds the attendee
    awaiting_confirmation --> confirmed: accepted, confirmation number, zero balance
    awaiting_confirmation --> failed_needs_attention: mismatch, charge, cancelled
    outcome_unknown --> failed_needs_attention: ambiguous or unmatched
    confirmed --> cancelled: cancelled here or in Cvent
    rejected --> [*]
    cancelled --> [*]
```

`rejected` and `cancelled` release the person's reservation, so they may register again; every other state holds it. `failed_needs_attention` is left for an operator. See [Reconciliation](#reconciliation) for every transition and its error code.

### Background work

| Worker | Runs | Does | Section |
| --- | --- | --- | --- |
| Reconciliation | Every 15 s, following each attempt's backoff; full scan at start and daily | Confirms or escalates uncertain attempts; compares confirmed ones with Cvent; reads back cancellations. Never writes to Cvent. | [Reconciliation](#reconciliation) |
| Webhook consumer | Continuously, while webhooks are on | Re-reads each attendee Cvent reported as changed; links registrations made on Cvent. | [Cvent webhooks](#cvent-webhooks) |
| Missed-webhook sync | Once a day per event, while webhooks are on | Lists each configured event's accepted attendees and links registrations made on Cvent whose webhooks were missed. | [Daily sync of missed webhooks](#daily-sync-of-missed-webhooks) |
| Index publisher | Every 30 s, while publishing is on | Publishes confirmed and cancelled registrations to the LFX index and FGA, readable by their registrant only. | [Index and FGA publication](#index-and-fga-publication) |
| Confirmation email | Every 30 s, while the email is on | Sends one LFX confirmation email per registration made here, at most once. | [Confirmation email](#confirmation-email) |
| Event details | At start, then daily per configured event | Reads each configured event from Cvent for its name, dates, time zone, venue, status and link code. | [API](#api) |
| Public event content | At start, then every 15 minutes per open event | Reads each open event from Cvent for its [public page](docs/api-contracts.md), with its ticket types, prices and public host. | [API contracts](docs/api-contracts.md) |
| Events website list | At start, then every 15 minutes, while public pages are on | Reads the events website's public list, for public pages' slugs, images and descriptions. | [Events website slug and images](#events-website-slug-and-images) |
| Cvent event list | Every 15 minutes, while the event map is on | Reads the account's event list, so [public pages](#public-page-for-every-event) and company codes can tell which events that are not configured take registrations. | [Company codes](#company-codes) |
| Contact check | Every 5 min | Resolves Cvent contact creates whose outcome was unknown. | [API](#api) |
| Retention | After the daily scan, and once after each start | Purges registration state past its retention period. | [Registration attempt state](#registration-attempt-state) |

### What is stored

The state bucket (`event-registrations`) holds, per person and event, one record of their attempts: states, timestamps, the Cvent contact and attendee IDs, the confirmation number and the attribution sent to Cvent. The principal (LFID), the confirmation number and the attribution are encrypted with a key derived from `REGISTRATION_STATE_KEY`, and keys are keyed hashes, so a key names no one. When someone else registered the person, only a keyed hash of who did is kept, to scope their status read. It never holds answers, contact details, raw Cvent responses or tokens. The webhook stream holds only message, attendee and event IDs. See [docs/privacy.md](docs/privacy.md) for every data item, where it goes and how long it is kept.

### Cvent usage

Each replica paces its calls (`CVENT_REQUESTS_PER_SECOND`, and `CVENT_BACKGROUND_REQUESTS_PER_SECOND` for background reads), since LF's limit is shared by every replica and integration on the account. Resolving a `cvent_event_id` not configured, or any `link_code`, configured or not, can read the account's event list, one request per 200 events (4 on LF's account), at most every 15 minutes per replica; a configured `cvent_event_id`, or a `slug`, costs nothing. While the event map is on, each replica also reads the list every 15 minutes in the background, whether or not anyone asks: about 400 requests a day per replica on LF's account. A failed background read is tried again after 2 minutes, then twice as long each time up to 15 minutes. Each replica also reads every configured event once at start and then once a day in the background (`operation="event_details"`), which gives its details and its link code; a link code reads an event on request only while that background read has not succeeded. A form open reads the event, registration types, admission items, fee items and questions (5 requests), plus one request per choice question for its choices; text questions have none to read. A form read is reused for `REGISTRATION_FORM_REUSE` (5 minutes) by every replica's form opens and submissions, so it is made at most once per event in that time while people register. A registration submitted within that window of its form's read reads no form; otherwise it reads the form again the same way. It then looks up the person's contacts (2) and their registrations on the event (one per contact), creates the contact if needed and the attendee. On LF's test event, with 12 questions of which 7 are choice questions, a first registration within the window costs about 4 calls, plus about 2 for its confirmation read: about 6, down from about 16 reading the form again (21 before text questions stopped reading choices, Dec 16). A registration lookup costs 4 to 8. The daily sync of missed webhooks costs, per event, one event read, one call per 200 accepted attendees and two per unrecorded attendee carrying an LFID. Each replica also reads every open event's public content every 15 minutes on the background client (`operation="public_event"`): 3 requests (the event, its registration types and fee items), more when a list has several pages, so at least 288 requests a day per open event per replica. When Cvent reports the daily quota spent, every replica pauses until the reset. Calls per operation are counted (`registration.cvent_calls`); see [Observability](#observability).

### Feature switches

| Setting | Turns on | Needs |
| --- | --- | --- |
| `REGISTRATION_ENABLED` | The form, registration and status. Not a global off switch: the registration lookup runs whenever Cvent credentials are set (never with mock authentication), and reconciliation of recorded attempts continues while the credentials and state key are set | Cvent credentials, the state bucket and key |
| per-event `enabled` | Native registration for that event | Its Cvent event ID, an approved ticket and `questions` |
| `REGISTRATION_EDIT_ENABLED` | `GET`/`PUT /registrations/{registration_uid}…` (edit) | Native registration |
| `REGISTRATION_CANCEL_ENABLED` | `DELETE /registrations/{registration_uid}` | Native registration |
| `REGISTRATION_DISCOUNTS_ENABLED` | `POST /events/{event_uid}/registration-discount-check` and the `discount_code` of a submission | Native registration, and Cvent scopes the production app may lack (see Discount codes) |
| `COMPANY_CODES_ENABLED` | The company code routes, their use count and their publication to the index (see Company codes) | Native registration, the company codes bucket, `event/event-discounts:write` on the Cvent app, and members of the issuer team |
| `CVENT_WEBHOOK_TOKEN` | `/webhooks/cvent` and its consumer | The webhook stream; the webhook configured in Cvent |
| `INDEX_PUBLISHING_ENABLED` | Publishing to the LFX index and FGA | The `event_registration` FGA type (lfx-v2-helm#197) |
| `CONFIRMATION_EMAIL_ENABLED` | The LFX confirmation email | The email service and `CONFIRMATION_EMAIL_MY_EVENTS_URL` |

### Code layout

| Path | Holds |
| --- | --- |
| `design/` | The Goa API design: every endpoint, type and error. The source of `gen/`. |
| `gen/` | Generated server code and the OpenAPI specs (`gen/http/openapi3.yaml`). Do not edit. |
| `cmd/event-api/` | `main`, the HTTP server and handler stack, and the end-to-end privacy test. |
| `internal/service/` | Endpoint handlers: authentication, ownership, rate limits and error mapping. |
| `internal/registration/` | Form, create, contacts, edit, cancel, lookup, reconciliation and webhook handling. |
| `internal/attempts/` | The state store: attempts, reservations, claims, marks, quota pause and retention. |
| `internal/webhook/` | The Cvent webhook receiver, queue and consumer. |
| `internal/indexing/` | The index and FGA publisher. |
| `internal/companycodes/` | Company codes: the records, create and reveal, the use count and their publisher. |
| `internal/confirmation/` | The confirmation email: templates, sender and mailer. |
| `internal/infrastructure/` | Cvent client, configuration, JWT auth, NATS and the LFX profile reader. |
| `internal/container/` | Wiring of all of the above from the configuration. |
| `pkg/` | Logging, telemetry and constants. |
| `charts/lfx-v2-event-service/` | The Helm chart: deployment, route, Heimdall rules, KV bucket, stream, network policy. |
| `scripts/smoke/` | The smoke test of every endpoint. |
| `scripts/eventconfig/` | Prints an event's configuration entry from its Cvent event. |

## Frontend integration guide

This section is for the LFX Self Serve developers wiring the registration screens. The machine-readable contract is the OpenAPI spec in [`gen/http/openapi3.yaml`](gen/http/openapi3.yaml) (also `.json`); the [API reference](#api) below gives every rule in full.

### Basics

- **Base URL:** `https://lfx-api.<domain>`, for example `https://lfx-api.dev.v2.cluster.linuxfound.info` in dev.
- **Authentication:** send the signed-in person's LFX access token as `Authorization: Bearer <token>`. Heimdall validates it and forwards a JWT the service checks. The person always comes from the token: no endpoint takes a user ID. Impersonated sessions (support staff acting as someone) are refused with `403 impersonation_not_allowed` by registration, status, cancel, edit, the edit form and the registration lookup. The registration form (`GET /events/{event_uid}/registration-form`) does not refuse them, and its `contact` prefill carries the person's name, company, job title and work address from their LFX profile: treat that response as personal data too.
- **Format:** JSON request and response bodies; send `Content-Type: application/json`. Request bodies are limited to 1 MiB.
- **Caching:** every response of these endpoints is `Cache-Control: no-store`. Do not cache forms, statuses or registrations on the client either: they change, and some carry the confirmation number.
- **Errors** share one shape: `{"code": "<stable machine code>", "message": "<safe text>"}`, with extra fields for some codes: `reason` and `fallback_url` (`409 registration_unavailable`) and the attempt fields for `422 registration_rejected`. Branch on `code` (and `reason`), never on `message`. A `429` carries the delay only in the `Retry-After` header (seconds), not in the body.
- **Rate limits** are per person, per replica:
  - reading Cvent (form, the person's registration, edit form): 5 in a burst, then one every 6 seconds, shared by the three;
  - writing (register, edit, cancel): 3 in a burst, then one every 30 seconds, shared;
  - status: not limited.

  On `429`, wait `Retry-After` seconds. Avoid calling the form and the registration lookup on every render.
- **Sensitive values:** never log, store or send to analytics the answers, the contact details, or the `confirmation_number` (it admits the person at check-in).

### Types

```ts
type QuestionType = 'OpenEndedTextOneLine' | 'OpenEndedTextCommentBox' | 'SingleChoice' | 'MultiChoice';

interface RegistrationForm {
  event_uid: string;
  form_revision: string;          // opaque; send back unchanged
  tickets: FormTicket[];          // open tickets: free ones registered here, paid ones bought on Cvent
  questions: FormQuestion[];      // in Cvent's order
  contact?: ContactDetails;       // prefill from the LFX profile; absent when unavailable
}
interface FormTicket {
  registration_type_id: string;
  admission_item_id: string;
  name: string;
  fee: { amount_minor: number; currency: string };   // 0 for native; the price for cvent
  registration: "native" | "cvent";  // native: register with this form; cvent: buy on Cvent
  registration_url?: string;         // present for cvent: the Cvent page to send the person to
}
interface FormQuestion {
  id: string;
  text: string;
  type: QuestionType;
  choices: { id?: string; text: string }[];   // empty for text questions
  required: boolean;              // LFX's configuration, the only source of truth
  link?: string;                  // https page the question refers to (e.g. code of conduct)
  code?: string;                  // informational only
  tag?: string;                   // informational only
}
interface ContactDetails {
  first_name?: string; last_name?: string; company?: string; job_title?: string;
  address1?: string; address2?: string; city?: string;
  region_code?: string;           // US state code, only with country_code 'US'
  postal_code?: string;
  country_code?: string;          // ISO 3166-1 alpha-2
}
interface Answer { question_id: string; values: string[] }

type RegistrationState = 'started' | 'creating_in_cvent' | 'awaiting_confirmation' | 'confirmed'
  | 'rejected' | 'outcome_unknown' | 'failed_needs_attention' | 'cancelled';
type NextAction = 'none' | 'check_status' | 'submit_again' | 'retry_later' | 'use_fallback';

interface RegistrationStatus {
  registration_uid: string;
  event_uid?: string;             // on status, cancel and edit responses
  status: RegistrationState;
  error_code?: string;
  next_action: NextAction;
  fallback_url?: string;
  confirmation_number?: string;   // only when confirmed; never log it
}
interface AcceptedRegistration {
  status: 'Accepted';
  confirmation_number: string;    // never log it
  attendee_id: string;            // Cvent attendee ID, for the wallet pass
  attendee_name?: string; ticket_name?: string;
  event_name: string; start_date: string; end_date: string; timezone?: string;
  venue?: string; venue_city?: string; venue_address?: string;
  registration_uid?: string;      // the person's confirmed registration made here, to cancel or edit
  can_cancel?: boolean;           // with registration_uid: offer Cancel (DELETE /registrations/{uid})
}
interface RegistrationEditForm {
  registration_uid: string; event_uid: string; form_revision: string;
  questions: FormQuestion[];
  answers: Answer[];              // current answers that may be shown
  hidden_answers: string[];       // question IDs whose answers are never shown
}
interface ApiError {
  code: string; message: string;
  reason?: string; fallback_url?: string;
}
```

### 0. Find the event's `event_uid`

Every endpoint is keyed by `event_uid`, the LFX event ID. When the page knows the event only by its Cvent event, its Cvent register link or its slug, ask the service which event it serves, with exactly one of:

```http
GET /events/resolve?cvent_event_id=6b0e14bf-42c2-4621-a35c-9d0b3eeb8042
GET /events/resolve?link_code=5czt8h        (from https://register.linuxfoundation.org/d/5czt8h/...)
GET /events/resolve?slug=test-one-page-form-2027
Authorization: Bearer <token>
```

| Response | Do |
| --- | --- |
| `200 {"event_uid": "...", "cvent_event_id": "...", "details": {...}}` | Use `event_uid` for every other call. `cvent_event_id` is left out when the event has none, and `details` (below) until the service has read them. |
| `404 not_served`, with `cvent_event_id`, `registration_url` and `event_uid` | The event is in Cvent, taking registrations, but not served here: send the person to `registration_url` (left out when Cvent has none). `event_uid`, its LFX event ID, is there when the platform's event table maps the Cvent event, so the client can link to the event's LFX page; it is not a registration the service serves. |
| `404 not_found` | The service does not serve the event, and has no Cvent page to offer: send the person to the page they came from in Cvent, if any. |
| `400 invalid_request` | Not exactly one of the three, one given empty or twice, or one malformed. |
| `503 upstream_unavailable` | Only for a `link_code`, or a `cvent_event_id` not configured here, while Cvent cannot be read yet: retry later, or resolve another way. |

Only events configured here are served: a `200` always means one, with its LFX event ID. A Cvent event ID or link code not configured here is looked up in the Cvent account's event list, read at most every 15 minutes, so an event created in Cvent gets `not_served` within about a quarter of an hour of being launched. Only an `Active` event, the status Cvent takes registrations in, is `not_served`, and never one whose `Test Event` custom field is "Yes". A slug resolves only when it is configured, as an alias of the LFX event ID. A `not_served` event's `event_uid` comes from the platform's event table, read from Snowflake every 15 minutes, so a new event has one once the table has it; it is left out for an event the table marks a test event, or maps to two LFX events. The `link_code` is the code after `/d/` in the event's Cvent links, not Cvent's own event `code` (such as `24N4XTGWC62`).

`details`, on this answer, on the settings and on the event list, is what Cvent says about the event, read by the service about once a day and never on a request: `{"name", "start_date", "end_date", "timezone", "venue_name", "venue_city", "status"}`. A field Cvent does not give is left out, and the whole object is left out until the event has been read. When a later read fails, the details read before are kept.

To list a project's events, ask with its LFX v2 project UID:

```http
GET /events?project_uid=<project uid>
Authorization: Bearer <token>
```

It answers `200 {"events": [{"event_uid", "keys", "cvent_event_id", "details", "native_registration", "company_codes"}]}`, in `event_uid` order: the events configured with that `project_uid` and `enabled`. `keys` are the event's aliases, such as its slug, which are not listed on their own. `company_codes` says whether company codes are on in the service. A restricted event is listed only to a person allowed to register for it. A project with none gets an empty list; a missing or empty `project_uid` is `400 invalid_request`.

### 1. Event page: choose the call to action

First ask which registration features the event has. This reads only the service's configuration: it never calls Cvent and is not rate-limited, so call it on every event page:

```http
GET /events/{event_uid}/settings
Authorization: Bearer <token>
```

| Response | Do |
| --- | --- |
| `200 {"native_registration": true, ...}` | Offer registration in LFX (the form in step 2). |
| `200 {"native_registration": false, ...}` | Send the person to Cvent to register. |
| `200 {..., "registration_lookup": true}` | Ask whether the person is already registered (below). |
| `200 {..., "registration_lookup": false}` | Skip that call: it would only answer `404`. |
| `404 not_found` | The event is not configured here: send the person to Cvent, and make neither call. |

`native_registration: true` means the form may be requested, not that it will open: the form can still answer `409 registration_unavailable` from Cvent's current data (step 2).

When `registration_lookup` is true, ask whether the person is already registered:

```http
GET /events/{event_uid}/registration
Authorization: Bearer <token>
```

| Response | Show |
| --- | --- |
| `200` | "You're registered", with the ticket and event details and the wallet pass. Offer cancel when `can_cancel` is true, with its `registration_uid`, and edit when that feature is on and `registration_uid` is present. Without `registration_uid`, for example for a registration made on Cvent's site, send the person to Cvent to change it. |
| `404 not_found` | The "Register" button: in LFX when `native_registration` is true, otherwise to Cvent. |
| `403 impersonation_not_allowed` | The session acts as another user: show neither "registered" nor "Register". The settings describe the event, not the caller, so they still say the lookup is on. |
| `429` / `503` | Keep the page usable; retry later. Do not show "not registered". |

This read finds registrations made anywhere, including on Cvent's own site. For the person's confirmed registration made here, or made in Cvent and linked to them, it also returns its `registration_uid`, which edit, cancel and status need, and `can_cancel`, so a reload or another device can still offer them. Right after a submission, the submission response has it too. Without a `registration_uid`, offer no edit or cancel, and send the person to Cvent. A UID does not guarantee the registration can be changed here: a registration made on Cvent's site and linked by Cvent's webhooks also gets one and is published like the others, without saying where it was made. Offer edit and cancel, and on `409 edit_in_cvent` or `409 cancel_in_cvent` send the person to Cvent (`fallback_url` when present).

### 2. Registration form

```http
GET /events/{event_uid}/registration-form
Authorization: Bearer <token>
```

- **`404 not_found`**: the event does not offer native registration. Show the event's regular Cvent registration link, if the page has one.
- **`409 registration_unavailable`**: not registrable natively right now. `reason` is `event_closed`, `unsupported_question`, `form_config_mismatch` or `no_eligible_ticket`. If `fallback_url` is present, offer "Register on Cvent" with it; otherwise say registration is unavailable.
- **`200`**: render the form:
  - **Tickets.** Let the person pick one of `tickets` (often just one; preselect the first `native` one). Show the name and the fee: `amount_minor` is in ISO 4217 minor units of `currency`, as `Intl.NumberFormat` uses (divide by 100 for USD; JPY has none). At least one ticket is `native`.
    - A `native` ticket (fee 0) is registered for with this form.
    - A `cvent` ticket is paid and bought on Cvent: show its price and a "Continue on Cvent" link to `registration_url` instead of the form's Register button. Never submit it: it is refused with `409 registration_unavailable` (`reason: ticket_unavailable`). The price shown is from Cvent's fee data; Cvent's page shows the price charged.
  - **Questions.** Render in the order given, by `type`:

    | `type` | Control | Answer `values` |
    | --- | --- | --- |
    | `OpenEndedTextOneLine` | Single-line text input | `["text"]` |
    | `OpenEndedTextCommentBox` | Multi-line text area | `["text"]` |
    | `SingleChoice` | Radio buttons or a select | `["<choice text>"]`: the choice's `text`, not its `id` |
    | `MultiChoice` | Checkboxes | `["<choice text>", ...]`, distinct |

  - **Required.** Mark and enforce `required: true` questions client-side. Use only this flag; never infer requiredness from the text, `code` or `tag`.
  - **Consent.** A consent (code of conduct, photo release, communication opt-in) is a `MultiChoice` question with one choice, usually "I agree". Render it as a checkbox; when required, the person must tick it. Show `link` next to it.
  - **Links.** When a question has `link`, show it (open in a new tab).
  - **Contact details.** Render the `contact` fields as an editable "Your details" section, prefilled from the LFX profile, and let the person confirm or change them. `first_name` and `last_name` are required. Limits: first name 30, last name 50, company and job title 100, address lines and city 40, postal code 25 characters; no line breaks. Offer a country list (send ISO codes) and, for the United States, a state list (send the two-letter code as `region_code`). When `contact` is absent, show empty fields.
  - **Keep `form_revision`** to send back with the submission.
  - Do not reproduce Cvent conditional logic or reorder questions: the API does not expose them.

### 3. Submit

Generate an **idempotency key** (a UUID) when the person presses "Register", and reuse it for every retry of that same submission, such as after a network error or a `503`. Generate a new one when the person changes the submission or starts a new attempt after a rejection, following `next_action` in step 4: reusing the key would only replay the rejected attempt.

```http
POST /events/{event_uid}/registrations
Authorization: Bearer <token>
Idempotency-Key: <a UUID the client generates per submission>
Content-Type: application/json

{
  "registration_type_id": "<tickets[i].registration_type_id>",
  "admission_item_id": "<tickets[i].admission_item_id>",
  "form_revision": "<form_revision from the form>",
  "answers": [
    { "question_id": "9b1f…", "values": ["Software"] },
    { "question_id": "c2d4…", "values": ["Cloud", "Security"] },
    { "question_id": "e7a0…", "values": ["I agree"] }
  ],
  "contact": {
    "first_name": "Jane", "last_name": "Doe", "company": "Example Org", "job_title": "Engineer",
    "address1": "1 Example Street", "city": "Austin", "region_code": "TX", "postal_code": "73301", "country_code": "US"
  },
  "attribution": { "utm_source": "newsletter", "utm_campaign": "summit" }
}
```

- `answers` may omit optional questions; send `[]` when there are none.
- `contact` is what the person confirmed. Leave out fields they cleared. Without `contact`, the LFX profile is used.
- `attribution` is optional: pass the page's `utm_*` parameters, `ref` and ad click IDs; anything else is dropped.
- Disable the button while the request is in flight.

Responses:

| Response | Meaning | Do |
| --- | --- | --- |
| `200`, `status: confirmed` | Registered. Carries `confirmation_number`. | Show the confirmation (step 5) at once, without a status read. Store `registration_uid`. |
| `202` | Recorded; Cvent's outcome is being established. | Store `registration_uid`; show "Confirming your registration…" and poll (step 4). |
| `422 registration_rejected` | Nothing was created. Body has `registration_uid`, `error_code`, `next_action`. | Act on `next_action` (step 4). |
| `400 invalid_request` | The submission does not fit the form; the message names at most a question ID or contact field. | Show the error on that field; let them fix and submit with a **new** key. |
| `403 forbidden` | The ticket is not offered to this person, or their token has no email. | Show that they cannot register for this ticket here. |
| `404 not_found` | The event does not offer native registration (anymore). | As in step 2. |
| `409 form_changed` | The event's form changed since it was loaded. | Reload the form, keep what the person typed where the question still exists, submit with a new key. |
| `409 registration_unavailable` | `reason` adds `ticket_unavailable` to step 2's reasons. | As in step 2; offer `fallback_url`. |
| `409 idempotency_conflict` | The key was used for a different submission. | Submit with a new key. |
| `429 rate_limited` | Too many submissions. | Wait `Retry-After` seconds. |
| `503 upstream_unavailable` | Cvent or the state store is unavailable. | Retry with the **same** key; it returns the attempt if one was recorded. |

A person has one live registration attempt per event: submitting again while one is pending or confirmed returns that same attempt.

### Register someone else

```http
POST /events/{event_uid}/registrations/on-behalf
Authorization: Bearer <the registrar's token>
Idempotency-Key: <a UUID the client generates per submission>
Content-Type: application/json

{
  "attendee_email": "jane.doe@example.com",
  "registration_type_id": "<tickets[i].registration_type_id>",
  "admission_item_id": "<tickets[i].admission_item_id>",
  "form_revision": "<form_revision from the form>",
  "answers": [{ "question_id": "e7a0…", "values": ["I agree"] }],
  "contact": { "first_name": "Jane", "last_name": "Doe", "company": "Example Org" }
}
```

As Cvent's "Someone Else" does: the caller enters the attendee's details and answers the form, consents included, for them. `discount_code` and `attribution` are as on [Submit](#3-submit), and the same rules on tickets apply.

- The form is read with `GET /events/{event_uid}/registration-form`. Its `contact` is the **caller's** own: never prefill or send it.
- The attendee is the account holding `attendee_email` as its verified primary or a linked address. No account is created for an address that has none.
- The registration is the attendee's: it is in their My Events, they get the confirmation email, and only they can read, edit or cancel it. The caller gets a notice by email, without the confirmation number (see Confirmation email).
- A contact the attendee already has in Cvent is not changed, except to fill a missing first or last name.
- The response never has a `confirmation_number`. The caller may poll `GET /registrations/{registration_uid}/status` with the returned UID; it has no confirmation number for them either, and answers `404` once the registration is cancelled.

| Response | Meaning |
| --- | --- |
| `200` / `202` | Registered, or recorded and being confirmed: poll as in step 4. |
| `400 invalid_request` | As on submit, or `attendee_email` is the caller's own. |
| `404 attendee_not_found` | No LFX account holds the email. |
| `409 already_registered` | The attendee is registered, or has a registration in progress under another key, the caller's own included. Nothing more is said: retry a lost response with the **same** key. |
| `409 registration_unavailable` | The attendee cannot be registered here; offer `fallback_url` when present. |
| `422 registration_rejected` | A passing failure; submit again with a new key. |
| `429 rate_limited` | 5 requests in a burst, then one every 30 seconds, per caller and replica, replays included. |
| `503 upstream_unavailable` | Cvent, the auth service or the state store is unavailable; retry with the **same** key. |

`403`, `404 not_found`, `409 form_changed` and `409 idempotency_conflict` are as on submit. Only the principals in `REGISTRATION_ON_BEHALF_ALLOWED_PRINCIPALS` may call it; anyone else gets `403 not_allowed` before any account is looked up, and an unset or empty list refuses everyone. LFX also decides in its UI whom it offers it to. A role check replaces the list later ([#90](https://github.com/linuxfoundation/lfx-v2-event-service/issues/90)). The status of an attempt already made stays readable by whoever made it, listed or not.

### 4. Follow the outcome

```http
GET /registrations/{registration_uid}/status
Authorization: Bearer <token>
```

Status is cheap (it reads only the service's own records, never Cvent) and is not rate-limited. A suggested schedule: every 2 seconds for the first 30 seconds, every 10 seconds up to 5 minutes, then stop and tell the person their registration is being confirmed and will appear in My Events. In the sandbox a registration was confirmed within 30 seconds.

Drive the UI from `next_action`, and use `status` and `error_code` only for wording:

| `next_action` | When | Show |
| --- | --- | --- |
| `none` | `confirmed` (no cancellation pending) or `cancelled` | Confirmed: "You're registered", with the `confirmation_number`. Cancelled: "Registration cancelled", and allow registering again. |
| `check_status` | `started`, `creating_in_cvent`, `awaiting_confirmation`, `outcome_unknown`, `failed_needs_attention` | "Confirming your registration…" Keep polling as above. Never tell the person they are not registered, and never submit again. |
| `check_status` | `confirmed` while a cancellation sent to Cvent is not yet shown there | "Cancelling…" Keep polling until `status` is `cancelled`; do not show the registration as confirmed or offer to register again. |
| `submit_again` | `rejected`; nothing was created | "Something went wrong, please try again" and let them submit with a new key. |
| `retry_later` | `rejected` with `contact_outcome_unknown` | "We're still setting up your registration details. Please try again later." Do not resubmit right away. |
| `use_fallback` | `rejected` with `already_registered`, `profile_incomplete`, `contact_incomplete`, `contact_unlinked`, `reregistration_refused` or `cvent_access_denied` | Show the reason and a "Register on Cvent" link to `fallback_url` when present. `already_registered`: Cvent already has a registration for their email. `contact_unlinked`: Cvent holds their email on a contact not linked to their LFX account; register on Cvent. `profile_incomplete`: their name is missing; ask them to complete their LFX profile, or use Cvent. `cvent_access_denied`: registration here is not working right now; register on Cvent. |

`403 forbidden` on status means the registration is someone else's and the caller did not make it; `404 not_found` that it is unknown or registration is off.

### 5. Confirmation, My Events and the wallet pass

- Show the `confirmation_number` from the status (only present when `confirmed`) or from `GET /events/{event_uid}/registration`. Display it; do not log it, put it in URLs or send it to analytics.
- My Events lists the person's registrations made in LFX from the index (`event_registration` documents, see step 1). For one event's details and the wallet pass, use `GET /events/{event_uid}/registration` (step 1): it returns the ticket, event dates (ISO 8601, with `timezone` when Cvent has one), venue and `attendee_id`, and also finds registrations made on Cvent's own site.
- The LFX confirmation email is sent by this service once it is switched on; the UI sends none. Cvent sends no confirmation email for registrations made here.

### 6. Edit answers

Available when editing is switched on, for registrations made in LFX that are confirmed.

```http
GET /registrations/{registration_uid}/form
Authorization: Bearer <token>
```

Render as in step 2, with the current `answers` filled in, except that `required` is checked only for questions the person changes: a required question cannot be cleared, but one left untouched (including a hidden one shown blank) keeps its saved answer and must not block saving. Questions listed in `hidden_answers` (sensitive ones, such as accessibility, diversity or allergy) have an answer that is never shown: render them blank, with a hint such as "Your previous answer is kept unless you enter a new one". The ticket and contact details cannot be changed here.

```http
PUT /registrations/{registration_uid}
Authorization: Bearer <token>
Content-Type: application/json

{ "form_revision": "<from the edit form>", "answers": [ { "question_id": "c2d4…", "values": ["Cloud"] } ] }
```

- Send only the questions the person changed. A question left out keeps its answer; `"values": []` clears it (a required question cannot be cleared). Cvent may refuse to clear some questions (LF's account refuses one on its test event): the whole edit is then refused with `409 edit_in_cvent`, and nothing is changed.
- `200` (`status: confirmed`): saved and shown by Cvent.
- `503 edit_unconfirmed`: Cvent did not show the change in time; it may still apply. Sending the same edit again is safe.
- `409 form_changed`: reload the edit form. `409 edit_in_progress`: another edit or a cancellation is in flight; try again shortly. `409 not_editable`: no longer editable (cancelled, or being cancelled). `409 edit_in_cvent`: change it on Cvent (`fallback_url` when present), for example a registration made on Cvent's site.
- Errors otherwise as in [Editing a registration's answers](#editing-a-registrations-answers).

### 7. Cancel

Available when cancellation is switched on. Ask the person to confirm first.

```http
DELETE /registrations/{registration_uid}
Authorization: Bearer <token>
```

| Response | Show |
| --- | --- |
| `200`, `status: cancelled` | "Registration cancelled". They may register again. |
| `202`, `status: confirmed`, `check_status` | "Cancelling…" Cvent accepted it but did not show it within the request. Poll status until `cancelled`. |
| `409 cancel_in_cvent` | Cancel on Cvent (`fallback_url` when present): made on Cvent, charged, or refused by Cvent. |
| `409 not_cancellable` | Only confirmed registrations can be cancelled. |
| `409 edit_in_progress` | An edit is in flight; try again shortly. |
| `503 cancellation_unconfirmed` / `upstream_unavailable` | Nothing was sent; try again later. |

Cvent sends whatever cancellation email the event is set up to send.

### Checklist

- [ ] Every call sends the person's token; no user IDs in requests.
- [ ] The event page starts from `GET /events/{event_uid}/settings`; the lookup and the form are called only when it says they are on.
- [ ] One idempotency key per submission, reused on retries, new after a change or a rejection.
- [ ] Branch on `code`, `reason` and `next_action`; never on `message`.
- [ ] `required` comes only from the form; consents rendered as checkboxes with their `link`.
- [ ] Choice answers sent as the choice `text`.
- [ ] `202` and `check_status` show "confirming" and poll status; never "failed".
- [ ] `fallback_url` offered whenever present.
- [ ] `Retry-After` honored on `429`.
- [ ] No answers, contact details or confirmation numbers in logs, analytics, URLs or local storage.
- [ ] Hidden answers shown blank on the edit form.

## Development

```bash
make setup       # Go dependencies
make setup-dev   # development tools (golangci-lint)
make apigen      # regenerate gen/ after changing design/ (commit gen/)
make lint        # golangci-lint
make test        # go test ./...
make build       # bin/lfx-v2-event-service
```

Run the tests with `go test -race ./...` before a PR. To run the service locally, start NATS with JetStream (`nats-server -js`), create the state bucket, and set the variables in [Configuration](#configuration); see [Registration attempt state](#registration-attempt-state). For a full local run against a Cvent sandbox with fake JWKS, profile, email and indexer services, use `go run ./scripts/smoke -local` (see [Smoke test](#smoke-test)). Never use real attendee data locally.

## Configuration

The service reads its configuration from environment variables; the Helm chart sets them from `values.yaml`. The service exits at startup if the configuration is invalid.

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT`, `HOST`, `DEBUG` | `8080`, `0.0.0.0`, `false` | HTTP listener and debug logging. |
| `JWKS_URL`, `JWT_AUDIENCE`, `JWT_ISSUER` | Heimdall defaults | Validation of the Heimdall-issued JWT. |
| `JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL`, `JWT_AUTH_DISABLED_MOCK_LOCAL_EMAIL` | unset | Local development only: skip JWT validation and authenticate every request as this principal. Rejected while native registration is enabled. |
| `NATS_URL`, `NATS_TIMEOUT`, `NATS_MAX_RECONNECT`, `NATS_RECONNECT_WAIT` | `nats://nats:4222`, `10s`, `-1` (unlimited), `2s` | NATS connection. `/readyz` fails while NATS is unavailable; if reconnection gives up, the service exits so Kubernetes restarts it. |
| `CVENT_BASE_URL`, `CVENT_TIMEOUT` | unset, `10s` | Regional Cvent API base (https, including `/ea`, for example `https://api-platform.cvent.com/ea`) of LF's account and per-request timeout. |
| `CVENT_REQUESTS_PER_SECOND` | `5` | Pace of Cvent calls per replica. Cvent's limit is account-wide and shared by every replica and integration; size this against LF's tier. |
| `CVENT_BACKGROUND_REQUESTS_PER_SECOND` | `1` | Pace of each replica's background Cvent reads (reconciliation, contact checks), separate from the calls of people registering. |
| `CVENT_CLIENT_ID`, `CVENT_CLIENT_SECRET` | unset | Cvent OAuth client credentials. Provide them from a Kubernetes secret managed by ExternalSecrets, never as plain values. |
| `REGISTRATION_ENABLED` | `false` | Global switch for native registration. When `true`, the Cvent settings above are required. |
| `EVENT_REGISTRATION_CONFIG` | `{}` | Per-event settings as JSON, keyed by LFX event UID; see `eventRegistration` in the chart's `values.yaml`. |
| `REGISTRATION_ALLOWED_PRINCIPALS` | unset | Principals (LFID usernames), separated by commas, who may register for an event configured with `restricted: true`; unset admits no one to such an event. It names people: provide it from a secret (the chart refuses a plain value). It is never logged. |
| `REGISTRATION_ON_BEHALF_ALLOWED_PRINCIPALS` | unset | Principals (LFID usernames) who may [register someone else](#register-someone-else), in the same form; unset allows no one. The chart takes it from `registrationOnBehalf.allowedPrincipals`, a secret reference only. It is never logged. |
| `REGISTRATION_STATE_BUCKET` | `event-registrations` | NATS KV bucket of registration attempt state, provisioned by the chart. The service does not start without it while registration is enabled. |
| `REGISTRATION_STATE_KEY` | unset | 32 random bytes, base64 encoded, protecting identity in that state. Required when registration is enabled; provide it from a secret. Changing it makes existing state unreadable. |
| `CVENT_WEBHOOK_TOKEN` | unset | The token configured for the Cvent webhook, sent by Cvent in the `Authorization` header: 32 to 150 printable ASCII characters without spaces. Unset turns the webhook endpoints off. Provide it from a secret. |
| `CVENT_WEBHOOK_STREAM` | `event-cvent-webhooks` | JetStream stream webhook work is queued in, provisioned by the chart. The service does not start without it while the token is set. |
| `SNOWFLAKE_ACCOUNT`, `SNOWFLAKE_USER`, `SNOWFLAKE_ROLE`, `SNOWFLAKE_WAREHOUSE`, `SNOWFLAKE_PRIVATE_KEY` | unset | The read-only Snowflake user the platform's LFX to Cvent event mapping is read with ([Event map](#event-map)). Set all five or none; unset turns the map off, and so does an invalid setting, with a warning at startup that names the setting, never its value: the map is optional, so it never stops the service. The account may be given as its identifier, host or URL. The private key is an unencrypted RSA key: PEM, as is, on one line with a literal `\n` for each line break, or base64 encoded, or the base64 DER of the key: provide it from a secret (the chart refuses a plain value). It is never logged. |
| `WEBSITE_EVENTS_URL` | the events website's list | https URL of the list [public pages take slugs, images and descriptions from](#events-website-slug-and-images). Set and empty turns it off. |
| `WEBSITE_DESCRIPTIONS_ENABLED` | `true` | `false` keeps Cvent's description on public pages instead of the events website's. |
| `WEBSITE_EVENT_LOGOS_ENABLED` | `true` | Adds the website's white event logo (`logo_url`) to public pages. `false` leaves it out. |
| `INDEX_PUBLISHING_ENABLED` | `false` | Publishes registrations to the LFX index and FGA (see Index and FGA publication). Needs the state bucket, the platform's OpenFGA model with `event_registration`, and an indexer that answers `lfx.indexer.index.<type>`. |
| `REGISTRATION_FORM_REUSE` | `5m` | How long an event's form read from Cvent is reused by every replica's form opens and submissions (Go duration, `0` to `1h`), kept in the state bucket. `0` reads Cvent on every form open and submission. A Cvent refusal of an attendee write drops the kept read, so the next one reads Cvent. |
| `REGISTRATION_DISCOUNTS_ENABLED` | `false` | Turns on discount codes (see Discount codes). Needs native registration and the Cvent scopes listed there; at startup the service warns, naming scopes only, when the Cvent app does not show them. |
| `COMPANY_CODES_ENABLED` | `false` | Turns on company codes (see Company codes). Needs native registration and the Cvent scopes listed there. |
| `COMPANY_CODES_BUCKET` | `event-company-codes` | NATS KV bucket of company code records. It must exist and have no TTL. |
| `COMPANY_CODES_REGISTER_BASE_URL` | the site of `CONFIRMATION_EMAIL_MY_EVENTS_URL` | https site the shared-code email links to. |
| `REGISTRATION_CANCEL_ENABLED` | `false` | Turns on `DELETE /registrations/{registration_uid}` (see Cancelling a registration). Needs native registration; Cvent sends whatever cancellation email the event is set up to send. |
| `REGISTRATION_EDIT_ENABLED` | `false` | Turns on `GET /registrations/{registration_uid}/form` and `PUT /registrations/{registration_uid}` (see Editing a registration's answers). Needs native registration; Cvent sends whatever email the event is set up to send for a change. |
| `CONFIRMATION_EMAIL_ENABLED` | `false` | Sends the LFX confirmation email of each registration made here once Cvent confirms it (see Confirmation email). Needs the state bucket, Cvent, and the email service on `lfx.email-service.send_email`. Production needs it, since Cvent sends none. |
| `CONFIRMATION_EMAIL_FROM` | (email service default) | Sender address, bare (`events@lfx.linuxfoundation.org`). Empty uses the email service's default, `noreply@lfx.linuxfoundation.org`; its domain must be one the email service allows. |
| `CONFIRMATION_EMAIL_FROM_NAME` | (email service default) | Sender display name. Empty uses the email service's default, `LFX Self Serve`. |
| `CONFIRMATION_EMAIL_REPLY_TO` | (none) | Reply-To address, bare. |
| `CONFIRMATION_EMAIL_MY_EVENTS_URL` | (none) | https link to the person's registrations, shown in the email. Required when the email is on. |

An event can be registered for natively only when `REGISTRATION_ENABLED` is `true` and the event is configured with `enabled: true`, its Cvent event ID and at least one approved ticket. Each ticket declares its `eligibility`: `public` tickets may be offered to any signed-in user, and `entitled` tickets are never offered until an approved entitlement verifier exists. Approving a ticket does not make it free. When the form opens and again at submission, the service reads Cvent and offers a public ticket only when all of the following hold:

- the event status is `Active`;
- the registration type is open and has a registration path;
- every active fee on the admission item that applies to the registration type is exactly zero in one currency. A fee that lists registration types (Cvent's `registrationTypes`) applies only to those; one that lists none applies to every type. A fee whose list cannot be read fails the read.

A public ticket that passes the first two checks but is paid is listed on the form as a `cvent` ticket, bought on Cvent, when there is a page to send the person to: the ticket's own `registration_url`, or else the event's `fallback_url`. Its price is shown only when certain: the fees that name the registration type are taken over those for every type (on LF's events a type's own fee sits beside a $0 default), and every active fee taken must have the same positive amount, in whole ISO 4217 minor units of one currency the service knows the minor unit of (AUD, BRL, CAD, CHF, CNY, CZK, DKK, EUR, GBP, HKD, ILS, INR, JPY, KRW, MXN, NOK, NZD, PLN, SEK, SGD, USD, ZAR). Otherwise the ticket is left out. A paid ticket is never registered for here, and an event whose only open tickets are paid has no form: the person is sent to Cvent.

A missing or ambiguous fee is never taken for zero. The supported question types are one-line text, comment box (multi-line text), single choice and multi choice; an event with any other type, such as a file upload or matrix, offers no native path. A `fallback_url` is offered only when configured.

To write an event's entry, run `go run ./scripts/eventconfig -cvent-event <Cvent event ID> -event <LFX event ID>`. It reads the event from LF's Cvent account (`-account sandbox` for the sandbox), with credentials from `bin/.vars` (`LF_CVENT_HOST`, `LF_CVENT_CLIENT_ID` and `LF_CVENT_CLIENT_SECRET`, or the same names without `LF_`), which it never prints. It only reads: about 6 Cvent calls (a token and 5 reads) plus one per question, and more for a list longer than a page. It prints a YAML entry indented to paste under `eventRegistration.events` in the environment's values:

- the tickets the form would offer now, judged by the rules above; every other ticket is a comment with its IDs and the reason, such as its price;
- every question as a comment with its ID, text and type, to copy into `required` (consents included) or `reusable`. None is required for you: Cvent's API does not say which are;
- a warning when the whole event cannot be offered, such as when it is not `Active` or has an unsupported question;
- `enabled: false`, to set once the entry is reviewed, and a commented `fallback_url`.

Events are keyed by LFX event ID. While clients still send an event's slug, the slug can stay as a second key: give that entry `alias_of: <LFX event ID>`, with the same `cvent_event_id`. The alias serves requests under its own key as before, but its Cvent event belongs to the event it names, so registrations made on Cvent are linked to that event (below). Without `alias_of`, two keys with one Cvent event are two events, and neither gets Cvent registrations linked. An alias must name another configured event that is not itself an alias. Native registrations made through the alias stay recorded under its key, so once clients send the ID, set the alias to `enabled: false` rather than removing it: removing it stops their reconciliation and keeps their records 400 days instead of 90 days after the event ends. Remove it only after those records are purged. An access or erasure request for such an event covers both keys (below).

`project_uid` is optional: the LFX v2 project UID the event belongs to, for `GET /events`. It must not be empty or have surrounding spaces. An alias takes the project of the event it names, so it omits `project_uid` or repeats the same value. An image without this setting refuses to start with it, so add it to a deployment only once the deployment runs an image that has it.

An event can be limited to named people, as for a dry run on a test event or a soft launch, with `restricted: true`: only the principals in `REGISTRATION_ALLOWED_PRINCIPALS` may then open its form, register, or read their registration for it (`GET /events/{event_uid}/registration`). Everyone else gets `409 registration_unavailable` with reason `no_eligible_ticket` from the form and a new submission, the answer an event without an eligible ticket gives but without the event's `fallback_url`, since its Cvent page is not for everyone either, and `404 not_found` from the registration read; all before Cvent is read, so they spend none of the account's quota. A submission's replay is still answered from the state. The restriction holds for every key configured with it, whether or not that key is enabled or native registration is on, since the registration read serves disabled keys too. Principals are compared exactly, and a space, control or format character anywhere in the list is a configuration error; a restricted event served while the list is empty admits no one, and is logged as a warning at startup. `GET /events` leaves a restricted event out for a principal not on the list. The settings endpoint and resolve still answer as for any served event, since they say nothing about the caller. The status, edit and cancellation endpoints are not limited: they act only on an attempt the caller already owns. Every key of one Cvent event, alias or not, must have the same `restricted` setting, so no key is a way around it.

## API

`GET /events/{slug}/public` needs no signed-in user and returns an open event's public content (name, dates, venue, description, lowest price and public host), read from Cvent in the background. It answers for the events this service serves and for [every other open public event](#public-page-for-every-event) of the Cvent account. See [API contracts](docs/api-contracts.md).

`GET /events/{event_uid}/registration-form` returns the event's live form to any signed-in user (Heimdall JWT): the public tickets that pass the checks above, with their fee in integer minor units and where each is registered for (`registration`: `native`, or `cvent` with its `registration_url`), and the questions the form asks (all the event's, or those its `questions.shown` configuration lists, below), in the order Cvent returns them. Optional values such as a question's `tag` or `code`, or a choice's `id`, are included only when Cvent supplies them. Each question's `required` flag comes from the event's required-question configuration (below), never from Cvent's tags or wording. Applicability and display order are not exposed by Cvent's API and are not inferred, so the form does not reproduce Cvent's conditional rules. The event's latest form read from Cvent, made by any replica for a form open or a submission, is reused for `REGISTRATION_FORM_REUSE` (5 minutes by default) after it began, kept in the state bucket (`form-reads.<cvent event id>`: the event, registration types, admission items, fees, questions and choices as Cvent returned them, compressed, naming no person). A form open within that window costs no Cvent call; after it, the next open or submission reads Cvent again and keeps the new read. Concurrent opens that find no recent read share the one read in flight. A kept read that cannot be loaded or decoded, or one too large to keep (over about 45 KiB compressed, whose record would not fit the bucket's 64 KiB values), is read from Cvent instead, so the cache never stops a form or a registration. Because each read spends the account-wide Cvent budget, each principal may open forms 5 times in a burst, then once every 6 seconds, per replica.

The form also carries `contact`: the signed-in person's first and last name, company, job title, work address lines 1 and 2, city, `region_code` (a US state code) and `country_code` (ISO 3166-1 alpha-2), read from their LFX profile through the platform auth service (`lfx.auth-service.user_metadata.read`). A value longer than Cvent accepts, a value holding a control character, or a country or state that does not map to a code, is left out, so the prefill is valid as shown; empty fields are left out. The profile's address lines after the first are joined, with ", ", into `address2`. The profile is read alongside the Cvent form, and a ready form waits at most 1 second more for it, so a slow auth service never holds the form. Debug payload logging leaves `contact` out. When the profile cannot be read, or holds none of these details, the form is returned without `contact` rather than failing, and the person types their details. The person confirms or edits these and sends them back as `contact` on submit. They are personal data, so they are not part of `form_revision`, which describes the event's form for everyone.

`form_revision` is an opaque digest of the questions the form asks and their choices, of which questions the configuration requires, and of the configured question links, so a change to any of them asks the client to reload. At submission the service checks them against the event's latest form read, reused within `REGISTRATION_FORM_REUSE` as for a form open, so usually the very read the form was opened from, and otherwise read from Cvent again; it refuses a different revision with `form_changed` before writing to Cvent, then checks each answer against the current question: one value for text and single-choice questions, distinct values for multi-choice questions, and choice answers given as the choice text. A question the configuration requires and the submission leaves unanswered is refused with `400 invalid_request` naming its question ID, before anything is recorded or written to Cvent; other questions may be left unanswered.

Cvent's API does not say which questions are required, so each enabled event must carry a `questions` configuration (`{}` for none). The `lf-standard` template names the custom questions LF-run events require: `industry`, `job_function`, `areas_of_interest` and `shirt_size`, all choice questions. Cvent question IDs differ between events, so the event maps each slot to its own question ID in `slots`, may opt slots out with `not_required`, and lists its other required question IDs in `required`; questions are named by ID, never by label. `links` maps a question ID to an `https` page the question refers to, such as the event's code of conduct; the form returns it as the question's `link`, since Cvent's API drops links from question text, and it is part of `form_revision`. A link, like `fallback_url`, must be an absolute `https` URL without credentials, of printable ASCII only, naming a host of ASCII letters, digits, dots and hyphens (an internationalized host in punycode, never percent-encoded) or an IP address, so it cannot look like one address and open another. A link to a question no longer on the form makes the event unavailable like a required one. The configuration is refused if any object in it gives the same key twice, compared ignoring case, since Go's JSON decoder matches field names ignoring case and would keep the last.

Consent (#53) is collected only through questions, and is checked like any other: an event's code of conduct, photo release or communication opt-in is a Cvent **Consent Question**, which the API lists as a `MultiChoice` question whose only choice is the agreement ("I agree"). Cvent refuses any other value, but it does **not** enforce a consent its editor marks required when a registration comes through the API, so every consent a person must give is listed in the event's `required`, and the service refuses a submission without it. An optional opt-in is left out of `required`. Cvent's Terms and Conditions and Attendee List Opt In elements are not visible through the API and are not enforced for API registrations, so an event registering through LFX must not rely on them: put each consent in a Consent Question instead. Checked in the sandbox, Dec 8, 2026.

Cvent's API lists every question of an event: the registration form's, the cancellation form's, other registration types' and leftover ones alike. It has no field that says which form, registration type, registration path or page a question belongs to (`GET /event-questions` returns only its text, code, tag, type, internal note and, for some, a session or admission item; checked against Cvent's published OpenAPI document, Dec 23, 2026). So an event lists the questions Cvent's registration form asks in `questions.shown`, by question ID: open that form on Cvent, and list what it asks. The form, the edit form, the answers accepted at submission and on edit, and `form_revision` then cover those questions only, in Cvent's order, whatever the order of the list. Leave out a question the contact details already answer. For a country or postal code question on Cvent's form, map it in `questions.from_contact` to `country_code` or `postal_code`: it is not asked, and the service sends the answer when registering, from the submitted `contact` (else the LFX profile), the country by name. A choice question with no choice for that country is left unanswered. Every required and linked question must be listed, or the configuration is refused; `[]` asks no question. There is one list per event, not one per registration type, since the form is read before the person picks a ticket: list what the natively registered ticket's Cvent form asks. An event without `shown` asks every question, and is logged as a warning at startup. `scripts/eventconfig` prints the event's question IDs to choose from.

```yaml
questions:
  shown: [<Cvent question ID>, <Cvent question ID>]
  required: [<Cvent question ID>]
  from_contact:
    <Cvent question ID>: country_code
    <Cvent question ID>: postal_code
```

Contact details are not questions: they come from the form's `contact` block (below). If a configured question (shown, required or linked) is no longer among the event's Cvent questions, or a slot's question is no longer a choice question, the event is not offered (`registration_unavailable`, reason `form_config_mismatch`) until the configuration is brought back in line. Only the Attendee registration type is configured for the pilot, so Cvent's conditional branches (such as an access code for Media) do not apply.

Errors have a stable `code` and a safe `message`:

| Status | `code` | Client action |
| --- | --- | --- |
| 401 | `unauthorized` | Sign in. |
| 404 | `not_found` | The event does not offer native registration (switched off, not configured or not enabled). |
| 409 | `registration_unavailable` | Not registrable natively right now; `reason` is `event_closed`, `unsupported_question`, `form_config_mismatch` or `no_eligible_ticket`. Offer `fallback_url` if present. |
| 429 | `rate_limited` | Wait for the `Retry-After` seconds, then retry. |
| 503 | `upstream_unavailable` | Cvent could not be read completely; retry. No stale or partial form is served. |

`POST /events/{event_uid}/registrations` registers the signed-in user. The body carries the chosen `registration_type_id` and `admission_item_id`, the `form_revision`, the `answers` and optional `attribution`; the caller sends a new `Idempotency-Key` header per submission. Identity comes from the token only: the person's email finds their Cvent contacts and their LFID is the contact's `sourceId`. The service:

1. returns the attempt already recorded for the `Idempotency-Key`, without reading or writing Cvent;
2. checks the submission against the form read, as above, and records the attempt, or returns the attempt that already holds the person's reservation for the event;
3. looks up every Cvent contact with the email or with the LFID as `sourceId` (so a contact created before an email change is found), in one request (`email eq … or sourceId eq …`). The last look before a contact is created, under the contact lock, lists by email and by LFID in two requests, so a contact under an older email is found even if Cvent ignored part of the combined filter. If any has a registration for the event that is not cancelled, the attempt is rejected with `already_registered`: a registration found by email alone is neither linked to the person nor duplicated. Deleted contacts, which Cvent still lists, are ignored. The contact whose `sourceId` is the LFID is used; a contact matched by email alone is never reused, so one with the LFID is created. A Cvent account that holds one contact per email, as LF's does, refuses that create while a contact matched by email alone exists: the attempt is then rejected with `contact_unlinked` and nothing is created. A new contact gets the contact details the person submitted as `contact`: first and last name are required, a value longer than Cvent accepts (first name 30, last name 50, company and job title 100, address lines and city 40, postal code 25), a control character (such as a line break), an unknown `country_code`, or a `region_code` that is not a US state code with `country_code` `US` gets `400 invalid_request` naming the field, before anything is recorded or sent to Cvent. A field the person left empty is left out, never filled back from the profile. Without `contact`, as before, the new contact gets the person's name, company, job title and work address from their LFX profile, read from the platform auth service (`lfx.auth-service.user_metadata.read` over NATS) just before it is created. When the person submitted `contact` and already has a contact with the LFID, each submitted detail that differs from their LFX profile (what the form prefills) is written to that contact before the registration, with a `PATCH` that changes only those fields ([#47](https://github.com/linuxfoundation/lfx-v2-event-service/issues/47)). A changed value the contact already holds in Cvent is left out, compared without surrounding spaces and, for region and country codes, in any case; an address Cvent holds exactly as submitted is not written. So a detail missing from the profile, which the person types again at each registration, is written once, and a registration with nothing new to write makes no `PATCH`. Cvent's values come with the contact lookup and are held for the request only, never stored or logged. A value left as prefilled never overwrites Cvent's, and a cleared field is not cleared in Cvent. The work address is one unit: if any part of it changed, it is written whole as submitted, its blank fields cleared, because Cvent would merge a partial address into one the person may never have seen. A contact missing a first or last name gets the submitted one; a name it has is changed only if the person changed it. Without `contact`, or when the profile cannot be read, a named contact is reused as it is; a contact found after this attempt's own create is not updated. A failed update of a named contact never stops its registration: if Cvent refuses the details, the changed names alone are written; any other failure is logged (`existing contact not updated`, with the field names, never the values) and the registration goes on. Cvent refuses to register a contact without a first and last name, so a new contact needs the profile's given and family name within Cvent's limits (first name 30, last name 50); without them the attempt is rejected with `profile_incomplete` before anything is written to Cvent. Other missing profile fields, and other values longer than Cvent's field allows (company and title 100, address lines and city 40, postal code 25), are left out, never truncated, and do not block the registration; if Cvent refuses the contact's values (`400` or `422`, so nothing was created), it is created once more, under the same lock, with email, LFID and name only. This applies to submitted details too: a company, title or address Cvent refuses despite the checks above does not stop the person registering, and is not kept. An existing contact with the LFID but without a first or last name is completed with the names the person submitted in `contact`; without `contact`, or if Cvent refuses the names, it is not registered (`contact_incomplete`), since Cvent would refuse it and it is never filled from the LFX profile. If the names cannot be written for another reason, the attempt is rejected with `upstream_unavailable` so the person can submit again. A create whose outcome is unknown is never sent again. The country is sent as its ISO 3166-1 alpha-2 code and a US state as its two-letter code, mapped from the labels the LFX profile form stores; a country or region that does not map is left out, never sent as free text. When the profile cannot be read, the attempt is rejected with `upstream_unavailable` before anything is written to Cvent, so the person can submit again. Profile and submitted contact details are used for that request only: never stored or logged. It is created under a per-person lock in the state bucket, after listing (and checking) the contacts again, so attempts for two events cannot both create one. The lock records the create before it is sent; if its outcome stays unknown, no other contact is created for the person until the contact turns up or an operator clears it, and attempts meanwhile are rejected with `contact_outcome_unknown`. Cvent may still be processing such a create, so neither elapsed time nor empty lookups clear it. Every replica checks for it in the background every 5 minutes, looking the contact up by LFID at most every 20 minutes (the lock keeps the LFID sealed for this): a contact found resolves it. After 3 such lookups (by checks or attempts) miss it, an error `contact create needs attention` is logged once with the lock key (`contact_lock`, a keyed hash that names no person); an operator who has confirmed in Cvent that no contact with the LFID exists deletes it (`nats kv del <state bucket> <contact_lock>`). Several contacts with the LFID need an operator (`failed_needs_attention`, `contact_ambiguous`);
4. records `creating_in_cvent`, then sends the attendee create once, with `sendEmail: false`, and records the result even if the caller has gone away. A create whose outcome is unknown is recorded as `outcome_unknown` and is never sent again. Cvent holds one attendee per contact and event, so when the person's own contact has a cancelled attendee on the event, that attendee is registered again instead (`PUT /attendees/{id}` with status `Accepted`, the ticket and the answers). Cvent merges answers, so every question left unanswered is sent cleared, or the cancelled registration's answer would stay. LF's Cvent refuses to clear some questions, and its API does not show which: when Cvent refuses the values, the re-acceptance is sent again clearing fewer: the questions whose answers the edit form hides (those not in `questions.reusable`, or naming a sensitive topic) together with the checkbox questions, then those naming a sensitive topic with the checkbox questions, then each of the three kinds alone, then once more clearing none. A step that would clear the same questions as one already tried is skipped. A checkbox question left blank, such as a marketing opt-in, is so cleared even when Cvent refuses to clear another question. An answer that could not be cleared stays from the cancelled registration, and the log line counts the questions not cleared. Cvent sends whatever email the event is set to send for it, since the update carries no `sendEmail`. The attendee is recorded before the write, so reconciliation reads it back even when the outcome is unknown or was not recorded. Cvent refusing the submission's values for it rejects the attempt with `reregistration_refused`.

Answers are sent to Cvent in that one request and are never stored or logged. `attribution` keeps only `utm_*` keys, `ref` and common ad click IDs, compacted into Cvent's `referenceId` as sorted `key=value` pairs joined by `|`, at most 100 characters (`lfx` when empty). New submissions are limited to 3 per principal in a burst, then one every 30 seconds, per replica; replays are not limited.

A recorded attempt is returned as `{"registration_uid", "status", "error_code", "next_action", "fallback_url"}`: `200` once `confirmed`, `202` while the outcome is pending, uncertain or needs attention, and `422` with `code: registration_rejected` when nothing was created. `next_action` says what the client should do (see the status endpoint below).

Cvent's create answers with the attendee's ID only, so before answering, the request reads the attendee back to confirm it: 1, 1.6, 2.2, 2.8, 3.8 and 5.3 seconds after the create, stopping once it is settled. Each read is due at that time whatever the reads before it took. A read is one attendee read, or two requests while Cvent still answers `404` just after the create, when the contact's attendees are listed too. On prod, three of four registrations were shown to the first read; the other was shown between 1.3 and 2.8 seconds after the write, hence the close reads until then. Each read applies reconciliation's checks (the event, the contact, `Accepted`, a confirmation number, and orders that charge nothing), so the usual registration is answered `200` `confirmed`, with its confirmation number on the status endpoint, after one read of about 2 Cvent calls (`operation="confirm"`). A create whose answer was lost (`outcome_unknown`) is looked for on the person's contact the same way, and never sent again. The reads stop after 10 seconds in all, Cvent's answers included, so a slow Cvent never holds the request near the server's write timeout, and at once when Cvent's daily quota is spent or Cvent refuses the service's credentials. A registration Cvent has not shown by then, or one whose caller has gone, is answered `202` and confirmed later by reconciliation (below), which is then the only background work it needs. Errors before an attempt is recorded:

| Status | `code` | Client action |
| --- | --- | --- |
| 400 | `invalid_request` | Fix the request; the message names at most a question ID. Missing headers, malformed JSON, schema violations and bodies over 1 MiB get this error too, with a generic message. |
| 401 | `unauthorized` | Sign in. |
| 403 | `forbidden` | The ticket is not offered to this user, or the token has no email. |
| 403 | `impersonation_not_allowed` | The session acts as another user (Heimdall's `act` claim). Only the person themselves may register. |
| 404 | `not_found` | The event does not offer native registration. |
| 409 | `form_changed` | Reload the form and submit again. |
| 409 | `registration_unavailable` | `reason` is `event_closed`, `unsupported_question`, `form_config_mismatch`, `no_eligible_ticket` or `ticket_unavailable`. Offer `fallback_url` if present. |
| 409 | `idempotency_conflict` | The key was used for a different submission; use a new key. |
| 429 | `rate_limited` | Wait for the `Retry-After` seconds, then retry. |
| 503 | `upstream_unavailable` | Cvent or the state store is unavailable; retry with the same key, which returns the attempt if one was recorded. |

`GET /registrations/{registration_uid}/status` returns `{"registration_uid", "event_uid", "status", "error_code", "next_action", "fallback_url", "confirmation_number"}` to the attendee, and, for a [registration made for someone else](#register-someone-else), to whoever made it, without the confirmation number and with no reason that says anything about the attendee's records; anyone else gets `403 forbidden`. It reads only the service's own records, never Cvent, so it can be polled, works while Cvent is down and keeps working after the event is switched off. It never contains answers. `confirmation_number` is included only while the status is `confirmed`; it admits the person at check-in, so clients must not log or share it. Every response of the service is sent with `Cache-Control: no-store`, so neither it nor a stale status is kept in a browser or proxy cache.

| `status` | `next_action` |
| --- | --- |
| `started`, `creating_in_cvent`, `awaiting_confirmation`, `outcome_unknown`, `failed_needs_attention` | `check_status`: the outcome is still being established, by the service or an operator. Show that it is being checked and read the status again later. |
| `confirmed`, `cancelled` | `none`. A `cancelled` registration, now recorded when it is cancelled in Cvent, releases the reservation: the client may offer to register again. |
| `rejected` with `profile_incomplete` | `use_fallback`: the LFX profile has no given or family name Cvent accepts; send them to `fallback_url`, whose form asks for it, or ask them to complete their LFX profile and submit again. |
| `rejected` with `contact_incomplete` | `use_fallback`: the person's Cvent contact has no first or last name and could not be completed (no `contact` was submitted, or Cvent refused the names); completing the LFX profile does not help, as the profile never fills an existing contact; send them to `fallback_url`. |
| `rejected` with `already_registered` | `use_fallback`: Cvent has a registration for the email that is not linked to the person; send them to `fallback_url` when present. |
| `rejected` with `contact_unlinked` | `use_fallback`: Cvent holds the email on a contact not linked to the person's LFID and refused another; nothing was created; send them to `fallback_url` when present. |
| `rejected` with `reregistration_refused` | `use_fallback`: Cvent refused to register the person's cancelled registration again with these values; submitting again would be refused too; send them to `fallback_url` when present. |
| `rejected` with `contact_outcome_unknown` | `retry_later`: nothing was created, but new submissions are refused until an earlier Cvent contact create is resolved. |
| `rejected` with `cvent_access_denied` | `use_fallback`: Cvent refused the service's own credentials (a `401` or `403`, for the request or for its item in Cvent's batch response; the daily quota is a `429` and stays `upstream_unavailable`), so nothing was created and submitting again cannot succeed until an operator fixes them; send them to `fallback_url` when present. It is logged at ERROR (`registration stopped: cvent refused the service's credentials`, or `cvent attendee create refused: cvent refused the service's credentials`), for an alert. |
| `rejected` with any other code | `submit_again`: nothing was created; a new submission with a new `Idempotency-Key` may succeed. |

Status errors: `400 invalid_request` for a malformed UID, `401 unauthorized`, `403 forbidden` for someone else's attempt, `403 impersonation_not_allowed` while acting as another user, `404 not_found` for an unknown attempt or while native registration is off, and `503 upstream_unavailable` when the state store cannot be read.

`GET /events/resolve` returns `{"event_uid", "cvent_event_id"}` for exactly one of `cvent_event_id` (a UUID), `link_code` (letters and digits, at most 32) or `slug` (at most 200 characters), to any signed-in user (Heimdall JWT). Only events in `EVENT_REGISTRATION_CONFIG` are served; `event_uid` is the key the event is served under, so an alias (`alias_of`) resolves to the event it names, and a Cvent event configured for two events that are not aliases is served by neither. A configured `cvent_event_id`, or a `slug`, is resolved from the configuration alone, without calling Cvent. A `link_code` is matched exactly against the code in each configured event's Cvent web links (the `<code>` of `https://<host>/d/<code>`, read from the event's `_links`), which each replica reads in the background with each event's details, at start and daily, on the background client (`operation="event_details"`). Only while no background read of an event has succeeded does a request read it, with the client of API requests (`operation="event_resolve"`), at most once a day. A failed read, its own deadline included, is tried again after a minute, and a code read before is used meanwhile; a configured event Cvent does not find, and whose code was never read, has no code. No request owns a read: a request that ends, or is cancelled, leaves the read to finish and be kept, and concurrent requests share it. So Cvent reads do not grow with requests, and the endpoint is not rate-limited. A code read before is matched at once, even while it is read again. A request that finds codes due starts all their reads at once, takes each as it ends, so a slow one does not hold up a match, and waits at most the server's write deadline less a margin (about 50 seconds); its Cvent reads number at most the configured events, once a day. It says nothing about the caller, so impersonated sessions may use it. Errors: `400 invalid_request` (not exactly one, or malformed); `401 unauthorized`; `404 not_served` or `404 not_found` when no event served matches (below); `503 upstream_unavailable` when a `link_code` matches no code read so far and an event's code was never read: its read failed less than a minute ago, or is still running when the request ends. A name given empty or more than once, or a query that cannot be decoded, is `400`, not ignored. A `cvent_event_id` no configured event has is then looked up in the Cvent account's event list, and a `link_code` is looked up there alongside the configured events' codes (`GET /events`, every page), read by each replica at most every 15 minutes (`operation="event_resolve"`) with the background client, paced by `CVENT_BACKGROUND_REQUESTS_PER_SECOND` so it cannot crowd out people registering (with the client of API requests when the service has no background client), in the same way: no request owns the read, concurrent requests share it, a failed read is tried again after a minute and the list read before is used meanwhile. A list Cvent answers that cannot be read whole, such as one past 100 pages (20,000 events) or with an event whose fields cannot be read, is tried again after 15 minutes: an event is never dropped from the list, since that could hide it or a clash of its link code. An event in the list as last read is found at once; one not in it waits for a read that is due, within the same deadline. An `Active` event found there answers `404 not_served` with its `cvent_event_id` and `registration_url` (the event's `_links.registration`, left out when it is not a `https://<host>/d/<code>` link), so the client sends the person to Cvent; `200` still always means a configured event. It is plain `404 not_found` when the event is not `Active` (not launched, closed, completed or cancelled), is a test event (its `Test Event` custom field is "Yes"; the Event team sets it by hand, so a blank one hides nothing), its Cvent event is configured (for two events that are not aliases), or two events of the list share the link code, even when one of them is configured: which one the person meant cannot be told (a request answered from a configured code before the list was ever read cannot know of the clash). A link code only one event of the list has can be no other event's, so it is answered from the list as soon as the list has it (as last read, or when a due read ends), without waiting for the configured events' reads: the configured event that has it, so even one whose own code could not be read, or `not_served`. A slow configured read never holds up such an answer. A `cvent_event_id` or `link_code` no configured event has answers `503 upstream_unavailable` while the list was never read: its read failed recently, or is still running when the request ends. So, unlike before, an unknown `link_code` can be `503` even when every configured event's code was read. An event not in the list as last read is `404 not_found` when a due read fails or outlives the request. When the service starts without a Cvent client (Cvent not configured, or mock authentication with native registration off), `link_code` and a `cvent_event_id` not configured always answer `404 not_found`.

`GET /events?project_uid=<uid>` returns `{"events": [...]}` for any signed-in user (Heimdall JWT): the project's enabled events, never an alias on its own, each with `event_uid`, `keys`, `cvent_event_id`, `details` when read, `native_registration` and `company_codes`. It reads only the configuration and the details cache, so it is not rate-limited. An event configured with `restricted: true` is listed only when the caller's principal is in `REGISTRATION_ALLOWED_PRINCIPALS`; anyone else does not see it. Impersonated sessions may use the list, and see what the person they act as would.

`GET /events/{event_uid}/settings` returns `{"native_registration": bool, "registration_lookup": bool}`, and `details` when read, for any signed-in user (Heimdall JWT), so a client knows which calls to make before it makes them. It reads only the configuration and what the service started with: it never calls Cvent, is not rate-limited, and says nothing about the caller, so impersonated sessions may read it. `native_registration` is true when `REGISTRATION_ENABLED` is on and the event is configured with `enabled: true`. `registration_lookup` is true when the event has a `cvent_event_id` (enabled or not) and the service reads registrations from Cvent (Cvent configured and no mock authentication). Errors: `401 unauthorized`; `404 not_found` when the event is not in `EVENT_REGISTRATION_CONFIG`.

`GET /events/{event_uid}/registration` returns the signed-in person's accepted Cvent registration for the event, for My Events and the wallet pass: `{"status": "Accepted", "confirmation_number", "attendee_id", "attendee_name", "ticket_name", "event_name", "start_date", "end_date", "timezone", "venue", "venue_city", "venue_address"}`. Optional values are included only when Cvent has them. The venue is the event's first venue in Cvent, and virtual events have none. It reads Cvent, so it also finds a registration made on Cvent's own site, for any event configured with a Cvent event ID, whether or not native registration is on for it. It is never served with mock authentication (`JWT_AUTH_DISABLED_MOCK_LOCAL_PRINCIPAL`), which would let anyone read the configured person's registration. The person comes from the token only. Their contacts are found by the LFID as `sourceId` first. Only if none of those has an accepted registration, they are found by the token's email. Heimdall's JWT carries an email only when the identity provider verified it: its `create_jwt` finalizer denies the request on an unverified one rather than forward an `email_verified` claim. A token without an email matches by LFID only. Contacts are checked newest first, at most 5 in all. The first Accepted attendee on the event with a confirmation number is returned (Dec 8 decision; the email match applies to this read only). It costs about 4–8 Cvent calls (`operation="registration_read"`) and shares the per-principal limit of form reads. Errors: `401 unauthorized`; `403 impersonation_not_allowed` while acting as another user, so support staff impersonating someone never see their confirmation number; `404 not_found` when there is no accepted registration, the event is not configured, Cvent is not configured, or the registration was made here with a discount code that is not settled yet (Cvent may already show it Accepted at full price; this holds when native registration is off too, while recovery still runs), always the same so nothing says whose registration exists; `429 rate_limited`; `503 upstream_unavailable` when Cvent cannot be read. The confirmation number admits the person at check-in: clients must not log or share it. When the registration was made here (or made in Cvent and linked to the person), is theirs and is confirmed, the response also has its `registration_uid`, to cancel, edit or read the status of, and `can_cancel`: true when cancellation is on, the registration was not made in Cvent, and no cancellation already sent is being read back. A registration made under one key of an event is found through another key of the same Cvent event, such as its slug and its LFX event ID (`alias_of`). They come from the state store's index of Cvent attendees, read with the attendee the Cvent read returned, so they cost no Cvent call; when the store cannot be read, the registration is returned without them. A paid registration is found only when it is cancelled, which answers `cancel_in_cvent`, since checking for payment here would cost a Cvent read on every view.

### Cancelling a registration

With `REGISTRATION_CANCEL_ENABLED=true`, `DELETE /registrations/{registration_uid}` cancels the signed-in person's confirmed registration made here ([#14](https://github.com/linuxfoundation/lfx-v2-event-service/issues/14)). Only its owner may cancel it, and not while impersonated.

Cvent is always read first:
- An attendee already cancelled in Cvent, or moved to another contact, is recorded `cancelled` without a write.
- An attendee shown for another event, or without its contact, is not cancelled (`503 cancellation_unconfirmed`): the registration cannot be shown to be still the person's.
- An attendee that is not `Accepted`, or whose open orders show any amount ordered, paid or due (or amounts that cannot be read), is cancelled in Cvent instead (`409 cancel_in_cvent`): only Cvent refunds.

The cancellation is then claimed in the state bucket, by compare-and-set, before it is sent, so it is sent once: by one request, and not again during the 10 minutes it is read back every minute. After that, a DELETE while Cvent still shows the attendee `Accepted` sends it again: the first did not take, and Cvent treats a repeat as the same cancellation. It is sent with `PUT /attendees/{id}` and status `Cancelled`, the call Cvent's API cancels with. Cvent then sends whatever cancellation email the event is set up to send; this service sends none (decided Dec 8).

Verified in the sandbox (Dec 8):
- Cvent accepts a cancellation in about a second, but a read shows it only about 7 seconds later.
- A cancelled attendee keeps its confirmation number and loses its answers and admission item.
- Cancelling it again answers 200 and changes nothing.

So a cancellation Cvent accepted, or whose outcome is unknown, is read back within the request before it is answered: 1.5, 3.5, 6 and 9 seconds after it (waits of 1.5, 2, 2.5 and 3 s), one attendee read each, stopping once Cvent shows it. Usually it is answered `200` `cancelled` within about 10 seconds. The reads stop at once when Cvent's daily quota is spent or it refuses the service's credentials, when the caller goes away, and after 12 seconds in all, Cvent's answers included; they count under `registration.cvent_calls{operation="cancel_confirm"}`. A cancellation Cvent has not shown by then is answered `202` with `status` `confirmed` and `next_action` `check_status`. Reconciliation reads the attendee back every minute for 10 minutes, then daily, even after the event's daily checks have stopped, and Cvent's cancellation webhook also prompts a read. A replica that stops after claiming the cancellation leaves it read back the same way. The status endpoint answers `check_status` until Cvent shows the cancellation, however long that takes, and a DELETE meanwhile answers `202`, sending nothing during the first 10 minutes and, after them, sending the cancellation again only while Cvent still shows the attendee `Accepted`. Once Cvent shows it, the registration is `cancelled`: the reservation is released and, with publishing on, the cancellation is published to the person's index. A cancelled registration answers `200` with `status` `cancelled` and `next_action` `none`. A cancellation Cvent refuses is withdrawn and answered `409 cancel_in_cvent`; one not sent because of an outage or a rate limit is withdrawn and answered `503 upstream_unavailable`, and may be sent again.

Each cancellation sent costs 3 Cvent calls (`operation="cancel"`): the attendee, its orders and the cancellation. It costs 2 when the orders show a charge or cannot be read, and 1 when the attendee read is enough to decide: Cvent already shows it cancelled or moved, cannot show it as the person's, or does not show it `Accepted`. It shares the per-principal limit of submissions.

Errors:
- `400 invalid_request` for a malformed UID.
- `401 unauthorized`.
- `403 forbidden` for someone else's registration, and `403 impersonation_not_allowed` while acting as another user.
- `404 not_found` for an unknown registration, or while cancellation is off.
- `409 not_cancellable` for a registration that is not confirmed.
- `409 edit_in_progress` while an edit of the registration's answers is in flight, or for 10 minutes after one Cvent did not confirm; retry later.
- `409 cancel_in_cvent`, with `fallback_url` when one is configured, for:
  - a registration made in Cvent (#13);
  - one that is not `Accepted` or that is charged there;
  - one Cvent refused to cancel;
  - one of an event no longer configured here.
- `429 rate_limited`.
- `503 cancellation_unconfirmed` when Cvent could not show the registration as the person's (not found, another event, or no contact). Nothing was sent.
- `503 upstream_unavailable` when Cvent or the state store is unavailable.

### Editing a registration's answers

With `REGISTRATION_EDIT_ENABLED=true`, the signed-in person can change the answers of their confirmed registration made here ([#14](https://github.com/linuxfoundation/lfx-v2-event-service/issues/14)). Only the answers change: the ticket and contact details do not. Only its owner may edit it, and not while impersonated. Only a registration of an event still configured and open for native registration is edited here; any other is changed in Cvent (`409 edit_in_cvent`).

`GET /registrations/{registration_uid}/form` returns `{"registration_uid", "event_uid", "form_revision", "questions", "answers", "hidden_answers"}`. The questions and revision are read from Cvent as on the registration form, limited to `questions.shown` the same way. `answers` holds the current answers, read from Cvent, of the reusable questions only: the `lf-standard` template's slots and the event's `questions.reusable` list. Every other question is treated as sensitive, such as an accessibility, diversity or allergy question: its answer is never read back or shown, and its ID is listed in `hidden_answers`. The form shows it blank. As a backstop to the configuration, a listed question whose text or code names a sensitive topic (accessibility or disability, diet, allergy, food or health, gender, pronouns, ethnicity or other diversity topics such as under-represented groups, sex and sexual orientation, religion or faith, caste, marital status, veteran status, nationality, citizenship, immigration, passport or visa) is treated as sensitive too, with a warning naming its ID: remove it from `questions.reusable`.

`PUT /registrations/{registration_uid}` takes `{"form_revision", "answers": [{"question_id", "values"}]}`. Only the questions sent change: one left out keeps its answer in Cvent, a hidden one included, and one sent with `"values": []` is cleared. A required question cannot be cleared. Answers are checked against a fresh read of the form, as at submission: a different revision is `409 form_changed`. Cvent is then read, as before a cancellation: an attendee cancelled or moved there is recorded `cancelled` (`409 not_editable`); one shown for another event, or without its contact, registration type or admission item, is not edited (`503 registration_unconfirmed`); one that is not `Accepted` is changed in Cvent (`409 edit_in_cvent`). A registration whose cancellation was sent and is not resolved is not edited (`409 not_editable`).

Before the update is sent, the edit is claimed in the state bucket by compare-and-set, for 45 seconds; the update and its read-back stop 10 seconds before the claim expires. An edit sends the attendee as `Accepted`, so it must never cross a cancellation: while the claim is held, a cancellation or another edit is answered `409 edit_in_progress`, and once a cancellation is claimed no edit is claimed. The claim also refuses cancellations (`409 edit_in_progress`) for 10 minutes, set before anything is sent, so a replica that stops or cannot settle the claim still protects a cancellation from an update that may land late; 10 minutes is far beyond the life of any request Cvent could still be processing. The guard is lifted when the edit ends only if its update cannot reach Cvent later: Cvent refused it, it was not sent, or Cvent answered it and shows it. An update with no answer from Cvent keeps the guard even when the answers match, since they may have been there already. A safe edit never lifts the guard of an earlier one. The answers are not kept, so an unresolved edit cannot be read back to lift its guard sooner. Sending the edit again stays allowed.

The answers are sent with `PUT /attendees/{id}`, with the attendee's event, contact, status, admission item and registration type as Cvent currently holds them, which Cvent requires, and read back within the request with `GET /attendees/{id}?expand=answers.question`, up to 8 times 1.5 seconds apart. Nothing is stored: there is no record of the edit to retry. `200` means Cvent shows the new answers on the same attendee, still `Accepted` on its event for the same contact. One Cvent does not show in time is `503 edit_unconfirmed`; sending the same edit again is safe, since it sets the same answers. Cvent then sends whatever email the event is set up to send for a change; this service sends none.

Verified in the sandbox (Dec 9):
- Cvent accepts the update in about a second; a read shows it 1 to 7 seconds later.
- Answers merge: a question left out is kept, and an empty value clears it. The confirmation number and status are kept. On LF's account (Dec 15) one single-choice question could not be cleared (`422`), and a text answer to a question with a format rule Cvent's API does not show (a phone country code) was refused.
- Repeating the update answers 200 and changes nothing.
- A plain attendee read has no answers; the `answers.question` expansion returns them. There is no answer-only endpoint and no `PATCH`. On LF's account (Dec 17) a plain read and a contact's attendee list do return them, with each question's ID: the same answered questions as the expansion. A cancelled attendee shows none, in a list or with the expansion, though Cvent keeps them: they show again once it is registered again.

An edit costs the 2 form reads, the attendee read, the update and 1 to 8 read-backs (`operation="edit"`); the edit form costs the 2 form reads and the attendee read (`operation="edit_form"`). Edits share the per-principal limit of submissions, and edit forms that of form reads.

Errors:
- `400 invalid_request` for a malformed UID or body, or answers that do not fit the form. A value is never echoed.
- `401 unauthorized`.
- `403 forbidden` for someone else's registration, and `403 impersonation_not_allowed` while acting as another user.
- `404 not_found` for an unknown registration, or while editing is off.
- `409 form_changed`; reload the edit form.
- `409 not_editable` for a registration that is not confirmed, is being cancelled, or that Cvent shows cancelled or moved.
- `409 edit_in_progress` while another edit of the registration is in flight; retry once it ends.
- `409 edit_in_cvent`, with `fallback_url` when one is configured, for a registration made in Cvent (#13), one that is not `Accepted` there, one Cvent refused to update, or one of an event no longer configured or open here.
- `429 rate_limited`.
- `503 registration_unconfirmed` when Cvent could not show the registration as the person's, or its registration type or admission item. Nothing was sent.
- `503 edit_unconfirmed` when Cvent did not show the edit in time. It may still be applied.
- `503 upstream_unavailable` when Cvent or the state store is unavailable.

## Discount codes

Behind `REGISTRATION_DISCOUNTS_ENABLED` (off by default; [lfx-self-serve#6555](https://github.com/linuxfoundation/lfx-self-serve/issues/6555)). First slice: the person enters a code, typed or from `?code=`. A code that brings a paid ticket to $0 registers natively; anything above $0 is bought on Cvent. There are no automatic member codes: LaunchDarkly holds user flags only, and where an event's member code lives is a later decision.

**Cvent scopes.** The Cvent app the service registers with needs these beyond what native registration uses (the sandbox's separate write app, "LFX event registration test write", had them; the production app is assumed not to). The exact scope strings are to be confirmed against the Cvent app's scope list.

| Scope | Used for |
| --- | --- |
| `event/event-discounts:read` | `GET /events/{id}/discounts` |
| `event/orders:read` | the order and its items |
| `event/discounts:write` | `PUT /events/{id}/orders/{orderId}/items/{itemId}/discounts/{code}` |
| `event/transactions:write` | `POST /events/{id}/transactions` (the refund) |
| `event/event-discounts:write` | `POST /events/{id}/discounts`, its `PUT` updates and agenda item links (company codes only) |

With the flag on, the service logs a warning at startup, naming scopes and nothing secret, when Cvent's token response shows the app lacks one, or does not list scopes so they cannot be checked. Without the scopes, discount checks answer `503` and applies fail; no registration is shown as done.

**The form.** With the flag on, an event whose approved tickets are all paid still gets a form (its tickets have `registration: cvent`), since a code may bring one to $0 and the form carries the questions and `form_revision` a submission needs. Off, such an event goes to Cvent as before.

**Check a code.** `POST /events/{event_uid}/registration-discount-check` with `registration_type_id`, `admission_item_id` and `discount_code` in the body (never the URL) answers `{valid, reason?, price_before, price_after, route, fallback_url?, fallback_code?}`. The code is matched without regard to case or surrounding whitespace against the event's Cvent discounts (kept for `REGISTRATION_FORM_REUSE`, like the form) and must be active, apply to the ticket's admission item, and not be applied by Cvent itself; one code only, never stacked. `route` is `native` when the price after is $0 (or the ticket is free already, `not_needed`: nothing is applied), otherwise `cvent`, with the event's `fallback_url` and, for a valid code, `fallback_code` to enter there: the Cvent link carries no code, since a link parameter for one is not confirmed. Checks are limited per person (burst 5, one per 12 s per replica), since codes are guessable. Reasons: `unknown_code`, `inactive`, `not_applicable`, `auto_applied`, `not_needed` (the ticket is free), `price_unknown` (the code's amount cannot be read in the ticket's currency). A ticket whose price is not certain is `409 registration_unavailable`, not a zero price.

**Submit with a code.** `discount_code` on `POST /events/{event_uid}/registrations`. A code that does not apply is `400 invalid_request`; one that leaves a price above $0 is `409 registration_unavailable` (check first). The code is part of what an idempotency key must repeat. Cvent takes no code on the attendee create, so a $0 code runs Phase 0's scenario C: the attendee is created (Cvent books the full price), the code is applied to the order item with the post-discount amount, and the overpayment is refunded with an Offline Refund that carries no amount.

**Never done early, always finished.** The attempt stays `awaiting_confirmation` through all of it and is confirmed only when a read of the order shows nothing ordered, paid or due. Its step (`planned`, `applying`, `applied`, `refunding`, `refunded`) is recorded before each write, and every pass reads the order and its item before it writes, so recovery, by the next read back or by reconciliation, resumes from what Cvent shows: a discount that already landed is never applied again, and a refund is never sent twice. A discount write that is not seen after 10 minutes is sent once more; a refund that is not seen after 10 minutes goes to an operator. Cvent's order total lags the item by about 20 seconds, so a total that has not caught up only waits. Codes: `discount_pending` (waiting, looked at again), `discount_incomplete` (a write was sent and the order never showed it, or the order has several items or orders: an operator may find it overpaid), `discount_refused` (Cvent refused a write). The code is kept in the attempt sealed, like identity, and dropped once confirmed; it is never logged in full (logs show the last two characters), sent to analytics or used as a metric label.

**Cancelling** a discounted registration is the usual cancel. The order is left as the discount left it, with nothing owed; what Cvent does with a refunded $0 order on cancel is to be verified on the test event.

**Verify before turning it on.** The order-item lookup (`GET /events/{id}/orders/{orderId}/items`) and the field names of the discounts list are not yet verified against Cvent; see the PR's manual check.

## Public page for every event

`GET /events/{slug}/public` also answers for an open event of the Cvent account that no one configured ([linuxfoundation/lfx-self-serve#7994](https://github.com/linuxfoundation/lfx-self-serve/issues/7994)). Native registration is unchanged: it stays limited to configured events, and such an event's answer carries its Cvent `registration_url` instead.

**Which key.** The LFX event ID, the code of the event's Cvent web link (`register.linuxfoundation.org/d/<code>`), or the event's [slug on the events website](#events-website-slug-and-images) when it has one. A code two events have, or a key that names two different events, serves neither.

**Which events.** All of:

- Cvent: registration status `Active`; event status `Upcoming`, `Ongoing` or `Completed`; `registrationSecurityLevel` `Public` or `Public and Private`; a registration web link; ended no more than 30 days ago.
- Not a test event: no `Test Event` custom field of `Yes`, not in test mode, no "do not use" in its title, not `IS_TEST` in the platform table.
- Not configured here, by LFX event ID, key or Cvent event, enabled or not.
- The [event map](#event-map) gives it an LFX event, and that event's row names one project (`PROJECT_ID`).
- The project is public: its v2 UID is read from lfx-v1-sync-helper (`lfx.lookup_v1_mapping`, `project.sfid.<id>`), then checked with fga-sync like the host of a configured event.

Anything Cvent or the platform does not say counts against the event.

**No added Cvent calls.** The content comes from the event list this service already reads every 15 minutes, so a request never calls Cvent, however many miss. No price is given: that would cost two reads per event. Projects are checked in the background, again every 15 minutes. A project that cannot be read answers `503` and is tried again after 1 minute; one with no v2 mapping is not served. Until the list, the map and the projects are first read, and when the list is over 24 hours old, the answer is `503`. It is on whenever the event map is on and the background Cvent client is configured, which also turns on the background event list read.

## Events website slug and images

While public pages are on, each replica reads the events website's public list (`WEBSITE_EVENTS_URL`) at start and every 15 minutes ([linuxfoundation/lfx-self-serve#8000](https://github.com/linuxfoundation/lfx-self-serve/issues/8000)): one request, with a 10 second timeout, at most 5 MiB, not followed to another host. A request never reads it, and a failed read, or one with no event that could be matched, keeps the copy read before. While there is no copy at all it is tried again after a minute, and an unknown key that could be a slug (one with a hyphen) answers `503`.

A matched event's public answer carries `cover_url` (the website's `featured_image`), `share_image_url` (`social_image_url`; each falls back to the other), `logo_url` (`white_logo`, no fallback; `WEBSITE_EVENT_LOGOS_ENABLED=false` leaves it out), `menu_color` (the website's `menu_color`, only a `#rrggbb` value) and `preferred_slug` (the last segment of its `url`). Only https URLs on `events.linuxfoundation.org` are used, passed through, never fetched. Its slug is also a key: `GET /events/{slug}/public` and `GET /events/resolve` answer for it. A slug two website events share, or that is already another event's configured key, link code or LFX event ID, is not added; those keys keep naming what they named. The website's `description`, as plain text of at most 2,000 characters, is the page's `description`; Cvent's is used when the website has none or the event is not matched, or when `WEBSITE_DESCRIPTIONS_ENABLED` is `false`. `public event descriptions` logs how many served events take theirs from the website, from Cvent, or have none.

**Matching.** A website event naming its Cvent event (`cvent_link_code`, else `cvent_event_id`, else a `register.linuxfoundation.org/d/<code>` link anywhere in it) matches that event or none, and one linking to several events matches none. A link code several listed events have names none. Otherwise the first day in the event's time zone must be the same, and then the name (lower case, without punctuation, `+`, `&` or a trailing year), or, for what is left, one name's words must all be among the other's, `the` and `maps` aside. Either way the match is one to one. Only configured events and events open for a public page are matched. `website events matched` logs how many website events matched, did not, or were ambiguous.

## Company codes

Behind `COMPANY_CODES_ENABLED` (chart: `companyCodes.enabled`, off by default; [#145](https://github.com/linuxfoundation/lfx-v2-event-service/issues/145)). An issuer creates a Cvent discount code for a company; the company's admins read it; the service counts its uses. While off, the routes answer `404` and nothing is counted or published.

| Route | Who (Heimdall) | Answer |
| --- | --- | --- |
| `POST /events/{event_uid}/company-codes` (`Idempotency-Key`) | `companyCodes.issuer`, by default `member` of `team:events` | `201`, the record and `code` |
| `GET /events/{event_uid}/company-codes` | the same | `{codes: [...]}`, newest first |
| `GET /events/{event_uid}/companies/{company_uid}/company-codes/{uid}` | `writer` of `b2b_org:{company_uid}` | the record and `code`; `404` for another company's |
| `POST /events/{event_uid}/companies/{company_uid}/company-codes/{uid}/shares` (`Idempotency-Key`) | `writer` of `b2b_org:{company_uid}` | `{sent[], refused[{email, reason}]}` |
| `GET /events/{event_uid}/companies/{company_uid}/company-codes/{uid}/shares` | `auditor` of `b2b_org:{company_uid}` | `{shares[{email, sent_at, sent_by_name, status}]}`, newest first |
| `GET /events/{event_uid}/company-codes/{uid}/shares` | the issuer | the same, for staff |
| `POST /events/{event_uid}/company-codes/{uid}/capacity` (`Idempotency-Key`) | the issuer | the record and `code`, with the new `capacity` |
| `POST /events/{event_uid}/company-codes/{uid}/expiry` (`Idempotency-Key`) | the issuer | the record and `code`, with the new `expires_on` |
| `POST /events/{event_uid}/companies/{company_uid}/shares` (`Idempotency-Key`) | `writer` of `b2b_org:{company_uid}` | `{sent[], refused[{email, reason}]}` |
| `GET /events/{event_uid}/companies/{company_uid}/shares` | `auditor` of `b2b_org:{company_uid}` | `{shares[{email, sent_at, sent_by_name, status}]}`, newest first |
| `GET /events/company-shares/{company_uid}` | `auditor` of `b2b_org:{company_uid}` | `{events[{event_uid, shared_count}]}` |
| `GET /me/company-codes` | any signed-in user | `{codes[{event_uid, event_name, start, end, discount{method, value, currency}, expires_at, company_name, register_url}]}` |

Records carry `shared_count`. The issuer routes (create and list) also carry `issued_by{username, name}`, which no other route and no index document does; codes issued before it was kept have none. They, and the add-uses and expiry answers, also carry `adds_uses: true` and `extends_expiry: true`, so a client can tell uses can be added and the expiry moved.

The create body is `{company_uid, company_name, event_slug, event_name, method: "percent"|"amount", value, capacity, expires_on, admission_item_ids?}`. `company_uid` is the 18-character Salesforce account id. The event is one of those under **Which events** below. An amount is in the currency of the event's fees, and is refused when they name none or several. Impersonated sessions are refused on every route. Errors: `400 invalid_request`, `403 impersonation_not_allowed`, `404 not_found`, `409 company_code_exists` (the company already has a code for the event that is pending, or active and not expired; the body's `uid` names it, and nothing is written to Cvent), `409 idempotency_conflict`, `429 rate_limited` (a burst of 10 per issuer, then one per 6 s per replica), `503 upstream_unavailable`.

**Which events.** A configured event is one with its Cvent event ID in `EVENT_REGISTRATION_CONFIG`, under its key or an alias; its configuration alone decides, and one without a Cvent event ID has no codes. Any other `event_uid` is an LFX event ID ([#166](https://github.com/linuxfoundation/lfx-v2-event-service/issues/166)), and a code is created only when the [event map](#event-map) gives it exactly one Cvent event (a test event's row counts) that no other LFX event claims and the table does not mark a test event, and the Cvent account's event list has that event `Active`, not a test event, not configured under any key and with a link code no other listed event has. A create also needs Cvent to report the event `Active` when it is made. Otherwise the routes answer `404`, before anything is written to Cvent. Both are read from memory: a request reads neither. The list is the one [resolve](#api) reads, also read in the background while the event map is on, so these events answer `404` until a replica has read both after it starts, and all the time when the map is off. Once an event has codes, they are still listed and revealed after it closes or the map changes, each against the Cvent event it was created on. A replay of a create still returns its code; one whose code is unfinished is finished only while the event still qualifies for the same Cvent event and Cvent reports it `Active`, and otherwise answers `503` without writing to Cvent, leaving it to the use count. Configuring such an event later under a key that does not include its LFX event ID would leave its codes unlisted. Company codes turn on nothing else: these events have no native registration, settings or event listing.

**In Cvent.** The service generates the code (`LFX-` and 14 random characters), names the discount `LFX <company> <last 4 of the code>`, and creates it never stackable and never applied automatically, counting guests toward its capacity, ending on `expires_on`, and linked to `admission_item_ids` when given. Cvent takes no idempotency key, so a create whose outcome is unknown is looked up in the event's discounts by code and never sent again; the same `Idempotency-Key` finishes it, or after 5 minutes without it in Cvent it is given up and a new key is needed. A code is not returned until its admission items are linked. It expires at the end of `expires_on` in the event's time zone. Registration here keeps the event's discounts for `REGISTRATION_FORM_REUSE`, so a new code can be refused as `unknown_code` there for up to that long (5 minutes). Apart from adding uses and moving the expiry later, editing, deactivating and importing codes made in Cvent are not supported.

**Adding uses** ([#170](https://github.com/linuxfoundation/lfx-v2-event-service/issues/170)). A company has one code per event, so more seats are added to it rather than issued as another code. The body is `{capacity}`, the new total (up to 32767). The capacity only goes up. Errors: `404` for no such code, `409 capacity_below_in_use` (below the uses counted, the registrations not yet counted and the addresses holding a use), `409 capacity_not_increased`, `409 code_expired`, `409 idempotency_conflict`, `400 invalid_request` (out of range, or Cvent refuses it), `429 rate_limited` (the issuer's limit, shared with create) and `503 upstream_unavailable`, after which the same `Idempotency-Key` finishes it. For an event that is not configured, uses are added only while the code's Cvent event is still the one codes are issued on and is `Active`; otherwise `404`. A code Cvent no longer has answers `404`; an admission item Cvent refuses to link again does not stop the new capacity being recorded. Cvent's update (`PUT /events/{id}/discounts/{discountId}`, scope `event/event-discounts:write`) replaces the whole discount, so the service sends what it created the code with under everything Cvent's discount list says of it now, with the new `capacity.total`; a capacity already at or above that in Cvent is left. The admission items are linked again. The record changes only after Cvent does, and one request at a time writes a code.

**Extending expiry** ([#173](https://github.com/linuxfoundation/lfx-v2-event-service/issues/173)). The body is `{expires_on}`, the new last day. It works on an expired code, so the company keeps using its one code. The date only moves later, is not before today and is not past the event's last day, both in the event's time zone. Errors: `404` for no such code, `409 expiry_not_later`, `409 expiry_after_event_end`, `409 company_code_exists` (an expired or inactive code cannot come back while the company has another live one; a code still live is extended regardless), `409 idempotency_conflict`, `400 invalid_request` (not a date, a date past, or Cvent refuses it), `429 rate_limited` (the issuer's limit, shared with create) and `503 upstream_unavailable` (Cvent, or an event with no readable end), after which the same `Idempotency-Key` finishes it. As adding uses, it reads the discount, never shortens it (one with no last day, or a later one, is left), and writes it back with only `effectiveTo` changed, then links the admission items and records it. Cvent is written first; the index follows the record. An extension that did not finish holds the company (create answers `company_code_exists`) until it is sent again or its date passes.

**Uses.** Every 15 minutes one replica per event reads the event's order lines (`GET /events/{id}/orders/items`) and counts the active, not deleted lines that carry the code, however the person registered. Cvent's `capacity.used` is compared and a difference logged as `company code use counts differ`, with counts only. A read with a line it cannot read counts nothing, so `used` is never lowered by a partial read. An event with more than 200,000 order lines is not counted.

**Index.** A code is published as `company_event_code` on `lfx.indexer.index.company_event_code` with the record and never the code, readable by the company's `auditor`s, its writers included (which cascades to parent and child companies): `public: false`, tags `b2b_org_uid:{company_uid}` and `event_uid:{event_uid}`, parent `b2b_org:{company_uid}`, and no FGA message. It does not depend on `INDEX_PUBLISHING_ENABLED`. Alert on `company_codes.publications` with outcome `dropped`.

**Sharing** ([#168](https://github.com/linuxfoundation/lfx-v2-event-service/issues/168)). The share body is `{emails[] (1 to 20), message? (plain text, 500 characters)}`. Each address is sent the code, the event, dates, discount, expiry, the sender's name and message, and a register link (`/events/<slug>/register?code=`), with one text whether or not the address has an LFX account; the service looks none up. A recipient is refused as `not_company_domain` unless its domain is exactly one of the company's (`primary_domain` or `domain_aliases`, read from the member service over `lfx.member.b2b_org_lookup`; common public mail providers never count), as `invalid` when it is not an address or the email service suppresses it, and as `over_capacity` when the code has no use left for it: uses left are `capacity - used` less the addresses shared with that have not registered. An address already shared with is sent again, while the code has a use left, and takes no further use. Sharing needs a member service that answers the domains: until it is deployed, every share answers `503`. Errors: `404` for another company's code, `409 code_not_shareable` (inactive or expired), `409 idempotency_conflict`, `429 rate_limited` (a burst of 5 per company, then one per 30 s per replica), and `503` when the domains, Cvent or the email service cannot be reached: the same `Idempotency-Key` then sends only what was not sent. An email that may have been sent is never sent again. Share records and requests are deleted 90 days after the event ends, or when the code expires if that is later.

`status` is `registered` once someone registers through LFX with the code and that address (settled by the use count when the confirmation comes later); registrations made on Cvent's own pages stay `sent`, since order lines carry no address. `GET /me/company-codes` answers the active codes with uses left that were shared with the token's email or a verified address linked to the account (`lfx.auth-service.user_emails.read`). The link's site is `COMPANY_CODES_REGISTER_BASE_URL` (chart: `companyCodes.registerBaseURL`), by default that of `CONFIRMATION_EMAIL_MY_EVENTS_URL`; with neither, sharing and `/me` answer `503`.

**Sharing without a code** ([#170](https://github.com/linuxfoundation/lfx-v2-event-service/issues/170)). The body is `{emails[] (1 to 20), message?, event_slug?}`; a repeated `Idempotency-Key` must repeat all three. Each address is sent the event, its dates, the sender's name and message and the registration link `/events/<event_slug, or event_uid without one>/register`, with no code and no discount. The email names the company when the member service's lookup answers a `name`, and otherwise none (the member service does not send one yet). `event_slug` is trusted from the caller: the service has no page slug for a platform event, so it checks only the shape, and the link always stays on the configured site. The rules are those of code sharing: company domains only, public mail providers refused, the same recipient and message limits, and one rate limit per company shared with code shares. No use is held. An event is one codes could be issued for now; others answer `404`. Errors: `400 invalid_request`, `409 idempotency_conflict`, `429 rate_limited`, `503 upstream_unavailable`. History answers `status: sent` only. `GET /events/company-shares/{company_uid}` answers `404` while nothing can be shared. It reads a counter per company and event, not the shares ([#172](https://github.com/linuxfoundation/lfx-v2-event-service/issues/172)): the counter names addresses by their keyed hashes, is updated as emails are sent, is brought up to date with the shares once a day (which also applies retention), and is built on first read for shares made before it. Shares and share requests are kept under keyed hashes of the company, event and address, and deleted 90 days after the event ends, or 400 days after they were made when the end cannot be read.

**Records.** The bucket `event-company-codes` is the only record of which company a code belongs to and who it was shared with. It has no TTL. Code records are kept; share records and share requests are deleted as described under Sharing. The code, the issuer's LFID and name, and each share's recipient, sender and message, with or without a code, are encrypted with keys derived from `REGISTRATION_STATE_KEY`; only the code's last 4 characters are kept in clear. Shares are keyed by a keyed hash of the recipient's address.

## Reconciliation

A create only records the attendee ID Cvent returned (`awaiting_confirmation`) or that the outcome is unknown (`outcome_unknown`); reconciliation, which runs on every replica and writes to Cvent only to finish a discount code's steps (see Discount codes), establishes the rest. Each attempt whose outcome is still being established is marked in the state bucket and looked at every 15 seconds, following its own backoff from when it entered its state (30 s, 1 min, 2, 5, 10, 20 and 30 min, then hourly). A new registration is first read back within its own request (see [API](#api)); those reads are passes like a webhook's, which neither count towards the backoff nor postpone it, so the schedule looks only at a registration the request could not settle. A compare-and-set claim lets one replica run each due pass and holds the attempt for 2 minutes, across the state changes the pass makes; everything a pass records needs that lease, so a pass that outlived it cannot undo what a newer one decided. Every attempt is also scanned within 5 minutes of start (a random delay, so replicas do not scan together) and daily, apart from the 15-second loop: it compares confirmed attempts with Cvent, looks again at escalated ones and finds an attempt whose mark was lost (its next pass writes the mark again). A record that cannot be read is skipped and the scan is retried after 5 minutes.

- `creating_in_cvent` for 5 minutes means the request stopped before recording the create's outcome: it becomes `outcome_unknown` (`create_outcome_unknown`).
- `outcome_unknown`: the live attendees of the recorded contact on the event are listed. Before the create no live attendee existed for any of the person's contacts, so exactly one found that carries the `referenceId` the create sent (recorded with the attempt) is the attempt's and it moves to `awaiting_confirmation`; several are `attendee_ambiguous`, and one with another reference, which may have been made in Cvent directly, is `attendee_unmatched` (`reference_unknown` for an attempt recorded before references were kept, which cannot be matched). None found keeps it `outcome_unknown`: the create is never sent again.
- `awaiting_confirmation`: the attendee is read by ID, falling back to the contact's attendees while Cvent answers `404` just after the create. Its orders are read whatever its status, so a charge is escalated at once. It is confirmed only when it belongs to the event and contact, is `Accepted`, has a confirmation number and every open order shows nothing ordered, paid or due; no order at all is an unknown balance, not a zero one. An attempt that carries a discount code takes its discount steps first (see Discount codes) and is confirmed only once the order shows nothing owed. The confirmation number is stored encrypted.
- `confirmed` attempts are read daily while their event is configured, until a week after it ends; one cancelled in Cvent is recorded `cancelled`, which releases the reservation and forgets the confirmation number. A read that fails or finds nothing changes nothing.

An attendee for another event or contact, not carrying the create's reference, cancelled before confirmation, or with any amount charged becomes `failed_needs_attention` at once (`attendee_mismatch`, `attendee_unmatched`, `reference_unknown`, `attendee_cancelled`, `balance_not_zero`; a charge, other than a discount code's own, also logs that native registration must be switched off for the event). Otherwise an attempt that 8 passes in one state read from Cvent without settling (about two hours) becomes `failed_needs_attention` with the reason (`create_outcome_unknown`, `attendee_not_found`, `attendee_unverified`, `attendee_not_accepted`, `balance_unknown`, `confirmation_missing`, `event_not_configured`). Passes that cannot read Cvent or the state store never count towards that; a pass that gets data it cannot read (for example orders without readable amounts) does, as that is not an outage. Escalated attempts with one of those reasons are looked at again daily and confirmed if Cvent now settles them. Each escalation logs `registration needs attention` with the attempt's UID and code. Attempts are reconciled after their event is switched off, as long as it stays configured, and while `REGISTRATION_ENABLED` is false, as long as the Cvent credentials and the state key are configured; new submissions stay disabled. Without a state bucket there is nothing to reconcile; any other failure to open it stops startup, so the pod is restarted rather than left running without reconciliation. An attendee the attempt registered again after its cancellation is the exception: Cvent shows it `Accepted` only seconds later, so while it still reads cancelled the attempt waits, and after the usual passes it is escalated as `attendee_not_accepted`, which is rechecked daily.

Background reads use their own Cvent client, paced by `CVENT_BACKGROUND_REQUESTS_PER_SECOND`, so they cannot crowd out people registering. A run stops after 3 failed passes in a row (the next one retries), each pass is bounded to a minute, and when Cvent reports the daily quota exhausted to any client, every Cvent client of every replica stops calling Cvent until midnight UTC (see Observability). On shutdown both loops are stopped before the NATS connection is closed.

## Cvent webhooks

Cvent sends webhooks to `https://lfx-api.<domain>/webhooks/cvent`, configured in Cvent with token-based authentication and the token in `CVENT_WEBHOOK_TOKEN` ([#11](https://github.com/linuxfoundation/lfx-v2-event-service/issues/11)). The chart routes this path to the service outside Heimdall, which would replace the `Authorization` header that carries the token, while `cventWebhook.enabled` is true. The service compares the header with the token in constant time; a missing or wrong token gets `401 unauthorized`, and while no token is configured both endpoints answer `404 not_found`.

- `GET /webhooks/cvent` is Cvent's check of the endpoint, sent when a webhook configuration is activated or validated: `200` with the token.
- `POST /webhooks/cvent` is a delivery: LF's live Cvent account posts to the configured URL itself. `POST /webhooks/cvent/<EventType>/<messageId>`, with the message type and ID appended as Cvent's documentation describes, is accepted too; the service ignores the appended path except to log it when the body cannot be read.

Cvent does not retry a delivery that fails (a status outside `2xx`, or no answer within 10 seconds), so the service answers only once the message's work is durably queued, within 5 seconds, and logs every delivery it refuses or fails to queue as an error, `cvent webhook not handed off`, with the message type, Cvent's message ID and a `reason`. When the body cannot be read, the type and ID come from the path Cvent posted to, if it appended them and they are valid. Cvent's webhook reports list failed deliveries, and a manual sync (`AttendeeManualSynced`) sends them again.

The body is read as a stream, at most 1 MiB (`413 payload_too_large` beyond), and never logged. Only the message type, its `messageStub` and `messageTime`, and each entry's `inviteeStub` (the attendee ID) and `eventStub` (the event ID) are kept; everything else in it, such as contact details, answers (`questionTags`) and orders, is read past and dropped. For a registration message (`InviteeOrGuestAccepted`, `InviteeOrGuestModified`, `InviteeOrGuestCancelled`, `InviteeOrGuestMarkedAsParticipant`, `InviteeOrGuestUnmarkedAsParticipant` (marked a no-show), `InviteeSubstitutedInAnEvent` or `AttendeeManualSynced`), one item per entry is published to the stream on the subject `lfx.event-service.cvent-webhook.<EventType>`, and `200` is returned once JetStream acknowledged every item. Other message types are acknowledged with `200` and not queued. A delivery is refused, with nothing queued, when its body is not a Cvent webhook message, including a type that is not a plain name of letters and digits (`400 invalid_request`) or when a registration message has no entries or an entry without a valid attendee or event ID (`422 missing_identifier`): such an entry cannot be read again from Cvent. If an item cannot be queued, the delivery gets `503 upstream_unavailable`; items queued before it stay queued, and processing them twice is harmless.

Each item carries Cvent's message ID and the entry's position as `Nats-Msg-Id`, so a message Cvent delivers again within the stream's duplicate window (1 hour) is stored once; a message without a valid ID is stored each time. Delivery order is not relied on: processing reads the attendee's current state from Cvent, so a duplicate, late or out-of-order message cannot undo a newer change. The service does not start with a stream that could lose work it acknowledged to Cvent: it must be a work queue on file storage that discards new messages when full, including at any per-subject limit, and has no maximum age. A publish whose acknowledgement does not come within 5 seconds fails the delivery, and is released, so it cannot hold up later ones; a publish waiting for a free slot among concurrent deliveries never waits past that budget. Work never expires from the stream: when full, the stream refuses new work, so deliveries fail with the alert rather than any work being dropped. A wrong token is logged at debug only, since the route is public; the metric counts it.

Every replica that runs reconciliation works through the queue, one item at a time, on the durable consumer `event-service-cvent-webhook`, which the service creates on the stream. An item is only a prompt that something changed: the attendee's registration is read again from Cvent, never written. An attendee an LFX attempt recorded, found through the attendee index in the state bucket, gets a reconciliation pass at once, whatever its backoff, as described under Reconciliation. Such a pass does not count towards the backoff or towards escalation, and does not postpone the next scheduled pass; what it finds is recorded as usual. An attempt that has been `creating_in_cvent` for less than 5 minutes is left to its writer. An attempt in a state reconciliation does not look at (`started` or `rejected`) is skipped, as is a cancellation, check-in or no-show message for a `cancelled` one; any other message for a `cancelled` attempt is handled as for an attendee no attempt recorded, so a registration reinstated in Cvent is linked again (see Registrations made on Cvent). So is a check-in or no-show message (`InviteeOrGuestMarkedAsParticipant`, `InviteeOrGuestUnmarkedAsParticipant`) for a confirmed registration, which attendance does not change; this keeps event-day check-ins from spending Cvent's daily quota. Every other message for a recorded attendee costs one Cvent read for a confirmed registration, and two or more for one still being settled. An attendee no LFX attempt recorded is counted as `event_not_configured`, without calling Cvent, when no LFX event is configured with its Cvent event; otherwise it may be a registration made on Cvent, which is linked as described under Registrations made on Cvent. That includes an attendee whose attempt has not recorded it yet, which scheduled reconciliation still settles: its contact carries the person's LFID, but their attempt on that contact holds the reservation, so it is counted as `external`, not linked and not as a `duplicate`.

Work that fails, because Cvent or the state bucket is unavailable, another pass holds the attempt, or Cvent's daily quota is paused, is retried after 30 seconds, then 1, 5, 15 and 30 minutes, then 1, 2, 4, 6, 8 and 8 hours: about 30 hours in all, so it outlasts a quota pause. A delivery interrupted by a stopping replica also counts towards those 12. After the 12th delivery the item is given up and logged as an error, `cvent webhook work needs attention; given up`, with the message type and ID, the entry's position, the event ID and the last error. The attendee ID is never logged, since logs outlive an erasure; the message ID and position find the entry in Cvent's webhook reports. Giving up loses no registration: reconciliation still reaches the attempt on its schedule, and confirmed registrations are compared with Cvent daily. An item that cannot be read is dropped with the error `cvent webhook work unreadable; dropped`. An item held by a replica that stops before finishing it goes to another after 5 minutes. Webhooks are processed only while reconciliation runs, that is, while native registration is on, or while Cvent and the state bucket are configured. Otherwise the service warns at startup and the work waits in the stream.

## Registrations made on Cvent

A registration made directly on Cvent, not through this service, is linked to a person when its Cvent contact's `sourceId` is their LFID username ([#13](https://github.com/linuxfoundation/lfx-v2-event-service/issues/13)), the same identity this service trusts when it reuses a Cvent contact. An email match alone never links one. Linking happens when a webhook names an attendee no LFX attempt recorded, on a Cvent event configured for exactly one LFX event, not counting aliases (`alias_of`): the attendee is read, and then its contact (two Cvent reads; nothing is written to Cvent). An attendee that is `Accepted`, has a confirmation number, belongs to that event and whose contact carries an LFID is recorded as a confirmed attempt of that person (the `sourceId` is compared exactly, as when a contact is reused, and one containing `*`, `:` or `#`, which OpenFGA gives a meaning to, is not taken as an LFID), with `origin` `cvent`, its contact, attendee, admission item and confirmation number (sealed). From then on it is like a confirmed registration made here: it holds the person's reservation for the event, so they cannot register a second time natively; later webhooks and the daily check find it and record its cancellation; each such check also reads its contact again (one more Cvent read). If the contact is gone, or its `sourceId` is no longer the person's LFID, as when a wrong one is corrected, the link is removed from them entirely: it was never theirs, so its index document and access are deleted and nothing of it stays in their export. A webhook prompts that check even after the event's daily checks have stopped, and the same message links the attendee to the LFID now on the contact; it is published to the index for the person when publishing is on; and it is exported, erased and purged with their other attempts.

It is not linked, and counted as `external`, when its contact has no LFID, it is a guest (registered by another attendee, its primary: a guest is never linked, even when its contact carries an LFID), it is not accepted, it has no confirmation number, or Cvent cannot find it. It is counted as `duplicate`, and logged as a warning, when the person already holds a registration for the event here; it is then left to the events team. A check-in, no-show or cancellation message for an attendee no attempt recorded spends no Cvent read, since none can be linked. Other messages for an attendee that cannot be linked spend their reads again each time.

A registration that moves to another Cvent contact, as on a substitution, is released from the person it was recorded for (`cancelled`, whatever its origin: it was theirs until then) when its attendee is next read, and the same message links it to the new contact's person if that contact carries an LFID. A registration cancelled and then reinstated in Cvent is linked again as a new attempt.

An attendee or contact Cvent cannot find yet, as just after a registration is made, is looked for again with the queue's backoff for 15 minutes after the webhook arrived. A link is refused, and the work retried with fresh reads, when the attendee's records here changed while Cvent was read, so a stale read cannot restore a cancelled registration or link it twice; one already linked to someone else stays theirs until a check finds it no longer is.

Linking trusts that only the events team sets a contact's `sourceId`: Cvent-hosted registration forms and contact self-service must not let a registrant set it. Checked in the sandbox (Dec 10): Cvent returns each guest as its own attendee (`guest: true`, its primary's attendee as `primaryId`) with its own contact and confirmation number; a contact holds one attendee per event, so a guest never carries its primary's contact or LFID. A guest's contact can be another existing contact carrying an LFID, and Cvent leaves its `sourceId` out of a guest's contact returned with the attendee; guests are therefore never linked, by webhooks or the daily sync alike. The registration read endpoint reads Cvent directly by LFID, so it still finds such a registration and is not affected by linking.

### Daily sync of missed webhooks

Cvent does not retry a webhook, so registrations whose webhooks were missed, or made before webhooks were on, are found by a daily sync (decided Dec 10). It runs only while webhooks are on, as part of reconciliation's scan: once a day per event, by whichever replica claims the event first (the claim, `cvent-sync.<cvent event id>` in the state bucket, lasts 20 hours, so drifting scans do not sync an event twice). It covers every configured event whose Cvent event belongs to exactly one LFX event, whether native registration is on or not, until a week after the event ends.

For each event it lists the accepted attendees (`GET /attendees`, 200 a page), each with its contact's `sourceId`. A guest, an attendee whose contact carries no LFID, or one that an LFX record already holds (made here or linked, and not cancelled), costs nothing more. Each other one is linked exactly as a webhook would link it: the attendee and its contact are read again (two reads), and the same rules decide `linked`, `duplicate` or `external`. Nothing is written to Cvent. So a day costs, per event, one read of the event (to know whether it ended), one list call per 200 accepted attendees, and two reads per attendee carrying an LFID that no record holds. That includes attendees not linked, such as a `duplicate`: nothing records them, so they are read again, and a duplicate warned about again, each day until the sync stops a week after the event ends. These calls are counted as `cvent_sync` and `webhook_link`. The sync stops while Cvent's quota is paused, and an event stops after 3 failed links in a row; a failed event waits for the next day, as does one cut short by a restart or the quota, since its claim is kept. A configured Cvent event Cvent does not find is logged as a warning and skipped. Each event whose attendees were listed logs `cvent registrations synced` with its counts (`listed`, `held`, `guest`, `no_lfid`, `linked`, `duplicate`, `external`, `failed`).

## Index and FGA publication

With `INDEX_PUBLISHING_ENABLED=true`, a confirmed registration is published to the LFX index for its registrant to read through the query service, and its access to FGA ([#12](https://github.com/linuxfoundation/lfx-v2-event-service/issues/12)). Only registrations are published: Snowflake stays the catalog of events, and My Events reads registrations from it, so nothing reads `event` documents from the index yet.

The document is the object type `event_registration`, keyed by the attempt UID, and holds only its `uid`, `event_uid`, `state` (`confirmed` or `cancelled`), `registration_type_id`, `admission_item_id`, `created_at` and `updated_at`: no answers, contact details, Cvent IDs or confirmation number. It is not public. Reads check `event_registration:<uid>#viewer`, which in the platform's OpenFGA model is the registrant alone (`owner`, the LFID username); the registration also references its `event`, which grants nothing yet. It carries the parent reference `event:<event_uid>` and the tag `event_uid:<event_uid>`.

Each state is sent with the indexer's request/reply subject `lfx.indexer.index.event_registration`, which writes the document and the FGA tuples together and answers whether both landed. A registration is published when it is confirmed, and again when it is cancelled after a publication was sent, so the registrant sees the cancellation; one cancelled before any publication was sent never is. When the record of a registration whose publication was sent is purged or erased, or the registration is dropped as one of the oldest released attempts of a record (each keeps at most 20), its document and access are deleted, even if no reply confirmed that publication, since a request can land after its reply is lost, or land in part. The indexer keeps whichever write arrives last, so each registration is published by one replica at a time: a publication holds the registration for 3 minutes, longer than the 50 seconds a request waits for the indexer's reply, and is not released early when it gets no confirming reply, since the indexer may still apply it. A deletion waits until any publication that could still land has ended, and is likewise held by one replica for 3 minutes per try. Once applied, it is sent once more an hour later: a request can wait in the indexer's queue before its own timeout starts, so a publication may land after the first deletion. That wait is also why ordering is not guaranteed for state updates: a confirmation held in the indexer's queue for more than 3 minutes could land after a later cancellation, and the indexer applies no deadline or version check that would refuse it. Correcting that needs indexer support.

Every replica looks for registrations to publish every 30 seconds. The work is marked in the state bucket (`publish.<uid>` and `unpublish.<uid>`, naming no person) when the state changes, so registrations confirmed while publishing is off are published once it is turned on; the daily retention scan writes back a mark lost to a crash. A request the indexer could not apply, or that got no reply, is tried again once its 3 minutes have passed, and a run stops publishing, or deleting, after 3 such requests in a row. A registration whose state cannot be read is reported and skipped; it does not hold up the others or the deletions. One the indexer rejects as invalid would fail the same way again: it is logged as an error and not resent until the registration changes. A publication is not a change for retention.

## Confirmation email

With `CONFIRMATION_EMAIL_ENABLED=true`, each registration made here gets one LFX confirmation email once Cvent confirms it, wherever that happens: in the submission, reconciliation or a webhook ([#17](https://github.com/linuxfoundation/lfx-v2-event-service/issues/17)). Cvent sends none, since attendees are created with `sendEmail: false`. Registrations made in Cvent get Cvent's own email, not this one.

The email is sent through [lfx-v2-email-service](https://github.com/linuxfoundation/lfx-v2-email-service) (`lfx.email-service.send_email`). It shows the event's name, its dates in the event's time zone, the venue, the ticket picked (named as on the form), the confirmation number and a link to My Events (`CONFIRMATION_EMAIL_MY_EVENTS_URL`), and greets the person by first name.

Its header takes the event's banner, white logo and colour from the event's [public page](#events-website-slug-and-images), as that page has them in the copy read in the background, so sending calls nothing more. Images are plain `https` links on `events.linuxfoundation.org` only; with images off the header is the colour (a dark LF blue when the event has none that white text reads on) and the event's name. An event the website does not have keeps the LF heading. A venue with a street gets a Get directions link (a Google Maps search). An event with a public page also gets a View your ticket button to `/events/{slug}` on the My Events site. The email holds no wallet link and no tracking image of its own. The registrar's notice has the same header and no link. The address and first name are read from Cvent's contact and attendee when sending, and are never stored or logged. Richer content (travel, hotel, visa letter, accessibility, wallet passes) is planned in lfx-self-serve#6534.

When someone else registered the person, both are emailed ([#161](https://github.com/linuxfoundation/lfx-v2-event-service/issues/161)). The attendee's email says "You've been registered for" the event and asks them to contact the event team if they did not expect it. The registrar gets a notice with the attendee's first name, the event and the ticket: no confirmation number, attendee address or link. It goes to the address in the registrar's token at submit, which is kept sealed in the attempt only until the notice is sent or can no longer be. The notice says the attendee was emailed, so it follows their email and is sent only if that one was: not after `suppressed`, `failed` or `unknown`. It is claimed, retried and sent at most once in the same way (marked `notice.<uid>`), and never holds up or repeats the attendee's.

Each email is sent at most once:

- The confirmation marks the registration in the state bucket (`email.<uid>`, naming no person). Every replica looks for marked registrations every 30 seconds and claims one by compare-and-set before sending, for 3 minutes; the daily retention scan writes back a mark lost to a crash.
- Just before sending, the registration is read again: a cancellation or erasure recorded while the email was prepared stops it, and so does a claim whose lease ran out.
- The claim records, before the email is sent, that it may have gone. A send the email service refused before sending (an invalid or disallowed sender, `sending throttled`), or that reached no email service, is known not to have gone and is tried again. Any other outcome (no reply, `email delivery failed`, which an SMTP timeout also gives while the send may complete, or a replica stopping mid-send) may have sent it. The email service cannot tell, since it takes no caller key and its records are best effort, so the email is never sent again: it ends as `unknown` and is alerted on. A person never gets two; in rare cases one gets none until an operator acts.
- An email is also tried again when its Cvent reads failed, or its attendee is not `Accepted` or now belongs to another Cvent contact, until reconciliation records the cancellation, which ends the email: a person Cvent moved the attendee to is never sent it. Retries wait 1 minute, doubling up to an hour.
- An email is given up after 12 tries, about 7 hours after its first, and logs `confirmation email given up; needs attention` with the registration UID. Only tries count, so an email whose mark was lost and written back by the retention scan is still sent, late.
- Only registrations confirmed while the email is on owe one: turning it on does not email registrations confirmed before.
- A recipient outside the email service's allowlist (in test environments) is accepted by the email service but not sent; the result is `suppressed`, and the email is not sent again.

## Event map

With the `SNOWFLAKE_*` settings, each replica reads the platform's LFX to Cvent event mapping from its event table, `FIVETRAN_INGEST.SFDC_CONNECTOR_PROD_PLATFORM.EVENT`, at startup and every 15 minutes: each row whose `SOURCE` is `cvent` and that Fivetran has not deleted, its `ID` the LFX event ID, its `EXTERNAL_ID` the Cvent event ID and its `PROJECT_ID` the Salesforce ID of its project. If Snowflake refuses the statement (HTTP 422, such as for a column the role may not read), it is read without `PROJECT_ID`, logged once as an error: the map still works, and events that are not configured get no [public page](#public-page-for-every-event). It is read through Snowflake's SQL API with a key-pair JWT, one fixed statement, so Snowflake answers it from its result cache, without resuming the warehouse, while the table is unchanged: only the first read after Fivetran changed the table costs warehouse time: the 60-second minimum, plus the warehouse's auto-suspend (60 seconds on `LFX_EVENT_SERVICE_WH`). The cache is shared by every replica of every environment, since they read with one role. The table changed 1 to 3 times a day over the 30 days to Dec 16, so the map costs about 1 to 2 credits a month. The map is held in memory. A row whose LFX event ID is not 1 to 64 letters and digits, or whose Cvent event ID is not a UUID, is left out, and so is a Cvent event two LFX events claim, a test event's claim included, and an event the table marks `IS_TEST`. A failed read is logged as a warning, with the map's age, and tried again after 5 minutes; the map read before is kept meanwhile. The map is not read without Cvent, since only the Cvent event list finds the events it names.

It names the LFX event ID of a Cvent event not served here: resolve's `not_served` answer carries it as `event_uid`. It changes nothing for configured events, which are still served under their configured key, and for registration serves no event: resolve's `200` still always means a configured event. [Company codes](#company-codes) read it the other way, from an LFX event ID to its Cvent event.

## Smoke test

`scripts/smoke` calls every endpoint once and prints what each answered.

- **Against a deployment:** `SMOKE_TOKEN=<bearer token> SMOKE_WEBHOOK_TOKEN=<webhook token> go run ./scripts/smoke -base <base URL> -event <LFX event UID>`.
  - By default it only reads: the form, the person's registration and the webhook checks. The health checks (`/livez`, `/readyz`) run only with `-local`: a deployment serves them inside the cluster, not on its public route.
  - `-write` also registers the token's person, then edits and cancels the registration. Use it with a test account and a test event only. The edit writes free text to the first one-line text question, or to the one given with `-edit-question <question ID>`: Cvent refuses free text for a question with a format rule (such as a phone country code), which its API does not show.
  - Without `SMOKE_WEBHOOK_TOKEN`, it only checks that the webhook endpoints refuse requests.
- **Locally:** `make build && go run ./scripts/smoke -local`. Resolve is checked by the event's key, Cvent event ID and link code (`-link-code`; the sandbox event's code with `-local`), an unknown link code (`404 not_found`) and, given `-unserved <Cvent event ID>` of an `Active` event not configured there, `404 not_served` with a registration URL.
  - It starts the built service against sandbox Cvent, with credentials read from `bin/.vars`, which it never prints.
  - It runs an embedded NATS and fake JWKS, profile, email and indexer services, and signs its own tokens for a fake `@example.com` person.
  - It runs the full write flow on the sandbox test event, then checks that one confirmation email went to that person and that the registration was published.
  - The event must be Active in Cvent.

## Observability

The service exports OpenTelemetry metrics when `OTEL_METRICS_EXPORTER=otlp` (see `pkg/telemetry`). Their attributes are fixed sets (endpoint templates with IDs replaced, methods, status codes, operations, states and safe error codes); no principal, email, event, answer or token reaches them.

| Metric | Type | Attributes | What it shows |
| --- | --- | --- | --- |
| `cvent.requests` | counter | `cvent.endpoint`, `http.request.method`, `http.response.status_code` (`0` when no response arrived), `operation` | Every Cvent request, including token requests and every 429, which all count toward the account's usage. |
| `cvent.request.duration` | histogram (s) | `cvent.endpoint`, `http.request.method`, `operation` | Cvent latency. |
| `cvent.rate_limited` | counter | `cvent.endpoint`, `cvent.limit` (`per_second` or `daily`) | Cvent 429s by kind; `daily` means the account's daily quota is used up. |
| `registration.cvent_calls` | histogram | `operation` (`form_open`, `submission`, `registration_read`, `reconcile_pass`, `confirm`, `webhook_pass`, `webhook_link`, `cvent_sync`, `contact_check`, `cancel`, `cancel_confirm`, `event_resolve`, `public_event`) | Cvent API requests per operation, token requests excluded. A form open that joined a read in flight costs 0. Form opens without a submission are the abandoned forms. `event_resolve` is one read of an event's link code, at most daily per event and replica, or of the account's event list (one request per 200 events), at most every 15 minutes per replica. Each new submission also logs the same count as `cvent_calls` on its `registration submission finished` line, with its `registration_uid`, `state`, `error_code` and `duration_ms`, the request's time, its reads back included (their Cvent calls count under `confirm`). A cancellation's reads back within its request count under `cancel_confirm`. The `registration confirmed` line gives `since_submission_ms`, the time from the submission to the confirmation, and `prompted`: true when the request or a webhook confirmed it, false for the schedule. |
| `registration.attempts` | counter | `state`, `error_code` | Attempts reaching a state: new submissions as they return, and reconciliation as it confirms or escalates. |
| `registration.needs_attention` | counter | `error_code` | Registrations and contact creates an operator must look at. |
| `cvent_webhook.messages` | counter | `outcome` (`handed_off`, `ignored`, `rejected`, `failed`, `unauthorized`), `message_type` (a registration message type, or `other`), `reason` (`too_large`, `malformed`, `missing_identifier`, `queue_unavailable`, or empty) | Cvent webhook requests and what became of them. |
| `cvent_webhook.processed` | counter | `outcome` (`reconciled`, `skipped`, `linked`, `duplicate`, `external`, `event_not_configured`, `retried`, `failed`, `unreadable`), `message_type` (a registration message type; empty for `unreadable`) | Queued webhook work and what became of it: `retried` counts each failure that is tried again, and `failed` each item given up. |
| `registration.publications` | counter | `operation` (`update`, `delete`), `outcome` (`published`, `retried`, `dropped`) | Registrations sent to the index and FGA, and what the indexer answered. |
| `registration.confirmation_emails` | counter | `outcome` (`sent`, `suppressed`, `retried`, `failed`, `unknown`), `email` (`confirmation`, `registrar_notice`) | Confirmation emails and registrar notices and what became of them: `failed` was given up unsent, `unknown` was given up when it may have been sent. |

`operation` is `other` for Cvent requests outside these operations, and for token requests, which are shared between operations and may finish after the one that started them. Cvent's responses carry no quota-remaining or reset headers (checked in the sandbox, Dec 7), so the daily quota is taken to reset at midnight UTC.

Recommended alerts:

- any `cvent_webhook.messages` with `outcome` `rejected` or `failed`: a Cvent delivery was not queued, and Cvent does not retry it. Find it in Cvent's webhook reports by the logged message ID, fix the cause, and send it again with a manual sync. A sustained rate of `unauthorized` means the token configured in Cvent and `CVENT_WEBHOOK_TOKEN` differ, or someone is probing the endpoint;
- any `cvent_webhook.processed` with `outcome` `failed` or `unreadable`: queued work was given up. The logged message ID and position find the entry in Cvent's webhook reports, and reconciliation still reaches the registration on its schedule; a sustained rate of `retried` means Cvent or the state bucket is failing;
- any `registration.publications` with `outcome` `dropped`: the indexer rejected a registration's document, access or deletion as invalid. The error log (`registration publication rejected by the indexer`, or `registration deletion rejected by the indexer; retrying later`) names the registration UID and the indexer's reason. An update is not resent until the registration changes. A deletion is sent again every 3 minutes until applied, since the registration is gone and cannot change; until then its document and access stay, so a rejected deletion, typically the indexer or the OpenFGA model out of step with this service, needs fixing promptly. A sustained rate of `retried` means the indexer, or its route `lfx.indexer.index.event_registration`, is unavailable;
- webhook work waiting: the number of pending messages in the `event-cvent-webhooks` stream, or the age of the oldest, rising (from the NATS exporter). Work is never expired, so a rise means processing has stopped or falls behind, for example while reconciliation is not running;
- any `registration.confirmation_emails` with `outcome` `failed` or `unknown`: a registrant may have no confirmation email. The error log (`confirmation email given up; needs attention`, or `registrar notice given up; needs attention`) names the registration UID; for `unknown`, check the email service's logs for a send to that registration's contact around that time before sending one by hand. That is the attendee's confirmation. A `registrar notice` goes to the registrar's address, not the registration's contact, and that address is cleared once the notice is given up: do not send one by hand. A sustained rate of `retried` means the email service or Cvent is unavailable, or the sender's domain is refused;
- any increase of `registration.needs_attention`: an operator follows the escalation (see Reconciliation);
- any ERROR log with `error_code=cvent_access_denied`: Cvent refused the service's own credentials (a `401` or `403`, for a request or its item) on the form, resolve, submission, registration read, edit or cancellation, including their Cvent writes and an edit's read-back. No retry helps: the Cvent app's credentials or access must be fixed. Submissions refused this way are rejected with `cvent_access_denied` and send the person to Cvent; the other endpoints answer `503 upstream_unavailable`;
- any `cvent.rate_limited` with `cvent.limit="daily"`: the account's daily quota is used up. Every replica then stops calling Cvent until midnight UTC, since every 429 counts toward the usage: forms and submissions fail with `upstream_unavailable` without calling Cvent, and background work waits. The pause is shared through the key `cvent-quota.paused-until` in the state bucket; deleting it (`nats kv del <state bucket> cvent-quota.paused-until`) lifts it, for an operator who knows the quota was reset early. Without a state bucket each replica pauses on its own first daily 429;
- a sustained rate of `cvent.rate_limited` with `cvent.limit="per_second"`: the replicas together, or other integrations on the account, exceed its per-second limit; lower `CVENT_REQUESTS_PER_SECOND`;
- Cvent unavailable: a rise of `cvent.requests` with `http.response.status_code` `0` (no response) or `5xx`. Most such failures happen at the first read of a submission, before any attempt is recorded, so `registration.attempts` with `error_code="upstream_unavailable"` only shows failures after that point.

### Logs

The chart sets `LOG_LEVEL` to `info`. A resolve that finds no event is logged as `event not resolved`, with a `reason` and the `lookup` kind (`slug`, `link_code` or `cvent_event_id`), never its value:

| `reason` | Level |
| --- | --- |
| `no served event matches` | debug: expected, since a client listing events asks about many that are not served |
| `the event is in Cvent but not served here` | debug: expected, likewise |
| `several events have the key` | info |
| `events are not resolved here` | info |

A Cvent read that fails is logged at warning or error.

## Privacy

No answer, token, email or other personal data reaches logs, traces, metrics, error responses, the state, the webhook queue or the index; sensitive answers are sent to Cvent and kept nowhere. Logs carry trace and span IDs but neither request baggage nor copies in spans, and exported spans have the client address blanked. [docs/privacy.md](docs/privacy.md) lists the controls by sink, the retention, the chart's deployment controls, the automated checks, and what must be confirmed outside this repository and by LF privacy before production ([#16](https://github.com/linuxfoundation/lfx-v2-event-service/issues/16)).

## Registration attempt state

Each registration attempt is recorded in NATS KV before anything is written to Cvent, without question answers or raw request or Cvent bodies. Each person has one reservation record per event; claiming it, replaying an idempotency key and every state change are compare-and-set updates of that one record, so concurrent requests and replicas cannot start two attendee creates through this service. Idempotency keys are scoped to the person and event; a reused key with a different ticket, form revision or reference is a conflict, and answers are never compared. A `started` attempt holds the reservation for a two-minute lease and must record `creating_in_cvent` before the attendee POST; after that, an expired lease never frees the reservation while the outcome is uncertain. Only `rejected` and `cancelled` attempts release it. Registrations made directly in Cvent or by other integrations are outside this guarantee.

The bucket also holds a short-lived contact lock per person while their Cvent contact is created; it is removed after use and expires after a minute if its holder dies. After a contact create whose outcome is unknown, the lock's record of it is kept: its key is a keyed hash of the LFID, and it holds the time of the create, the times of up to 3 lookups that missed the contact, whether an operator was asked, and the LFID encrypted with the service key (for the background check). It is kept until a lookup finds the contact, made by a later attempt or by the background check, or an operator deletes it; it has no maximum age, as expiring it could allow a duplicate Cvent contact (#27). KV keys contain keyed hashes, not the principal, event or idempotency key; the principal, confirmation number and the attribution sent to Cvent (`referenceId`, kept to recognise the attendee of an uncertain create) are encrypted with a key derived from `REGISTRATION_STATE_KEY`. Records are purged after the daily reconciliation scan, at most daily per replica and once after each start ([#27](https://github.com/linuxfoundation/lfx-v2-event-service/issues/27)): 90 days after their event ends, 30 days after the last change of a record none of whose attempts holds the reservation, and 400 days after the last change of one whose event end cannot be told. A record's last change is its attempts' last state or data change; the daily check of a confirmed registration against Cvent and publishing to the index do not count. An event's end cannot be told when it is no longer configured, not in Cvent, or has no end time. A reserved record of an event still `Active` in Cvent is never purged, however long ago its last change: registration here is gated on that status, not the end date, so a reservation is never released while the event takes registrations. Each purge run logs a warning (`event still Active in Cvent long after its end`) for an event still `Active` more than 90 days after its end date, so one left open by mistake can be closed in Cvent. The purge removes the record's history, pointers, reconciliation marks and attendee index entries too, writes back any pointer or index entry missing from a record it keeps, and removes any pointer or index entry more than an hour old whose record does not hold its attempt or attendee, such as one left by a claim, purge or erasure that stopped partway; it reads each event's end from Cvent once per run, keeps a record whose event end cannot be read, and does not start while Cvent's daily quota is paused; a purge that fails is tried again after the next daily scan. The bucket has no TTL, which would expire pointers apart from their records. The attendee index finds an attempt from the Cvent attendee ID a webhook names: its key is a keyed hash of the attendee ID, and it holds the key of the record whose attempt recorded the attendee. It is written once the attempt records the attendee; a lookup returns nothing unless the record still holds the attendee, and returns the newest such attempt. For access and erasure requests, `Store.Export` returns a person's attempts for one event, those someone else made for them included (the registrar appears only as a keyed hash, `RegisteredByHash`), and `Store.Erase` purges them, with their attendee index entries; for an event with an alias (`alias_of`), run them for the event's key and for each alias, since registrations made through an alias are recorded under it; erasure is refused while an attempt still holds the reservation, so cancel the Cvent registration first. `Store.ExportContactCreate` and `Store.EraseContactCreate` do the same for the person's contact lock record; erasing it lifts the block on creating another contact, so check Cvent for a contact with the LFID first. `Store.Erase` is refused (`ErrContactCreateUnresolved`) while that record exists, so an erasure is never reported complete while it still holds the principal.

For local development, run NATS with JetStream locally (for example `nats-server -js -p 4222`) and set `NATS_URL=nats://localhost:4222`. With native registration enabled, create the state bucket first (`nats kv add event-registrations --history 1`). Leave native registration disabled unless you use non-production Cvent credentials; never use real attendee data.
