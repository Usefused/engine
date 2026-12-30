package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

// grantOIDCBindingGraphQLType exposes one Grant OIDC trust binding and optional actor IdP rules without secrets.
var grantOIDCBindingGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "GrantOIDCBinding",
	Fields: graphql.Fields{
		"id":                       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"grant_id":                 &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"oidc_provider_id":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"provider_name":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"provider_issuer":          &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":                     &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"claim_rules":              &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"actor_provider_id":        &graphql.Field{Type: graphql.String},
		"actor_expected_audience":  &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"actor_claim_rules":        &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"actor_end_user_ref_claim": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"max_ttl_override_sec":     &graphql.Field{Type: graphql.Int},
		"enabled":                  &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"created_by_subject":       &graphql.Field{Type: graphql.String},
		"created_at":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"updated_at":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
	},
})

// grantFixedBindingGraphQLType exposes one pinned outbound OAuth connection metadata row on a fixed-mode Grant.
var grantFixedBindingGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "GrantFixedBinding",
	Fields: graphql.Fields{
		"service_id":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"auth_name":          &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"auth_connection_id": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"resource_id":        &graphql.Field{Type: graphql.String},
		"created_at":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
	},
})

// grantServiceApprovalGraphQLType exposes one owning-team approval row for a locked service or Capability App.
var grantServiceApprovalGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "GrantServiceApproval",
	Fields: graphql.Fields{
		"id":                  &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"grant_id":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"change_request_id":   &graphql.Field{Type: graphql.String},
		"service_id":          &graphql.Field{Type: graphql.String},
		"service_slug":        &graphql.Field{Type: graphql.String},
		"app_family_id":       &graphql.Field{Type: graphql.String},
		"app_slug":            &graphql.Field{Type: graphql.String},
		"approving_team_id":   &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"approving_team_slug": &graphql.Field{Type: graphql.String},
		"approving_team_name": &graphql.Field{Type: graphql.String},
		"scope_digest":        &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"status":              &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"decided_by_subject":  &graphql.Field{Type: graphql.String},
		"decision_reason":     &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"decided_at":          &graphql.Field{Type: graphql.String},
		"created_at":          &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
	},
})

// grantChangeRequestGraphQLType exposes one zero-downtime staged Grant widening request and its team approval gates.
var grantChangeRequestGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "GrantChangeRequest",
	Fields: graphql.Fields{
		"id":                    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"grant_id":              &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"base_grant_rev":        &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"proposed_spec":         &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"proposed_scope_digest": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"status":                &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"requested_by_subject":  &graphql.Field{Type: graphql.String},
		"created_at":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"resolved_at":           &graphql.Field{Type: graphql.String},
		"approvals":             &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantServiceApprovalGraphQLType)))},
	},
})

// executionGrantGraphQLType exposes one complete secret-free Execution Grant definition and approval state.
var executionGrantGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ExecutionGrant",
	Fields: graphql.Fields{
		"id":                     &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":                   &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"principal_id":           &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"grant_rev":              &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"owner_subject_id":       &graphql.Field{Type: graphql.String},
		"owner_team_id":          &graphql.Field{Type: graphql.String},
		"default_bucket_id":      &graphql.Field{Type: graphql.String},
		"service_buckets":        &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"webhook_buckets":        &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"allowed_operations":     &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"version_pins":           &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"allowed_events":         &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"allowed_transports":     &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"binding_mode":           &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"actor_mode":             &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"default_ttl_sec":        &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"max_ttl_sec":            &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"cap_ttl_to_subject_exp": &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"allow_static_tokens":    &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"allow_developer_mint":   &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"can_delegate":           &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"max_child_ttl_sec":      &graphql.Field{Type: graphql.Int},
		"rate_limit_rpm":         &graphql.Field{Type: graphql.Int},
		"concurrency_limit":      &graphql.Field{Type: graphql.Int},
		"approval_status":        &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"scope_digest":           &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"revoked_at":             &graphql.Field{Type: graphql.String},
		"revoked_by_subject":     &graphql.Field{Type: graphql.String},
		"created_at":             &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"updated_at":             &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"oidc_bindings":          &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantOIDCBindingGraphQLType)))},
		"fixed_bindings":         &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantFixedBindingGraphQLType)))},
		"approvals":              &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantServiceApprovalGraphQLType)))},
		"pending_change_request": &graphql.Field{Type: grantChangeRequestGraphQLType},
	},
})

// executionGrantApprovalsGraphQLType bundles live per-service approvals and any pending change request for one Grant.
var executionGrantApprovalsGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ExecutionGrantApprovals",
	Fields: graphql.Fields{
		"grant_id":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"grant_name":             &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"grant_rev":              &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"approval_status":        &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"scope_digest":           &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"approvals":              &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(grantServiceApprovalGraphQLType)))},
		"pending_change_request": &graphql.Field{Type: grantChangeRequestGraphQLType},
	},
})

// executionTokenBindingSummaryGraphQLType exposes one fixed connection binding on a listed static token without secrets.
var executionTokenBindingSummaryGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ExecutionTokenBindingSummary",
	Fields: graphql.Fields{
		"service_id":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"auth_name":          &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"auth_connection_id": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"resource_id":        &graphql.Field{Type: graphql.String},
	},
})

// executionTokenSummaryGraphQLType exposes all saved non-secret static token config fields (ZERO plaintext).
var executionTokenSummaryGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ExecutionTokenSummary",
	Fields: graphql.Fields{
		"id":                 &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"grant_id":           &graphql.Field{Type: graphql.String},
		"grant_rev":          &graphql.Field{Type: graphql.Int},
		"parent_token_id":    &graphql.Field{Type: graphql.String},
		"default_bucket_id":  &graphql.Field{Type: graphql.String},
		"service_buckets":    &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"webhook_buckets":    &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"allowed_operations": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"allowed_events":     &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"allowed_transports": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"version_pins":       &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"binding_mode":       &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"bindings":           &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(executionTokenBindingSummaryGraphQLType)))},
		"can_delegate":       &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"max_child_ttl_sec":  &graphql.Field{Type: graphql.Int},
		"rate_limit_rpm":     &graphql.Field{Type: graphql.Int},
		"concurrency_limit":  &graphql.Field{Type: graphql.Int},
		"expires_at":         &graphql.Field{Type: graphql.String},
		"created_at":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"last_used_at":       &graphql.Field{Type: graphql.String},
		"revoked_at":         &graphql.Field{Type: graphql.String},
	},
})

// oidcProviderGraphQLType exposes one workspace-trusted external OIDC provider configuration.
var oidcProviderGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "OIDCProvider",
	Fields: graphql.Fields{
		"id":                    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"name":                  &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"issuer":                &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"jwks_uri":              &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"discovery_uri":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"usage":                 &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"expected_audience":     &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"allowed_algs":          &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String)))},
		"network_policy":        &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"ca_bundle_pem":         &graphql.Field{Type: graphql.String},
		"static_jwks":           &graphql.Field{Type: engineJSONType},
		"max_clock_skew_sec":    &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"jwks_cache_ttl_sec":    &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"max_assertion_ttl_sec": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
		"enabled":               &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
		"created_by_subject":    &graphql.Field{Type: graphql.String},
		"created_at":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"updated_at":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
	},
})

// signingKeySummaryGraphQLType exposes public metadata for one Engine Ed25519 JWT signing key (zero private material).
var signingKeySummaryGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "SigningKeySummary",
	Fields: graphql.Fields{
		"kid":            &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"algorithm":      &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"public_key_jwk": &graphql.Field{Type: graphql.NewNonNull(engineJSONType)},
		"status":         &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"activated_at":   &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"retire_at":      &graphql.Field{Type: graphql.String},
		"expires_at":     &graphql.Field{Type: graphql.String},
		"created_at":     &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
	},
})

// workspaceServiceOwnerGraphQLType exposes team ownership lock metadata for one workspace service.
var workspaceServiceOwnerGraphQLType = graphql.NewObject(graphql.ObjectConfig{
	Name: "WorkspaceServiceOwner",
	Fields: graphql.Fields{
		"service_id":      &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"service_slug":    &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		"owner_team_id":   &graphql.Field{Type: graphql.String},
		"owner_team_slug": &graphql.Field{Type: graphql.String},
		"owner_team_name": &graphql.Field{Type: graphql.String},
	},
})

// executionGrantsGraphQLField lists Execution Grants visible to the caller, admitting both admins and team approvers.
func executionGrantsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(executionGrantGraphQLType))),
		Args: graphql.FieldConfigArgument{
			"status": &graphql.ArgumentConfig{Type: graphql.String},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.execution_grants.list")
			defer span.End()

			actor, ok := accesscontrol.ActorFromContext(ctx)
			// Reject unauthenticated calls before inspecting any Execution Grant storage.
			if !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			grantStore := executionGrantStoreFrom(s)
			// Fail closed when Execution Grant persistence is unavailable.
			if grantStore == nil {
				return nil, errors.New("execution grant storage is unavailable")
			}

			filter := store.ExecutionGrantListFilter{
				IncludeAll:     actorHasWorkspaceGrantRead(ctx, actor),
				ActorSubjectID: optionalActorID(actor.SubjectID),
			}
			// Validate optional approval_status filter strictly against schema-admitted values.
			if rawStatus, ok := p.Args["status"].(string); ok && strings.TrimSpace(rawStatus) != "" {
				st := store.ExecutionGrantApprovalStatus(strings.TrimSpace(rawStatus))
				if !st.Valid() {
					return nil, errors.New("invalid approval_status: use pending_approval, approved, rejected, or revoked")
				}
				filter.ApprovalStatus = st
			}
			// Scope non-admin actors strictly to Grants owned by or awaiting approval from their active teams.
			if !filter.IncludeAll {
				if ownerStore := workspaceServiceOwnerRepo(s); ownerStore != nil {
					teams, err := activeTeamIDsForActor(ctx, ownerStore, actor)
					if err != nil {
						slog.ErrorContext(ctx, "failed to load active team memberships for executionGrants", slog.String("error_code", "execution_grant_list_failed"))
						return nil, errors.New("failed to determine team visibility")
					}
					filter.ActorActiveTeamIDs = teams
				}
			}

			grants, err := grantStore.ListExecutionGrants(ctx, filter)
			if err != nil {
				slog.ErrorContext(ctx, "failed to list execution grants via GraphQL", slog.String("error_code", "execution_grant_list_failed"))
				return nil, errors.New("failed to list execution grants")
			}
			out := make([]map[string]any, 0, len(grants))
			for _, g := range grants {
				out = append(out, projectExecutionGrantGraphQL(g))
			}
			span.SetAttributes(attribute.Int("grant_count", len(out)))
			return out, nil
		},
	}
}

// executionGrantGraphQLField resolves one Execution Grant by UUID or name after enforcing actor visibility.
func executionGrantGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: executionGrantGraphQLType,
		Args: graphql.FieldConfigArgument{
			"ref": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.execution_grants.get")
			defer span.End()

			actor, ok := accesscontrol.ActorFromContext(ctx)
			// Reject unauthenticated calls before resolving any Execution Grant reference.
			if !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			grantStore := executionGrantStoreFrom(s)
			// Fail closed when Execution Grant persistence is unavailable.
			if grantStore == nil {
				return nil, errors.New("execution grant storage is unavailable")
			}
			ref := normalizeGrantRefParam(p.Args["ref"].(string))
			// Require a non-empty Grant UUID or name.
			if ref == "" {
				return nil, errors.New("grant reference is required")
			}
			const errExecutionGrantForbidden = "forbidden: you do not have permission to view this execution grant"
			grant, err := grantStore.GetExecutionGrant(ctx, ref)
			if errors.Is(err, store.ErrExecutionGrantNotFound) {
				// Suppress Grant name/UUID existence oracles: only workspace-wide Grant readers may distinguish missing from forbidden.
				if !actorHasWorkspaceGrantRead(ctx, actor) {
					return nil, errors.New(errExecutionGrantForbidden)
				}
				return nil, nil
			}
			if err != nil {
				slog.ErrorContext(ctx, "failed to get execution grant via GraphQL", slog.String("error_code", "execution_grant_get_failed"))
				return nil, errors.New("failed to load execution grant")
			}
			visible, err := actorCanViewGrant(ctx, s, actor, *grant)
			if err != nil {
				slog.ErrorContext(ctx, "failed to evaluate execution grant visibility", slog.String("error_code", "execution_grant_get_failed"))
				return nil, errors.New("failed to authorize execution grant visibility")
			}
			// Deny actors lacking token.read, access.manage, or owning/approving team membership with the identical forbidden error.
			if !visible {
				return nil, errors.New(errExecutionGrantForbidden)
			}
			span.SetAttributes(attribute.String("grant.id", grant.ID.String()))
			return projectExecutionGrantGraphQL(*grant), nil
		},
	}
}

// executionGrantTokensGraphQLField lists secret-free static token summaries (including hydrated fixed bindings)
// issued under one Execution Grant after enforcing token.read or token.manage.
func executionGrantTokensGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(executionTokenSummaryGraphQLType))),
		Args: graphql.FieldConfigArgument{
			"grant":           &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
			"include_revoked": &graphql.ArgumentConfig{Type: graphql.Boolean},
			"include_expired": &graphql.ArgumentConfig{Type: graphql.Boolean},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.execution_grant_tokens.list")
			defer span.End()

			actor, ok := accesscontrol.ActorFromContext(ctx)
			// Reject unauthenticated calls before evaluating token RBAC.
			if !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			// Enforce token.read or token.manage BEFORE probing whether the target Grant exists.
			if !actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionTokenRead) &&
				!actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionTokenManage) {
				return nil, errors.New("forbidden: token.read or token.manage is required to list grant static tokens")
			}
			grantStore := executionGrantStoreFrom(s)
			tokenRepo := executionTokenRepo(s)
			// Fail closed when Grant or token storage is unavailable.
			if grantStore == nil || tokenRepo == nil {
				return nil, errors.New("execution grant or token storage is unavailable")
			}
			ref := normalizeGrantRefParam(p.Args["grant"].(string))
			// Require a non-empty Grant UUID or name.
			if ref == "" {
				return nil, errors.New("grant reference is required")
			}
			grant, err := grantStore.GetExecutionGrant(ctx, ref)
			if errors.Is(err, store.ErrExecutionGrantNotFound) {
				return nil, errors.New("execution grant not found")
			}
			if err != nil {
				slog.ErrorContext(ctx, "failed to load execution grant for token list", slog.String("error_code", "grant_static_tokens_list_failed"))
				return nil, errors.New("failed to load execution grant")
			}

			includeRevoked, _ := p.Args["include_revoked"].(bool)
			includeExpired, _ := p.Args["include_expired"].(bool)
			grantIDCopy := grant.ID
			tokens, err := tokenRepo.ListTokens(ctx, store.ExecutionTokenListFilter{
				GrantID:        &grantIDCopy,
				IncludeRevoked: includeRevoked,
				IncludeExpired: includeExpired,
			})
			if err != nil {
				slog.ErrorContext(ctx, "failed to list grant static tokens via GraphQL", slog.String("error_code", "grant_static_tokens_list_failed"))
				return nil, errors.New("failed to list static tokens for execution grant")
			}

			out := make([]map[string]any, 0, len(tokens))
			for _, tok := range tokens {
				var bindings []store.ExecutionTokenBinding
				// Hydrate fixed connection bindings only for fixed-mode tokens so dynamic listings avoid extra queries.
				if tok.BindingMode == store.ExecutionTokenBindingFixed {
					bindings, err = tokenRepo.ListTokenBindings(ctx, tok.ID)
					// Fail closed on binding lookup errors rather than returning incomplete static token config.
					if err != nil {
						slog.ErrorContext(ctx, "failed to hydrate grant static token bindings", slog.String("error_code", "grant_static_tokens_bindings_failed"))
						return nil, errors.New("failed to load static token bindings")
					}
				}
				out = append(out, projectExecutionTokenSummaryGraphQL(tok, bindings))
			}
			span.SetAttributes(attribute.String("grant.id", grant.ID.String()), attribute.Int("token_count", len(out)))
			return out, nil
		},
	}
}

// executionGrantApprovalsGraphQLField returns live team approvals and any pending staged widening change request for a Grant.
func executionGrantApprovalsGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(executionGrantApprovalsGraphQLType),
		Args: graphql.FieldConfigArgument{
			"grant": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.execution_grant_approvals.get")
			defer span.End()

			actor, ok := accesscontrol.ActorFromContext(ctx)
			// Reject unauthenticated calls before inspecting Grant approvals.
			if !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			grantStore := executionGrantStoreFrom(s)
			// Fail closed when Execution Grant persistence is unavailable.
			if grantStore == nil {
				return nil, errors.New("execution grant storage is unavailable")
			}
			ref := normalizeGrantRefParam(p.Args["grant"].(string))
			// Require a non-empty Grant UUID or name.
			if ref == "" {
				return nil, errors.New("grant reference is required")
			}
			const errExecutionGrantApprovalsForbidden = "forbidden: you do not have permission to view approvals for this execution grant"
			grant, err := grantStore.GetExecutionGrant(ctx, ref)
			if errors.Is(err, store.ErrExecutionGrantNotFound) {
				// Suppress Grant name/UUID existence oracles: only workspace-wide Grant readers may see not-found errors.
				if !actorHasWorkspaceGrantRead(ctx, actor) {
					return nil, errors.New(errExecutionGrantApprovalsForbidden)
				}
				return nil, errors.New("execution grant not found")
			}
			if err != nil {
				slog.ErrorContext(ctx, "failed to load execution grant approvals via GraphQL", slog.String("error_code", "grant_approvals_get_failed"))
				return nil, errors.New("failed to load execution grant approvals")
			}
			visible, err := actorCanViewGrant(ctx, s, actor, *grant)
			if err != nil {
				slog.ErrorContext(ctx, "failed to verify grant visibility for approvals", slog.String("error_code", "grant_approvals_get_failed"))
				return nil, errors.New("failed to authorize execution grant visibility")
			}
			// Enforce the same owning/approving team and token.read/access.manage visibility rule with the identical forbidden error.
			if !visible {
				return nil, errors.New(errExecutionGrantApprovalsForbidden)
			}
			span.SetAttributes(attribute.String("grant.id", grant.ID.String()))
			return map[string]any{
				"grant_id":               grant.ID.String(),
				"grant_name":             grant.Name,
				"grant_rev":              int(grant.GrantRev),
				"approval_status":        string(grant.ApprovalStatus),
				"scope_digest":           grant.ScopeDigest,
				"approvals":              projectGrantApprovalsGraphQL(grant.Approvals),
				"pending_change_request": projectGrantChangeRequestGraphQL(grant.PendingChangeRequest),
			}, nil
		},
	}
}

// oidcProvidersGraphQLField lists all workspace-trusted external OIDC providers after access.read policy enforcement.
func oidcProvidersGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(oidcProviderGraphQLType))),
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.oidc_providers.list")
			defer span.End()

			// Require an authenticated actor even when invoked directly in unit tests bypassing middleware.
			if _, ok := accesscontrol.ActorFromContext(ctx); !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			repo := oidcProviderStoreFrom(s)
			// Fail closed when OIDC provider storage is unavailable.
			if repo == nil {
				return nil, errors.New("OIDC provider storage is unavailable")
			}
			providers, err := repo.ListOIDCProviders(ctx)
			if err != nil {
				slog.ErrorContext(ctx, "failed to list OIDC providers via GraphQL", slog.String("error_code", "oidc_provider_list_failed"))
				return nil, errors.New("failed to list OIDC providers")
			}
			out := make([]map[string]any, 0, len(providers))
			for _, provider := range providers {
				out = append(out, projectOIDCProviderGraphQL(provider))
			}
			span.SetAttributes(attribute.Int("provider_count", len(out)))
			return out, nil
		},
	}
}

// oidcProviderGraphQLField loads one workspace-trusted external OIDC provider by UUID or exact name.
func oidcProviderGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: oidcProviderGraphQLType,
		Args: graphql.FieldConfigArgument{
			"ref": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.oidc_providers.get")
			defer span.End()

			// Require an authenticated actor even when invoked directly in unit tests.
			if _, ok := accesscontrol.ActorFromContext(ctx); !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			repo := oidcProviderStoreFrom(s)
			// Fail closed when OIDC provider storage is unavailable.
			if repo == nil {
				return nil, errors.New("OIDC provider storage is unavailable")
			}
			ref := strings.TrimSpace(p.Args["ref"].(string))
			// Reject blank references before querying storage.
			if ref == "" {
				return nil, errors.New("OIDC provider reference is required")
			}
			provider, err := repo.GetOIDCProvider(ctx, ref)
			// Missing OIDC providers resolve cleanly to null on nullable single-object lookups.
			if errors.Is(err, store.ErrOIDCProviderNotFound) {
				return nil, nil
			}
			if err != nil {
				slog.ErrorContext(ctx, "failed to load OIDC provider via GraphQL", slog.String("error_code", "oidc_provider_get_failed"))
				return nil, errors.New("failed to load OIDC provider")
			}
			span.SetAttributes(attribute.String("oidc_provider.id", provider.ID.String()))
			return projectOIDCProviderGraphQL(*provider), nil
		},
	}
}

// signingKeysGraphQLField lists secret-free public metadata for Engine's Ed25519 signing keys.
func signingKeysGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(signingKeySummaryGraphQLType))),
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.signing_keys.list")
			defer span.End()

			// Require an authenticated actor before listing Engine signing key metadata.
			if _, ok := accesscontrol.ActorFromContext(ctx); !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			repo := signingKeyStoreFrom(s)
			// Fail closed when signing-key storage is unavailable.
			if repo == nil {
				return nil, errors.New("signing key storage is unavailable")
			}
			keys, err := repo.ListSigningKeys(ctx)
			if err != nil {
				slog.ErrorContext(ctx, "failed to list signing keys via GraphQL", slog.String("error_code", "signing_key_list_failed"))
				return nil, errors.New("failed to list signing keys")
			}
			out := make([]map[string]any, 0, len(keys))
			for _, key := range keys {
				out = append(out, projectSigningKeyGraphQL(key))
			}
			span.SetAttributes(attribute.Int("signing_key_count", len(out)))
			return out, nil
		},
	}
}

// workspaceServiceOwnerGraphQLField resolves a workspace service by UUID or slug and returns its team ownership lock
// after enforcing service.read or service.manage on the canonical service UUID without leaking existence to unauthorized callers.
func workspaceServiceOwnerGraphQLField(s store.Store) *graphql.Field {
	return &graphql.Field{
		Type: workspaceServiceOwnerGraphQLType,
		Args: graphql.FieldConfigArgument{
			"service_id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
		},
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			ctx, span := otel.Tracer("engine").Start(p.Context, "engine.graphql.workspace_service_owner.get")
			defer span.End()

			actor, ok := accesscontrol.ActorFromContext(ctx)
			// Reject unauthenticated calls before touching service ownership storage.
			if !ok {
				return nil, accesscontrol.ErrAuthenticationRequired
			}
			ownerStore := workspaceServiceOwnerRepo(s)
			// Fail closed when service ownership storage is unavailable.
			if ownerStore == nil {
				return nil, errors.New("service ownership storage is unavailable")
			}
			serviceRef := strings.TrimSpace(p.Args["service_id"].(string))
			// Require a non-empty UUID or slug before querying storage.
			if serviceRef == "" {
				return nil, errors.New("service_id is required")
			}
			const errWorkspaceServiceOwnerForbidden = "forbidden: service.read or service.manage is required"
			svc, err := ownerStore.ResolveWorkspaceServiceByRef(ctx, serviceRef)
			if err != nil {
				// Suppress existence and ambiguity oracles for both zero-scope and resource-scoped callers;
				// only workspace-wide service readers/managers may observe null or ambiguity diagnostics.
				if !actorHasWorkspaceServiceRead(ctx, actor) {
					return nil, errors.New(errWorkspaceServiceOwnerForbidden)
				}
				// Missing services resolve to null only for callers holding workspace-wide service visibility.
				if errors.Is(err, store.ErrWorkspaceServiceNotFound) {
					return nil, nil
				}
				// Ambiguous short slugs return an explicit disambiguation error only to workspace-wide service readers.
				if errors.Is(err, store.ErrWorkspaceServiceRefAmbiguous) {
					return nil, errors.New("multiple workspace services match that slug; specify the service UUID or @provider/<slug>")
				}
				slog.ErrorContext(ctx, "failed to resolve workspace service owner via GraphQL", slog.String("error_code", "service_owner_resolve_failed"))
				return nil, errors.New("failed to resolve workspace service")
			}
			// Enforce exact resource-scoped or workspace-scoped service.read/service.manage on the resolved UUID.
			if !actorHasAnyServicePermission(ctx, actor, svc.ServiceID, accesscontrol.PermissionServiceRead, accesscontrol.PermissionServiceManage) {
				return nil, errors.New(errWorkspaceServiceOwnerForbidden)
			}
			owner, err := ownerStore.GetWorkspaceServiceOwner(ctx, svc.ServiceID)
			// Concurrent removal resolves cleanly to null for authorized callers.
			if errors.Is(err, store.ErrWorkspaceServiceNotFound) {
				return nil, nil
			}
			if err != nil {
				slog.ErrorContext(ctx, "failed to load workspace service owner via GraphQL", slog.String("error_code", "service_owner_get_failed"))
				return nil, errors.New("failed to load workspace service owner")
			}
			span.SetAttributes(attribute.String("service.id", owner.ServiceID.String()))
			return map[string]any{
				"service_id":      owner.ServiceID.String(),
				"service_slug":    owner.ServiceSlug,
				"owner_team_id":   optionalUUIDPtrGraphQLValue(owner.OwnerTeamID),
				"owner_team_slug": optionalNonEmptyGraphQLString(owner.OwnerTeamSlug),
				"owner_team_name": optionalNonEmptyGraphQLString(owner.OwnerTeamName),
			}, nil
		},
	}
}

// actorHasWorkspaceGrantRead reports whether actor holds workspace-wide visibility over all Execution Grants.
func actorHasWorkspaceGrantRead(ctx context.Context, actor accesscontrol.Actor) bool {
	// Workspace-wide token.read or access.manage permits distinguishing missing Grants from unauthorized Grants.
	return actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionTokenRead) ||
		actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionAccessManage)
}

// actorHasWorkspaceServiceRead reports whether actor holds workspace-wide service.read or service.manage.
func actorHasWorkspaceServiceRead(ctx context.Context, actor accesscontrol.Actor) bool {
	// Workspace-wide service visibility is required before reporting missing or ambiguous service slugs.
	return actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionServiceRead) ||
		actorHasWorkspacePermission(ctx, actor, accesscontrol.PermissionServiceManage)
}

// projectExecutionGrantGraphQL converts a store.ExecutionGrant into its secret-free GraphQL map projection.
func projectExecutionGrantGraphQL(g store.ExecutionGrant) map[string]any {
	return map[string]any{
		"id":                     g.ID.String(),
		"name":                   g.Name,
		"principal_id":           g.PrincipalID.String(),
		"grant_rev":              int(g.GrantRev),
		"owner_subject_id":       optionalUUIDPtrGraphQLValue(g.OwnerSubjectID),
		"owner_team_id":          optionalUUIDPtrGraphQLValue(g.OwnerTeamID),
		"default_bucket_id":      optionalUUIDPtrGraphQLValue(g.DefaultBucketID),
		"service_buckets":        uuidMapToGraphQLStringMap(g.ServiceBuckets),
		"webhook_buckets":        uuidMapToGraphQLStringMap(g.WebhookBuckets),
		"allowed_operations":     nonNilSlice(g.AllowedOperations),
		"version_pins":           nonNilStringMap(g.VersionPins),
		"allowed_events":         nonNilSlice(g.AllowedEvents),
		"allowed_transports":     nonNilSlice(g.AllowedTransports),
		"binding_mode":           string(g.BindingMode),
		"actor_mode":             string(g.ActorMode),
		"default_ttl_sec":        g.DefaultTTLSec,
		"max_ttl_sec":            g.MaxTTLSec,
		"cap_ttl_to_subject_exp": g.CapTTLToSubjectExp,
		"allow_static_tokens":    g.AllowStaticTokens,
		"allow_developer_mint":   g.AllowDeveloperMint,
		"can_delegate":           g.CanDelegate,
		"max_child_ttl_sec":      optionalIntPtrGraphQLValue(g.MaxChildTTLSec),
		"rate_limit_rpm":         optionalIntPtrGraphQLValue(g.RateLimitRPM),
		"concurrency_limit":      optionalIntPtrGraphQLValue(g.ConcurrencyLimit),
		"approval_status":        string(g.ApprovalStatus),
		"scope_digest":           g.ScopeDigest,
		"revoked_at":             optionalGraphQLTimePtrValue(g.RevokedAt),
		"revoked_by_subject":     optionalUUIDPtrGraphQLValue(g.RevokedBySubject),
		"created_at":             formatGraphQLTimestamp(g.CreatedAt),
		"updated_at":             formatGraphQLTimestamp(g.UpdatedAt),
		"oidc_bindings":          projectGrantOIDCBindingsGraphQL(g.OIDCBindings),
		"fixed_bindings":         projectGrantFixedBindingsGraphQL(g.FixedBindings),
		"approvals":              projectGrantApprovalsGraphQL(g.Approvals),
		"pending_change_request": projectGrantChangeRequestGraphQL(g.PendingChangeRequest),
	}
}

// projectGrantOIDCBindingsGraphQL projects Grant OIDC trust bindings as a non-nil GraphQL list.
func projectGrantOIDCBindingsGraphQL(bindings []store.GrantOIDCBinding) []map[string]any {
	out := make([]map[string]any, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, map[string]any{
			"id":                       b.ID.String(),
			"grant_id":                 b.GrantID.String(),
			"oidc_provider_id":         b.OIDCProviderID.String(),
			"provider_name":            b.ProviderName,
			"provider_issuer":          b.ProviderIssuer,
			"name":                     b.Name,
			"claim_rules":              decodeGraphQLJSONValue(b.ClaimRules, []any{}),
			"actor_provider_id":        optionalUUIDPtrGraphQLValue(b.ActorProviderID),
			"actor_expected_audience":  b.ActorExpectedAudience,
			"actor_claim_rules":        decodeGraphQLJSONValue(b.ActorClaimRules, []any{}),
			"actor_end_user_ref_claim": b.ActorEndUserRefClaim,
			"max_ttl_override_sec":     optionalIntPtrGraphQLValue(b.MaxTTLOverrideSec),
			"enabled":                  b.Enabled,
			"created_by_subject":       optionalUUIDPtrGraphQLValue(b.CreatedBySubject),
			"created_at":               formatGraphQLTimestamp(b.CreatedAt),
			"updated_at":               formatGraphQLTimestamp(b.UpdatedAt),
		})
	}
	return out
}

// projectGrantFixedBindingsGraphQL projects Grant fixed OAuth connection bindings as a non-nil GraphQL list.
func projectGrantFixedBindingsGraphQL(bindings []store.GrantFixedBinding) []map[string]any {
	out := make([]map[string]any, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, map[string]any{
			"service_id":         b.ServiceID.String(),
			"auth_name":          b.AuthName,
			"auth_connection_id": b.AuthConnectionID.String(),
			"resource_id":        optionalUUIDPtrGraphQLValue(b.ResourceID),
			"created_at":         formatGraphQLTimestamp(b.CreatedAt),
		})
	}
	return out
}

// projectGrantApprovalsGraphQL projects per-service and per-app team approvals as a non-nil GraphQL list.
func projectGrantApprovalsGraphQL(approvals []store.GrantServiceApproval) []map[string]any {
	out := make([]map[string]any, 0, len(approvals))
	for _, a := range approvals {
		out = append(out, map[string]any{
			"id":                  a.ID.String(),
			"grant_id":            a.GrantID.String(),
			"change_request_id":   optionalUUIDPtrGraphQLValue(a.ChangeRequestID),
			"service_id":          optionalUUIDPtrGraphQLValue(a.ServiceID),
			"service_slug":        optionalNonEmptyGraphQLString(a.ServiceSlug),
			"app_family_id":       optionalUUIDPtrGraphQLValue(a.AppFamilyID),
			"app_slug":            optionalNonEmptyGraphQLString(a.AppSlug),
			"approving_team_id":   a.ApprovingTeamID.String(),
			"approving_team_slug": optionalNonEmptyGraphQLString(a.ApprovingTeamSlug),
			"approving_team_name": optionalNonEmptyGraphQLString(a.ApprovingTeamName),
			"scope_digest":        a.ScopeDigest,
			"status":              string(a.Status),
			"decided_by_subject":  optionalUUIDPtrGraphQLValue(a.DecidedBySubject),
			"decision_reason":     a.DecisionReason,
			"decided_at":          optionalGraphQLTimePtrValue(a.DecidedAt),
			"created_at":          formatGraphQLTimestamp(a.CreatedAt),
		})
	}
	return out
}

// projectGrantChangeRequestGraphQL projects an optional staged widening change request for GraphQL.
func projectGrantChangeRequestGraphQL(cr *store.GrantChangeRequest) interface{} {
	// Return GraphQL null when no staged change request exists on the Grant.
	if cr == nil {
		return nil
	}
	return map[string]any{
		"id":                    cr.ID.String(),
		"grant_id":              cr.GrantID.String(),
		"base_grant_rev":        int(cr.BaseGrantRev),
		"proposed_spec":         decodeGraphQLJSONValue(cr.ProposedSpec, map[string]any{}),
		"proposed_scope_digest": cr.ProposedScopeDigest,
		"status":                string(cr.Status),
		"requested_by_subject":  optionalUUIDPtrGraphQLValue(cr.RequestedBySubject),
		"created_at":            formatGraphQLTimestamp(cr.CreatedAt),
		"resolved_at":           optionalGraphQLTimePtrValue(cr.ResolvedAt),
		"approvals":             projectGrantApprovalsGraphQL(cr.Approvals),
	}
}

// projectExecutionTokenSummaryGraphQL converts one persisted ExecutionToken and its fixed bindings into a secret-free summary.
func projectExecutionTokenSummaryGraphQL(tok store.ExecutionToken, bindings []store.ExecutionTokenBinding) map[string]any {
	projectedBindings := make([]map[string]any, 0, len(bindings))
	for _, b := range bindings {
		projectedBindings = append(projectedBindings, map[string]any{
			"service_id":         b.ServiceID.String(),
			"auth_name":          b.AuthName,
			"auth_connection_id": b.AuthConnectionID.String(),
			"resource_id":        optionalUUIDPtrGraphQLValue(b.ResourceID),
		})
	}
	return map[string]any{
		"id":                 tok.ID.String(),
		"name":               tok.Name,
		"grant_id":           optionalUUIDPtrGraphQLValue(tok.GrantID),
		"grant_rev":          optionalInt64PtrGraphQLValue(tok.GrantRev),
		"parent_token_id":    optionalUUIDPtrGraphQLValue(tok.ParentTokenID),
		"default_bucket_id":  optionalUUIDPtrGraphQLValue(tok.DefaultBucketID),
		"service_buckets":    uuidMapToGraphQLStringMap(tok.ServiceBuckets),
		"webhook_buckets":    uuidMapToGraphQLStringMap(tok.WebhookBuckets),
		"allowed_operations": nonNilSlice(tok.AllowedOperations),
		"allowed_events":     nonNilSlice(tok.AllowedEvents),
		"allowed_transports": nonNilSlice(tok.AllowedTransports),
		"version_pins":       nonNilStringMap(tok.VersionPins),
		"binding_mode":       string(tok.BindingMode),
		"bindings":           projectedBindings,
		"can_delegate":       tok.CanDelegate,
		"max_child_ttl_sec":  optionalIntPtrGraphQLValue(tok.MaxChildTTLSec),
		"rate_limit_rpm":     optionalIntPtrGraphQLValue(tok.RateLimitRPM),
		"concurrency_limit":  optionalIntPtrGraphQLValue(tok.ConcurrencyLimit),
		"expires_at":         optionalGraphQLTimePtrValue(tok.ExpiresAt),
		"created_at":         formatGraphQLTimestamp(tok.CreatedAt),
		"last_used_at":       optionalGraphQLTimePtrValue(tok.LastUsedAt),
		"revoked_at":         optionalGraphQLTimePtrValue(tok.RevokedAt),
	}
}

// projectOIDCProviderGraphQL converts a store.OIDCProvider into its GraphQL map projection.
func projectOIDCProviderGraphQL(p store.OIDCProvider) map[string]any {
	return map[string]any{
		"id":                    p.ID.String(),
		"name":                  p.Name,
		"issuer":                p.Issuer,
		"jwks_uri":              p.JWKSURI,
		"discovery_uri":         p.DiscoveryURI,
		"usage":                 string(p.Usage),
		"expected_audience":     p.ExpectedAudience,
		"allowed_algs":          nonNilSlice(p.AllowedAlgs),
		"network_policy":        p.NetworkPolicy,
		"ca_bundle_pem":         optionalNonEmptyGraphQLString(p.CABundlePEM),
		"static_jwks":           decodeOptionalGraphQLJSONValue(p.StaticJWKS),
		"max_clock_skew_sec":    p.MaxClockSkewSec,
		"jwks_cache_ttl_sec":    p.JWKSCacheTTLSec,
		"max_assertion_ttl_sec": p.MaxAssertionTTLSec,
		"enabled":               p.Enabled,
		"created_by_subject":    optionalUUIDPtrGraphQLValue(p.CreatedBySubject),
		"created_at":            formatGraphQLTimestamp(p.CreatedAt),
		"updated_at":            formatGraphQLTimestamp(p.UpdatedAt),
	}
}

// projectSigningKeyGraphQL converts a secret-free store.SigningKey into its GraphQL map projection.
func projectSigningKeyGraphQL(k store.SigningKey) map[string]any {
	return map[string]any{
		"kid":            k.KID,
		"algorithm":      k.Algorithm,
		"public_key_jwk": decodeGraphQLJSONValue(k.PublicKeyJWK, map[string]any{}),
		"status":         string(k.Status),
		"activated_at":   formatGraphQLTimestamp(k.ActivatedAt),
		"retire_at":      optionalGraphQLTimePtrValue(k.RetireAt),
		"expires_at":     optionalGraphQLTimePtrValue(k.ExpiresAt),
		"created_at":     formatGraphQLTimestamp(k.CreatedAt),
	}
}

// uuidMapToGraphQLStringMap converts a map[string]uuid.UUID into a non-nil JSON-friendly string map.
func uuidMapToGraphQLStringMap(values map[string]uuid.UUID) map[string]string {
	out := make(map[string]string, len(values))
	for key, id := range values {
		out[key] = id.String()
	}
	return out
}

// decodeGraphQLJSONValue decodes raw JSON bytes into generic Go values with a guaranteed non-nil fallback for JSON! fields.
func decodeGraphQLJSONValue(raw json.RawMessage, fallback any) any {
	// Return the explicit non-nil fallback whenever raw JSON bytes are absent or whitespace-only.
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fallback
	}
	var decoded any
	// Fall back safely instead of failing response marshaling if legacy bytes are unreadable.
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded == nil {
		return fallback
	}
	return decoded
}

// decodeOptionalGraphQLJSONValue decodes optional raw JSON bytes into generic Go values or nil for nullable JSON fields.
func decodeOptionalGraphQLJSONValue(raw json.RawMessage) any {
	// Empty JSON payloads serialize as GraphQL null on nullable JSON fields.
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil
	}
	return decoded
}

// formatGraphQLTimestamp renders a timestamp in UTC RFC3339 format matching Engine GraphQL conventions.
func formatGraphQLTimestamp(t time.Time) string {
	// Zero timestamps emit an empty string rather than year 0001 when test fixtures omit CreatedAt.
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(mcpGraphQLTimeFormat)
}

// optionalGraphQLTimePtrValue renders an optional timestamp pointer as an RFC3339 string or GraphQL null.
func optionalGraphQLTimePtrValue(t *time.Time) interface{} {
	// Return GraphQL null when the timestamp pointer is absent.
	if t == nil {
		return nil
	}
	return t.UTC().Format(mcpGraphQLTimeFormat)
}

// optionalUUIDPtrGraphQLValue converts a nullable UUID pointer into its canonical string or GraphQL null.
func optionalUUIDPtrGraphQLValue(id *uuid.UUID) interface{} {
	// Treat both nil pointers and zero UUID placeholders as GraphQL null.
	if id == nil || *id == uuid.Nil {
		return nil
	}
	return id.String()
}

// optionalIntPtrGraphQLValue converts a nullable int pointer into a concrete int value or GraphQL null.
func optionalIntPtrGraphQLValue(v *int) interface{} {
	// Return GraphQL null when the integer ceiling is unset.
	if v == nil {
		return nil
	}
	return *v
}

// optionalInt64PtrGraphQLValue converts a nullable int64 pointer into a concrete int value or GraphQL null.
func optionalInt64PtrGraphQLValue(v *int64) interface{} {
	// Return GraphQL null when the revision counter pointer is unset.
	if v == nil {
		return nil
	}
	return int(*v)
}

// optionalNonEmptyGraphQLString converts an optional string into itself or GraphQL null when blank.
func optionalNonEmptyGraphQLString(v string) interface{} {
	// Represent empty optional metadata fields as GraphQL null.
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return v
}
