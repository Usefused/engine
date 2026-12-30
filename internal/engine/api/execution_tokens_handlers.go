package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const maxExecutionTokenBodyBytes = 1 << 20

// ExecutionTokenRevoker persists token revocation (including child cascade) and broadcasts peer invalidation.
type ExecutionTokenRevoker interface {
	RevokeToken(ctx context.Context, tokenID uuid.UUID) (*store.ExecutionTokenRevocation, error)
}

// ExecutionTokenBindingInput is the HTTP wire format for pinning one fixed end-user OAuth connection.
type ExecutionTokenBindingInput struct {
	Service          string     `json:"service,omitempty"`
	ServiceSlug      string     `json:"service_slug,omitempty"`
	ServiceID        *uuid.UUID `json:"service_id,omitempty"`
	AuthName         string     `json:"auth_name"`
	EndUserRef       string     `json:"end_user_ref,omitempty"`
	AuthConnectionID *uuid.UUID `json:"auth_connection_id,omitempty"`
	ResourceID       *uuid.UUID `json:"resource_id,omitempty"`
}

// ExecutionTokenSubstituteRequest is the runtime request payload for deriving a depth-1 substitute token.
type ExecutionTokenSubstituteRequest struct {
	Name             string                          `json:"name"`
	Allow            []string                        `json:"allow,omitempty"`
	VersionPins      map[string]string               `json:"version_pins,omitempty"`
	Events           []string                        `json:"events,omitempty"`
	Transports       []string                        `json:"transports,omitempty"`
	DefaultBucketID  *uuid.UUID                      `json:"default_bucket_id,omitempty"`
	ServiceBuckets   map[string]uuid.UUID            `json:"service_buckets,omitempty"`
	WebhookBuckets   map[string]uuid.UUID            `json:"webhook_buckets,omitempty"`
	BindingMode      store.ExecutionTokenBindingMode `json:"binding_mode,omitempty"`
	Bindings         []ExecutionTokenBindingInput    `json:"bindings,omitempty"`
	CanDelegate      bool                            `json:"can_delegate,omitempty"`
	ExpiresIn        *int64                          `json:"expires_in,omitempty"`
	ExpiresAt        *time.Time                      `json:"expires_at,omitempty"`
	RateLimitRPM     *int                            `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit *int                            `json:"concurrency_limit,omitempty"`
}

// ExecutionTokenBindingResponse exposes safe fixed connection metadata without secrets.
type ExecutionTokenBindingResponse struct {
	ServiceID        uuid.UUID  `json:"service_id"`
	AuthName         string     `json:"auth_name"`
	AuthConnectionID uuid.UUID  `json:"auth_connection_id"`
	ResourceID       *uuid.UUID `json:"resource_id,omitempty"`
}

// ExecutionTokenResponse is the wire representation of an Execution Token.
// Token is populated once on creation responses and omitted on all subsequent reads.
type ExecutionTokenResponse struct {
	ID                uuid.UUID                       `json:"id"`
	Name              string                          `json:"name"`
	PolicyID          *uuid.UUID                      `json:"policy_id,omitempty"`
	GrantID           *uuid.UUID                      `json:"grant_id,omitempty"`
	GrantRev          *int64                          `json:"grant_rev,omitempty"`
	ParentTokenID     *uuid.UUID                      `json:"parent_token_id,omitempty"`
	PrincipalID       uuid.UUID                       `json:"principal_id"`
	DefaultBucketID   *uuid.UUID                      `json:"default_bucket_id,omitempty"`
	ServiceBuckets    map[string]uuid.UUID            `json:"service_buckets"`
	WebhookBuckets    map[string]uuid.UUID            `json:"webhook_buckets"`
	Allow             []string                        `json:"allow"`
	AllowedOperations []string                        `json:"allowed_operations"`
	VersionPins       map[string]string               `json:"version_pins"`
	Events            []string                        `json:"events"`
	AllowedEvents     []string                        `json:"allowed_events"`
	Transports        []string                        `json:"transports"`
	AllowedTransports []string                        `json:"allowed_transports"`
	BindingMode       store.ExecutionTokenBindingMode `json:"binding_mode"`
	Bindings          []ExecutionTokenBindingResponse `json:"bindings,omitempty"`
	CanDelegate       bool                            `json:"can_delegate"`
	MaxChildTTLSec    *int                            `json:"max_child_ttl_sec,omitempty"`
	RateLimitRPM      *int                            `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit  *int                            `json:"concurrency_limit,omitempty"`
	IssuedBySubjectID *uuid.UUID                      `json:"issued_by_subject_id,omitempty"`
	ExpiresAt         *time.Time                      `json:"expires_at,omitempty"`
	RevokedAt         *time.Time                      `json:"revoked_at,omitempty"`
	LastUsedAt        *time.Time                      `json:"last_used_at,omitempty"`
	CreatedAt         time.Time                       `json:"created_at"`
	Token             string                          `json:"token,omitempty"`
}

// MountExecutionTokenControlRoutes registers the control-plane revocation route for Execution Tokens.
// Static tokens are minted under approved Execution Grants via POST /v1/grants/{grant_id}/tokens,
// and token reads live on Engine GraphQL (/engine/graphql).
func MountExecutionTokenControlRoutes(r chi.Router, _ store.Store, revoker ExecutionTokenRevoker) {
	r.Delete("/v1/tokens/{token_id}", RevokeExecutionTokenHandler(revoker))
}

// MountExecutionTokenRuntimeRoutes registers the parent-token-authenticated depth-1 substitute endpoint.
func MountExecutionTokenRuntimeRoutes(r chi.Router, s store.Store, validator auth.ExecutionTokenValidator) {
	MountExecutionTokenRuntimeRoutesWithSigner(r, s, validator, nil, "")
}

// MountExecutionTokenRuntimeRoutesWithSigner registers POST /v1/tokens/substitute supporting both static
// delegable root tokens and zero-DB-write depth-0 minted Ed25519 runtime JWTs.
func MountExecutionTokenRuntimeRoutesWithSigner(
	r chi.Router,
	s store.Store,
	validator auth.ExecutionTokenValidator,
	keyRing *auth.SigningKeyRing,
	publicURL string,
) {
	r.Post("/v1/tokens/substitute", SubstituteExecutionTokenHandlerWithSigner(s, validator, keyRing, publicURL))
}

// executionTokenRepo unwraps the segregated ExecutionTokenStore capability from s fail-closed.
func executionTokenRepo(s store.Store) store.ExecutionTokenRepository {
	provider, ok := s.(store.ExecutionTokenStore)
	// Refuse operations when the configured store does not support execution tokens.
	if !ok {
		return nil
	}
	return provider.ExecutionTokens()
}

// SubstituteExecutionTokenHandler authenticates strictly with a parent Execution Token bearer
// credential, enforces depth-1 and all 7 monotonic narrowing dimensions, and returns a one-time substitute secret.
func SubstituteExecutionTokenHandler(s store.Store, validator auth.ExecutionTokenValidator) http.HandlerFunc {
	return SubstituteExecutionTokenHandlerWithSigner(s, validator, nil, "")
}

// SubstituteExecutionTokenHandlerWithSigner authenticates via either a static delegable parent Execution Token
// or a depth-0 minted Ed25519 JWT, returning a depth-1 Ed25519 JWT with zero Postgres writes for minted parents.
func SubstituteExecutionTokenHandlerWithSigner(
	s store.Store,
	validator auth.ExecutionTokenValidator,
	keyRing *auth.SigningKeyRing,
	publicURL string,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.execution_tokens.substitute")
		defer span.End()

		rawToken, ok := bearerTokenFromRequest(r)
		// Substitute minting accepts ONLY a parent Execution Token via Authorization: Bearer.
		if !ok || validator == nil {
			recordExecutionTokenSpanOutcome(span, "unauthorized")
			writeRuntimeTokenError(w, http.StatusUnauthorized, "authentication_required", "A valid parent Execution Token bearer credential is required.")
			return
		}
		parentIdentity, err := validator.ValidateExecutionToken(ctx, rawToken)
		// Invalid, expired, or revoked parent tokens fail closed identically.
		if err != nil {
			recordExecutionTokenSpanOutcome(span, "unauthorized")
			writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented parent Execution Token is invalid or inactive.")
			return
		}
		// Enforce the hard depth-1 ceiling before reading or decoding the request body.
		if parentIdentity.ParentTokenID != nil || !parentIdentity.CanDelegate {
			recordExecutionTokenSpanOutcome(span, "delegation_forbidden")
			writeRuntimeTokenError(w, http.StatusForbidden, "token_delegation_forbidden", "Only root Execution Tokens with delegation enabled may mint substitute tokens.")
			return
		}

		repo := executionTokenRepo(s)
		// Static parent tokens require execution token persistence; minted JWT parents require a signing key ring.
		if !parentIdentity.IsMintedJWT && repo == nil {
			recordExecutionTokenSpanOutcome(span, "unavailable")
			writeRuntimeTokenError(w, http.StatusServiceUnavailable, "execution_token_store_unavailable", "Execution token storage is unavailable.")
			return
		}
		if parentIdentity.IsMintedJWT && keyRing == nil {
			recordExecutionTokenSpanOutcome(span, "unavailable")
			writeRuntimeTokenError(w, http.StatusServiceUnavailable, "signing_key_ring_unavailable", "Minted JWT delegation is unavailable.")
			return
		}

		var payload ExecutionTokenSubstituteRequest
		// Strictly decode one bounded JSON payload without unknown fields.
		if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxExecutionTokenBodyBytes), &payload); err != nil {
			recordExecutionTokenSpanOutcome(span, "invalid")
			writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_substitute_request", "The substitute token request body is invalid.")
			return
		}
		// Reject explicit attempts to request delegation on a substitute token with 403.
		if payload.CanDelegate {
			recordExecutionTokenSpanOutcome(span, "delegation_forbidden")
			writeRuntimeTokenError(w, http.StatusForbidden, "token_delegation_forbidden", "Substitute tokens can never delegate further.")
			return
		}
		// Prevent a sub-agent substitute from overriding end_user_ref OR injecting an arbitrary auth_connection_id when the parent minted JWT carries a verified actor identity.
		if parentIdentity.IsMintedJWT && parentIdentity.VerifiedActorFingerprint != "" {
			for _, b := range payload.Bindings {
				if strings.TrimSpace(b.EndUserRef) != "" || b.AuthConnectionID != nil {
					recordExecutionTokenSpanOutcome(span, "actor_binding_mismatch")
					writeRuntimeTokenError(w, http.StatusForbidden, "actor_binding_mismatch", "Cannot supply end_user_ref or auth_connection_id overrides on a verified actor-bound minted token.")
					return
				}
			}
		}
		// Depth-1 minted JWTs never embed internal bucket UUIDs on the wire; fail closed instead of silently ignoring bucket override requests.
		if parentIdentity.IsMintedJWT && (payload.DefaultBucketID != nil || payload.ServiceBuckets != nil || payload.WebhookBuckets != nil) {
			recordExecutionTokenSpanOutcome(span, "invalid")
			writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_substitute_request", "Bucket overrides cannot be changed when deriving depth-1 minted JWT substitutes.")
			return
		}

		expiresIn, err := tokenExpiryDuration(payload.ExpiresIn)
		// Reject non-positive or out-of-range relative TTLs before narrowing checks.
		if err != nil {
			recordExecutionTokenSpanOutcome(span, "invalid")
			writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_substitute_request", "The requested substitute expiry is invalid.")
			return
		}

		parentToken := parentIdentity.ToExecutionToken()
		now := time.Now().UTC()
		narrowingReq := auth.SubstituteNarrowingRequest{
			Name:             payload.Name,
			Allow:            payload.Allow,
			VersionPins:      payload.VersionPins,
			Events:           payload.Events,
			Transports:       payload.Transports,
			DefaultBucketID:  payload.DefaultBucketID,
			ServiceBuckets:   payload.ServiceBuckets,
			WebhookBuckets:   payload.WebhookBuckets,
			BindingMode:      payload.BindingMode,
			CanDelegate:      payload.CanDelegate,
			ExpiresAt:        payload.ExpiresAt,
			ExpiresIn:        expiresIn,
			RateLimitRPM:     payload.RateLimitRPM,
			ConcurrencyLimit: payload.ConcurrencyLimit,
		}

		// Validate operations, version pins, events, buckets, transports, expiry, and quotas BEFORE
		// touching PostgreSQL for bindings so callers cannot probe end_user_ref existence on invalid requests.
		scope, err := auth.ValidateSubstituteScopeAndLimits(parentToken, narrowingReq, now)
		if err != nil {
			writeSubstituteNarrowingError(w, span, err)
			return
		}

		// Resolve or match fixed bindings strictly within the validated child scope and parent binding mode.
		var resolvedBindings []store.ExecutionTokenBinding
		if len(payload.Bindings) > 0 || parentIdentity.BindingMode == store.ExecutionTokenBindingFixed {
			if repo == nil && len(payload.Bindings) > 0 {
				recordExecutionTokenSpanOutcome(span, "unavailable")
				writeRuntimeTokenError(w, http.StatusServiceUnavailable, "execution_token_store_unavailable", "Connection binding resolution is unavailable.")
				return
			}
			resolvedBindings, err = resolveSubstituteBindingInputs(ctx, repo, parentIdentity, scope, payload.BindingMode, payload.Bindings)
			if err != nil {
				writeSubstituteBindingError(w, span, err)
				return
			}
			// Because depth-1 minted JWTs never execute insertExecutionTokenBindingsTx, explicitly verify any direct
			// (service_id, auth_connection_id, resource_id) binding against the Grant's exact outbound bucket before sealing into fbd.
			if parentIdentity.IsMintedJWT && parentIdentity.BindingMode != store.ExecutionTokenBindingFixed && len(payload.Bindings) > 0 {
				resolvedBindings, err = verifyMintedDirectBindings(ctx, s, scope.DefaultBucketID, scope.ServiceBuckets, payload.Bindings, resolvedBindings)
				if err != nil {
					writeSubstituteBindingError(w, span, err)
					return
				}
			}
		}
		narrowingReq.Bindings = resolvedBindings

		narrowed, err := auth.ValidateSubstituteNarrowing(parentToken, parentIdentity.Bindings, narrowingReq, now)
		// Reject any remaining depth-2 or monotonic widening attempt with explicit secret-free status codes.
		if err != nil {
			writeSubstituteNarrowingError(w, span, err)
			return
		}

		// Depth-0 minted Ed25519 JWT parents mint a depth-1 Ed25519 JWT with ZERO PostgreSQL writes.
		if parentIdentity.IsMintedJWT {
			issuer := CanonicalEngineIssuer(ctx, publicURL)
			childJTI, signedJWT, signErr := mintDepth1SubstituteJWT(keyRing, issuer, parentIdentity, narrowed, now)
			if signErr != nil {
				recordExecutionTokenSpanOutcome(span, "failed")
				slog.ErrorContext(ctx, "failed to sign depth-1 substitute minted JWT", slog.String("error_code", "substitute_jwt_sign_failed"))
				writeRuntimeTokenError(w, http.StatusInternalServerError, "substitute_token_create_failed", "The Engine could not sign the depth-1 substitute token.")
				return
			}
			childTok := narrowed.Token
			childTok.ID = childJTI
			childTok.CreatedAt = now
			// Preserve backing Grant lineage on the wire projection for minted depth-1 substitutes.
			if parentIdentity.GrantID != nil {
				gid := *parentIdentity.GrantID
				childTok.GrantID = &gid
				rev := parentIdentity.GrantRev
				childTok.GrantRev = &rev
			}
			span.SetAttributes(
				attribute.String("outcome", "created"),
				attribute.Bool("token.is_substitute", true),
				attribute.Bool("token.is_minted_jwt", true),
				attribute.String("token.binding_mode", string(childTok.BindingMode)),
				attribute.Int("token.binding_count", len(narrowed.Bindings)),
			)
			setOneTimeSecretResponseHeaders(w)
			writeJSONStatus(w, http.StatusCreated, projectExecutionTokenResponse(childTok, narrowed.Bindings, signedJWT))
			return
		}

		// Propagate backing Grant lineage onto static substitute children so Grant revocation kills children too.
		if parentIdentity.GrantID != nil {
			gid := *parentIdentity.GrantID
			narrowed.Token.GrantID = &gid
			if parentIdentity.GrantRev > 0 {
				rev := parentIdentity.GrantRev
				narrowed.Token.GrantRev = &rev
			}
		}

		plaintext, tokenHash, err := auth.NewSubstituteExecutionToken()
		// Abort if CSPRNG token generation fails.
		if err != nil {
			recordExecutionTokenSpanOutcome(span, "failed")
			slog.ErrorContext(ctx, "failed to generate substitute execution token", slog.String("error_code", "substitute_token_generate_failed"))
			writeRuntimeTokenError(w, http.StatusInternalServerError, "substitute_token_create_failed", "The Engine could not generate the substitute token.")
			return
		}

		stored, err := repo.CreateSubstituteToken(ctx, store.ExecutionTokenIssue{
			Token:     narrowed.Token,
			TokenHash: tokenHash,
			Bindings:  narrowed.Bindings,
		})
		// Re-check persistence-level delegation race (e.g. concurrent parent or Grant revocation) and binding errors.
		if err != nil {
			writeSubstitutePersistenceError(w, ctx, span, err)
			return
		}

		span.SetAttributes(
			attribute.String("outcome", "created"),
			attribute.Bool("token.is_substitute", true),
			attribute.String("token.binding_mode", string(stored.BindingMode)),
			attribute.Int("token.binding_count", len(narrowed.Bindings)),
		)
		setOneTimeSecretResponseHeaders(w)
		writeJSONStatus(w, http.StatusCreated, projectExecutionTokenResponse(*stored, narrowed.Bindings, plaintext))
	}
}

// RevokeExecutionTokenHandler revokes one execution token (and cascades children for root tokens)
// through the cross-replica invalidation service.
func RevokeExecutionTokenHandler(revoker ExecutionTokenRevoker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.execution_tokens.revoke")
		defer span.End()
		ctx = contextWithControlMutationTelemetryRecorded(ctx)

		// Revoking tokens requires an authenticated control-plane actor.
		if _, err := controlActorAccount(ctx); err != nil {
			recordExecutionTokenSpanOutcome(span, "unauthorized")
			writeControlAPIMutationError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required to revoke an execution token.", "Log in or provide a valid Fused credential.", "execution_token_revoke", "", "not_committed", "")
			return
		}
		if revoker == nil {
			recordExecutionTokenSpanOutcome(span, "unavailable")
			writeControlAPIMutationError(w, ctx, http.StatusServiceUnavailable, "execution_token_revoker_unavailable", "Execution token revocation service is unavailable.", "Retry after Engine startup completes.", "execution_token_revoke", "", "not_committed", "")
			return
		}
		tokenID, err := uuid.Parse(chi.URLParam(r, "token_id"))
		// Require an exact UUID selector so revocation never broadens.
		if err != nil || tokenID == uuid.Nil {
			recordExecutionTokenSpanOutcome(span, "invalid")
			writeControlAPIMutationError(w, ctx, http.StatusBadRequest, "invalid_token_id", "The execution token ID is not a valid UUID.", "Use a token ID returned by GET /v1/tokens.", "execution_token_revoke", "", "not_committed", "")
			return
		}
		if _, err := revoker.RevokeToken(ctx, tokenID); err != nil {
			// Absent token proves revocation did not commit.
			if errors.Is(err, store.ErrExecutionTokenNotFound) {
				recordExecutionTokenSpanOutcome(span, "not_found")
				writeControlAPIMutationError(w, ctx, http.StatusNotFound, "execution_token_not_found", "The requested execution token was not found.", "Refresh the token list before retrying.", "execution_token_revoke", "", "not_committed", "")
				return
			}
			recordExecutionTokenSpanOutcome(span, "failed")
			slog.ErrorContext(ctx, "failed to revoke execution token", slog.String("error_code", "execution_token_revoke_failed"))
			writeControlAPIMutationError(w, ctx, http.StatusInternalServerError, "execution_token_revoke_failed", "The Engine could not revoke the execution token.", "Inspect the token list before retrying.", "execution_token_revoke", "", "unknown", "")
			return
		}
		span.SetAttributes(attribute.String("outcome", "revoked"))
		w.WriteHeader(http.StatusNoContent)
	}
}

// resolveRootTokenExpiry validates mutually exclusive expires_in / expires_at inputs.
func resolveRootTokenExpiry(expiresInSec *int64, expiresAt *time.Time, now time.Time) (*time.Time, error) {
	// Reject ambiguous payloads specifying both relative and absolute expiry.
	if expiresInSec != nil && expiresAt != nil {
		return nil, fmtInvalidPolicyErr("specify either expires_in or expires_at, not both")
	}
	if expiresInSec != nil {
		dur, err := tokenExpiryDuration(expiresInSec)
		if err != nil {
			return nil, fmtInvalidPolicyErr(err.Error())
		}
		t := now.Add(*dur).UTC()
		return &t, nil
	}
	if expiresAt != nil {
		// Reject already-expired timestamps before inserting a dead credential.
		if !expiresAt.After(now) {
			return nil, fmtInvalidPolicyErr("expires_at must be in the future")
		}
		t := expiresAt.UTC()
		return &t, nil
	}
	return nil, nil
}

// fmtInvalidPolicyErr wraps static safe validation messages under auth.ErrInvalidTokenPolicy.
func fmtInvalidPolicyErr(reason string) error {
	return errors.Join(auth.ErrInvalidTokenPolicy, errors.New(reason))
}

// resolveOptionalBucketRef resolves either an explicit bucket UUID or bucket name via store lookup.
func resolveOptionalBucketRef(ctx context.Context, s store.Store, id *uuid.UUID, name string) (*uuid.UUID, error) {
	trimmedName := strings.TrimSpace(name)
	// Reject explicit nil UUID pointers.
	if id != nil && *id == uuid.Nil {
		return nil, fmtInvalidPolicyErr("default_bucket_id must be a valid UUID")
	}
	if id == nil && trimmedName == "" {
		return nil, nil
	}
	if trimmedName == "" {
		copied := *id
		return &copied, nil
	}
	// Resolve friendly bucket names against the workspace store.
	if s == nil {
		return nil, store.ErrBucketNotFound
	}
	bucket, err := s.GetBucketByName(ctx, trimmedName)
	if err != nil || bucket == nil {
		return nil, store.ErrBucketNotFound
	}
	// Reject conflicting default_bucket_id and default_bucket values.
	if id != nil && *id != bucket.ID {
		return nil, fmtInvalidPolicyErr("default_bucket_id conflicts with default_bucket")
	}
	copied := bucket.ID
	return &copied, nil
}

// resolveBucketRefMap converts a map of target -> bucket UUID or bucket name into a normalized UUID map.
func resolveBucketRefMap(ctx context.Context, s store.Store, raw map[string]string) (map[string]uuid.UUID, error) {
	if len(raw) == 0 {
		return map[string]uuid.UUID{}, nil
	}
	resolved := make(map[string]uuid.UUID, len(raw))
	for k, v := range raw {
		trimmedVal := strings.TrimSpace(v)
		// Every bucket map entry requires a non-empty bucket UUID or bucket name.
		if trimmedVal == "" {
			return nil, fmtInvalidPolicyErr("bucket reference cannot be empty")
		}
		if parsed, err := uuid.Parse(trimmedVal); err == nil {
			if parsed == uuid.Nil {
				return nil, fmtInvalidPolicyErr("bucket UUID cannot be nil")
			}
			resolved[k] = parsed
			continue
		}
		if s == nil {
			return nil, store.ErrBucketNotFound
		}
		bucket, err := s.GetBucketByName(ctx, trimmedVal)
		if err != nil || bucket == nil {
			return nil, store.ErrBucketNotFound
		}
		resolved[k] = bucket.ID
	}
	return auth.NormalizeBucketMap(resolved)
}

// resolveSubstituteBindingInputs resolves or verifies substitute bindings without introducing
// any cross-user or cross-service end_user_ref existence oracle.
func resolveSubstituteBindingInputs(
	ctx context.Context,
	repo store.ExecutionTokenRepository,
	parent auth.ExecutionTokenIdentity,
	scope *auth.ValidatedSubstituteScope,
	requestedMode store.ExecutionTokenBindingMode,
	inputs []ExecutionTokenBindingInput,
) ([]store.ExecutionTokenBinding, error) {
	// Reject widening a fixed parent back to dynamic mode before touching bindings.
	if parent.BindingMode == store.ExecutionTokenBindingFixed && requestedMode == store.ExecutionTokenBindingDynamic {
		return nil, auth.ErrNarrowingViolation
	}
	// Distinguish omitted bindings (nil -> inherit on fixed parent) from explicit empty [] (reject on fixed parent).
	if inputs == nil {
		return nil, nil
	}
	if len(inputs) == 0 {
		return []store.ExecutionTokenBinding{}, nil
	}
	// Fixed parents NEVER invoke ResolveBinding on caller-supplied end_user_refs; they match strictly
	// against the parent's already-pinned auth_connection_id and optionally narrow nil -> active resource_id.
	if parent.BindingMode == store.ExecutionTokenBindingFixed {
		return resolveFixedParentSubstituteBindings(ctx, repo, parent.Bindings, scope.AllowedOperations, inputs)
	}
	// Dynamic parents may lock bindings only for services actually authorized by the child's narrowed allowlist.
	return resolveDynamicParentSubstituteBindings(ctx, repo, scope, inputs)
}

// resolveFixedParentSubstituteBindings validates substitute bindings against a fixed-mode parent's
// closed set of pinned connections without ever querying fused_auth_connections by end_user_ref.
func resolveFixedParentSubstituteBindings(
	ctx context.Context,
	repo store.ExecutionTokenRepository,
	parentBindings []store.ExecutionTokenBinding,
	childAllowedOps []string,
	inputs []ExecutionTokenBindingInput,
) ([]store.ExecutionTokenBinding, error) {
	type bindingKey struct {
		serviceID uuid.UUID
		authName  string
	}
	parentByKey := make(map[bindingKey]store.ExecutionTokenBinding, len(parentBindings))
	for _, pb := range parentBindings {
		parentByKey[bindingKey{serviceID: pb.ServiceID, authName: pb.AuthName}] = pb
	}
	allowedTargets := allowedOperationTargets(childAllowedOps)
	resolved := make([]store.ExecutionTokenBinding, 0, len(inputs))

	for _, input := range inputs {
		// Reject any end_user_ref probe on a fixed parent with a uniform narrowing violation so callers
		// can never distinguish existing victim end_user_refs from nonexistent ones.
		if strings.TrimSpace(input.EndUserRef) != "" {
			return nil, auth.ErrNarrowingViolation
		}
		serviceRef, err := canonicalBindingServiceRef(input)
		// Missing or malformed service references fail with uniform narrowing violation on fixed parents.
		if err != nil {
			return nil, auth.ErrNarrowingViolation
		}
		serviceID, serviceSlug, err := repo.ResolveServiceIdentity(ctx, serviceRef)
		// Unknown services fail uniformly without touching connections.
		if err != nil {
			return nil, auth.ErrNarrowingViolation
		}
		// Reject bindings for services outside the child's narrowed allow scope.
		if !bindingServiceAuthorizedByOps(allowedTargets, serviceID, serviceSlug) {
			return nil, auth.ErrNarrowingViolation
		}
		pb, exists := parentByKey[bindingKey{serviceID: serviceID, authName: strings.TrimSpace(input.AuthName)}]
		// Reject any (service_id, auth_name) slot not already pinned on the fixed parent, or mismatched connection ID.
		if !exists || input.AuthConnectionID == nil || *input.AuthConnectionID != pb.AuthConnectionID {
			return nil, auth.ErrNarrowingViolation
		}
		// When parent already pinned a specific resource_id, child must match it identically.
		if pb.ResourceID != nil {
			if input.ResourceID == nil || *input.ResourceID != *pb.ResourceID {
				return nil, auth.ErrNarrowingViolation
			}
		} else if input.ResourceID != nil {
			// When parent left resource_id unpinned, verify the requested resource is active on pb.AuthConnectionID.
			if err := repo.VerifyConnectionResource(ctx, pb.AuthConnectionID, *input.ResourceID); err != nil {
				return nil, auth.ErrNarrowingViolation
			}
		}
		resolved = append(resolved, store.ExecutionTokenBinding{
			ServiceID:        serviceID,
			AuthName:         pb.AuthName,
			AuthConnectionID: pb.AuthConnectionID,
			ResourceID:       input.ResourceID,
		})
	}
	return resolved, nil
}

// resolveDynamicParentSubstituteBindings verifies every requested binding targets a service granted
// in the child's narrowed allow scope before resolving connections inside that service's exact bucket.
func resolveDynamicParentSubstituteBindings(
	ctx context.Context,
	repo store.ExecutionTokenRepository,
	scope *auth.ValidatedSubstituteScope,
	inputs []ExecutionTokenBindingInput,
) ([]store.ExecutionTokenBinding, error) {
	allowedTargets := allowedOperationTargets(scope.AllowedOperations)
	for _, input := range inputs {
		serviceRef, err := canonicalBindingServiceRef(input)
		// Reject incomplete binding specs before touching Postgres.
		if err != nil {
			return nil, err
		}
		// Fast-path reject slug-based bindings outside the child's narrowed allowlist with zero DB lookups.
		if _, parseErr := uuid.Parse(serviceRef); parseErr != nil {
			if _, ok := allowedTargets[strings.ToLower(serviceRef)]; !ok {
				return nil, auth.ErrNarrowingViolation
			}
			continue
		}
		// UUID-based bindings resolve their canonical slug (workspace services only, never connections) to check scope.
		serviceID, serviceSlug, err := repo.ResolveServiceIdentity(ctx, serviceRef)
		if err != nil || !bindingServiceAuthorizedByOps(allowedTargets, serviceID, serviceSlug) {
			return nil, auth.ErrNarrowingViolation
		}
	}
	return resolveBindingInputsForToken(ctx, repo, scope.DefaultBucketID, scope.ServiceBuckets, inputs)
}

// allowedOperationTargets collects the lowercase service/app target keys granted by childAllowedOps.
func allowedOperationTargets(ops []string) map[string]struct{} {
	targets := make(map[string]struct{}, len(ops))
	for _, op := range ops {
		// Split canonical "<target>:<activity>" entries to extract target namespaces.
		if target, _, ok := strings.Cut(op, ":"); ok && target != "" {
			targets[strings.ToLower(target)] = struct{}{}
		}
	}
	return targets
}

// bindingServiceAuthorizedByOps reports whether either the canonical slug or UUID string is present in allowedTargets.
func bindingServiceAuthorizedByOps(allowedTargets map[string]struct{}, serviceID uuid.UUID, serviceSlug string) bool {
	// Match canonical lowercase slug when registered in workspace services.
	if serviceSlug != "" {
		if _, ok := allowedTargets[strings.ToLower(serviceSlug)]; ok {
			return true
		}
	}
	// Allow direct UUID match only when the allowlist itself addresses the service by UUID.
	_, ok := allowedTargets[strings.ToLower(serviceID.String())]
	return ok
}

// resolveBindingInputsForToken resolves direct UUID or (service, auth_name, end_user_ref) bindings
// strictly inside each service's SINGLE exact outbound bucket resolved by the repository.
func resolveBindingInputsForToken(
	ctx context.Context,
	repo store.ExecutionTokenRepository,
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	inputs []ExecutionTokenBindingInput,
) ([]store.ExecutionTokenBinding, error) {
	bindings := make([]store.ExecutionTokenBinding, 0, len(inputs))
	for _, input := range inputs {
		// Support direct (service_id, auth_connection_id) pairs; repository enforces single exact service bucket inside TX.
		if input.AuthConnectionID != nil && input.ServiceID != nil {
			// Reject nil UUID placeholders before persistence.
			if *input.AuthConnectionID == uuid.Nil || *input.ServiceID == uuid.Nil {
				return nil, store.ErrExecutionTokenBindingInvalid
			}
			bindings = append(bindings, store.ExecutionTokenBinding{
				ServiceID:        *input.ServiceID,
				AuthName:         strings.TrimSpace(input.AuthName),
				AuthConnectionID: *input.AuthConnectionID,
				ResourceID:       input.ResourceID,
			})
			continue
		}

		// Resolve human-facing (service / service_slug / service_id, auth_name, end_user_ref) via canonical exact bucket lookup.
		serviceRef, err := canonicalBindingServiceRef(input)
		if err != nil {
			return nil, err
		}
		resolved, err := repo.ResolveBinding(ctx, store.ExecutionTokenBindingLookup{
			DefaultBucketID: defaultBucketID,
			ServiceBuckets:  serviceBuckets,
			ServiceRef:      serviceRef,
			AuthName:        strings.TrimSpace(input.AuthName),
			EndUserRef:      strings.TrimSpace(input.EndUserRef),
			ResourceID:      input.ResourceID,
		})
		// Propagate invalid or missing binding failures immediately.
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, *resolved)
	}
	return bindings, nil
}

// canonicalBindingServiceRef extracts one unambiguous service identifier from a binding input.
func canonicalBindingServiceRef(input ExecutionTokenBindingInput) (string, error) {
	// Prefer explicit service_id UUID when supplied, rejecting nil UUID placeholders.
	if input.ServiceID != nil {
		if *input.ServiceID == uuid.Nil {
			return "", store.ErrExecutionTokenBindingInvalid
		}
		return input.ServiceID.String(), nil
	}
	ref := strings.TrimSpace(input.Service)
	// Accept legacy service_slug alias when the primary service field is omitted.
	if ref == "" {
		ref = strings.TrimSpace(input.ServiceSlug)
	}
	// Reject bindings lacking any service identifier.
	if ref == "" {
		return "", store.ErrExecutionTokenBindingInvalid
	}
	return ref, nil
}

// bearerTokenFromRequest extracts the raw bearer secret from Authorization: Bearer <token> only.
func bearerTokenFromRequest(r *http.Request) (string, bool) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	// Reject requests without an Authorization header.
	if header == "" {
		return "", false
	}
	scheme, token, ok := strings.Cut(header, " ")
	// Enforce exact Bearer scheme and non-empty single-token secret.
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	// Reject empty credentials or credentials containing internal whitespace.
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

// projectExecutionTokenResponse builds a clean secret-free wire response with optional one-time plaintext.
func projectExecutionTokenResponse(tok store.ExecutionToken, bindings []store.ExecutionTokenBinding, oneTimePlaintext string) ExecutionTokenResponse {
	// Normalize capability slices once so both compact (allow/events/transports) and canonical (allowed_*) keys serialize as non-nil arrays.
	allowedOps := nonNilSlice(tok.AllowedOperations)
	allowedEvents := nonNilSlice(tok.AllowedEvents)
	allowedTransports := nonNilSlice(tok.AllowedTransports)
	resp := ExecutionTokenResponse{
		ID:                tok.ID,
		Name:              tok.Name,
		PolicyID:          tok.PolicyID,
		GrantID:           tok.GrantID,
		GrantRev:          tok.GrantRev,
		ParentTokenID:     tok.ParentTokenID,
		PrincipalID:       tok.PrincipalID,
		DefaultBucketID:   tok.DefaultBucketID,
		ServiceBuckets:    nonNilUUIDMap(tok.ServiceBuckets),
		WebhookBuckets:    nonNilUUIDMap(tok.WebhookBuckets),
		Allow:             allowedOps,
		AllowedOperations: allowedOps,
		VersionPins:       nonNilStringMap(tok.VersionPins),
		Events:            allowedEvents,
		AllowedEvents:     allowedEvents,
		Transports:        allowedTransports,
		AllowedTransports: allowedTransports,
		BindingMode:       tok.BindingMode,
		CanDelegate:       tok.CanDelegate,
		MaxChildTTLSec:    tok.MaxChildTTLSec,
		RateLimitRPM:      tok.RateLimitRPM,
		ConcurrencyLimit:  tok.ConcurrencyLimit,
		IssuedBySubjectID: tok.IssuedBySubject,
		ExpiresAt:         tok.ExpiresAt,
		RevokedAt:         tok.RevokedAt,
		LastUsedAt:        tok.LastUsedAt,
		CreatedAt:         tok.CreatedAt,
		Token:             oneTimePlaintext,
	}
	// Populate fixed connection metadata only when present so dynamic tokens omit the bindings field.
	if len(bindings) > 0 {
		resp.Bindings = make([]ExecutionTokenBindingResponse, len(bindings))
		for i, b := range bindings {
			resp.Bindings[i] = ExecutionTokenBindingResponse{
				ServiceID:        b.ServiceID,
				AuthName:         b.AuthName,
				AuthConnectionID: b.AuthConnectionID,
				ResourceID:       b.ResourceID,
			}
		}
	}
	return resp
}

// writeSubstituteBindingError maps substitute binding verification errors while preserving uniform 403
// responses for narrowing/scope violations so callers cannot probe user existence.
func writeSubstituteBindingError(w http.ResponseWriter, span trace.Span, err error) {
	// Route narrowing and scope denials uniformly to 403 token_narrowing_violation.
	if errors.Is(err, auth.ErrNarrowingViolation) {
		writeSubstituteNarrowingError(w, span, err)
		return
	}
	// Remaining binding errors represent unresolvable dynamic-parent bindings inside an authorized service.
	recordExecutionTokenSpanOutcome(span, "invalid_binding")
	writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_token_binding", "One or more requested fixed bindings could not be resolved in the token's bound buckets.")
}

// writeSubstituteNarrowingError maps monotonic narrowing failures onto stable runtime HTTP responses without leaking allowlists.
func writeSubstituteNarrowingError(w http.ResponseWriter, span trace.Span, err error) {
	// Classify delegation, narrowing, expiry, and syntax failures into bounded runtime codes.
	switch {
	case errors.Is(err, auth.ErrDelegationForbidden):
		// Depth-2 or non-delegable parents always return 403 token_delegation_forbidden.
		recordExecutionTokenSpanOutcome(span, "delegation_forbidden")
		writeRuntimeTokenError(w, http.StatusForbidden, "token_delegation_forbidden", "This Execution Token is not permitted to mint substitute tokens.")
	case errors.Is(err, auth.ErrNarrowingViolation):
		// Any widening attempt across all 7 dimensions returns uniform 403 token_narrowing_violation.
		recordExecutionTokenSpanOutcome(span, "narrowing_violation")
		writeRuntimeTokenError(w, http.StatusForbidden, "token_narrowing_violation", "Substitute token scope, buckets, bindings, transports, expiry, or limits cannot widen parent authority.")
	case errors.Is(err, auth.ErrParentTokenInactive):
		// Revoked or expired parents return 401.
		recordExecutionTokenSpanOutcome(span, "unauthorized")
		writeRuntimeTokenError(w, http.StatusUnauthorized, "parent_token_inactive", "The parent Execution Token is revoked or expired.")
	default:
		// Structural request validation failures return 400.
		recordExecutionTokenSpanOutcome(span, "invalid")
		writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_substitute_request", "The substitute token request parameters are invalid.")
	}
}

// writeSubstitutePersistenceError maps repository errors during substitute commit into safe runtime responses.
func writeSubstitutePersistenceError(w http.ResponseWriter, ctx context.Context, span trace.Span, err error) {
	// Classify concurrent parent revocation races, binding failures, and persistence errors safely.
	switch {
	case errors.Is(err, store.ErrExecutionTokenDelegationForbidden):
		// Concurrent parent revocation caught under FOR SHARE maps to 403 token_delegation_forbidden.
		recordExecutionTokenSpanOutcome(span, "delegation_forbidden")
		writeRuntimeTokenError(w, http.StatusForbidden, "token_delegation_forbidden", "The parent Execution Token is no longer eligible to mint substitute tokens.")
	case errors.Is(err, store.ErrExecutionTokenBindingInvalid):
		// Connection bucket mismatch or inactive resource detected inside TX returns 400.
		recordExecutionTokenSpanOutcome(span, "invalid_binding")
		writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_token_binding", "One or more fixed bindings are invalid or outside the parent's bound buckets.")
	case errors.Is(err, store.ErrExecutionTokenInvalid):
		// Persistence structural violations return 400.
		recordExecutionTokenSpanOutcome(span, "invalid")
		writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_substitute_request", "The substitute token definition could not be admitted.")
	default:
		// Unexpected database errors log only a static code and return opaque 500.
		recordExecutionTokenSpanOutcome(span, "failed")
		slog.ErrorContext(ctx, "failed to persist substitute execution token", slog.String("error_code", "substitute_token_create_failed"))
		writeRuntimeTokenError(w, http.StatusInternalServerError, "substitute_token_create_failed", "The Engine could not create the substitute token.")
	}
}

// writeRuntimeTokenError emits a secret-free runtime error envelope for POST /v1/tokens/substitute.
func writeRuntimeTokenError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}

// recordExecutionTokenSpanOutcome sets safe outcome metadata on handler spans without leaking credentials.
func recordExecutionTokenSpanOutcome(span trace.Span, outcome string) {
	span.SetAttributes(attribute.String("outcome", outcome))
	span.SetStatus(codes.Error, outcome)
}

// nonNilSlice normalizes nil slices to empty JSON arrays.
func nonNilSlice(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// nonNilUUIDMap normalizes nil UUID maps to empty JSON objects.
func nonNilUUIDMap(values map[string]uuid.UUID) map[string]uuid.UUID {
	if values == nil {
		return map[string]uuid.UUID{}
	}
	return values
}

// nonNilStringMap normalizes nil string maps to empty JSON objects.
func nonNilStringMap(values map[string]string) map[string]string {
	if values == nil {
		return map[string]string{}
	}
	return values
}

// optionalActorID returns nil for uuid.Nil so nullable audit columns remain SQL NULL when unattributed.
func optionalActorID(id uuid.UUID) *uuid.UUID {
	// Avoid persisting zero UUIDs into nullable actor columns.
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// tokenExpiryDuration validates an optional expiry in seconds and converts it to a bounded time.Duration.
func tokenExpiryDuration(seconds *int64) (*time.Duration, error) {
	// Treat omitted expiry as non-expiring token configuration.
	if seconds == nil {
		return nil, nil
	}
	const maxDurationSeconds = int64((1<<63 - 1) / int64(time.Second))
	// Reject non-positive or overflow-prone expirations fail-closed.
	if *seconds <= 0 || *seconds > maxDurationSeconds {
		return nil, errors.New("expires_in must be a positive in-range number of seconds")
	}
	duration := time.Duration(*seconds) * time.Second
	return &duration, nil
}
