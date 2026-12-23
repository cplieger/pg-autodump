# pg-autodump 3

Wire version\: `a803d5d203e0296f`

- [Overview](#overview)
- [Shared concepts](#shared-concepts)
  - [The error envelope](#the-error-envelope)
  - [The wire version](#the-wire-version)
  - [Request ids](#request-ids)
  - [Caching, waits and HTTP versions](#caching-waits-and-http-versions)
  - [How the TypeScript client reads an answer](#how-the-typescript-client-reads-an-answer)
- [Area `document`](#area-document)
  - [`GET /.well-known/api-catalog` document.api\_catalog](#get-well-knownapi-catalog-documentapi_catalog)
  - [`GET /api/openapi.json` document.get](#get-apiopenapijson-documentget)
  - [`GET /api/reference` document.reference](#get-apireference-documentreference)
- [Area `dumps`](#area-dumps)
  - [`POST /api/dumps/run` dumps.run](#post-apidumpsrun-dumpsrun)
- [Shapes](#shapes)
  - [Shape `DatabaseResult`](#shape-databaseresult)
  - [Shape `DumpFailure`](#shape-dumpfailure)
  - [Shape `DumpRun`](#shape-dumprun)
  - [Shape `Envelope.cycle_coordination_failed`](#shape-envelopecycle_coordination_failed)
  - [Shape `Envelope.dump_failed`](#shape-envelopedump_failed)
  - [Shape `Envelope.internal_error`](#shape-envelopeinternal_error)
  - [Shape `Envelope.internal_not_run`](#shape-envelopeinternal_not_run)
  - [Shape `Envelope.no_databases_configured`](#shape-envelopeno_databases_configured)
  - [Shape `EnvelopeField`](#shape-envelopefield)
  - [Shape `EnvelopeRange`](#shape-enveloperange)
  - [Shape `FailedDatabase`](#shape-faileddatabase)
  - [Shape `Outcome`](#shape-outcome)
  - [Shape `RangeUnit`](#shape-rangeunit)
  - [Shape `Upstream`](#shape-upstream)

## Overview

The API that runs a dump of every configured PostgreSQL database on demand.

## Shared concepts

### The error envelope

Every refusal is one JSON object of at most 65,536 bytes (`MaxEnvelopeBytes` in Go, `MAX_ENVELOPE_BYTES` in TypeScript), decoded from its bytes by the same rules in Go (`DecodeEnvelope`) and TypeScript (`decodeEnvelope`)\: UTF-8 text with no byte order mark, nested at most 10,000 deep, naming no member twice in any object ([RFC 7493](https://www.rfc-editor.org/rfc/rfc7493) section 2.3), and each integer member a number whose exact value is a whole number, so `1.5e3` is 1500 and `1.00000000000000001` is no `retry_after_ms`. A reader reads an error body to that budget at most and treats a longer one as a failed read; the binder cuts a refusal's `fields` to fit it. The budget is apart from any download limit.

Its members are\:

- `code`\: required, one or more lowercase ASCII letters, digits and `_`.
- `message`\: required, at most 4 KiB.
- `remediation`\: required, at most 4 KiB.
- `request_id`\: required, this request's id, except that a replayed answer keeps the first request's.
- `reason`\: optional, the same grammar as `code`, at most 64 bytes.
- `fields`\: optional, at most 100 entries of `path`, `code`, `message` and, only on code `range`, `range`\: `of` (`value`, `characters`, `bytes` or `items`) with optional `min` and `max`, integers within ±(2^53 - 1) and `min` at most `max`. The writer writes a `path` in errcode's grammar (dotted members, each an ASCII letter then letters, digits and `_` in the case the row declares, each with optional `[...]` elements of 1 to 128 bytes), a `code` that is one of errcode's eight field codes or a code of the row's union, and the `message` itself\: one fixed sentence per field code, or the row code's remediation.
- `retry_after_ms`\: optional, an integer from 0 to 2^53 - 1.
- `upstream`\: optional, the other service behind a failure\: `service`, required, in the same grammar, and `status`, optional, from 100 to 599.
- `detail`\: optional, the code's typed detail\: a JSON object with at most 100 members per object and 100 items per array, nested at most 8 deep (the detail itself is 1), at most 4 KiB as RFC 8785 encodes it, and every string, member names included, one line of at most 512 bytes.

A known member present as `null` breaks its rule, and an unknown member is ignored, `null` or not. `internal_error` carries the message `internal error` and no optional member. The binder answers `internal_not_run` (500, `no_effect`) for a failure it knows had no effect, such as a reader's or a store lookup's panic before the handler ran, or an admission its row cannot take, so `internal_error` always means the request may have run. On a `Keyed` row, a panic while the request is read into the row's types is settled with the run, and answers `outcome_unknown` unless settlement finds a record of the run's credential and request ([Idempotency](https://github.com/cplieger/go/blob/dev/httpwire/docs/binder.md#idempotency)). [Answers and errors](https://github.com/cplieger/go/blob/dev/httpwire/docs/binder.md#answers-and-errors), in the server's guide, says when the server answers one code in place of another. No member carries another service's text\: a handler words a reason itself, in `message`, a `reason` or a typed `detail`, from facts it checked.

A refusal sent as written before the binder reads a `Keyed` row's idempotency slot carries `pre_lookup` in the document's `x-error-codes`\: it reports nothing about the key, so a resend under the same key may run. Whether the request had an effect is `no_effect`'s alone, which a `pre_lookup` code may lack, such as a guard's throttle that still counts the request. A `Keyed` row's own code is never `pre_lookup`.

`outcome_unknown` (502) answers a write whose effect is not known\: it may have run, so the person reads its result before sending it again. A row's union holds it exactly when the row can answer it. On a `Keyed` row the binder answers it to a run whose outcome the store does not establish, and a resend under the key replays the record that run committed or runs once more; it is httpwire's own code, never kept from a handler. Whether a `Keyed` client resends under the same `Idempotency-Key` is the client's choice. Any other write answers it through an `Owners` mapping that sends a store's unknown-commit error to it. A row that records an outside write's state answers a success naming that state, never `outcome_unknown`.

`action_unresolved` (409, `no_effect`) is a handler's refusal of a press while an earlier act on the same object has no settled outcome (app API layer guide 4.7); httpwire never answers it on its own. Its detail, `ActionUnresolved` in Go, carries `action_id`, the row that holds that act's state, and `since`, the time of the press it waits on. The code has no fixed delay\: an answer carries `retry_after_ms` and `Retry-After` when the handler sets `Error.RetryAfter` to the time left in the act's bound. An app's catalog set may give it other words but not another detail type. A `Keyed` row's handler that answers it keeps it, so a resend under the key replays it.

### The wire version

Every answer carries `Wire-Version`, whatever a handler set. A write may send it too\: a write that names another one answers `wire_mismatch` (409), and so does a `Keyed` write naming none; any other request naming none passes. The binder answers `wire_mismatch` before any handler, so a client reads it as a refusal with `no_effect` and `pre_lookup` whatever the document says; any other answer to a write under another version is unknown to it.

The wire version is the first 16 lowercase hex characters of the SHA-256 of the committed document's bytes. Any edit to them moves it, a description's or the layout's included, so a release that changes only the document's text has a new wire version too.

### Request ids

`X-Request-Id` goes both ways. An API answers with its context's id when that is valid, else the request's first `X-Request-Id` when that is valid, else a fresh one; a `Keyed` row's request always gets a fresh one, never the inbound one. A refusal written in front of the APIs, as `ListenerResponder` writes one, or by `Catalog.WriteError` outside an API reads no inbound header\: its id is the context's when valid, else the valid id the response already holds when it holds only one, else a fresh one. Every answer's `X-Request-Id` is this request's id, whatever a handler set, and a refusal's `request_id` is the same id, except that a replayed answer's body keeps the first request's.

### Caching, waits and HTTP versions

Every answer carries `Cache-Control: no-store`, refusals, replays and bodiless answers included, whatever a handler set; a stream its producer writes carries `Cache-Control: no-store, no-transform`, so no compliant proxy transforms its events; one may still buffer them.

A refusal that carries a wait carries `Retry-After` in whole seconds, rounded up; the envelope's `retry_after_ms` gives the wait in milliseconds, rounded up. Every 429 has one. A `Retry-After` set in front of the server's writer, such as by a listener-wide rate limiter, can come with no `retry_after_ms`. The server's guide, [Answers and errors](https://github.com/cplieger/go/blob/dev/httpwire/docs/binder.md#answers-and-errors), says when a refusal carries a wait.

A row may also take request headers of its own, each an `in: header` parameter of its operation. A header name matches in any case. Each takes one value, and a required one missing, one sent twice, or a value outside its schema answers `bad_header` (400) with no `fields`, since a header name is never a field path. No row takes `Wire-Version`, `Wire-Passive`, `Account-Expect`, `X-Request-Id`, `Idempotency-Key`, `If-Match`, `If-None-Match`, a credential, body framing or connection header, or `Client-Version` as its own.

A client sends `Wire-Passive: ?1` on a read it starts on its own, such as the change feed's re-read after a `changed` frame or its catch-up, so the server counts the read as a poll, not as the person's activity. The first read when a view opens and a read the person asks for carry none. Only `?1` marks a read passive; the app's guard decides what counts as activity. Every row accepts it, and it changes nothing in the answer.

A `Raw` row answers over HTTP/1.1 or HTTP/2 only\: an HTTP/1.0 request to one answers `http11_required` (426, `no_effect` and `pre_lookup`) with `Upgrade: HTTP/1.1` and `Connection: Upgrade, close`, since HTTP/1.0 reads a closed connection as the answer's end and a cut download would read as whole. Every other row serves HTTP/1.0.

### How the TypeScript client reads an answer

`clientRequest` answers by the first of these rules that applies, and a failure is returned, never thrown.

#### Rule 1

`invalid`, with nothing sent\: an `undefined` spec; a spec whose method and path, as URL parsing resolves it with its dot segments, do not match its `route` (a HEAD matches its GET row's route, each `{name}` one non-empty segment, the path on the page's origin without userinfo); an `answers` status outside 2xx, `ifNoneMatch` on a method other than GET, a header `Headers` refuses, one named twice in any case, or one the transport sets; `replay` on a GET or HEAD, beside `setsAccount` or `ifNoneMatch`, or with a bytes body or answer; a spec with `replay` and no `opts.key` or one that is not 22 to 255 base64url characters, or without `replay` and with an `opts.key`; a `wire` that is not 16 lowercase hex digits; and an `opts.expect` that is no sf-string.

#### Rule 2

`network`, `timeout`, `cancelled`\: `network` and `timeout` mean no answer arrived; `cancelled` is the caller's signal firing, or an answer discarded because the signed-in account changed during the call (any answer to a read, or a write's 2xx or 3xx). `sent` is false only when the signal or the timeout had already fired before `fetch` was called; on a write, `sent: true` leaves the outcome unknown.

#### Rule 3

A redirect, either the browser's opaque one (the status-0 answer with no headers that is all `redirect: "manual"` lets a script see) or the 301, 302, 303, 307 or 308 itself in a runtime that does not filter it, such as Node\: `unexpected`, status 0.

#### Rule 4

Authority, before any success, 304 or envelope. Rules 5 to 7 read only an answer carrying a well-formed `Wire-Version`, which on a write must equal the spec's `wire` it sent. An answer with none, a malformed one, two combined (`a, b`), or on a write one other than the spec's `wire`, is `unexpected` with its status, a 304 or an envelope included. The one exception is a write's JSON 409 under another well-formed version whose envelope's code is `wire_mismatch`\: the binder answers it before any handler under every version, so it is `http` and the write ran nothing. A well-formed other version on a GET or HEAD is accepted and tells the page a new API version is out. The listener's own refusals in front of the API, such as `non_canonical_path` or `host_not_allowed`, carry the API's version when the app builds its writers with httpwire's `api.Responder()`, so they read as `http` like a row's own.

#### Rule 5

304 to a spec carrying `ifNoneMatch` (sent as `If-None-Match`)\: `{ok: true, status: 304, notModified: true, headers}`, before any success check or body read. A 304 to any other spec is `decode`.

#### Rule 6

A 2xx in `spec.answers`\: its body is decoded with `decode(body, response.status)`, read as `answers` declares for that status\: a `Blob` for `bytes`, the parsed JSON for `json`, `undefined` for `none`, which must be empty. A `types` entry carries no parameters, and the transport compares a media type by type and subtype alone. JSON is read as UTF-8 with a fatal decoder and refused when it names a member twice or holds a number token that rounds onto an integer it does not spell (`9007199254740993`). A wrong media type or a `decode` that throws is `decode`.

#### Rule 7

A 4xx or 5xx envelope\: `http` when `spec.codes` lists its code and `refused` otherwise, keeping its status, code and envelope. An `http` result also carries the envelope's `upstream` and `detail` when the envelope has them, and never invents one it lacks.

#### Rule 8

Any other 4xx or 5xx\: `unexpected`, with its status.

#### Rule 9

Anything else, such as an undeclared 2xx or a 300\: `decode`.

#### Body reads that fail

A body read that fails after the headers, under rule 6 or 7, is `truncated`, or `cancelled` or `timeout` when the caller's signal or the timeout aborted it.

## Area `document`

The API's own description\: its OpenAPI document, its reference page and its API catalog.

### `GET /.well-known/api-catalog` document.api\_catalog

Read the API catalog

Answers the RFC 9727 API catalog, which links this API's document and reference.

Access\: public\: no credential

Adapter\: `document`

Answers of document.api\_catalog

| Status | Answer |
| --- | --- |
| 200 OK | bytes of `application/linkset+json` |

Errors of document.api\_catalog

| Status | Code | No effect | Before lookup | Adapter | Body | Remediation |
| --- | --- | --- | --- | --- | --- | --- |
| 400 | `forwarded_proto_required` | yes | yes | | [the error envelope](#the-error-envelope) | Set the proxy to replace X-Forwarded-Proto with the scheme its client used, as exactly one field, and to take credentials only over its client's HTTPS. |
| 400 | `idempotency_key_unsupported` | yes | yes | | [the error envelope](#the-error-envelope) | Resend without the Idempotency-Key header; this endpoint does not take one. |
| 400 | `non_canonical_path` | yes | yes | | [the error envelope](#the-error-envelope) | Resend the path exactly as the API documents it, with no empty, "." or ".." segment, written or percent-encoded, no percent-encoded "/" or "\\" inside a segment, and every byte but a letter, a digit and -.\_\~\!\$\&'()\*+,;=\:\@ percent-encoded. |
| 403 | `auth_https_required` | yes | yes | | [the error envelope](#the-error-envelope) | Resend the request over HTTPS. |
| 403 | `cross_origin_refused` | yes | yes | | [the error envelope](#the-error-envelope) | Send the request from a page served by this server's own origin. |
| 403 | `host_not_allowed` | yes | yes | | [the error envelope](#the-error-envelope) | Add this request's host name to ALLOWED\_HOSTS, or use a host name it lists. |
| 403 | `loopback_only` | yes | yes | | [the error envelope](#the-error-envelope) | Call this endpoint from the server's own host. |
| 404 | `not_found` | yes | no | | [the error envelope](#the-error-envelope) | Check the path; nothing is served at it. |
| 405 | `method_not_allowed` | no | no | | [the error envelope](#the-error-envelope) | Resend with a method the Allow header lists. |
| 426 | `http11_required` | yes | yes | | [the error envelope](#the-error-envelope) | Retry over HTTP/1.1 or HTTP/2. |
| 500 | `internal_error` | no | no | | [the error envelope](#the-error-envelope) | The request may have run\: check its result before sending it again; if it fails again, report its request id. |
| 500 | `internal_not_run` | yes | yes | | [the error envelope](#the-error-envelope) | The server failed before running the request, and nothing ran. Retry it; if it fails again, report its request id. |

### `GET /api/openapi.json` document.get

Read the API document

Answers this API's committed OpenAPI document.

Access\: public\: no credential

Adapter\: `document`

Answers of document.get

| Status | Answer |
| --- | --- |
| 200 OK | JSON any JSON value |

Errors of document.get

| Status | Code | No effect | Before lookup | Adapter | Body | Remediation |
| --- | --- | --- | --- | --- | --- | --- |
| 400 | `forwarded_proto_required` | yes | yes | | [the error envelope](#the-error-envelope) | Set the proxy to replace X-Forwarded-Proto with the scheme its client used, as exactly one field, and to take credentials only over its client's HTTPS. |
| 400 | `idempotency_key_unsupported` | yes | yes | | [the error envelope](#the-error-envelope) | Resend without the Idempotency-Key header; this endpoint does not take one. |
| 400 | `non_canonical_path` | yes | yes | | [the error envelope](#the-error-envelope) | Resend the path exactly as the API documents it, with no empty, "." or ".." segment, written or percent-encoded, no percent-encoded "/" or "\\" inside a segment, and every byte but a letter, a digit and -.\_\~\!\$\&'()\*+,;=\:\@ percent-encoded. |
| 403 | `auth_https_required` | yes | yes | | [the error envelope](#the-error-envelope) | Resend the request over HTTPS. |
| 403 | `cross_origin_refused` | yes | yes | | [the error envelope](#the-error-envelope) | Send the request from a page served by this server's own origin. |
| 403 | `host_not_allowed` | yes | yes | | [the error envelope](#the-error-envelope) | Add this request's host name to ALLOWED\_HOSTS, or use a host name it lists. |
| 403 | `loopback_only` | yes | yes | | [the error envelope](#the-error-envelope) | Call this endpoint from the server's own host. |
| 404 | `not_found` | yes | no | | [the error envelope](#the-error-envelope) | Check the path; nothing is served at it. |
| 405 | `method_not_allowed` | no | no | | [the error envelope](#the-error-envelope) | Resend with a method the Allow header lists. |
| 426 | `http11_required` | yes | yes | | [the error envelope](#the-error-envelope) | Retry over HTTP/1.1 or HTTP/2. |
| 500 | `internal_error` | no | no | | [the error envelope](#the-error-envelope) | The request may have run\: check its result before sending it again; if it fails again, report its request id. |
| 500 | `internal_not_run` | yes | yes | | [the error envelope](#the-error-envelope) | The server failed before running the request, and nothing ran. Retry it; if it fails again, report its request id. |

### `GET /api/reference` document.reference

Read the API reference

Answers the reference page rendered from this API's OpenAPI document.

Access\: public\: no credential

Adapter\: `document`

Answers of document.reference

| Status | Answer |
| --- | --- |
| 200 OK | bytes of `text/html` |

Errors of document.reference

| Status | Code | No effect | Before lookup | Adapter | Body | Remediation |
| --- | --- | --- | --- | --- | --- | --- |
| 400 | `forwarded_proto_required` | yes | yes | | [the error envelope](#the-error-envelope) | Set the proxy to replace X-Forwarded-Proto with the scheme its client used, as exactly one field, and to take credentials only over its client's HTTPS. |
| 400 | `idempotency_key_unsupported` | yes | yes | | [the error envelope](#the-error-envelope) | Resend without the Idempotency-Key header; this endpoint does not take one. |
| 400 | `non_canonical_path` | yes | yes | | [the error envelope](#the-error-envelope) | Resend the path exactly as the API documents it, with no empty, "." or ".." segment, written or percent-encoded, no percent-encoded "/" or "\\" inside a segment, and every byte but a letter, a digit and -.\_\~\!\$\&'()\*+,;=\:\@ percent-encoded. |
| 403 | `auth_https_required` | yes | yes | | [the error envelope](#the-error-envelope) | Resend the request over HTTPS. |
| 403 | `cross_origin_refused` | yes | yes | | [the error envelope](#the-error-envelope) | Send the request from a page served by this server's own origin. |
| 403 | `host_not_allowed` | yes | yes | | [the error envelope](#the-error-envelope) | Add this request's host name to ALLOWED\_HOSTS, or use a host name it lists. |
| 403 | `loopback_only` | yes | yes | | [the error envelope](#the-error-envelope) | Call this endpoint from the server's own host. |
| 404 | `not_found` | yes | no | | [the error envelope](#the-error-envelope) | Check the path; nothing is served at it. |
| 405 | `method_not_allowed` | no | no | | [the error envelope](#the-error-envelope) | Resend with a method the Allow header lists. |
| 426 | `http11_required` | yes | yes | | [the error envelope](#the-error-envelope) | Retry over HTTP/1.1 or HTTP/2. |
| 500 | `internal_error` | no | no | | [the error envelope](#the-error-envelope) | The request may have run\: check its result before sending it again; if it fails again, report its request id. |
| 500 | `internal_not_run` | yes | yes | | [the error envelope](#the-error-envelope) | The server failed before running the request, and nothing ran. Retry it; if it fails again, report its request id. |

## Area `dumps`

A dump run dumps and verifies every configured database once.

### `POST /api/dumps/run` dumps.run

Run a dump of every database

Dumps and verifies every database in `DB_SPECS` once and answers with that run's results when it ends, which can take minutes, after any rerun a one-shot `run` asked for meanwhile. Send the token `AUTH_TOKEN` or `AUTH_TOKEN_FILE` sets as `Authorization: Bearer <token>`. With neither set, every request that reaches the token check is refused `unauthorized`. A client past its failed-token limit is answered `too_many_auth_failures` before the API, and a token over its request rate `rate_limited`. The body is not used. A client that disconnects does not stop the run. A run in which any database failed answers `dump_failed`, whose `detail` counts the databases and the failures and lists the first failed ones; the log holds a line for every database.

Access\: an API key

Credentials\: `auth_token` (HTTP bearer)

Parameters of dumps.run

| Name | In | Required | Type | Constraints | Description |
| --- | --- | --- | --- | --- | --- |
| `Wire-Version` | header | no | string | exactly `16` characters; pattern `"^[\\x20-\\x7E]*$"` | |
| `Account-Expect` | header | no | string | at least `2` characters; pattern `"^[\\x20-\\x7E]*$"` | The account the request was built for, as an RFC 9651 String\: the Account-Hint of the answer the screen was built from, "" signed out. Required on a write by a signed-in session; a write with no principal may omit it. A request authenticated by anything but a session must omit it. A malformed value, or one naming another account, is refused account\_mismatch. |

Answers of dumps.run

| Status | Answer |
| --- | --- |
| 200 OK | JSON [`DumpRun`](#shape-dumprun) |

Errors of dumps.run

| Status | Code | No effect | Before lookup | Adapter | Body | Remediation |
| --- | --- | --- | --- | --- | --- | --- |
| 400 | `forwarded_proto_required` | yes | yes | | [the error envelope](#the-error-envelope) | Set the proxy to replace X-Forwarded-Proto with the scheme its client used, as exactly one field, and to take credentials only over its client's HTTPS. |
| 400 | `idempotency_key_unsupported` | yes | yes | | [the error envelope](#the-error-envelope) | Resend without the Idempotency-Key header; this endpoint does not take one. |
| 400 | `non_canonical_path` | yes | yes | | [the error envelope](#the-error-envelope) | Resend the path exactly as the API documents it, with no empty, "." or ".." segment, written or percent-encoded, no percent-encoded "/" or "\\" inside a segment, and every byte but a letter, a digit and -.\_\~\!\$\&'()\*+,;=\:\@ percent-encoded. |
| 401 | `unauthorized` | yes | yes | | [the error envelope](#the-error-envelope) | Set AUTH\_TOKEN or AUTH\_TOKEN\_FILE on pg-autodump, then send that token as Authorization\: Bearer \<token\>. |
| 403 | `auth_https_required` | yes | yes | | [the error envelope](#the-error-envelope) | Resend the request over HTTPS. |
| 403 | `cross_origin_refused` | yes | yes | | [the error envelope](#the-error-envelope) | Send the request from a page served by this server's own origin. |
| 403 | `host_not_allowed` | yes | yes | | [the error envelope](#the-error-envelope) | Add this request's host name to ALLOWED\_HOSTS, or use a host name it lists. |
| 403 | `loopback_only` | yes | yes | | [the error envelope](#the-error-envelope) | Call this endpoint from the server's own host. |
| 404 | `not_found` | yes | no | | [the error envelope](#the-error-envelope) | Check the path; nothing is served at it. |
| 405 | `method_not_allowed` | no | no | | [the error envelope](#the-error-envelope) | Resend with a method the Allow header lists. |
| 409 | `account_mismatch` | yes | yes | | [the error envelope](#the-error-envelope) | Another account is signed in on this server now; reload, then act again as that account or sign in again. |
| 409 | `wire_mismatch` | yes | yes | | [the error envelope](#the-error-envelope) | Reload the client\: the server's API changed since it loaded. |
| 429 | `dump_in_progress` | yes | no | | [the error envelope](#the-error-envelope) | Wait for the running dump to finish, then send the request again. |
| 429 | `rate_limited` | yes | yes | | [the error envelope](#the-error-envelope) | Wait for the Retry-After delay, then retry. |
| 429 | `too_many_auth_failures` | yes | yes | | [the error envelope](#the-error-envelope) | Wait for the Retry-After delay, then send the token AUTH\_TOKEN or AUTH\_TOKEN\_FILE sets as Authorization\: Bearer \<token\>. With neither set, set one on pg-autodump and restart it first. |
| 500 | `cycle_coordination_failed` | yes | no | | [`Envelope.cycle_coordination_failed`](#shape-envelopecycle_coordination_failed) | Read the 'cycle coordination failed' line in pg-autodump's log, fix what it names, then send the request again. |
| 500 | `dump_failed` | no | no | | [`Envelope.dump_failed`](#shape-envelopedump_failed) | Read the failed databases in detail and each database's 'dump \<outcome\>' line in pg-autodump's log, fix what failed, then run again. |
| 500 | `internal_error` | no | no | | [`Envelope.internal_error`](#shape-envelopeinternal_error) | The request may have run\: check its result before sending it again; if it fails again, report its request id. |
| 500 | `internal_not_run` | yes | yes | | [`Envelope.internal_not_run`](#shape-envelopeinternal_not_run) | The server failed before running the request, and nothing ran. Retry it; if it fails again, report its request id. |
| 500 | `no_databases_configured` | no | no | | [`Envelope.no_databases_configured`](#shape-envelopeno_databases_configured) | Set DB\_SPECS to the databases to dump, then restart pg-autodump. |
| 503 | `shutting_down` | yes | no | | [the error envelope](#the-error-envelope) | Send the request again once pg-autodump has restarted. |

## Shapes

### Shape `DatabaseResult`

An answer may carry members not listed here; a client ignores them.

Members of DatabaseResult

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `bytes` | integer | yes | `0` to `9007199254740991` |
| `database` | string | yes | `1` to `255` bytes |
| `detail` | string | yes | at most `1024` bytes |
| `host` | string | yes | `1` to `255` bytes |
| `outcome` | [`Outcome`](#shape-outcome) | yes | |
| `port` | integer | yes | `0` to `65535` |

### Shape `DumpFailure`

An answer may carry members not listed here; a client ignores them.

Members of DumpFailure

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `databases` | integer | yes | `0` to `65536` |
| `failed` | integer | yes | `0` to `65536` |
| `failures` | array of [`FailedDatabase`](#shape-faileddatabase) | yes | `1` to `20` items |

### Shape `DumpRun`

An answer may carry members not listed here; a client ignores them.

Members of DumpRun

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `databases` | array of [`DatabaseResult`](#shape-databaseresult) | yes | `1` to `65536` items |

### Shape `Envelope.cycle_coordination_failed`

An answer may carry members not listed here; a client ignores them.

Members of Envelope.cycle\_coordination\_failed

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `code` | `"cycle_coordination_failed"` | yes | |
| `detail` | never sent | no | |
| `fields` | array of [`EnvelopeField`](#shape-envelopefield) | no | |
| `message` | string | yes | |
| `reason` | string | no | |
| `remediation` | string | yes | |
| `request_id` | string | yes | |
| `retry_after_ms` | integer | no | `0` to `9007199254740991` |
| `upstream` | [`Upstream`](#shape-upstream) | no | |

### Shape `Envelope.dump_failed`

An answer may carry members not listed here; a client ignores them.

Members of Envelope.dump\_failed

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `code` | `"dump_failed"` | yes | |
| `detail` | [`DumpFailure`](#shape-dumpfailure) | no | |
| `fields` | array of [`EnvelopeField`](#shape-envelopefield) | no | |
| `message` | string | yes | |
| `reason` | string | no | |
| `remediation` | string | yes | |
| `request_id` | string | yes | |
| `retry_after_ms` | integer | no | `0` to `9007199254740991` |
| `upstream` | [`Upstream`](#shape-upstream) | no | |

### Shape `Envelope.internal_error`

An answer may carry members not listed here; a client ignores them.

Members of Envelope.internal\_error

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `code` | `"internal_error"` | yes | |
| `detail` | never sent | no | |
| `fields` | array of [`EnvelopeField`](#shape-envelopefield) | no | |
| `message` | string | yes | |
| `reason` | string | no | |
| `remediation` | string | yes | |
| `request_id` | string | yes | |
| `retry_after_ms` | integer | no | `0` to `9007199254740991` |
| `upstream` | [`Upstream`](#shape-upstream) | no | |

### Shape `Envelope.internal_not_run`

An answer may carry members not listed here; a client ignores them.

Members of Envelope.internal\_not\_run

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `code` | `"internal_not_run"` | yes | |
| `detail` | never sent | no | |
| `fields` | array of [`EnvelopeField`](#shape-envelopefield) | no | |
| `message` | string | yes | |
| `reason` | string | no | |
| `remediation` | string | yes | |
| `request_id` | string | yes | |
| `retry_after_ms` | integer | no | `0` to `9007199254740991` |
| `upstream` | [`Upstream`](#shape-upstream) | no | |

### Shape `Envelope.no_databases_configured`

An answer may carry members not listed here; a client ignores them.

Members of Envelope.no\_databases\_configured

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `code` | `"no_databases_configured"` | yes | |
| `detail` | never sent | no | |
| `fields` | array of [`EnvelopeField`](#shape-envelopefield) | no | |
| `message` | string | yes | |
| `reason` | string | no | |
| `remediation` | string | yes | |
| `request_id` | string | yes | |
| `retry_after_ms` | integer | no | `0` to `9007199254740991` |
| `upstream` | [`Upstream`](#shape-upstream) | no | |

### Shape `EnvelopeField`

An answer may carry members not listed here; a client ignores them.

Members of EnvelopeField

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `code` | string | yes | |
| `message` | string | yes | |
| `path` | string | yes | |
| `range` | [`EnvelopeRange`](#shape-enveloperange) | no | |

### Shape `EnvelopeRange`

An answer may carry members not listed here; a client ignores them.

Members of EnvelopeRange

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `max` | integer | no | `-9007199254740991` to `9007199254740991` |
| `min` | integer | no | `-9007199254740991` to `9007199254740991` |
| `of` | [`RangeUnit`](#shape-rangeunit) | yes | |

### Shape `FailedDatabase`

An answer may carry members not listed here; a client ignores them.

Members of FailedDatabase

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `database` | string | yes | `1` to `255` bytes |
| `host` | string | yes | `1` to `255` bytes |
| `outcome` | [`Outcome`](#shape-outcome) | yes | |

### Shape `Outcome`

Type\: one of `"ok"`, `"empty"`, `"truncated"`, `"timeout"`, `"killed"`, `"pg_error"`, `"connect_error"`, `"auth_error"`, `"version_mismatch"`, `"other"`, `"duplicate"`, `"invalid"`, `"mkdir_failed"`, `"rename_failed"`, `"skipped"`

### Shape `RangeUnit`

Type\: one of `"value"`, `"characters"`, `"bytes"`, `"items"`

### Shape `Upstream`

An answer may carry members not listed here; a client ignores them.

Members of Upstream

| Member | Type | Required | Constraints |
| --- | --- | --- | --- |
| `service` | string | yes | |
| `status` | integer | no | `100` to `599` |

Generated by wiregen from the OpenAPI document; wire version `a803d5d203e0296f`.
