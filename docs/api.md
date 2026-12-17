# HTTP API

The HTTP API is served by `server`. Development exposes it directly on
`http://localhost:8080`. Production exposes it through Nginx under `/api/...`;
for example, development `GET /workflows` maps to production
`GET /api/workflows`.

All non-auth application routes require a valid session cookie. Mutating routes
also require CSRF validation. Browser clients get the session and CSRF cookies
from login or registration.

Internal cleanup attempts, completion receipts and administrative redrive use
admin-authorized gRPC messages in [jobs.proto](../proto/jobs/jobs.proto), not public
HTTP endpoints. Their repair reason and authenticated audit actor do not extend
this document's public request/response schemas. See the
[operations runbook](operations.md) for redrive and audit inspection.

## Common Behavior

### Headers

- `Content-Type: application/json` for JSON request bodies.
- `Idempotency-Key: <unique-key>` is required for retry-prone mutations:
  - `POST /auth/register`
  - `POST /workflows`
  - `PUT /workflows/{workflow_id}`
  - `POST /workflows/{workflow_id}/jobs/schedule`

Use a stable idempotency key when retrying the same user action. Use a new key
for a new action. Keys are valid UTF-8, contain 1–255 bytes after trimming only
outer ASCII spaces, and cannot contain Unicode control characters. The same key
and normalized request replays the successful result; changed input returns
`409 Conflict`. A different key always represents a distinct command.

Durable protocol operations are stable values:

| Scope | Operation | Identity | Retention |
|---|---|---|---|
| `public` | `user.register` | HTTP header | 24 hours |
| `user:<id>` | `workflow.create` | HTTP header | 24 hours |
| `user:<id>` | `workflow.update:<workflow-id>` | HTTP header | 24 hours |
| `user:<id>` | `job.schedule.manual:<workflow-id>` | HTTP header | 24 hours |
| `workflow:<id>` | `job.schedule.automatic` | Event identity | Configurable, 14 days by default |
| `user:<id>` | `notification.create` | Event identity | Configurable, 14 days by default |
| `job:<id>` | `job.cancel` | Job termination identity | Configurable, 14 days by default |
| `worker:<process-id>` | `job.claim` | Derived command | 24 hours |
| `job:<id>` | `job.attach_container` | Random command | 24 hours |
| `job:<id>` | `job.complete` | Random command | 24 hours |
| `job:<id>` | `job.fail` | Random command | 24 hours |
| `job:<id>` | `job.cancel_claimed` | Random command | 24 hours |
| `job:<id>` | `job.release_for_retry` | Random command | 24 hours |
| `worker:<process-id>` | `job.recover_expired_leases` | Random recovery wave | 24 hours |

### Status Mapping

The server maps gRPC errors to HTTP status codes. Important cases:

- `400 Bad Request`: invalid input, invalid filters, missing idempotency key.
- `401 Unauthorized`: missing or invalid session.
- `403 Forbidden`: permission denied.
- `404 Not Found`: resource not found.
- `409 Conflict`: already exists or aborted operation.
- `412 Precondition Failed`: state precondition failed, including disabled log
  retention on retained log read/search routes. SSE stream-open failures are
  sent as `event: error` frames after stream headers are written.
- `429 Too Many Requests`: resource exhausted.
- `503 Service Unavailable`: downstream service unavailable.
- `504 Gateway Timeout`: the downstream RPC reported that its deadline expired.

## Authentication

### Register

`POST /auth/register`

Body:

```json
{
  "email": "user@example.com",
  "password": "BlueFalcon$22Dances!"
}
```

Creates the user, issues a session cookie, and returns `201 Created`. Emails are
trimmed and lowercased; registration passwords need 8–72 characters with a
zxcvbn score of at least 3 and must not match the bundled common-password dictionary.
A replay
returns the same account but always issues fresh authentication material.

### Login

`POST /auth/login`

Body:

```json
{
  "email": "user@example.com",
  "password": "BlueFalcon$22Dances!"
}
```

Issues a session cookie and returns `201 Created`.

### Logout

`POST /auth/logout`

Deletes the session and CSRF cookies and returns `204 No Content`.
 
### Validate Session

`POST /auth/validate`

Returns `200 OK` when the current session and CSRF token are valid.

## Users

### Get Current User

`GET /users`

Returns the current user's profile and preference data.

### Update Current User

`PUT /users`

Body:

```json
{
  "notification_preference": "ALL"
}
```

Returns `204 No Content`. Only `notification_preference` (`ALERTS`, `ALL`, `NONE`) is accepted.

## Workflows

Workflow kinds:

- `HEARTBEAT`: no execution logs and `log_retention` must be disabled.
- `CONTAINER`: executes a container workload and may retain logs.

Build statuses:

- `QUEUED`
- `STARTED`
- `COMPLETED`
- `FAILED`
- `CANCELED`

### Cron schedules

Every workflow is scheduled by a required `cron_expression` evaluated in its
`timezone`.

The expression is standard five-field cron — minute (`0`–`59`), hour (`0`–`23`),
day of month (`1`–`31`), month (`1`–`12` or `JAN`–`DEC`), day of week (`0`–`6`
or `SUN`–`SAT`, `0` is Sunday; `7` is rejected) — with lists, ranges, steps
(including `N/step`, which runs from `N` through the field maximum, e.g.
minute `2/15` is 2, 17, 32, 47; a step value must be positive and at most
`10000`), and case-insensitive month/weekday names.
When both day-of-month and day-of-week are restricted, a day matches when
either field matches; `*/1` in either field counts as unrestricted (star) for
this rule, so `0 0 */1 * MON` runs on Mondays only. The descriptors `@yearly`,
`@annually`, `@monthly`, `@weekly`, `@daily`, `@midnight`, and `@hourly` are
accepted and are case-sensitive: they must be lowercase (`@Daily` is rejected).
`@every`, `TZ=` / `CRON_TZ=` prefixes, the Quartz-style `?` placeholder, signed
values such as `+5`, empty list elements, and a seconds field are rejected;
the finest cadence is one minute. Examples: `*/15 * * * *` (every 15 minutes),
`0 9 * * MON-FRI` (weekdays at 09:00), `@daily` (midnight).

An expression with no occurrence within the search horizon — for example
`0 0 30 2 *` (February 30) or `0 0 31 4 *` (April 31) — is rejected with
`400` at create and update time instead of being stored as a schedule that
would never run. February 29 is accepted, including across a century boundary
(2096 to 2104). The expression is normalized (trimmed, internal whitespace
collapsed to single spaces) and the normalized form is at most 256 characters;
the timezone is trimmed and at most 64 characters. Canonical-equivalent respellings (a descriptor versus its expanded form,
`MON` versus `1`, reordered lists) and timezone aliases are canonicalized
for change detection and idempotency hashing, so they are not a schedule
change. Semantically equal forms with different field sets, such as
`1-31` versus `*` in the day-of-month field, count as a change.

`timezone` is an IANA time zone name such as `America/New_York`. An empty or
omitted timezone means `UTC`; aliases are canonicalized (for example
`Etc/UTC` is stored as `UTC` and `US/Eastern` as `America/New_York`), and
responses always return the stored canonical name non-empty. Host-dependent
names such as `Local` (in any letter case) are rejected. The
expression is evaluated as local wall-clock time in that zone, so a 09:00
weekday schedule in `America/New_York` stays at 09:00 local time across
daylight-saving changes while its UTC instant shifts. A local time in the
spring-forward gap does not occur that day; a local time repeated at fall-back
fires once, at its first instant — even if the workflow becomes ready or a job
is claimed during the second fold, that day's ambiguous time does not fire
again.

The first automatic run is the first occurrence strictly after build
completion, not after creation; occurrences that pass while building are not
caught up. For a schedule-only change to an already-built workflow (no
rebuild), the first run under the new schedule is the first occurrence strictly
after the update. Edits that neither change the schedule nor trigger a
rebuild do not move an already queued run; an edit that triggers a rebuild
re-anchors the first run to the first occurrence strictly after the rebuild
completes. Each follow-up is anchored at the later of the previous run's
`scheduled_at` and its claim time: coalescing applies to delayed dispatch or
start, so occurrences missed while a claim was delayed (downtime, backlog)
coalesce into that run instead of bursting to catch up. Execution duration
does not coalesce — the anchor is claim time, not completion time, so a long
run claimed on time does not by itself skip later occurrences. See the
[scheduling guide](../static/content/docs/concepts/scheduling.mdx) for the
canonical syntax and semantics.

### List Workflows

`GET /workflows`

Query parameters:

- `cursor`: pagination cursor.
- `query`: text query, max 100 characters.
- `kind`: `HEARTBEAT` or `CONTAINER`.
- `build_status`: one of the build statuses above.
- `terminated`: boolean string.

Invalid filter values return `400 Bad Request`; `build_status` cannot be
combined with `terminated=true`.

Response includes `workflows` and `cursor`. Each workflow item always carries
`cron_expression` and a non-empty canonical `timezone`.

### Create Workflow

`POST /workflows`

Requires `Idempotency-Key`.

Body:

```json
{
  "name": "nightly-report",
  "payload": "{\"image\":\"alpine:latest\",\"cmd\":[\"echo\",\"hello\"]}",
  "kind": "CONTAINER",
  "cron_expression": "0 2 * * *",
  "timezone": "America/New_York",
  "max_consecutive_job_failures_allowed": 3,
  "log_retention": true
}
```

Fields:

- `name`: display name, 1–255 characters.
- `payload`: workflow-kind-specific JSON string.
- `kind`: `HEARTBEAT` or `CONTAINER`.
- `cron_expression`: required five-field cron expression or supported
  lowercase descriptor, at most 256 characters after whitespace normalization;
  see [Cron schedules](#cron-schedules) for ranges and rejected forms.
- `timezone`: optional IANA time zone name, at most 64 characters after
  trimming; empty or omitted means `UTC`, host-dependent names such as
  `Local` are rejected, and the stored value is the canonical name.
- `max_consecutive_job_failures_allowed`: failure threshold before workflow behavior changes.
- `log_retention`: optional. `CONTAINER` defaults to retained logs when unset;
  `HEARTBEAT` persists with retention disabled.

Returns `201 Created` with the workflow ID.

### Get Workflow

`GET /workflows/{workflow_id}`

Returns workflow fields including:

- `id`
- `name`
- `payload`
- `kind`
- `build_status`
- `cron_expression`: the normalized stored expression.
- `timezone`: the canonical stored IANA name, always non-empty.
- `consecutive_job_failures_count`
- `max_consecutive_job_failures_allowed`
- `created_at`
- `updated_at`
- `terminated_at`
- `log_retention`
- `generation`
- `resolved_image_ref` and `resolved_image_digest` for container workflows,
  omitted when empty

### Update Workflow

`PUT /workflows/{workflow_id}`

Requires `Idempotency-Key`.

Body:

```json
{
  "name": "nightly-report",
  "payload": "{\"image\":\"alpine:latest\",\"cmd\":[\"echo\",\"updated\"]}",
  "cron_expression": "0 */2 * * *",
  "timezone": "America/New_York",
  "max_consecutive_job_failures_allowed": 3
}
```

Update replaces the whole workflow definition. Fields follow the create rules
and ranges in [Cron schedules](#cron-schedules): `cron_expression` is required
(at most 256 characters after normalization).

> **Warning:** `timezone` is not preserved by omission. An empty or omitted
> `timezone` on update resets the workflow to `UTC`. Always resend the current
> timezone (at most 64 characters; host-dependent names such as `Local` are
> rejected) to keep a non-UTC
> schedule.

A schedule-only change to an already-built workflow re-anchors the first run
to the first occurrence strictly after the update; an update that neither
changes the schedule (a canonical-equivalent respelling or timezone alias is not a
schedule change) nor triggers a rebuild does not move an already queued run.
An update that triggers a rebuild re-anchors the first run to the first
occurrence strictly after the rebuild completes.

Returns `204 No Content`.

### Terminate Workflow

`PATCH /workflows/{workflow_id}`

Terminates the workflow and returns `204 No Content`.

### Delete Workflow

`DELETE /workflows/{workflow_id}`

Deletes a terminated workflow and returns `204 No Content`. Active workflows or
workflows with active jobs can fail with `412 Precondition Failed`. A missing or
inaccessible workflow, or one concurrently reactivated during deletion, can
return `404 Not Found`. An HTTP `504 Gateway Timeout` leaves the deletion outcome
unknown.

## Jobs

Job statuses:

- `PENDING`
- `QUEUED`
- `RUNNING`
- `COMPLETED`
- `FAILED`
- `CANCELED`

Job triggers:

- `AUTOMATIC`
- `MANUAL`

### List Jobs

`GET /workflows/{workflow_id}/jobs`

Query parameters:

- `cursor`: pagination cursor.
- `status`: job status filter.
- `trigger`: `AUTOMATIC` or `MANUAL`.

Response includes `jobs` and `cursor`. Job entries include `attempts` in list
responses. Failed and canceled entries also include `status_reason_code` and
`status_reason_message` with a normalized, user-safe explanation.

### Manual Schedule

`POST /workflows/{workflow_id}/jobs/schedule`

Requires `Idempotency-Key`.

Schedules an immediate manual job and returns `201 Created` with the job ID.
A manual run does not move the workflow's automatic cron schedule.

An accepted `scheduled_at` is normalized to UTC before storage, so an offset spelling
denotes the instant it stands for rather than its own wall clock. The same applies to
`next_attempt_at` on job release.

### Get Job

`GET /workflows/{workflow_id}/jobs/{job_id}`

Returns:

- `id`
- `workflow_id`
- `status`
- `trigger`
- `scheduled_at`, returned as a UTC instant
- `started_at`
- `completed_at`
- `created_at`
- `updated_at`
- `status_reason_code` for failed and canceled jobs
- `status_reason_message` for failed and canceled jobs

For example:

```json
{
  "id": "01900000-0000-7000-8000-000000000001",
  "workflow_id": "01900000-0000-7000-8000-000000000002",
  "status": "FAILED",
  "status_reason_code": "TIME_LIMIT_EXCEEDED",
  "status_reason_message": "Execution time limit exceeded"
}
```

The reason fields are omitted for non-terminal and completed jobs. Older failed
or canceled records whose cause cannot be determined safely return an
unavailable reason. Raw diagnostic errors are never returned in these fields.

Lease metadata such as lease tokens is internal to worker gRPC APIs and is not
returned by the public HTTP job detail route.

## Job Logs

Log streams:

- `stdout`
- `stderr`
- omit `stream` for all streams.

Log APIs are available only when the workflow supports logs and log retention is
enabled. `HEARTBEAT` workflows do not produce execution logs. If retention is
disabled, retained log read/search routes return `412 Precondition Failed`; live
SSE streams report the failure as an `event: error` frame. Stream and download
failures return a generic `stream failed` message; details are logged
server-side with the trace ID.

### Get Logs

`GET /workflows/{workflow_id}/jobs/{job_id}/logs`

Query parameters:

- `cursor`: pagination cursor.

Returns retained logs from ClickHouse in descending sequence order: latest logs
first, older logs on later cursor pages.

### Search Logs

`GET /workflows/{workflow_id}/jobs/{job_id}/logs/search`

Query parameters:

- `cursor`: pagination cursor.
- `stream`: `stdout` or `stderr`.
- `q`: message search text.

If `q` is omitted, the route returns filtered retained logs by stream. If `q` is
present, Meilisearch matches all of the first ten terms it identifies and
allows typos. Terms after the tenth are ignored. Results are ordered by
descending sequence number. Meilisearch-backed pages contain at most 999 rows.
Continue while a cursor is present, even when a page is shorter because of the
encoded response budget. A log whose highlights alone
would put the encoded record over budget is returned as original text. If a
Meilisearch response exceeds the 8 MiB decoded body limit, the service retries
without highlights and reduces the page size if needed.

### Download Raw Logs

`GET /workflows/{workflow_id}/jobs/{job_id}/logs/raw`

Query parameters:

- `stream`: `stdout` or `stderr`. Omit to include all streams.
- `q`: message search text. The same ten-term limit applies. The export omits highlight markers.

The gateway sends `Cache-Control: no-store` on authenticated reads, including
early errors and supported HEAD requests. Downloads require a terminal job
(`COMPLETED`, `FAILED`, or `CANCELED`). The first page is authorized before
success headers, and later pages recheck visibility. A supported HEAD request
performs the terminal-job and first-page checks, then returns headers without
reading further pages or writing a response body. Before streaming, downstream
cancellation can return `408` if the connection is still open. Both ingress
limits and downstream resource exhaustion can return `429`.

The endpoint sends newline-terminated UTF-8 `application/x-ndjson` records in
ascending sequence order. A `log` record carries `timestamp`, `sequence_num`,
`stream`, `event_id`, and `message_raw`. Exactly one final `complete` record
and clean EOF certify the cursor traversal, including an empty export.
A late failure may send an `error` record. Reject that record, missing or
duplicate completion, trailing records, and incomplete lines.

The dashboard saves TXT, JSON, or JSONL after successful completion. TXT appends
one newline to each raw message. JSON and JSONL save log data without protocol
records and embed valid JSON messages without changing numeric tokens. The
dashboard limits both the received NDJSON and the assembled file to 8 MiB.
Use stream and text filters to narrow larger dashboard exports.

### Stream Live Logs

`GET /workflows/{workflow_id}/jobs/{job_id}/events`

Streams Server-Sent Events for a running job. Production Nginx has a dedicated
no-buffering proxy location for this route:

`/api/workflows/{workflow_id}/jobs/{job_id}/events`

After the SSE headers are sent, stream-open and stream-receive failures are sent
as `event: error` frames on the `text/event-stream` response. For example, a
non-running job or disabled log retention is reported as an SSE error event
rather than an HTTP `412 Precondition Failed` response.

## Notifications

### List Notifications

`GET /notifications`

Query parameters:

- `cursor`: pagination cursor.

Returns notifications for the current user.

### Mark Notifications Read

`PUT /notifications`

Body:

```json
{
  "ids": ["notification-id"]
}
```

Returns `204 No Content`.

Duplicate IDs are ignored. Every distinct ID must exist and belong to the
authenticated user; otherwise the request returns `404 Not Found` without
changing any notification.

## Analytics

Both analytics routes can return `504 Gateway Timeout`. The analytics service's
`GRPC_REQUEST_TIMEOUT` sets the per-request budget and defaults to 500 ms.

### User Analytics

`GET /analytics`

Returns current-user lifetime aggregates:

- `total_workflows`
- `total_jobs`
- `total_joblogs`
- `total_job_execution_duration_ms`
- `total_logged_jobs`
- `total_terminal_duration_ms`
- `total_terminal_logs`
- `workflow_kinds`: the same durable counters grouped by workflow kind
- `top_workflows`: up to 10 workflows ranked by terminal job count; deleted
  workflows retain their aggregate history and use the fallback name
  `Deleted workflow`

The Top 10 cap is enforced by the analytics service rather than by the
dashboard.

### Workflow Analytics

`GET /analytics/{workflow_id}`

Returns workflow aggregate totals:

- `workflow_id`
- `total_job_execution_duration_ms`
- `total_jobs`
- `total_joblogs`
- `total_logged_jobs`
- `total_terminal_duration_ms`
- `total_terminal_logs`

These counters are lifetime aggregates. `total_jobs` counts terminal jobs:
completed, failed, or canceled after starting (jobs canceled before they
started are excluded). `total_job_execution_duration_ms` sums every attempt's
duration in milliseconds, so retries and canceled-after-start attempts count
toward it. `total_logged_jobs` counts terminal jobs whose final attempt
captured at least one log line. `total_terminal_duration_ms` sums only each
terminal job's final-attempt duration, so dividing it by `total_jobs` gives
the average terminal runtime without retry attempts of unfinished jobs.
`total_terminal_logs` sums the final-attempt lines of exactly the
`total_logged_jobs` population, so dividing it by `total_logged_jobs` gives
logs per logged job. `total_joblogs` counts lines captured
on retention-enabled attempts, including retries and recoverable canceled output.
Totals update asynchronously after settlement and may include lines that
failed publication. Workflows with log retention disabled behave like `HEARTBEAT`
workflows: no log events are generated, counted, or stored, while job counts
and execution durations still accumulate. Previously aggregated history is
not erased.
