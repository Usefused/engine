# Scheduled Triggers

Because Fused v1 **Apps** (`fused/apps/*.ts`) are environment-agnostic, recurring schedules are registered outside App source code as **decoupled scheduled triggers** (`fused_triggers`) binding a cron expression and encrypted static input to a target App function (`app_slug`, `entry_name`) and an explicit Execution Grant / Token scope.

One deployed App cleanly serves `staging`, `prod`, or multiple tenant environments simply by attaching distinct triggers bound to each environment's Execution Grant / Bucket.

## Control-Plane Trigger API

Manage decoupled triggers with standard control-plane authentication (`X-API-Key` or CLI/browser login):

```http
POST   /v1/triggers
GET    /v1/triggers
GET    /v1/triggers/{trigger_id}
DELETE /v1/triggers/{trigger_id}
```

### Create a scheduled trigger (`POST /v1/triggers`)

```json
{
  "name": "weekday-billing-report",
  "kind": "schedule",
  "cron_expr": "0 9 * * 1-5",
  "encrypted_input": "<optional-payload>",
  "app_slug": "billing-ops",
  "entry_name": "generateReport",
  "execution_token_id": "550e8400-e29b-41d4-a716-446655440000",
  "enabled": true
}
```

- **`cron_expr`** uses standard 5-field cron syntax (`minute hour day-of-month month weekday`):
  - `0 9 * * *` — daily at 09:00 UTC
  - `0 9 * * 1-5` — weekdays at 09:00 UTC
  - `*/15 * * * *` — every 15 minutes
  - `0 9 1 * *` — first day of each month at 09:00 UTC
  - Seconds and `@every` directives are rejected at creation time.
- **Authorization validation at write time:** Engine verifies that the referenced execution scope is active and explicitly grants `<app_slug>:<entry_name>` before persisting the trigger. Responses omit secret material and encrypted input bodies (`has_encrypted_input: true` only).
- **Encrypted static input:** Trigger inputs (up to 512 KiB) are encrypted at rest with `FUSED_ENCRYPTION_KEY` and never written to logs, OpenTelemetry spans, or execution event payloads.

## Execution & Durability Guarantees

- **Multi-replica safe:** Engine's built-in scheduler starts automatically (no separate cron daemon needed) and claims each occurrence in a single PostgreSQL transaction so horizontally scaled replicas never double-fire the same tick.
- **Non-overlapping runs:** A recurring trigger does not overlap its previous in-flight run. Missed recurring ticks coalesce into one catch-up run before advancing to the next future tick.
- **Live scope re-verification:** Before executing each scheduled run, Engine rechecks the active App version, Grant / token revocation status (`grant_rev`), bucket credentials, and shared Engine-wide admission capacity (`engine.unified_apps.max_concurrency`). Revoking the Grant or retiring the App immediately prevents future scheduled executions.
- **Uncertain outcomes:** Scheduled runs are never blindly retried on `indeterminate` failures so provider side effects are not duplicated. Inspect execution receipts and Activity logs before resuming or re-running.
