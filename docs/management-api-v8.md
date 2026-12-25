# v8 Management API

The base path is `/v8/management`. Configuration endpoints follow the structure in
[config.example.yaml](../config.example.yaml); operational endpoints are grouped
by function. The existing `/v0/management` API remains supported. Its reference is
available in the [management API guide](https://help.router-for.me/management/api).

## Access

The v8 endpoints use the same management key and remote-access policy as v0.
Send `Authorization: Bearer <management-key>` or `X-Management-Key: <management-key>`.
OAuth callbacks validate a pending login state and do not require a management-key
header. Home mode disables local management endpoints for both versions.

## Configuration endpoints

All paths below are relative to `/v8/management`.

| Path | Methods | Description |
| --- | --- | --- |
| `/config` | GET, PUT, PATCH | Read, replace, or merge the complete configuration as JSON. |
| `/config.yaml` | GET, PUT | Read or replace the complete configuration as YAML. |
| `/config/<section>/<field>` | GET, PUT, PATCH, DELETE | Read or modify a section or field using its path in the v8 tree. |

GET renders the persisted configuration in the v8 layout without migrating the
file or adding omitted runtime defaults. Successful v8 configuration writes save
the latest layout; reads and rejected writes leave the file unchanged.
Historical v8 paths and request bodies remain accepted as aliases.

JSON writes accept the value directly, without a `{ "value": ... }` envelope.
PUT replaces its target. PATCH merges objects and replaces lists and scalars.
Scalar field updates retain existing comments; complete replacements use the submitted document.
DELETE removes a field. Paths identify mapping keys, not array indexes; replace
an entire list to change its entries. Optional per-key `null` overrides inherit
the corresponding group value. Legacy field names are rejected by v8 writes.

| Example path | Value or purpose |
| --- | --- |
| `/config/access/api-keys` | Client authentication keys, for example `["client-key"]`. |
| `/config/api-keys` | All upstream provider groups. |
| `/config/api-keys/codex` | Codex upstream groups. |
| `/config/client/codex/optimize-multi-agent-v2` | Boolean, default `false`; applies to Codex clients across OAuth and API-key routes. |
| `/config/observability/logs/debug` | A boolean, for example `true`. |
| `/config/routing/retry/request-retry` | A number, for example `0`. |
| `/config/plugins/configs/<id>` | A plugin configuration object. |

For example, `PATCH /v8/management/config` with this body disables additional
request retries while preserving other settings:

```json
{
  "routing": {
    "retry": {
      "request-retry": 0
    }
  }
}
```

JSON reads omit TURN usernames and credentials under
`oauth.providers.codex.live-media-relay.ice-servers`; YAML reads include them.
The Home-owned revision fields
`credentials.concurrency.lifecycle-config-revision`,
`credentials.concurrency.observation-barrier-revision`, and `plugins.auth-revision`
cannot be changed through these endpoints.

### Codex multi-agent configuration migration

`client.codex.optimize-multi-agent-v2` is the sole runtime setting. Loading older
YAML accepts `providers.codex.optimize-multi-agent-v2`,
`oauth.providers.codex.optimize-multi-agent-v2`, and the flat
`codex.optimize-multi-agent-v2` path. The client path always wins conflicts,
including explicit `false` or `null`. If it is absent, the historical OAuth path
wins over `providers`, which wins over the flat path.

These aliases now have client-wide semantics, not OAuth-only scope. Loading does
not rewrite legacy-only settings; normalization removes aliases conflicting with
the client path. A successful v8 write migrates the aliases while preserving their
comments. Historical API paths remain usable. Home configuration publishers
need matching client schema support before emitting the new path; older YAML
payloads remain readable.

## Operational endpoints

All paths below are relative to `/v8/management`. Request and response bodies
retain the corresponding business operation's fields.

| Path | Methods | Description |
| --- | --- | --- |
| `/config/upstream/<provider>` | GET, PUT, PATCH, DELETE | Manage shared provider settings. |
| `/server/latest-version` | GET | Get latest release information. |
| `/requests/api-call` | POST | Make an authenticated upstream call. |
| `/routing/cooldown/reset` | POST | Clear credential cooldown. |
| `/routing/model-definitions/<channel>` | GET | Get model definitions. |
| `/observability/logs` | GET, DELETE | Read or clear application logs. |
| `/observability/logs/errors` | GET | List error-log files. |
| `/observability/logs/errors/<name>` | GET | Download an error-log file. |
| `/observability/logs/requests/<id>` | GET | Get a request log. |
| `/observability/usage/api-keys` | GET | Get API-key usage. |
| `/observability/usage/queue` | GET | Get queued usage events. |
| `/observability/usage/models?range=<range>` | GET | Get token usage per provider, model and subagent flag over a range; see [Model usage ranges](#model-usage-ranges). |
| `/observability/usage/series?from=<date>&to=<date>&bucket=<bucket>` | GET | Get token usage per day or hour, provider, model, subagent flag and node; see [Usage series](#usage-series). |
| `/credentials` | GET, POST, DELETE | List, upload, or delete credential files. |
| `/credentials/models` | GET | Get credential models. |
| `/credentials/quota` | GET | Get per-credential Claude OAuth plan limits (`session` = 5h, `weekly_all` = 7d, `weekly_scoped.Fable` = 7d_oi) derived from the `Anthropic-Ratelimit-Unified-*` headers of normal traffic; never calls Anthropic. `enabled` is always true. Each window comes from the newest response that reported it (`percent`, `status`, `resets_at`, `observed_at`); accounts without an observed window are `pending`. A window past its reset (without a reported reset: `observed_at` plus 5h or 7d) counts as reset, marks the account `stale` and counts as 0% used in `summary`, which averages enabled accounts. A scoped window (Fable) is capped by `weekly_all`, so `summary.scoped.<name>.used_pct` averages `max(scoped, weekly_all)` per account, and an account out of weekly quota counts as fully used even without a reading for the scope. |
| `/credentials/download` | GET | Download a credential file. |
| `/credentials/status` | PATCH | Change credential status. |
| `/credentials/fields` | PATCH | Change credential fields. |
| `/credentials/refresh` | POST | Refresh credentials. |
| `/oauth/import?provider=vertex` | POST | Import a Vertex service account using a multipart `file` upload. |
| `/oauth/auth-url?provider=<provider>` | GET | Start built-in or plugin OAuth. |
| `/oauth/status?state=<state>` | GET | Get login status. |
| `/oauth/session?state=<state>` | DELETE | Cancel a login session. |
| `/oauth/callback` | GET, POST | Submit an OAuth callback. |
| `/plugins` | GET | List installed plugins. |
| `/plugins/<id>` | DELETE | Delete a plugin. |
| `/plugins/store` | GET | List the plugin store. |
| `/plugins/store/<id>/install` | POST | Install or update a plugin. |
| `/plugins/<id>/quota` | GET, POST, DELETE | Read, fetch, or reset plugin quota. |

### Model usage ranges

`GET /observability/usage/models?range=window|today|7d|total` sums usage per provider, model and subagent flag, across nodes. Usage is counted in 10-minute buckets aligned to the Unix epoch.

| `range` | Covers |
| --- | --- |
| `window` (default when absent) | The 200-minute recent-request window: the current bucket and the 19 before it. |
| `today` | Since local midnight in the server's timezone. A bucket counts when it starts at or after midnight, so in zones whose offset is not a multiple of 10 minutes the bucket containing midnight belongs to the previous day. Midnight follows DST: the day is 23 or 25 hours long on transition days. |
| `7d` | The last 7 × 24 hours: the current bucket and the 1007 before it. |
| `total` | Everything since tracking began (the first record ever counted, kept across restarts). |

Any other value returns `400` with `{"error": "..."}`.

Response fields:

- `range`: the range served (`window` when the parameter is absent).
- `since`: RFC3339 start of the covered span, in the server's timezone: now minus 200 minutes for `window`, local midnight for `today`, now minus 7 days for `7d`, the tracking start for `total` (now while nothing was ever recorded).
- `timezone`: IANA name of the zone used for `today` (from `TZ`, else `/etc/localtime`; `Local` when neither names one).
- `window_minutes`: minutes from `since` to now, rounded.
- `bucket_seconds`, `generated_at` (UTC).
- `models[]`: `provider`, `model`, `subagent`, `requests`, `failed`, `input_tokens`, `output_tokens`, `cached_tokens`, `reasoning_tokens`, `total_tokens`, summed over the range. Rows with no requests are omitted; order is `total_tokens` desc. Input includes cached tokens, output includes reasoning tokens, total = input + output.

At most 512 keys (provider, model, subagent flag, node) are kept. Past that the least recently active key is folded, buckets, days and total, into a row with `provider` and `model` both `other` and no node, so no range loses counts.

Persistence: the counters are written as JSON to `model-usage.state` in `WRITABLE_PATH` when set, otherwise in the directory of the config file. The name has no `.json` extension because the config directory may also be the auth directory, where `*.json` files are loaded as credentials. Without a config path nothing is persisted. The file is loaded on start, rewritten atomically (temp file + rename) every 60 seconds when usage changed and on graceful shutdown. It holds, per key, the buckets of the last 7 days, the counters of the last 400 calendar days and the all-time total; older buckets and days are pruned, their counts stay in the total. A file without day counters seeds them from its buckets on load. A corrupt or unreadable file does not stop startup: it is renamed to `model-usage.state.bak`, a warning is logged and counting starts empty. The file is local even when a Postgres, git or object store backs the auth files; usage up to 60 seconds before a crash is lost.

### Usage series

`GET /observability/usage/series?from=YYYY-MM-DD&to=YYYY-MM-DD&bucket=day|hour` returns usage over a date range, both dates inclusive in the server's timezone (`TZ`). `bucket` defaults to `day`. A malformed date, `to` before `from`, a range over 400 days or another `bucket` returns `400` with `{"error": "..."}`.

- `bucket`, `timezone`, `from`, `to`: what the answer covers. With `bucket=hour` a `from` older than the 7 days of buckets is clamped to the day of the oldest one, which is then only partly covered.
- `first_day`: the earliest day with a counter; absent before any usage.
- `node_since`: the first day a request named a node; absent before one did.
- `generated_at`: RFC3339 in the server's timezone.
- `points[]`: `start` (a date, or an RFC3339 hour for `bucket=hour`) and `rows[]`, ascending. A day or hour without usage is left out.
- `rows[]`: `provider`, `model`, `subagent`, `node` (empty when none was named) and the counters of the model usage rows, plus `cache_write_tokens`, `cost_usd_micros`, `unpriced_requests` and `cost_partial`.

A client names its node with the request header `X-Motherboard-Node` (`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`; anything else counts as none). The server removes the header on arrival, so neither the upstream nor a request log sees it. The first 64 distinct names are accepted, for good and across restarts; requests with any further name count as none.

A bucket belongs to the day it starts on, as for `range=today`. Stored days keep their date when `TZ` changes later.

## OAuth

The login URL is shared by all providers. Set the required `provider` query
parameter to `claude`, `codex`, `antigravity`, `kimi`, `kimi-ai`, `xai`, `devin`,
`meta`, or a registered plugin provider ID. For example:

```http
GET /v8/management/oauth/auth-url?provider=codex
Authorization: Bearer <management-key>
```

Keep any provider-specific login parameters in the query string. The login
response includes the authorization URL and a session `state`. Use that state
for status queries and cancellation.

Callbacks accept `provider`, `state`, `code`, and `error` as GET query parameters
or POST JSON fields. POST also accepts `redirect_url` containing the complete
callback URL. If `provider` is omitted, it is inferred from the pending state;
an explicit provider must match that state. Poll until the status is `ok` or
`error`; `wait` means the login is still pending. Callback acceptance alone does
not mean credential exchange and persistence have completed.

Import uses `POST /v8/management/oauth/import?provider=vertex`. The `provider`
query parameter is required; Vertex is currently the supported import provider.

## v0 compatibility

The `/v0/management` endpoints keep their original paths and payloads, including
provider-specific OAuth login URLs, callbacks, status queries, and cancellation.
For example, `GET /v0/management/codex-auth-url` and
`GET /v8/management/oauth/auth-url?provider=codex` start the same login flow.

Legacy flat configuration endpoints such as `/debug`, `/request-retry`, and
`/codex-api-key` exist under `/v0/management` only.
`/v0/management/api-keys` continues to manage client authentication keys; the v8
equivalent is `/v8/management/config/access/api-keys`.

Legacy-only configuration files keep their layout until a successful v8
configuration write. When both layouts specify a field, the new field takes
precedence and its legacy equivalent is removed. V0 setters keep legacy-only
files in their original layout; existing v8 files are saved in the latest v8
layout. `PUT /v0/management/config.yaml` still replaces the complete file and
accepts legacy, new, or mixed layouts, normalizing v8 documents on save.

Plugin OAuth uses the shared v8 login endpoint. Other plugin-defined HTTP
extensions retain their declared `/v0/management` routes.
