package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine/apptokeninvalidation"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/browserauth"
	"github.com/Usefused/engine/internal/engine/oidcverify"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	maxTokenExchangeBodyBytes = 64 << 10
	rfc8693GrantType          = "urn:ietf:params:oauth:grant-type:token-exchange"
	rfc8693TokenTypeJWT       = "urn:ietf:params:oauth:token-type:jwt"
	rfc8693TokenTypeIDToken   = "urn:ietf:params:oauth:token-type:id_token"
	rfc8693TokenTypeAccess    = "urn:ietf:params:oauth:token-type:access_token"
)

// TokenExchangeDeps bundles runtime dependencies for POST /v1/tokens/exchange and POST /v1/tokens/revoke.
type TokenExchangeDeps struct {
	Store          store.Store
	KeyRing        *auth.SigningKeyRing
	Validator      auth.ExecutionTokenValidator
	Invalidator    apptokeninvalidation.Invalidator
	TokenPublisher *apptokeninvalidation.ExecutionTokenPublisher
	JWKSCache      *oidcverify.JWKSCache
	PublicURL      string
	Now            func() time.Time
}

// TokenExchangeJSONRequest is the ergonomic Fused JSON request body for POST /v1/tokens/exchange.
type TokenExchangeJSONRequest struct {
	Grant            string                       `json:"grant"`
	SubjectToken     string                       `json:"subject_token"`
	ActorToken       string                       `json:"actor_token,omitempty"`
	Name             string                       `json:"name,omitempty"`
	Allow            []string                     `json:"allow,omitempty"`
	VersionPins      map[string]string            `json:"version_pins,omitempty"`
	Events           []string                     `json:"events,omitempty"`
	Transports       []string                     `json:"transports,omitempty"`
	Bindings         []ExecutionTokenBindingInput `json:"bindings,omitempty"`
	ExpiresIn        *int64                       `json:"expires_in,omitempty"`
	RateLimitRPM     *int                         `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit *int                         `json:"concurrency_limit,omitempty"`
}

// parsedExchangeRequest unifies RFC 8693 form requests and Fused JSON requests into one normalized struct.
type parsedExchangeRequest struct {
	GrantRef         string
	SubjectToken     string
	ActorToken       string
	Name             string
	Allow            []string
	VersionPins      map[string]string
	Events           []string
	EventsSet        bool
	Transports       []string
	Bindings         []ExecutionTokenBindingInput
	ExpiresInSec     *int64
	RateLimitRPM     *int
	ConcurrencyLimit *int
}

// exchangeKeyLimiter applies per-(provider, grant) rate limiting inside POST /v1/tokens/exchange.
type exchangeKeyLimiter struct {
	mu          sync.Mutex
	maxPerKey   int
	maxGlobal   int
	window      time.Duration
	windowStart time.Time
	global      int
	counts      map[string]int
	now         func() time.Time
}

// newExchangeKeyLimiter constructs a bounded window limiter keyed by (providerID, grantID).
func newExchangeKeyLimiter(maxPerKey, maxGlobal int, window time.Duration, now func() time.Time) *exchangeKeyLimiter {
	if now == nil {
		now = time.Now
	}
	return &exchangeKeyLimiter{
		maxPerKey: maxPerKey,
		maxGlobal: maxGlobal,
		window:    window,
		counts:    make(map[string]int),
		now:       now,
	}
}

// Allow admits one exchange attempt for key iff both per-key and global window limits remain below ceiling.
func (l *exchangeKeyLimiter) Allow(key string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// Reset fixed window counters cleanly once the current window elapses.
	if l.windowStart.IsZero() || now.Sub(l.windowStart) >= l.window {
		l.windowStart = now
		l.global = 0
		l.counts = make(map[string]int)
	}
	if l.global >= l.maxGlobal || l.counts[key] >= l.maxPerKey {
		return false
	}
	l.global++
	l.counts[key]++
	return true
}

// MountTokenExchangeRoutes mounts POST /v1/tokens/exchange (IP + per-provider-grant rate-limited)
// and POST /v1/tokens/revoke (Bearer minted JWT self-revocation) on the runtime router.
func MountTokenExchangeRoutes(r chi.Router, deps TokenExchangeDeps) {
	// Skip mounting only if router itself is nil.
	if r == nil {
		return
	}
	ipLimiter := browserauth.NewRequestLimiter(120, 1200, time.Minute)
	r.With(limitAuthenticationRequests(ipLimiter)).
		Post("/v1/tokens/exchange", TokenExchangeHandler(deps))
	r.Post("/v1/tokens/revoke", RevokeMintedTokenHandler(deps))
}

// TokenExchangeHandler implements RFC 8693 form encoding and Fused JSON token exchange,
// verifying workload OIDC assertions, optional end-user actor_token assertions, monotonic narrowing,
// and minting short-lived opaque runtime execution tokens ("fused-tok-...") persisted in fused_execution_tokens.
func TokenExchangeHandler(deps TokenExchangeDeps) http.HandlerFunc {
	verifier := oidcverify.NewVerifier(deps.JWKSCache)
	pairLimiter := newExchangeKeyLimiter(300, 3000, time.Minute, deps.Now)
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.tokens.exchange")
		defer span.End()
		setOneTimeSecretResponseHeaders(w)

		grantStore := executionGrantStoreFrom(deps.Store)
		providerStore := oidcProviderStoreFrom(deps.Store)
		tokenRepo := executionTokenRepo(deps.Store)
		// Fail closed when Grant storage, OIDC provider storage, or execution token storage is unavailable.
		if grantStore == nil || providerStore == nil || tokenRepo == nil {
			span.SetStatus(codes.Error, "unavailable")
			writeRuntimeTokenError(w, http.StatusServiceUnavailable, "token_exchange_unavailable", "Token exchange is temporarily unavailable.")
			return
		}

		req, errCode, errMsg := parseTokenExchangeRequest(w, r)
		// Reject malformed RFC 8693 form or JSON bodies fail-closed.
		if errCode != "" {
			span.SetStatus(codes.Error, errCode)
			writeRuntimeTokenError(w, http.StatusBadRequest, errCode, errMsg)
			return
		}

		grant, err := grantStore.GetExecutionGrant(ctx, req.GrantRef)
		// Reject unknown, unapproved, or revoked Execution Grants without leaking workspace internals.
		if err != nil || grant == nil {
			span.SetStatus(codes.Error, "invalid_grant")
			writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_grant", "The requested Execution Grant is unavailable or not eligible for token exchange.")
			return
		}
		if grant.ApprovalStatus != store.ExecutionGrantApproved || grant.RevokedAt != nil {
			span.SetStatus(codes.Error, "grant_not_approved")
			writeRuntimeTokenError(w, http.StatusForbidden, "grant_not_approved", "The requested Execution Grant is not approved and active.")
			return
		}

		// Match subject_token against enabled OIDC trust bindings on this Grant (cryptographic verify + claim rules).
		matchedBinding, workloadProvider, subjectVerified, status, errCode, errMsg := matchGrantOIDCBinding(
			ctx, providerStore, verifier, pairLimiter, *grant, req.SubjectToken,
		)
		if status != http.StatusOK {
			span.SetStatus(codes.Error, errCode)
			writeRuntimeTokenError(w, status, errCode, errMsg)
			return
		}

		// Enforce Grant actor_mode and cryptographically derive verified_end_user_ref when actor_token is present.
		actorClaim, verifiedEndUserRef, actorExp, status, errCode, errMsg := verifyExchangeActorToken(
			ctx, providerStore, verifier, *grant, *matchedBinding, req,
		)
		if status != http.StatusOK {
			span.SetStatus(codes.Error, errCode)
			writeRuntimeTokenError(w, status, errCode, errMsg)
			return
		}

		effectiveMaxTTL := grant.MaxTTLSec
		// Honor tighter per-binding max_ttl_override_sec ceilings without ever widening past grant.MaxTTLSec.
		if matchedBinding.MaxTTLOverrideSec != nil && *matchedBinding.MaxTTLOverrideSec < effectiveMaxTTL {
			effectiveMaxTTL = *matchedBinding.MaxTTLOverrideSec
		}

		// Build secret-free, PII-free opaque subject label for token audit naming when caller omitted name.
		subHash := sha256.Sum256([]byte(subjectVerified.Subject))
		mintedSub := "oidc:" + workloadProvider.ID.String()[:8] + ":sha256:" + hex.EncodeToString(subHash[:8])

		var expCaps []time.Time
		// Cap minted token lifetime to workload assertion expiry when cap_ttl_to_subject_exp is enabled.
		if grant.CapTTLToSubjectExp && !subjectVerified.ExpiresAt.IsZero() {
			expCaps = append(expCaps, subjectVerified.ExpiresAt)
		}
		// Never let an actor-bound token outlive the verified end-user actor_token.
		if !actorExp.IsZero() {
			expCaps = append(expCaps, actorExp)
		}

		resp, mintStatus, mintCode, mintMsg := mintOpaqueTokenFromGrant(ctx, deps.Store, *grant, mintGrantOptions{
			Subject:            mintedSub,
			Name:               req.Name,
			Allow:              req.Allow,
			VersionPins:        req.VersionPins,
			Events:             req.Events,
			EventsSet:          req.EventsSet,
			Transports:         req.Transports,
			Bindings:           req.Bindings,
			ExpiresInSec:       req.ExpiresInSec,
			RateLimitRPM:       req.RateLimitRPM,
			ConcurrencyLimit:   req.ConcurrencyLimit,
			EffectiveMaxTTL:    effectiveMaxTTL,
			ExpiryCaps:         expCaps,
			ActorClaim:         actorClaim,
			VerifiedEndUserRef: verifiedEndUserRef,
			MintMode:           store.ExecutionTokenMintOIDC,
		}, nowFn().UTC())
		if mintStatus != http.StatusOK {
			span.SetStatus(codes.Error, mintCode)
			writeRuntimeTokenError(w, mintStatus, mintCode, mintMsg)
			return
		}

		span.SetAttributes(
			attribute.String("outcome", "exchanged"),
			attribute.String("grant.id", grant.ID.String()),
			attribute.Int64("grant.rev", grant.GrantRev),
			attribute.Bool("token.has_actor", actorClaim != nil),
		)
		writeJSONStatus(w, http.StatusOK, resp)
	}
}

// RevokeMintedTokenHandler lets a live workload self-revoke its opaque runtime Execution Token on graceful shutdown,
// marking revoked_at in fused_execution_tokens, evicting local caches/sessions synchronously, and broadcasting to peers.
func RevokeMintedTokenHandler(deps TokenExchangeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.tokens.self_revoke")
		defer span.End()
		setOneTimeSecretResponseHeaders(w)

		rawToken, ok := bearerTokenFromRequest(r)
		// Self-revocation authenticates exclusively via Authorization: Bearer <execution_token>.
		if !ok || deps.Validator == nil {
			writeRuntimeTokenError(w, http.StatusUnauthorized, "authentication_required", "A valid runtime execution token bearer credential is required.")
			return
		}
		identity, err := deps.Validator.ValidateExecutionToken(ctx, rawToken)
		if err != nil {
			writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented runtime token is invalid or already inactive.")
			return
		}
		tokenRepo := executionTokenRepo(deps.Store)
		if tokenRepo == nil {
			writeRuntimeTokenError(w, http.StatusServiceUnavailable, "execution_token_store_unavailable", "Execution token storage is unavailable.")
			return
		}

		revocation, err := tokenRepo.RevokeToken(ctx, identity.TokenID)
		// Ignore missing/already-revoked tokens fail-closed as unauthorized rather than 500.
		if errors.Is(err, store.ErrExecutionTokenNotFound) {
			writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented runtime token is invalid or already inactive.")
			return
		}
		if err != nil {
			slog.ErrorContext(ctx, "failed to persist runtime token self-revocation", slog.String("error_code", "token_self_revoke_failed"))
			writeRuntimeTokenError(w, http.StatusInternalServerError, "token_revoke_failed", "The Engine could not revoke the runtime token.")
			return
		}

		// Synchronously evict local validator cache + /mcp sessions + SSE streams BEFORE returning HTTP 200.
		if deps.Invalidator != nil {
			deps.Invalidator.InvalidateToken(identity.TokenID)
		}
		// Broadcast revocation to peer Engine replicas on ExecutionTokenInvalidatedSubject.
		if deps.TokenPublisher != nil {
			rev := store.ExecutionTokenRevocation{
				TokenID:       identity.TokenID,
				ParentTokenID: identity.ParentTokenID,
				RevokedAt:     time.Now().UTC(),
			}
			// Preserve exact store revocation timestamp and child metadata when returned.
			if revocation != nil {
				rev = *revocation
			}
			_ = deps.TokenPublisher.Publish(ctx, rev)
		}

		span.SetAttributes(attribute.String("outcome", "revoked"), attribute.String("token.id", identity.TokenID.String()))
		writeJSONStatus(w, http.StatusOK, map[string]any{
			"revoked":  true,
			"token_id": identity.TokenID,
		})
	}
}

// --- Shared Exchange Parsing, Verification, Actor Pinning & Minting Helpers ---

// parseTokenExchangeRequest decodes either Mode A (RFC 8693 form) or Mode B (Fused JSON) with a 64 KiB cap.
func parseTokenExchangeRequest(w http.ResponseWriter, r *http.Request) (parsedExchangeRequest, string, string) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	// Reject missing or unsupported Content-Type headers fail-closed.
	if err != nil {
		return parsedExchangeRequest{}, "invalid_request", "Content-Type must be application/x-www-form-urlencoded or application/json."
	}
	limited := http.MaxBytesReader(w, r.Body, maxTokenExchangeBodyBytes)

	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "application/x-www-form-urlencoded":
		return parseRFC8693FormExchange(limited)
	case "application/json":
		return parseJSONTokenExchange(limited)
	default:
		return parsedExchangeRequest{}, "invalid_request", "Content-Type must be application/x-www-form-urlencoded or application/json."
	}
}

// parseRFC8693FormExchange parses Mode A (RFC 8693 application/x-www-form-urlencoded) exchange parameters.
func parseRFC8693FormExchange(body io.Reader) (parsedExchangeRequest, string, string) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return parsedExchangeRequest{}, "invalid_request", "Token exchange request body could not be read or exceeded 64 KiB."
	}
	values, err := url.ParseQuery(string(raw))
	if err != nil {
		return parsedExchangeRequest{}, "invalid_request", "Malformed form-encoded token exchange payload."
	}
	// RFC 8693 mandates grant_type == urn:ietf:params:oauth:grant-type:token-exchange.
	if values.Get("grant_type") != rfc8693GrantType {
		return parsedExchangeRequest{}, "unsupported_grant_type", "grant_type must be urn:ietf:params:oauth:grant-type:token-exchange."
	}
	grantRef := normalizeGrantRefParam(values.Get("resource"))
	subjectToken := strings.TrimSpace(values.Get("subject_token"))
	if grantRef == "" || subjectToken == "" {
		return parsedExchangeRequest{}, "invalid_request", "resource and subject_token are required."
	}
	if stt := strings.TrimSpace(values.Get("subject_token_type")); stt != "" && !isAllowedAssertionTokenType(stt) {
		return parsedExchangeRequest{}, "invalid_request", "Unsupported subject_token_type."
	}
	actorToken := strings.TrimSpace(values.Get("actor_token"))
	if att := strings.TrimSpace(values.Get("actor_token_type")); att != "" && !isAllowedAssertionTokenType(att) {
		return parsedExchangeRequest{}, "invalid_request", "Unsupported actor_token_type."
	}
	if rtt := strings.TrimSpace(values.Get("requested_token_type")); rtt != "" && rtt != issuedExecutionTokenType && rtt != rfc8693TokenTypeAccess {
		return parsedExchangeRequest{}, "invalid_request", "Unsupported requested_token_type."
	}

	req := parsedExchangeRequest{
		GrantRef:     grantRef,
		SubjectToken: subjectToken,
		ActorToken:   actorToken,
	}
	// Parse optional RFC 8693 space-delimited scope entries: op:<svc>:<op>, ev:<svc>:<event>, transport:<t>.
	if rawScope := strings.TrimSpace(values.Get("scope")); rawScope != "" {
		for _, field := range strings.Fields(rawScope) {
			switch {
			case strings.HasPrefix(field, "op:"):
				req.Allow = append(req.Allow, strings.TrimPrefix(field, "op:"))
			case strings.HasPrefix(field, "ev:"):
				req.Events = append(req.Events, strings.TrimPrefix(field, "ev:"))
				req.EventsSet = true
			case strings.HasPrefix(field, "transport:"):
				req.Transports = append(req.Transports, strings.TrimPrefix(field, "transport:"))
			default:
				return parsedExchangeRequest{}, "invalid_scope", "Unsupported scope token; expected op:<svc>:<op>, ev:<svc>:<ev>, or transport:<t>."
			}
		}
	}
	return req, "", ""
}

// isAllowedAssertionTokenType verifies RFC 8693 subject_token_type / actor_token_type identifiers.
func isAllowedAssertionTokenType(t string) bool {
	return t == rfc8693TokenTypeJWT || t == rfc8693TokenTypeIDToken || t == rfc8693TokenTypeAccess
}

// parseJSONTokenExchange parses Mode B (Fused application/json) token exchange requests strictly.
func parseJSONTokenExchange(body io.Reader) (parsedExchangeRequest, string, string) {
	var payload TokenExchangeJSONRequest
	if err := decodeOneStrictJSON(body, &payload); err != nil {
		return parsedExchangeRequest{}, "invalid_request", "Token exchange JSON body is invalid or exceeded 64 KiB."
	}
	grantRef := normalizeGrantRefParam(payload.Grant)
	subjectToken := strings.TrimSpace(payload.SubjectToken)
	if grantRef == "" || subjectToken == "" {
		return parsedExchangeRequest{}, "invalid_request", "grant and subject_token are required."
	}
	return parsedExchangeRequest{
		GrantRef:         grantRef,
		SubjectToken:     subjectToken,
		ActorToken:       strings.TrimSpace(payload.ActorToken),
		Name:             strings.TrimSpace(payload.Name),
		Allow:            payload.Allow,
		VersionPins:      payload.VersionPins,
		Events:           payload.Events,
		EventsSet:        payload.Events != nil,
		Transports:       payload.Transports,
		Bindings:         payload.Bindings,
		ExpiresInSec:     payload.ExpiresIn,
		RateLimitRPM:     payload.RateLimitRPM,
		ConcurrencyLimit: payload.ConcurrencyLimit,
	}, "", ""
}

// matchGrantOIDCBinding finds the first enabled OIDC trust binding on grant whose provider cryptographically
// verifies subjectToken AND whose declarative claim_rules all match.
func matchGrantOIDCBinding(
	ctx context.Context,
	providerStore store.OIDCProviderStore,
	verifier *oidcverify.Verifier,
	pairLimiter *exchangeKeyLimiter,
	grant store.ExecutionGrant,
	subjectToken string,
) (*store.GrantOIDCBinding, *store.OIDCProvider, *oidcverify.VerifiedAssertion, int, string, string) {
	// Extract unverified iss strictly as a routing hint; signature & iss equality are enforced cryptographically below.
	hintIssuer := extractUnverifiedJWTIssuer(subjectToken)
	providerCache := make(map[uuid.UUID]*store.OIDCProvider)
	verifiedByProvider := make(map[uuid.UUID]*oidcverify.VerifiedAssertion)
	failedByProvider := make(map[uuid.UUID]bool)

	for i := range grant.OIDCBindings {
		binding := &grant.OIDCBindings[i]
		// Skip disabled trust bindings.
		if !binding.Enabled {
			continue
		}
		provider, loaded := providerCache[binding.OIDCProviderID]
		if !loaded {
			p, err := providerStore.GetOIDCProvider(ctx, binding.OIDCProviderID.String())
			if err != nil || p == nil {
				continue
			}
			provider = p
			providerCache[binding.OIDCProviderID] = provider
		}
		// Enforce provider enabled status and workload usage separation.
		if !provider.Enabled || !provider.Usage.AllowsWorkload() {
			continue
		}
		// Skip providers whose configured issuer cannot match the assertion's iss claim.
		if hintIssuer != "" && provider.Issuer != hintIssuer {
			continue
		}
		// Enforce per-(provider, grant) rate limiting before triggering JWKS verification.
		if !pairLimiter.Allow(provider.ID.String() + ":" + grant.ID.String()) {
			return nil, nil, nil, http.StatusTooManyRequests, "rate_limit_exceeded", "Token exchange rate limit exceeded for this provider and Grant."
		}

		verified, ok := verifiedByProvider[provider.ID]
		if !ok {
			if failedByProvider[provider.ID] {
				continue
			}
			v, err := verifier.VerifyAssertion(ctx, subjectToken, OIDCProviderToVerifyConfig(*provider))
			if err != nil {
				failedByProvider[provider.ID] = true
				continue
			}
			verified = v
			verifiedByProvider[provider.ID] = verified
		}

		var rules []oidcverify.ClaimRule
		if err := json.Unmarshal(binding.ClaimRules, &rules); err != nil {
			continue
		}
		// Admit this binding ONLY when EVERY declarative claim predicate matches strictly.
		if err := oidcverify.EvaluateClaimRules(verified.Claims, rules); err != nil {
			continue
		}
		return binding, provider, verified, http.StatusOK, "", ""
	}
	return nil, nil, nil, http.StatusUnauthorized, "invalid_subject_token", "The workload OIDC assertion did not satisfy any enabled trust binding on this Grant."
}

// verifyExchangeActorToken enforces grant.ActorMode, cryptographically verifies actor_token, rejects any self-asserted
// caller end_user_ref, and returns the opaque actor claim + derived verified_end_user_ref.
func verifyExchangeActorToken(
	ctx context.Context,
	providerStore store.OIDCProviderStore,
	verifier *oidcverify.Verifier,
	grant store.ExecutionGrant,
	binding store.GrantOIDCBinding,
	req parsedExchangeRequest,
) (*oidcverify.MintedActorClaim, string, time.Time, int, string, string) {
	// Reject actor_token unconditionally when Grant actor_mode == 'none'.
	if grant.ActorMode == store.ExecutionGrantActorNone {
		if req.ActorToken != "" {
			return nil, "", time.Time{}, http.StatusBadRequest, "actor_token_not_allowed", "This Execution Grant does not permit end-user actor_token assertions."
		}
		return nil, "", time.Time{}, http.StatusOK, "", ""
	}
	// Require actor_token unconditionally when Grant actor_mode == 'required'.
	if grant.ActorMode == store.ExecutionGrantActorRequired && req.ActorToken == "" {
		return nil, "", time.Time{}, http.StatusBadRequest, "actor_token_required", "This Execution Grant requires a verified end-user actor_token."
	}
	// Optional mode with no actor_token supplied proceeds without actor binding.
	if req.ActorToken == "" {
		return nil, "", time.Time{}, http.StatusOK, "", ""
	}

	// Zero self-assertion invariant: reject ANY caller-supplied end_user_ref OR direct auth_connection_id
	// whenever actor_token is present or actor_mode == required so callers can never bypass verified actor binding.
	for _, b := range req.Bindings {
		if strings.TrimSpace(b.EndUserRef) != "" || b.AuthConnectionID != nil {
			return nil, "", time.Time{}, http.StatusForbidden, "actor_binding_mismatch", "Caller-supplied end_user_ref and auth_connection_id are forbidden when end-user identity is derived from actor_token."
		}
	}

	// Verify the trust binding configures a valid enabled actor OIDC provider.
	if binding.ActorProviderID == nil || *binding.ActorProviderID == uuid.Nil {
		return nil, "", time.Time{}, http.StatusForbidden, "actor_provider_unconfigured", "This Grant trust binding has no configured actor OIDC provider."
	}
	actorProvider, err := providerStore.GetOIDCProvider(ctx, binding.ActorProviderID.String())
	if err != nil || actorProvider == nil || !actorProvider.Enabled || !actorProvider.Usage.AllowsActor() {
		return nil, "", time.Time{}, http.StatusUnauthorized, "invalid_actor_token", "The configured actor OIDC provider is unavailable or disabled."
	}

	actorCfg := OIDCProviderToVerifyConfig(*actorProvider)
	// Honor per-binding actor_expected_audience override when configured.
	if strings.TrimSpace(binding.ActorExpectedAudience) != "" {
		actorCfg.ExpectedAudience = strings.TrimSpace(binding.ActorExpectedAudience)
	}
	actorVerified, err := verifier.VerifyAssertion(ctx, req.ActorToken, actorCfg)
	if err != nil {
		return nil, "", time.Time{}, http.StatusUnauthorized, "invalid_actor_token", "The end-user actor_token failed cryptographic verification."
	}

	// Evaluate optional declarative actor_claim_rules when configured on the trust binding.
	if len(binding.ActorClaimRules) > 0 {
		var actorRules []oidcverify.ClaimRule
		if err := json.Unmarshal(binding.ActorClaimRules, &actorRules); err != nil {
			return nil, "", time.Time{}, http.StatusUnauthorized, "invalid_actor_token", "The actor claim rules on this binding are invalid."
		}
		if len(actorRules) > 0 {
			if err := oidcverify.EvaluateClaimRules(actorVerified.Claims, actorRules); err != nil {
				return nil, "", time.Time{}, http.StatusForbidden, "actor_claim_not_matched", "The end-user actor_token did not satisfy required actor claim predicates."
			}
		}
	}

	verifiedEndUserRef, err := deriveVerifiedEndUserRef(actorVerified, binding.ActorEndUserRefClaim)
	if err != nil {
		return nil, "", time.Time{}, http.StatusForbidden, "actor_identity_missing", "The verified actor_token did not contain a valid end-user identity claim."
	}

	// Derive secret-free, PII-free opaque actor fingerprint sha256(actor_provider_id || "\x00" || verified_end_user_ref).
	fpSum := sha256.Sum256([]byte(actorProvider.ID.String() + "\x00" + verifiedEndUserRef))
	actorClaim := &oidcverify.MintedActorClaim{
		ProviderID:         actorProvider.ID.String(),
		SubjectFingerprint: hex.EncodeToString(fpSum[:]),
	}
	return actorClaim, verifiedEndUserRef, actorVerified.ExpiresAt, http.StatusOK, "", ""
}

// deriveVerifiedEndUserRef extracts end_user_ref strictly from verified actor JWT claims without coercive conversion.
func deriveVerifiedEndUserRef(verified *oidcverify.VerifiedAssertion, claimSpec string) (string, error) {
	spec := strings.TrimSpace(claimSpec)
	if spec == "" {
		spec = "sub"
	}
	switch spec {
	case "sub":
		if strings.TrimSpace(verified.Subject) == "" {
			return "", errors.New("missing sub claim")
		}
		return verified.Subject, nil
	case "iss|sub":
		if strings.TrimSpace(verified.Issuer) == "" || strings.TrimSpace(verified.Subject) == "" {
			return "", errors.New("missing iss or sub claim")
		}
		return verified.Issuer + "|" + verified.Subject, nil
	case "email":
		// Require strict boolean email_verified == true before trusting an email claim as end_user_ref.
		ev, ok := verified.Claims["email_verified"].(bool)
		if !ok || !ev {
			return "", errors.New("email claim requires email_verified == true")
		}
		email, ok := verified.Claims["email"].(string)
		if !ok || strings.TrimSpace(email) == "" {
			return "", errors.New("missing email claim")
		}
		return email, nil
	default:
		val, ok := verified.Claims[spec].(string)
		if !ok || strings.TrimSpace(val) == "" {
			return "", errors.New("missing configured actor claim")
		}
		return val, nil
	}
}

// mintGrantOptions collects validated inputs for mintOpaqueTokenFromGrant (shared by /v1/tokens/exchange and /v1/grants/{id}/mint).
type mintGrantOptions struct {
	Subject            string
	Name               string
	Allow              []string
	VersionPins        map[string]string
	Events             []string
	EventsSet          bool
	Transports         []string
	Bindings           []ExecutionTokenBindingInput
	ExpiresInSec       *int64
	RateLimitRPM       *int
	ConcurrencyLimit   *int
	EffectiveMaxTTL    int
	ExpiryCaps         []time.Time
	ActorClaim         *oidcverify.MintedActorClaim
	VerifiedEndUserRef string
	IssuedBySubject    *uuid.UUID
	MintMode           store.ExecutionTokenMintMode
}

// mintOpaqueTokenFromGrant enforces TTL caps, optional monotonic narrowing via ValidateSubstituteNarrowing,
// actor fixed-binding resolution, and persists a regular opaque runtime Execution Token ("fused-tok-...")
// so every minted token is visible, individually revocable, and reveals zero metadata on the wire.
func mintOpaqueTokenFromGrant(
	ctx context.Context,
	s store.Store,
	grant store.ExecutionGrant,
	opts mintGrantOptions,
	now time.Time,
) (*TokenExchangeResponse, int, string, string) {
	tokenRepo := executionTokenRepo(s)
	// Fail closed when execution token persistence is unavailable.
	if tokenRepo == nil {
		return nil, http.StatusServiceUnavailable, "execution_token_store_unavailable", "Execution token storage is unavailable."
	}

	maxTTL := opts.EffectiveMaxTTL
	if maxTTL <= 0 || maxTTL > grant.MaxTTLSec {
		maxTTL = grant.MaxTTLSec
	}
	maxExpiry := now.Add(time.Duration(maxTTL) * time.Second).UTC()
	for _, capTime := range opts.ExpiryCaps {
		if !capTime.IsZero() && capTime.Before(maxExpiry) {
			maxExpiry = capTime.UTC()
		}
	}
	// Fail closed if the underlying OIDC assertion has no remaining lifetime.
	if !maxExpiry.After(now) {
		return nil, http.StatusUnauthorized, "assertion_expired", "The presenting OIDC assertion has expired."
	}

	// Compute desired lifetime defaulting to min(grant.DefaultTTLSec, maxExpiry - now).
	effectiveExpiry := now.Add(time.Duration(grant.DefaultTTLSec) * time.Second).UTC()
	if effectiveExpiry.After(maxExpiry) {
		effectiveExpiry = maxExpiry
	}
	if opts.ExpiresInSec != nil {
		if *opts.ExpiresInSec <= 0 {
			return nil, http.StatusBadRequest, "invalid_request", "expires_in must be a positive number of seconds."
		}
		requestedExp := now.Add(time.Duration(*opts.ExpiresInSec) * time.Second).UTC()
		if requestedExp.After(maxExpiry) {
			return nil, http.StatusForbidden, "narrowing_violation", "Requested expires_in exceeds the Grant maximum TTL or assertion expiry."
		}
		effectiveExpiry = requestedExp
	}

	tokenName := strings.TrimSpace(opts.Name)
	// Default token audit label to caller subject or Grant name when omitted.
	if tokenName == "" {
		if strings.TrimSpace(opts.Subject) != "" {
			tokenName = strings.TrimSpace(opts.Subject)
		} else {
			tokenName = grant.Name
		}
	}

	hasNarrowing := len(opts.Allow) > 0 ||
		len(opts.VersionPins) > 0 ||
		opts.EventsSet ||
		len(opts.Transports) > 0 ||
		len(opts.Bindings) > 0 ||
		opts.RateLimitRPM != nil ||
		opts.ConcurrencyLimit != nil

	parentFixed := make([]store.ExecutionTokenBinding, 0, len(grant.FixedBindings))
	for _, b := range grant.FixedBindings {
		parentFixed = append(parentFixed, b.ToExecutionTokenBinding())
	}

	effectiveOps := append([]string(nil), grant.AllowedOperations...)
	effectiveEvents := append([]string(nil), grant.AllowedEvents...)
	effectiveTransports := append([]string(nil), grant.AllowedTransports...)
	effectiveVersionPins := grant.VersionPins
	effectiveBindingMode := grant.BindingMode
	effectiveBindings := parentFixed
	effectiveRateLimit := grant.RateLimitRPM
	effectiveConcurrency := grant.ConcurrencyLimit

	if hasNarrowing {
		parentTok := auth.ProjectGrantToVirtualParentToken(grant, maxExpiry)

		// When caller narrowed transports/quotas/bindings without specifying allow or events, inherit Grant operations (events still default to []!).
		reqAllow := opts.Allow
		if len(reqAllow) == 0 && !opts.EventsSet {
			reqAllow = grant.AllowedOperations
		}
		reqEvents := opts.Events
		if !opts.EventsSet {
			reqEvents = []string{}
		}

		narrowReq := auth.SubstituteNarrowingRequest{
			Name:             tokenName,
			Allow:            reqAllow,
			VersionPins:      opts.VersionPins,
			Events:           reqEvents,
			Transports:       opts.Transports,
			ExpiresAt:        &effectiveExpiry,
			RateLimitRPM:     opts.RateLimitRPM,
			ConcurrencyLimit: opts.ConcurrencyLimit,
		}

		// Validate all non-binding dimensions BEFORE touching PostgreSQL for binding resolution.
		scope, err := auth.ValidateSubstituteScopeAndLimits(parentTok, narrowReq, now)
		if err != nil {
			status, code, msg := classifyNarrowingMintError(err)
			return nil, status, code, msg
		}

		// Resolve requested fixed bindings strictly using verifiedEndUserRef when actor_token was presented.
		if len(opts.Bindings) > 0 {
			inputs := make([]ExecutionTokenBindingInput, len(opts.Bindings))
			for i, b := range opts.Bindings {
				if opts.VerifiedEndUserRef != "" {
					b.EndUserRef = opts.VerifiedEndUserRef
				}
				inputs[i] = b
			}
			resolvedBindings, bErr := resolveDynamicParentSubstituteBindings(ctx, tokenRepo, scope, inputs)
			if bErr != nil {
				if errors.Is(bErr, auth.ErrNarrowingViolation) {
					return nil, http.StatusForbidden, "narrowing_violation", "One or more requested connection bindings target a service outside the narrowed allowlist."
				}
				return nil, http.StatusForbidden, "actor_binding_unavailable", "One or more requested end-user connection bindings could not be resolved in the Grant's bound bucket."
			}
			// Explicitly verify any non-actor direct (service_id, auth_connection_id, resource_id) binding against the Grant's exact outbound bucket.
			if opts.VerifiedEndUserRef == "" {
				resolvedBindings, bErr = verifyMintedDirectBindings(ctx, s, scope.DefaultBucketID, scope.ServiceBuckets, inputs, resolvedBindings)
				if bErr != nil {
					return nil, http.StatusForbidden, "actor_binding_unavailable", "One or more requested direct connection bindings are invalid or outside the Grant's bound bucket."
				}
			}
			narrowReq.BindingMode = store.ExecutionTokenBindingFixed
			narrowReq.Bindings = resolvedBindings
		}

		validated, err := auth.ValidateSubstituteNarrowing(parentTok, parentFixed, narrowReq, now)
		if err != nil {
			status, code, msg := classifyNarrowingMintError(err)
			return nil, status, code, msg
		}

		effectiveOps = validated.Token.AllowedOperations
		effectiveEvents = validated.Token.AllowedEvents
		effectiveTransports = validated.Token.AllowedTransports
		effectiveVersionPins = validated.Token.VersionPins
		effectiveBindingMode = validated.Token.BindingMode
		effectiveBindings = validated.Bindings
		effectiveRateLimit = validated.Token.RateLimitRPM
		effectiveConcurrency = validated.Token.ConcurrencyLimit
	}

	// When an actor_token verified an end-user identity without explicit JSON bindings (e.g. Mode A form exchange),
	// auto-resolve and seal any unambiguous OAuth connections for that verified actor in the Grant's bound buckets.
	// API-key services stay unbound (and work under actor-isolated fixed mode); unconnected OAuth services fail closed at runtime.
	verifiedActorFP := ""
	if opts.ActorClaim != nil && strings.TrimSpace(opts.ActorClaim.SubjectFingerprint) != "" {
		verifiedActorFP = strings.TrimSpace(opts.ActorClaim.SubjectFingerprint)
		effectiveBindingMode = store.ExecutionTokenBindingFixed
	}
	if opts.VerifiedEndUserRef != "" && len(effectiveBindings) == 0 {
		if grantStore := executionGrantStoreFrom(s); grantStore != nil {
			targetRefs := extractTargetSlugsFromOps(effectiveOps)
			autoBindings, autoErr := grantStore.ResolveActorFixedBindingsForTargets(
				ctx, grant.DefaultBucketID, grant.ServiceBuckets, targetRefs, opts.VerifiedEndUserRef,
			)
			// Fail closed if actor connection lookup encountered a storage error rather than minting an under-bound token.
			if autoErr != nil {
				slog.ErrorContext(ctx, "failed to auto-resolve verified actor fixed bindings", slog.String("error_code", "actor_binding_lookup_failed"))
				return nil, http.StatusInternalServerError, "token_mint_failed", "The Engine could not resolve verified actor connection bindings."
			}
			if len(autoBindings) > 0 {
				effectiveBindings = autoBindings
				effectiveBindingMode = store.ExecutionTokenBindingFixed
			}
		}
	}

	plaintext, tokenHash, err := auth.NewRootExecutionToken()
	// Abort if CSPRNG token generation fails.
	if err != nil {
		slog.ErrorContext(ctx, "failed to generate opaque runtime execution token", slog.String("error_code", "opaque_token_generate_failed"))
		return nil, http.StatusInternalServerError, "token_mint_failed", "The Engine could not generate the runtime token."
	}

	grantIDCopy := grant.ID
	grantRevCopy := grant.GrantRev
	expCopy := effectiveExpiry.UTC()
	rootTok := store.ExecutionToken{
		Name:                     tokenName,
		GrantID:                  &grantIDCopy,
		GrantRev:                 &grantRevCopy,
		PrincipalID:              grant.PrincipalID,
		DefaultBucketID:          grant.DefaultBucketID,
		ServiceBuckets:           grant.ServiceBuckets,
		WebhookBuckets:           grant.WebhookBuckets,
		AllowedOperations:        effectiveOps,
		VersionPins:              effectiveVersionPins,
		AllowedEvents:            effectiveEvents,
		AllowedTransports:        effectiveTransports,
		BindingMode:              effectiveBindingMode,
		VerifiedActorFingerprint: verifiedActorFP,
		CanDelegate:              grant.CanDelegate,
		MaxChildTTLSec:           grant.MaxChildTTLSec,
		RateLimitRPM:             effectiveRateLimit,
		ConcurrencyLimit:         effectiveConcurrency,
		IssuedBySubject:          opts.IssuedBySubject,
		ExpiresAt:                &expCopy,
	}

	stored, persistErr := tokenRepo.CreateRootToken(ctx, store.ExecutionTokenIssue{
		Token:     rootTok,
		TokenHash: tokenHash,
		Bindings:  effectiveBindings,
		MintMode:  opts.MintMode,
	})
	// Translate TOCTOU grant state transitions and binding rejections into clean HTTP responses.
	if persistErr != nil {
		switch {
		case errors.Is(persistErr, store.ErrExecutionGrantNotFound):
			return nil, http.StatusUnauthorized, "invalid_grant", "The requested Execution Grant is unavailable or not eligible for token minting."
		case errors.Is(persistErr, store.ErrExecutionTokenGrantNotApproved):
			return nil, http.StatusForbidden, "grant_not_approved", "The requested Execution Grant is not approved and active."
		case errors.Is(persistErr, store.ErrExecutionTokenGrantDeveloperMintDisabled):
			return nil, http.StatusForbidden, "developer_mint_forbidden", "Developer token minting is disabled on this Execution Grant."
		case errors.Is(persistErr, store.ErrExecutionGrantConflict):
			return nil, http.StatusConflict, "execution_grant_conflict", "The Execution Grant revision changed while minting the token; retry."
		case errors.Is(persistErr, store.ErrExecutionTokenBindingInvalid):
			return nil, http.StatusForbidden, "actor_binding_unavailable", "One or more requested connection bindings are invalid or outside the Grant's bound bucket."
		default:
			slog.ErrorContext(ctx, "failed to persist minted runtime execution token", slog.String("error_code", "opaque_token_persist_failed"))
			return nil, http.StatusInternalServerError, "token_mint_failed", "The Engine could not persist the runtime token."
		}
	}

	ttlSec := int64(effectiveExpiry.Sub(now).Seconds())
	if ttlSec < 1 {
		ttlSec = 1
	}
	return &TokenExchangeResponse{
		AccessToken:     plaintext,
		IssuedTokenType: issuedExecutionTokenType,
		TokenType:       "Bearer",
		ExpiresIn:       ttlSec,
		ExpiresAt:       effectiveExpiry,
		Scope:           formatExchangeScopeString(effectiveOps, effectiveEvents),
		TokenID:         stored.ID,
		GrantID:         grant.ID,
		GrantRev:        grant.GrantRev,
		PrincipalID:     grant.PrincipalID,
		CanDelegate:     stored.CanDelegate,
	}, http.StatusOK, "", ""
}

// verifyMintedDirectBindings validates every direct (service_id, auth_connection_id, resource_id) binding
// against the Grant's SINGLE exact outbound bucket and active connection resources before sealing into a minted JWT.
func verifyMintedDirectBindings(
	ctx context.Context,
	s store.Store,
	defaultBucketID *uuid.UUID,
	serviceBuckets map[string]uuid.UUID,
	inputs []ExecutionTokenBindingInput,
	resolved []store.ExecutionTokenBinding,
) ([]store.ExecutionTokenBinding, error) {
	hasDirect := false
	for _, in := range inputs {
		if in.AuthConnectionID != nil {
			hasDirect = true
			break
		}
	}
	// Skip DB verification when all bindings were already resolved via repo.ResolveBinding(end_user_ref).
	if !hasDirect {
		return resolved, nil
	}
	grantStore := executionGrantStoreFrom(s)
	// Fail closed if direct binding verification storage is unavailable.
	if grantStore == nil {
		return nil, store.ErrExecutionTokenBindingInvalid
	}
	verified := make([]store.ExecutionTokenBinding, len(resolved))
	for i, b := range resolved {
		if i < len(inputs) && inputs[i].AuthConnectionID != nil {
			checked, err := grantStore.VerifyGrantDirectBinding(ctx, defaultBucketID, serviceBuckets, b)
			if err != nil {
				return nil, err
			}
			verified[i] = *checked
			continue
		}
		verified[i] = b
	}
	return verified, nil
}

// extractTargetSlugsFromOps collects the deduplicated lowercase base target namespaces from "<target>[/<surface>]:<activity>" allowlist entries.
func extractTargetSlugsFromOps(ops []string) []string {
	seen := make(map[string]struct{}, len(ops))
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		// Extract canonical lowercase base targets (stripping optional /mcp or /a2a surfaces) for scope summaries.
		norm, ok := auth.BaseTargetFromOperation(op)
		// Skip malformed or already-recorded targets while preserving first-seen order.
		if !ok {
			continue
		}
		if _, dup := seen[norm]; !dup {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	return out
}

// extractUnverifiedJWTIssuer decodes the unverified payload's iss claim strictly as a candidate-provider hint.
func extractUnverifiedJWTIssuer(rawJWT string) string {
	parts := strings.Split(rawJWT, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return claims.Iss
}

// formatExchangeScopeString builds the RFC 8693 space-delimited scope summary without leaking secrets.
func formatExchangeScopeString(ops, events []string) string {
	parts := make([]string, 0, len(ops)+len(events))
	parts = append(parts, ops...)
	for _, ev := range events {
		parts = append(parts, "ev:"+ev)
	}
	return strings.Join(parts, " ")
}

// classifyNarrowingMintError translates auth.ValidateSubstituteNarrowing errors into clean HTTP status + error code pairs.
func classifyNarrowingMintError(err error) (int, string, string) {
	switch {
	case errors.Is(err, auth.ErrDelegationForbidden):
		return http.StatusForbidden, "token_delegation_forbidden", "Delegation is forbidden for this token."
	case errors.Is(err, auth.ErrNarrowingViolation):
		return http.StatusForbidden, "narrowing_violation", "Requested token scope or limits widen the approved Grant."
	case errors.Is(err, auth.ErrParentTokenInactive):
		return http.StatusUnauthorized, "grant_inactive", "The Grant or assertion is no longer active."
	default:
		return http.StatusBadRequest, "invalid_narrowing_request", "One or more narrowing parameters are invalid."
	}
}
