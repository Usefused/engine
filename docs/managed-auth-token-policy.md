<a id="publishing-an-engine-owned-oauth-registration"></a>

# Publishing a Fused-owned OAuth registration

The managed-auth broker uses ordinary bucket credentials and an exact locally stored service auth contract.

1. Enable the reviewed provider service/version on the broker Fused Engine through the workspace flow. Confirm its OAuth authorization-code contract, HTTPS token endpoint, client authentication method, media type, and PKCE policy.
2. Store the provider client pair in an operator-owned bucket through `fused-cli connect`, under the exact service and OAuth scheme.
3. Publish that registration through the operator-authenticated endpoint:

`PUT /managed-auth/broker/admin/apps/{serviceID}/{authName}`

```json
{
  "bucket_id": "11111111-1111-4111-8111-111111111111",
  "service_version_id": "22222222-2222-4222-8222-222222222222",
  "flow_name": "authorizationCode"
}
```

Use the configured broker administrator credential through the operator workflow. The publication body contains references only; client pairs, raw auth definitions, and inline token policies are rejected. Unpublished bucket values remain private. Publication admits an exact OAuth2 authorization-code scheme, not API-key or OIDC configurations.

The `fused_oauth_publications` table stores the source identities and a fingerprint of the approved client ID/auth contract. Exchange and refresh resolve credentials through the same bucket reader as customer-owned OAuth. Token routing, encoding, extra parameters, and PKCE behavior come from the broker's exact service snapshot. Caller-supplied auth/flow fields have no authority. Token requests use HTTPS and never follow redirects, including same-origin redirects.

Publishing the same unchanged registration is idempotent. Client-secret rotation in its bucket takes effect normally. A client-ID or auth-contract change fails closed so existing grants are never silently retargeted. Publication remains pinned after source deletion, preventing silent reassignment to a different bucket or version.

## Installation-scoped enrollment & lifecycle

Registry ticket issuance requires Fused's `X-Fused-Installation-ID` header and validates ownership using the shared Fused identity repository. Ticket redemption returns both `account_id` and `installation_id`. Broker credentials are unique per `(account_id, installation_id)` pair; renewing one Fused deployment never revokes another Fused deployment under the same account.

- The consumer stores enabled/disabled intent independently from its credential. `fused-cli workspace managed-auth disable` (or the Settings control) saves opt-out before attempting remote revocation. `GET /workspace/managed-auth` reports `status: disabled` and `revocation_pending` when broker acknowledgement is still retrying. `DELETE /workspace/managed-auth` requires `workspace.update`, matching enable. Broker revocation is idempotent and does not require a valid Registry license. Provider connections remain in the consumer database; already-issued provider access tokens are not revoked by disabling managed auth.
- Consumer startup and repeated enable requests reuse a healthy persisted grant. One PostgreSQL transaction lock serializes enrollment/refresh across replicas (bounded to 45 seconds). Broker rotation updates both hashes atomically. Transient errors preserve local credentials and never delete user connections. The background worker retries initial enrollment, renewal, and pending revocation every 30 seconds without overwriting saved disable. Explicit re-enable clears pending local broker material and enrolls again for the same installation.
- Each renewal includes a fresh Registry ticket for the same account and installation. Broker access lasts at most the Registry ticket's five-minute approval window, so suspension, license deletion, or installation withdrawal blocks new broker operations within five minutes of the last approval (in-flight operations already admitted may finish). Registry also checks eligibility when a ticket is redeemed.
- The broker publishes one Fused-owned OAuth application per `(service_id, auth_name)`. Multiple enrolled consumer Fused deployments use that same application through separate end-user connections. Consumer Fused deployments own their encrypted provider access/refresh tokens and the connection/refresh lifecycle.
