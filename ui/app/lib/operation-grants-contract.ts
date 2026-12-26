export const OPERATION_GRANT_FIELDS = `
  grant_id account_id team_id subject_id service_id stable_operation_key
  service_version_id created_revision revoked_revision created_by_subject_id
  revoked_by_subject_id created_at revoked_at
`;

export const OPERATION_GRANT_OPERATIONS = {
  list: `
    query OperationGrants($teamId: ID, $subjectId: ID, $serviceId: ID, $stableOperationKey: String, $includeRevoked: Boolean) {
      operationGrants(
        team_id: $teamId,
        subject_id: $subjectId,
        service_id: $serviceId,
        stable_operation_key: $stableOperationKey,
        include_revoked: $includeRevoked
      ) { ${OPERATION_GRANT_FIELDS} }
    }
  `,
  impact: `
    query OperationGrantImpact($grantId: ID!) {
      operationGrantImpact(grant_id: $grantId) {
        app_id app_family_id canonical_name display_name kind version status
        promoted entry_id operation_id service_id stable_operation_key approval_revision
      }
    }
  `,
  grant: `
    mutation GrantOperationAccess($input: GrantOperationAccessInput!) {
      grantOperationAccess(input: $input) {
        grant { ${OPERATION_GRANT_FIELDS} }
        authorization_revision changed
      }
    }
  `,
  revoke: `
    mutation RevokeOperationAccess($grantId: ID!) {
      revokeOperationAccess(grant_id: $grantId) {
        grant { ${OPERATION_GRANT_FIELDS} }
        authorization_revision changed
      }
    }
  `,
  deactivateApp: `
    mutation DeactivateAppFromGrantImpact($appId: String!) {
      deactivateApp(app_id: $appId)
    }
  `,
} as const;

/** Maps an impacted app kind and version ID to its detail page for token revocation or lifecycle management. */
export function operationGrantAppHref(impact: { kind: string; app_id: string }): string {
  // Route each app kind to its dedicated detail view where runtime tokens live.
  if (impact.kind === "mcp") return `/integrations/mcp/${encodeURIComponent(impact.app_id)}`;
  if (impact.kind === "sdk") return `/integrations/sdks/${encodeURIComponent(impact.app_id)}`;
  return `/integrations/unified-apps/${encodeURIComponent(impact.app_id)}`;
}
