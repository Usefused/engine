import { api } from "./api";
import { OPERATION_GRANT_OPERATIONS, operationGrantAppHref } from "./operation-grants-contract";

export { OPERATION_GRANT_OPERATIONS, operationGrantAppHref };

export interface OperationGrant {
  grant_id: string;
  account_id: string;
  team_id: string | null;
  subject_id: string | null;
  service_id: string;
  stable_operation_key: string;
  service_version_id: string | null;
  created_revision: number;
  revoked_revision: number | null;
  created_by_subject_id: string;
  revoked_by_subject_id: string | null;
  created_at: string;
  revoked_at: string | null;
}

export interface OperationGrantImpact {
  app_id: string;
  app_family_id: string;
  canonical_name: string;
  display_name: string;
  kind: string;
  version: string;
  status: string;
  promoted: boolean;
  entry_id: string;
  operation_id: string;
  service_id: string;
  stable_operation_key: string;
  approval_revision: number;
}

export interface OperationGrantMutationPayload {
  grant: OperationGrant;
  authorization_revision: number;
  changed: boolean;
}

export interface GrantOperationAccessInput {
  team_id?: string;
  subject_id?: string;
  service_id: string;
  stable_operation_key: string;
  service_version_id?: string;
}

export interface OperationGrantListFilter {
  team_id?: string;
  subject_id?: string;
  service_id?: string;
  stable_operation_key?: string;
  include_revoked?: boolean;
}

/** Loads filtered per-operation grants for a team, subject, or service. */
export async function listOperationGrants(filter: OperationGrantListFilter): Promise<OperationGrant[]> {
  const data = await api.mcpGraphql<{ operationGrants: OperationGrant[] }>(OPERATION_GRANT_OPERATIONS.list, {
    teamId: filter.team_id || null,
    subjectId: filter.subject_id || null,
    serviceId: filter.service_id || null,
    stableOperationKey: filter.stable_operation_key || "",
    includeRevoked: Boolean(filter.include_revoked),
  });
  return data.operationGrants;
}

/** Loads deployed app versions whose entry approvals depend on one operation grant. */
export async function previewOperationGrantImpact(grantId: string): Promise<OperationGrantImpact[]> {
  const data = await api.mcpGraphql<{ operationGrantImpact: OperationGrantImpact[] }>(OPERATION_GRANT_OPERATIONS.impact, {
    grantId,
  });
  return data.operationGrantImpact;
}

/** Grants one canonical provider operation to a team or subject idempotently. */
export async function grantOperationAccess(input: GrantOperationAccessInput): Promise<OperationGrantMutationPayload> {
  const data = await api.mcpGraphql<{ grantOperationAccess: OperationGrantMutationPayload }>(OPERATION_GRANT_OPERATIONS.grant, {
    input,
  });
  return data.grantOperationAccess;
}

/** Revokes an operation grant idempotently; future plan/apply runs are blocked immediately. */
export async function revokeOperationAccess(grantId: string): Promise<OperationGrantMutationPayload> {
  const data = await api.mcpGraphql<{ revokeOperationAccess: OperationGrantMutationPayload }>(OPERATION_GRANT_OPERATIONS.revoke, {
    grantId,
  });
  return data.revokeOperationAccess;
}

/** Deactivates an impacted app version immediately to cut off live traffic after revoking a grant. */
export async function deactivateImpactedApp(appId: string): Promise<boolean> {
  const data = await api.mcpGraphql<{ deactivateApp: boolean }>(OPERATION_GRANT_OPERATIONS.deactivateApp, {
    appId,
  });
  return Boolean(data.deactivateApp);
}
