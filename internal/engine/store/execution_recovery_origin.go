package store

import (
	"context"

	"github.com/google/uuid"
)

// ExecutionRecoveryOrigin retains credential-free authority across nested calls and process restarts.
// Only Engine constructs it; request bodies never supply this metadata.
type ExecutionRecoveryOrigin struct {
	AppID          uuid.UUID               `json:"appId"`
	ScheduleID     *uuid.UUID              `json:"scheduleId,omitempty"`
	WebhookEventID string                  `json:"webhookEventId,omitempty"`
	Calls          []ExecutionRecoveryCall `json:"calls"`
}

// ExecutionRecoveryCall pins one authored delegation rather than inferring access from a token's family.
type ExecutionRecoveryCall struct {
	CallerID uuid.UUID `json:"callerId"`
	TargetID uuid.UUID `json:"targetId"`
	Alias    string    `json:"alias"`
}

// HasAutomation identifies Engine-owned origins without borrowing a child's event-delivery identity.
func (origin *ExecutionRecoveryOrigin) HasAutomation() bool {
	return origin != nil && (origin.ScheduleID != nil || origin.WebhookEventID != "")
}

// validRecoveryOrigin bounds persisted provenance and ensures the chain reaches this exact execution.
func validRecoveryOrigin(record ExecutionResult) bool {
	origin := record.RecoveryOrigin
	// Direct callers retain the original token/trigger representation.
	if origin == nil {
		return true
	}
	// Depth remains bounded even when continuation starts in another Engine process.
	if origin.AppID == uuid.Nil || len(origin.Calls) < 1 || len(origin.Calls) > 8 {
		return false
	}
	return validRecoveryCalls(origin, record.AppID)
}

// validRecoveryCalls rejects discontinuities and cycles before durable authority is admitted.
func validRecoveryCalls(origin *ExecutionRecoveryOrigin, target uuid.UUID) bool {
	caller := origin.AppID
	seen := map[uuid.UUID]bool{caller: true}
	// Every edge must be contiguous and must not recreate a cycle on recovery.
	for _, call := range origin.Calls {
		// A malformed edge cannot skip an intermediate caller or regain a visited app.
		if call.CallerID != caller || call.TargetID == uuid.Nil || seen[call.TargetID] || len(call.Alias) < 1 || len(call.Alias) > 64 {
			return false
		}
		seen[call.TargetID] = true
		caller = call.TargetID
	}
	return caller == target
}

// recoveryOriginAuthority rechecks the root token, every immutable binding (exact pin for legacy
// SDK/MCP/YAML attachments or compatible major/caret/exact Manifest v2 useApp family promotion
// with calledExports verification), and current traffic in one bounded SQL query. All JSONB
// array/object accesses are guarded with jsonb_typeof so corrupt rows fail closed without raising
// SQL runtime errors. The surrounding query supplies result alias r; no credential material is
// persisted or reconstructed.
const recoveryOriginAuthority = `EXISTS (
 SELECT 1 FROM fused_apps root JOIN fused_app_families root_family ON root_family.app_family_id=root.app_family_id
 LEFT JOIN fused_app_tokens origin_token ON origin_token.id=r.app_token_id AND origin_token.app_family_id=root.app_family_id
 WHERE root.app_id=COALESCE((r.recovery_origin->>'appId')::uuid,r.app_id)
 AND root.account_id=r.account_id AND root_family.account_id=r.account_id AND root_family.archived_at IS NULL
 AND root.status IN ('active','deprecated')
 AND (root_family.kind<>'unified_app' OR root_family.unified_active_app_id=root.app_id)
 AND (r.recovery_origin IS NULL OR (jsonb_typeof(r.recovery_origin)='object' AND jsonb_typeof(r.recovery_origin->'calls')='array'))
 AND ((r.app_token_id='00000000-0000-0000-0000-000000000000' AND
   (r.source_schedule_id IS NOT NULL OR r.source_webhook_event_id IS NOT NULL OR
    r.recovery_origin->>'scheduleId' IS NOT NULL OR r.recovery_origin->>'webhookEventId' IS NOT NULL))
 OR (origin_token.id IS NOT NULL AND (origin_token.expires_at IS NULL OR origin_token.expires_at>clock_timestamp())
   AND (r.recovery_origin IS NULL OR origin_token.allow_all OR
     ('unified_app:'||(r.recovery_origin->'calls'->0->>'alias'))=ANY(origin_token.allowed_operations))))
 AND NOT EXISTS (
   SELECT 1 FROM jsonb_to_recordset(
     CASE WHEN jsonb_typeof(r.recovery_origin)='object' AND jsonb_typeof(r.recovery_origin->'calls')='array'
       THEN r.recovery_origin->'calls' ELSE '[]'::jsonb END
   ) edge("callerId" uuid,"targetId" uuid,alias text)
   WHERE NOT EXISTS (
     SELECT 1 FROM fused_apps caller JOIN fused_app_families caller_family ON caller_family.app_family_id=caller.app_family_id
     JOIN fused_apps target ON target.app_id=edge."targetId" AND target.account_id=r.account_id
     JOIN fused_app_families target_family ON target_family.app_family_id=target.app_family_id AND target_family.account_id=r.account_id
     JOIN LATERAL (
       SELECT applied.resolved_payload FROM fused_config_plans applied
       WHERE applied.config_key=caller.config_key AND applied.source_hash=caller.source_hash AND applied.status='applied'
       AND NOT COALESCE((applied.resolved_payload->>'noop')::boolean,false)
       ORDER BY applied.applied_at DESC,applied.created_at DESC LIMIT 1
     ) plan ON true
     WHERE caller.app_id=edge."callerId" AND caller.account_id=r.account_id AND caller_family.account_id=r.account_id
     AND caller.status IN ('active','deprecated') AND caller_family.archived_at IS NULL
     AND (caller_family.kind<>'unified_app' OR caller_family.unified_active_app_id=caller.app_id)
     AND target.status IN ('active','deprecated') AND target_family.archived_at IS NULL
     AND target_family.kind='unified_app' AND target_family.unified_active_app_id=target.app_id
     AND EXISTS (
       SELECT 1 FROM jsonb_array_elements(
         CASE WHEN jsonb_typeof(plan.resolved_payload)='object' AND jsonb_typeof(plan.resolved_payload->'unified_apps')='array'
           THEN plan.resolved_payload->'unified_apps' ELSE '[]'::jsonb END
       ) binding
       WHERE jsonb_typeof(binding)='object'
         AND binding->>'alias'=edge.alias
         AND (
           (CASE WHEN COALESCE(binding->>'app_id','') ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
             THEN (binding->>'app_id')::uuid=target.app_id ELSE false END
            AND binding->>'source_hash'=target.source_hash
            AND binding->>'bundle_digest'=target.bundle_digest)
           OR (caller_family.kind='unified_app'
            AND CASE WHEN COALESCE(binding->>'app_family_id','') ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
              THEN (binding->>'app_family_id')::uuid=target_family.app_family_id ELSE false END
            AND EXISTS (
              SELECT 1
              FROM fused_unified_app_bundles caller_bundle
              JOIN fused_unified_app_bundles target_bundle
                ON target_bundle.app_id=target.app_id AND target_bundle.source_hash=target.source_hash
              CROSS JOIN LATERAL jsonb_array_elements(
                CASE WHEN jsonb_typeof(caller_bundle.manifest)='object' AND jsonb_typeof(caller_bundle.manifest->'apps')='array'
                  THEN caller_bundle.manifest->'apps' ELSE '[]'::jsonb END
              ) dep
              CROSS JOIN LATERAL (
                SELECT
                  regexp_replace(btrim(COALESCE(dep->>'versionConstraint','')),'^@','') AS norm_c,
                  split_part(split_part(target.version,'+',1),'-',1) AS t_core,
                  CASE WHEN strpos(split_part(target.version,'+',1),'-')>0
                    THEN substr(split_part(target.version,'+',1),strpos(split_part(target.version,'+',1),'-')+1)
                    ELSE '' END AS t_pre
              ) sv
              CROSS JOIN LATERAL (
                SELECT regexp_replace(sv.norm_c,'^\^v?','') AS c_body
              ) sc
              CROSS JOIN LATERAL (
                SELECT
                  split_part(split_part(sc.c_body,'+',1),'-',1) AS c_core,
                  CASE WHEN strpos(split_part(sc.c_body,'+',1),'-')>0
                    THEN substr(split_part(sc.c_body,'+',1),strpos(split_part(sc.c_body,'+',1),'-')+1)
                    ELSE '' END AS c_pre
              ) sc2
              WHERE caller_bundle.app_id=caller.app_id AND caller_bundle.source_hash=caller.source_hash
                AND jsonb_typeof(caller_bundle.manifest)='object'
                AND caller_bundle.manifest->'schemaVersion'='2'::jsonb
                AND jsonb_typeof(target_bundle.manifest)='object'
                AND target_bundle.manifest->'schemaVersion'='2'::jsonb
                AND jsonb_typeof(target_bundle.manifest->'exports')='object'
                AND jsonb_typeof(dep)='object'
                AND dep->>'localId'=edge.alias
                AND dep->>'targetFamilyId'=target_family.app_family_id::text
                AND jsonb_typeof(dep->'calledExports')='array'
                AND jsonb_array_length(
                  CASE WHEN jsonb_typeof(dep->'calledExports')='array' THEN dep->'calledExports' ELSE '[]'::jsonb END
                )>0
                AND NOT EXISTS (
                  SELECT 1
                  FROM jsonb_array_elements(
                    CASE WHEN jsonb_typeof(dep->'calledExports')='array' THEN dep->'calledExports' ELSE '[]'::jsonb END
                  ) exp_elem
                  WHERE jsonb_typeof(exp_elem)<>'string'
                    OR ((exp_elem#>>'{}')='*' AND (
                      SELECT count(*) FROM jsonb_object_keys(
                        CASE WHEN jsonb_typeof(target_bundle.manifest->'exports')='object' THEN target_bundle.manifest->'exports' ELSE '{}'::jsonb END
                      )
                    )<>1)
                    OR ((exp_elem#>>'{}')<>'*' AND NOT (target_bundle.manifest->'exports' ? (exp_elem#>>'{}')))
                )
                AND (
                  CASE
                    WHEN target.version !~ '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'
                      THEN false
                    WHEN sv.norm_c ~ '^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'
                      THEN split_part(target.version,'+',1)=split_part(regexp_replace(sv.norm_c,'^v',''),'+',1)
                    WHEN sv.norm_c ~ '^v?(0|[1-9][0-9]*)(\.[xX*])?$'
                      THEN split_part(sv.t_core,'.',1)::numeric=regexp_replace(sv.norm_c,'^v?([0-9]+)(\.[xX*])?$','\1')::numeric
                    WHEN sv.norm_c ~ '^\^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'
                      THEN split_part(sv.t_core,'.',1)::numeric=split_part(sc2.c_core,'.',1)::numeric
                       AND (
                         split_part(sv.t_core,'.',2)::numeric>split_part(sc2.c_core,'.',2)::numeric
                         OR (
                           split_part(sv.t_core,'.',2)::numeric=split_part(sc2.c_core,'.',2)::numeric
                           AND (
                             split_part(sv.t_core,'.',3)::numeric>split_part(sc2.c_core,'.',3)::numeric
                             OR (
                               split_part(sv.t_core,'.',3)::numeric=split_part(sc2.c_core,'.',3)::numeric
                               AND (
                                 sv.t_pre=''
                                 OR (sc2.c_pre<>'' AND sv.t_pre COLLATE "C">=sc2.c_pre COLLATE "C")
                               )
                             )
                           )
                         )
                       )
                    ELSE false
                  END
                )
            ))
         )
     )
   )
 ))`

// validateRecoveryOrigin admits automatic work only when its durable caller chain still has live authority.
func (s *postgresStore) validateRecoveryOrigin(ctx context.Context, record ExecutionResult) error {
	// Manual policy remains explicitly authorized at the rerun boundary.
	if record.Recovery.Mode != "automatic" {
		return nil
	}
	// Reject malformed internal provenance before SQL evaluates any supplied UUIDs.
	if !validRecoveryOrigin(record) {
		return ErrExecutionRecoveryOrigin
	}
	var allowed bool
	err := s.db.QueryRow(ctx, `SELECT `+recoveryOriginAuthority+` FROM (SELECT $1::uuid account_id,$2::uuid app_id,
      $3::uuid app_token_id,$4::uuid source_schedule_id,NULLIF($5::text,'') source_webhook_event_id,$6::jsonb recovery_origin) r`,
		record.AccountID, record.AppID, record.AppTokenID, record.SourceScheduleID, record.SourceWebhookEventID, record.RecoveryOrigin).Scan(&allowed)
	// Database uncertainty cannot authorize autonomous effects.
	if err != nil {
		return err
	}
	// Unsupported provenance and revoked authority both fail before initial execution.
	if !allowed {
		return ErrExecutionRecoveryOrigin
	}
	return nil
}
