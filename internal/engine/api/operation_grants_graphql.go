package api

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"go.opentelemetry.io/otel/trace"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/store"
)

var operationGrantGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "OperationGrant",
	Fields: graphql.Fields{
		"grant_id":              &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"account_id":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"team_id":               &graphql.Field{Type: graphql.String},
		"subject_id":            &graphql.Field{Type: graphql.String},
		"service_id":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"stable_operation_key":  &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"service_version_id":    &graphql.Field{Type: graphql.String},
		"created_revision":      &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"revoked_revision":      &graphql.Field{Type: graphql.Int},
		"created_by_subject_id": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"revoked_by_subject_id": &graphql.Field{Type: graphql.String},
		"created_at":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"revoked_at":            &graphql.Field{Type: graphql.String},
	},
})

// operationGrantImpactGraphQLType reports impacted Token-Centric v1 Execution Grants
// and deployed Capability App entries without depending on retired Manifest v2 apps.
var operationGrantImpactGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "OperationGrantImpact",
	Fields: graphql.Fields{
		"target_kind":          &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"target_id":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"execution_grant_id":   &graphql.Field{Type: graphql.String},
		"app_id":               &graphql.Field{Type: graphql.String},
		"app_family_id":        &graphql.Field{Type: graphql.String},
		"canonical_name":       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"display_name":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"kind":                 &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"version":              &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"status":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"promoted":             &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"entry_id":             &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"operation_id":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"service_id":           &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"stable_operation_key": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
	},
})

var operationGrantMutationPayloadGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "OperationGrantMutationPayload",
	Fields: graphql.Fields{
		"grant":                  &graphql.Field{Type: graphql.NewNonNull(operationGrantGraphQLType)},
		"authorization_revision": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"changed":                &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
	},
})

var grantOperationAccessGraphQLInput = graphql.NewInputObject(graphql.InputObjectConfig{
	Name: "GrantOperationAccessInput",
	Fields: graphql.InputObjectConfigFieldMap{
		"team_id":              &graphql.InputObjectFieldConfig{Type: graphql.ID},
		"subject_id":           &graphql.InputObjectFieldConfig{Type: graphql.ID},
		"service_id":           &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.ID)},
		"stable_operation_key": &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.String)},
		"service_version_id":   &graphql.InputObjectFieldConfig{Type: graphql.ID},
	},
})

// operationGrantsGraphQLField exposes filtered per-operation grant reads scoped to the actor's account.
func operationGrantsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(operationGrantGraphQLType))),
		Args: graphql.FieldConfigArgument{
			"team_id":              &graphql.ArgumentConfig{Type: graphql.ID},
			"subject_id":           &graphql.ArgumentConfig{Type: graphql.ID},
			"service_id":           &graphql.ArgumentConfig{Type: graphql.ID},
			"stable_operation_key": &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
			"include_revoked":      &graphql.ArgumentConfig{Type: graphql.Boolean, DefaultValue: false},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			actor, ok := accesscontrol.ActorFromContext(p.Context)
			// Require authenticated workspace scope so grant listings cannot cross accounts.
			if !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			repository, err := operationGrantRepository(s)
			// Fail explicitly if the configured store omits operation-grant support.
			if err != nil {
				return nil, err
			}
			filter, err := operationGrantFilterFromGraphQL(p, s)
			// Return validation errors for malformed filters before querying grants.
			if err != nil {
				return nil, operationGrantGraphQLError(err)
			}
			grants, err := repository.ListOperationGrants(p.Context, actor.AccountID, filter)
			// Sanitize repository failures before returning them over GraphQL.
			if err != nil {
				return nil, operationGrantGraphQLError(err)
			}
			return projectGraphQLOperationGrants(grants), nil
		},
	}
}

// operationGrantImpactGraphQLField reports active Execution Grants and deployed Capability App
// entries referencing the service operation authorized by one operation grant.
func operationGrantImpactGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(operationGrantImpactGraphQLType))),
		Args: graphql.FieldConfigArgument{
			"grant_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			actor, ok := accesscontrol.ActorFromContext(p.Context)
			// Scope impact previews strictly to the authenticated account.
			if !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			repository, err := operationGrantRepository(s)
			// Fail explicitly when the backing store cannot serve impact previews.
			if err != nil {
				return nil, err
			}
			grantID, err := requiredGraphQLUUIDArg(p, "grant_id")
			// Reject invalid grant IDs before issuing an impact query.
			if err != nil {
				return nil, operationGrantGraphQLError(err)
			}
			impacts, err := repository.PreviewOperationGrantImpact(p.Context, actor.AccountID, grantID)
			// Surface repository errors safely so previews never falsely show zero impact.
			if err != nil {
				return nil, operationGrantGraphQLError(err)
			}
			return projectGraphQLOperationGrantImpacts(impacts), nil
		},
	}
}

// grantOperationAccessGraphQLField grants a single operation to a team (SSO-gated) or subject (no SSO required).
func grantOperationAccessGraphQLField(s store.Store) *graphql.Field {
	return buildTracedGraphQLMutationField(operationGrantMutationPayloadGraphQLType, graphql.FieldConfigArgument{
		"input": &graphql.ArgumentConfig{Type: graphql.NewNonNull(grantOperationAccessGraphQLInput)},
	}, graphQLMutationConfig[store.OperationGrantRepository, store.MutationActor]{
		action:         "operation_grant.grant",
		includeAction:  true,
		loadService:    func() (store.OperationGrantRepository, error) { return operationGrantRepository(s) },
		loadActor:      accessMutationActor,
		actorSubjectID: func(actor store.MutationActor) uuid.UUID { return actor.SubjectID },
		execute: func(p graphql.ResolveParams, _ trace.Span, repository store.OperationGrantRepository, actor store.MutationActor) (interface{}, error) {
			authActor, ok := accesscontrol.ActorFromContext(p.Context)
			// Reject calls missing account scope before constructing a tenant-bound grant.
			if !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			input, err := operationGrantInputFromGraphQL(p, s, authActor.AccountID)
			// Abort before entitlement checks or persistence when GraphQL input is invalid.
			if err != nil {
				return nil, err
			}
			// Enforce the SSO entitlement strictly for team grants while allowing personal subject grants.
			if input.TeamID != nil && !entitlement.LiveEntitlement.Load().SSOEnabled {
				slog.InfoContext(p.Context, "operation grant mutation denied: sso not enabled on current plan")
				return nil, errTeamSSONotEnabled
			}
			grant, changed, err := repository.GrantOperationAccess(p.Context, actor, input)
			// Propagate store errors to mapResolveError so raw internals never leak.
			if err != nil {
				return nil, err
			}
			invalidateAuthorizationRevision(p.Context, grant.CreatedRevision, changed, nil)
			return projectOperationGrantMutationResult(grant, grant.CreatedRevision, changed), nil
		},
		mapResolveError: operationGrantGraphQLError,
	})
}

// revokeOperationAccessGraphQLField revokes a team (SSO-gated) or subject operation grant idempotently.
func revokeOperationAccessGraphQLField(s store.Store) *graphql.Field {
	return buildTracedGraphQLMutationField(operationGrantMutationPayloadGraphQLType, graphql.FieldConfigArgument{
		"grant_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
	}, graphQLMutationConfig[store.OperationGrantRepository, store.MutationActor]{
		action:         "operation_grant.revoke",
		includeAction:  true,
		loadService:    func() (store.OperationGrantRepository, error) { return operationGrantRepository(s) },
		loadActor:      accessMutationActor,
		actorSubjectID: func(actor store.MutationActor) uuid.UUID { return actor.SubjectID },
		execute: func(p graphql.ResolveParams, _ trace.Span, repository store.OperationGrantRepository, actor store.MutationActor) (interface{}, error) {
			authActor, ok := accesscontrol.ActorFromContext(p.Context)
			// Require authenticated account context before inspecting or revoking a grant.
			if !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			grantID, err := requiredGraphQLUUIDArg(p, "grant_id")
			// Reject malformed grant UUIDs before querying the store or revoking.
			if err != nil {
				return nil, err
			}
			// When SSO is disabled, inspect the single grant row so team revocations stay gated
			// while personal subject grants remain revocable without SSO.
			if !entitlement.LiveEntitlement.Load().SSOEnabled {
				existing, getErr := repository.GetOperationGrant(p.Context, authActor.AccountID, grantID)
				// Surface lookup failures (including not-found) instead of bypassing the team SSO gate.
				if getErr != nil {
					return nil, getErr
				}
				// Deny team-scoped grant revocations when the plan lacks SSO entitlement.
				if existing.TeamID != nil {
					slog.InfoContext(p.Context, "operation grant revoke denied: sso not enabled on current plan")
					return nil, errTeamSSONotEnabled
				}
			}
			grant, changed, err := repository.RevokeOperationAccess(p.Context, actor, grantID)
			// Return store errors through mapResolveError so GraphQL stays sanitized.
			if err != nil {
				return nil, err
			}
			revision := grant.CreatedRevision
			// Prefer the revocation revision when present so clients observe the exact bump.
			if grant.RevokedRevision != nil {
				revision = *grant.RevokedRevision
			}
			invalidateAuthorizationRevision(p.Context, revision, changed, nil)
			return projectOperationGrantMutationResult(grant, revision, changed), nil
		},
		mapResolveError: operationGrantGraphQLError,
	})
}

// operationGrantRepository unwraps the OperationGrantRepository capability from the GraphQL store.
func operationGrantRepository(s store.Store) (store.OperationGrantRepository, error) {
	repository, ok := s.(store.OperationGrantRepository)
	// Return a clear availability error when the backing store omits operation-grant support.
	if !ok {
		return nil, errors.New("operation grant management is unavailable")
	}
	return repository, nil
}

// operationGrantFilterFromGraphQL parses optional team, subject, service, and operation filters.
func operationGrantFilterFromGraphQL(p graphql.ResolveParams, s store.Store) (store.OperationGrantFilter, error) {
	includeRevoked, _ := p.Args["include_revoked"].(bool)
	stableKey, _ := p.Args["stable_operation_key"].(string)
	filter := store.OperationGrantFilter{
		IncludeRevoked:     includeRevoked,
		StableOperationKey: strings.TrimSpace(stableKey),
	}
	teamID, err := optionalGraphQLResourceReference(p, s, "team_id", store.ReferenceTeam)
	// Abort filter decoding when a supplied team slug or UUID cannot be resolved.
	if err != nil {
		return filter, err
	}
	filter.TeamID = teamID
	subjectID, err := optionalGraphQLResourceReference(p, s, "subject_id", store.ReferenceUser)
	// Abort filter decoding when a supplied subject reference is invalid or missing.
	if err != nil {
		return filter, err
	}
	filter.SubjectID = subjectID
	serviceID, err := optionalGraphQLResourceReference(p, s, "service_id", store.ReferenceService)
	// Abort filter decoding when a supplied service slug or UUID cannot be resolved.
	if err != nil {
		return filter, err
	}
	filter.ServiceID = serviceID
	return filter, nil
}

// operationGrantInputFromGraphQL decodes and validates a GrantOperationAccessInput object.
func operationGrantInputFromGraphQL(p graphql.ResolveParams, s store.Store, accountID uuid.UUID) (store.OperationGrantInput, error) {
	raw, _ := p.Args["input"].(map[string]interface{})
	input := store.OperationGrantInput{
		AccountID: accountID,
	}
	// Trim surrounding whitespace on the operation key when supplied as a string.
	if key, ok := raw["stable_operation_key"].(string); ok {
		input.StableOperationKey = strings.TrimSpace(key)
	}
	// Resolve optional team slug or UUID when provided.
	if teamID, err := optionalGraphQLMapReference(p.Context, s, raw, "team_id", store.ReferenceTeam); err != nil {
		return input, err
	} else {
		input.TeamID = teamID
	}
	// Resolve optional subject email/UUID when provided.
	if subjectID, err := optionalGraphQLMapReference(p.Context, s, raw, "subject_id", store.ReferenceUser); err != nil {
		return input, err
	} else {
		input.SubjectID = subjectID
	}
	// Enforce principal XOR early so callers get an immediate validation message.
	if (input.TeamID != nil) == (input.SubjectID != nil) {
		return input, store.ErrInvalidOperationGrantRequest
	}
	serviceID, err := optionalGraphQLMapReference(p.Context, s, raw, "service_id", store.ReferenceService)
	// A grant must target a concrete resolved service ID; propagate resolution errors directly.
	if err != nil || serviceID == nil {
		// Preserve the underlying resolution failure for accurate GraphQL error mapping.
		if err != nil {
			return input, err
		}
		return input, store.ErrInvalidOperationGrantRequest
	}
	input.ServiceID = *serviceID
	// Parse optional version pin UUID when explicitly supplied.
	if versionStr := optionalGraphQLString(raw, "service_version_id"); versionStr != nil && strings.TrimSpace(*versionStr) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(*versionStr))
		// Reject malformed or nil version pins rather than silently widening to all versions.
		if err != nil || parsed == uuid.Nil {
			return input, store.ErrInvalidOperationGrantRequest
		}
		input.ServiceVersionID = &parsed
	}
	return input, nil
}

// optionalGraphQLResourceReference resolves an optional top-level GraphQL ID argument (slug or UUID).
func optionalGraphQLResourceReference(p graphql.ResolveParams, source any, name string, kind store.ResourceReferenceKind) (*uuid.UUID, error) {
	return optionalGraphQLMapReference(p.Context, source, p.Args, name, kind)
}

// optionalGraphQLMapReference resolves an optional reference field inside a GraphQL input object.
func optionalGraphQLMapReference(ctx context.Context, source any, raw map[string]interface{}, key string, kind store.ResourceReferenceKind) (*uuid.UUID, error) {
	val, present := raw[key]
	// Absent or null fields indicate the optional reference was not requested.
	if !present || val == nil {
		return nil, nil
	}
	text, ok := val.(string)
	// Treat non-string or blank optional values as omitted rather than failing lookup.
	if !ok || strings.TrimSpace(text) == "" {
		return nil, nil
	}
	subParams := graphql.ResolveParams{
		Context: ctx,
		Args:    map[string]interface{}{key: text},
	}
	id, err := requiredGraphQLResourceReference(subParams, source, key, kind, uuid.Nil)
	// Propagate resolution failures so unknown slugs or UUIDs reject the request explicitly.
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// projectGraphQLOperationGrants converts a slice of store grants into GraphQL maps.
func projectGraphQLOperationGrants(grants []store.OperationGrant) []map[string]interface{} {
	items := make([]map[string]interface{}, 0, len(grants))
	for _, grant := range grants {
		items = append(items, projectGraphQLOperationGrant(grant))
	}
	return items
}

// projectGraphQLOperationGrant formats one operation grant row with nullable optional pointers.
func projectGraphQLOperationGrant(grant store.OperationGrant) map[string]interface{} {
	var teamID, subjectID, serviceVersionID, revokedBy, revokedAt interface{}
	var revokedRevision interface{}
	// Project nullable optional pointers so GraphQL returns JSON null instead of empty strings.
	if grant.TeamID != nil {
		teamID = grant.TeamID.String()
	}
	if grant.SubjectID != nil {
		subjectID = grant.SubjectID.String()
	}
	if grant.ServiceVersionID != nil {
		serviceVersionID = grant.ServiceVersionID.String()
	}
	if grant.RevokedRevision != nil {
		revokedRevision = int(*grant.RevokedRevision)
	}
	if grant.RevokedBySubjectID != nil {
		revokedBy = grant.RevokedBySubjectID.String()
	}
	if grant.RevokedAt != nil {
		revokedAt = graphQLTeamTime(*grant.RevokedAt)
	}
	return map[string]interface{}{
		"grant_id":              grant.GrantID.String(),
		"account_id":            grant.AccountID.String(),
		"team_id":               teamID,
		"subject_id":            subjectID,
		"service_id":            grant.ServiceID.String(),
		"stable_operation_key":  grant.StableOperationKey,
		"service_version_id":    serviceVersionID,
		"created_revision":      int(grant.CreatedRevision),
		"revoked_revision":      revokedRevision,
		"created_by_subject_id": grant.CreatedBySubjectID.String(),
		"revoked_by_subject_id": revokedBy,
		"created_at":            graphQLTeamTime(grant.CreatedAt),
		"revoked_at":            revokedAt,
	}
}

// projectGraphQLOperationGrantImpacts converts Token-Centric v1 Execution Grant and Capability App
// impact preview rows into GraphQL maps with cleanly discriminated nullable target IDs.
func projectGraphQLOperationGrantImpacts(impacts []store.OperationGrantImpact) []map[string]interface{} {
	items := make([]map[string]interface{}, 0, len(impacts))
	for _, impact := range impacts {
		var executionGrantID, appID, appFamilyID interface{}
		// Populate only the target-specific ID field(s) matching target_kind.
		switch impact.TargetKind {
		case store.OperationGrantImpactTargetExecutionGrant:
			executionGrantID = impact.TargetID.String()
		case store.OperationGrantImpactTargetCapabilityApp:
			appID = impact.TargetID.String()
			// Emit nullable app_family_id only when present on Capability App impacts.
			if impact.AppFamilyID != nil {
				appFamilyID = impact.AppFamilyID.String()
			}
		}
		items = append(items, map[string]interface{}{
			"target_kind":          impact.TargetKind,
			"target_id":            impact.TargetID.String(),
			"execution_grant_id":   executionGrantID,
			"app_id":               appID,
			"app_family_id":        appFamilyID,
			"canonical_name":       impact.CanonicalName,
			"display_name":         impact.DisplayName,
			"kind":                 impact.Kind,
			"version":              impact.Version,
			"status":               impact.Status,
			"promoted":             impact.Promoted,
			"entry_id":             impact.EntryID,
			"operation_id":         impact.OperationID,
			"service_id":           impact.ServiceID.String(),
			"stable_operation_key": impact.StableOperationKey,
		})
	}
	return items
}

// projectOperationGrantMutationResult wraps a mutated grant with revision and idempotency metadata.
func projectOperationGrantMutationResult(grant *store.OperationGrant, revision int64, changed bool) map[string]interface{} {
	return map[string]interface{}{
		"grant":                  projectGraphQLOperationGrant(*grant),
		"authorization_revision": int(revision),
		"changed":                changed,
	}
}

// operationGrantGraphQLError maps internal store sentinels into safe GraphQL error messages.
func operationGrantGraphQLError(err error) error {
	// Reuse shared sentinel mappings so team and operation-grant errors stay aligned.
	if mapped, ok := commonTeamGraphQLError(err); ok {
		return mapped
	}
	// Classify grant-specific sentinels explicitly so raw database errors never cross GraphQL.
	switch {
	case errors.Is(err, store.ErrOperationGrantNotFound):
		// Hide internal lookup details behind a stable not-found message.
		return errors.New("operation grant not found")
	case errors.Is(err, store.ErrOperationGrantSubjectNotFound):
		// Collapse missing and inactive subjects so callers get one actionable reason.
		return errors.New("operation grant subject not found or inactive")
	case errors.Is(err, store.ErrInvalidOperationGrantRequest):
		// Avoid echoing raw validation internals while indicating malformed input.
		return errors.New("invalid operation grant request")
	default:
		// Redact unexpected failures behind a generic message.
		return errors.New("operation grant operation failed")
	}
}
