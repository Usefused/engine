# Workspace apply recovery

Workspace configuration apply uses the existing saved plan and runs synchronously. Each service's local activation, versions, connection profiles, and policy changes commit in one PostgreSQL transaction with a success receipt. Independent services continue after a proven service-specific rollback.

A partial result returns HTTP 409 with `status: partially_applied`, the original `plan_id`, and per-group `services` results. The CLI prints these outcomes and exits unsuccessfully instead of printing a completed-apply message. Successful groups remain active. The applied configuration and managed resources include only committed changes; the complete requested source remains in the saved plan until all required work finishes.

After correcting a transient failure, reuse the same config and receipt:

```sh
fused-cli workspace apply -f .fused/workspace.yaml
```

An explicit saved plan can also be selected with the existing flag:

```sh
fused-cli workspace apply --plan-id <plan-id> -f .fused/workspace.yaml
```

Fused skips groups with durable success receipts. It does not resolve newer service versions during resume. A completed plan can be repeated to recover a lost success response without replaying its writes. Reading the existing plan resource exposes `apply_results` for durable progress inspection.

Generic bucket secrets form a shared prerequisite; failure prevents dependent service work. Whole-service removals retain their composite transaction boundary. Local group failure preserves the service's earlier committed configuration. Leases and database-owned configuration revisions stop obsolete workers or retries from overwriting later workspace changes. When state has changed, create a fresh reviewed plan instead of resuming stale intent.

## Registry recovery

Fused records a `registry` step before the first external write, after all local groups succeed. When a plan changes service and version visibility together, Fused hides services first, hides private versions, publishes public versions, then publishes services. Each visibility request has a 30-second limit or the remaining caller deadline, whichever is shorter.

For a partial result, check the Registry step and the reported action. The HTTP 409 includes `error.phase` and `error.details.reason` for Registry failures. Visibility failures also identify the service and, where applicable, the service version. The CLI prints these fields and the request ID when available. Use that ID to find the failed apply in the control audit log. Its `reason_code` records a safe classification such as `registry_timeout` without the upstream response body.

* **`failed (visibility_rejected)`** — The Registry rejected a visibility change. Correct the access or ownership problem, then run `fused-cli workspace plan` and review the remaining changes. Earlier visibility changes may already have succeeded.
* **`running (needs_reconciliation)`** — Fused cannot confirm the outcome. If the only external writes were visibility changes, rerun apply with the same receipt. Fused checks ownership, explicit visibility flags, and the exact version names and IDs on the Registry used for writes. A missing flag or a match in a fallback catalog cannot confirm the outcome. When all checks pass, Fused completes the receipt and finalizes the plan without repeating any Registry writes. If a change is missing, verify the intended settings in Registry and correct them before resuming. Hide any staged versions before publishing the service.
* **Other uncertain Registry writes** — Deprecations, execution policy changes, and profile publications need separate reconciliation. Visibility checks cannot establish whether those writes succeeded. Pending uncertain work continues to block superseding the plan, even after lease expiry.

The schema update is additive. Pending plans created before this protocol have no trustworthy per-service history and must be replanned. Historical applied plans remain readable. Older clients receive a non-success HTTP response for partial outcomes rather than an apparent success.

Verification includes real PostgreSQL failures during policy, applied-state, and success-receipt persistence in a 100-service plan, selective retry after restarting repository objects, a lost COMMIT acknowledgement, replaced leases, direct configuration changes, old-plan rejection, and a Registry response lost after dispatch through the HTTP handler. CLI tests check partial output, non-success return behavior, and reuse of the same plan.
