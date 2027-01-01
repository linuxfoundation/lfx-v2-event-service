# API contracts

Contracts other LFX services rely on. The [README](../README.md) covers the signed-in endpoints, and `design/design.go` is the source of truth for every schema.

## `GET /events/{slug}/public`

What anyone may read about an open event, for the public event page ([linuxfoundation/lfx-self-serve#7937](https://github.com/linuxfoundation/lfx-self-serve/issues/7937)). It needs no signed-in user: Heimdall lets an anonymous caller through.

### Which events answer

The slug is a key the service is configured with, or the event's [slug on the events website](../README.md#events-website-slug-and-images). The event it names (for an alias, the aliased event) must be enabled, not restricted, have a Cvent event, and be `Active` in Cvent. An event no one configured is answered too, under its LFX event ID or Cvent link code, when it is open and public ([which events](../README.md#public-page-for-every-event)); it has no `price_from`, and carries `registration_url`. Any other slug is `404 not_found`. The global `REGISTRATION_ENABLED` switch does not hide a public event; the service needs its background Cvent client, without which every open event answers `503`.

### Response

Only `slug` and `name` are always present. A field with no value is absent, never empty or null.

| Field | Type | Source |
| --- | --- | --- |
| `slug` | string | The slug asked for |
| `name` | string | Cvent `title` |
| `start`, `end` | ISO 8601 string | Cvent `start`, `end` |
| `timezone` | string | Cvent `timezone` |
| `venue_name`, `city`, `country` | string | First venue; `country` is its name, or its ISO 3166 code when Cvent gives no name |
| `venue_address` | string | First venue's address in one line, only when it has a street |
| `description` | string | The events website's `description` of the matched event, at most 2,000 characters (longer is cut at a word and ends in `…`); else, or while `WEBSITE_DESCRIPTIONS_ENABLED` is `false`, Cvent `description`. Plain text with newlines; no markup is kept |
| `registration_url` | string | The Cvent registration page, only for an event this service has no registration of its own for. Register there |
| `cover_url` | string | The event's banner on the events website |
| `menu_color` | string | The event's brand colour on the events website, as `#rrggbb` |
| `share_image_url` | string | The event's image for link previews on the events website |
| `logo_url` | string | The event's white logo on the events website, for a dark background. Absent when the website has none, or logos are switched off (`WEBSITE_EVENT_LOGOS_ENABLED`) |
| `preferred_slug` | string | The event's slug on the events website, also served |
| `price_from` | number | Lowest price, in major units, of the configured `public` tickets whose registration type is open. `0` is free. Absent when any of those prices is unknown or their currencies differ |
| `currency` | string | ISO 4217, present with `price_from` |
| `registration_closes` | ISO 8601 string | Cvent `closeAfter` |
| `website_url` | string | The event's Cvent summary page, `https` only |
| `host` | object | `name`, `logo_url?`, `parent?` (a name), from the event's `project_uid` |

`cover_url` is part of the page's contract but is not returned: Cvent's published event schema has no image field.

`description`, `closeAfter` and the venue's country are named as in Cvent's published Events API schema.

### Host

`host` is returned only when fga-sync answers that the anonymous user may view the project (`lfx.access_check.request`, `project:<uid>#viewer@user:_anonymous`), which the project service grants only to a public project. `parent` is checked the same way on its own. Any error or timeout omits what was being checked. The name, logo and parent are read from the project service over NATS (`lfx.projects-api.get_name`, `get_logo`, `get_parent_uid`).

### Data

The response holds nothing about people, registrations or company codes. Only the slug is logged.

### Caching and errors

The content is read from Cvent in the background, about every 15 minutes; a request never calls Cvent. A failed read keeps the content read before, for at most 24 hours; after that the event answers `503`. The host is checked again even while Cvent cannot be read. A refused or unreadable Cvent response is retried after 15 minutes, any other failure after 2 minutes, then twice as long each time up to 15. A price that has not been read for 24 hours is omitted.

A `200` is `Cache-Control: public, max-age=60`. Errors are `no-store`:

| Status | Code | Meaning |
| --- | --- | --- |
| 400 | `invalid_request` or Goa's validation name | The slug is malformed |
| 404 | `not_found` | No open event is served under the slug |
| 503 | `upstream_unavailable` | The event is open but not yet read from Cvent |
