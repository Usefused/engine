import assert from "node:assert/strict";
import test from "node:test";

import {
  OPERATION_GRANT_OPERATIONS,
  operationGrantAppHref,
} from "./operation-grants-contract.ts";

test("operation grant GraphQL documents use exact Engine schema fields and mutations", () => {
  assert.match(OPERATION_GRANT_OPERATIONS.list, /operationGrants\(/);
  assert.match(OPERATION_GRANT_OPERATIONS.list, /team_id: \$teamId/);
  assert.match(OPERATION_GRANT_OPERATIONS.list, /subject_id: \$subjectId/);
  assert.match(OPERATION_GRANT_OPERATIONS.list, /service_id: \$serviceId/);
  assert.match(OPERATION_GRANT_OPERATIONS.list, /stable_operation_key: \$stableOperationKey/);
  assert.match(OPERATION_GRANT_OPERATIONS.list, /include_revoked: \$includeRevoked/);

  assert.match(OPERATION_GRANT_OPERATIONS.impact, /operationGrantImpact\(grant_id: \$grantId\)/);
  assert.match(OPERATION_GRANT_OPERATIONS.impact, /promoted entry_id operation_id/);

  assert.match(OPERATION_GRANT_OPERATIONS.grant, /grantOperationAccess\(input: \$input\)/);
  assert.match(OPERATION_GRANT_OPERATIONS.grant, /authorization_revision changed/);

  assert.match(OPERATION_GRANT_OPERATIONS.revoke, /revokeOperationAccess\(grant_id: \$grantId\)/);
  assert.match(OPERATION_GRANT_OPERATIONS.revoke, /authorization_revision changed/);

  assert.match(OPERATION_GRANT_OPERATIONS.deactivateApp, /deactivateApp\(app_id: \$appId\)/);
});

test("operationGrantAppHref routes each app kind to its detail view", () => {
  assert.equal(operationGrantAppHref({ kind: "unified_app", app_id: "app-1" }), "/integrations/unified-apps/app-1");
  assert.equal(operationGrantAppHref({ kind: "mcp", app_id: "mcp-1" }), "/integrations/mcp/mcp-1");
  assert.equal(operationGrantAppHref({ kind: "sdk", app_id: "sdk-1" }), "/integrations/sdks/sdk-1");
});
