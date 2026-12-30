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
// and signing compact Ed25519 runtime JWTs with zero PostgreSQL writes.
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
		// Fail closed when Grant storage, OIDC provider storage, or Engine signing key ring is unavailable.
		if grantStore == nil || providerStore == nil || deps.KeyRing == nil {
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

		issuer := CanonicalEngineIssuer(ctx, deps.PublicURL)
		if issuer == "" {
			span.SetStatus(codes.Error, "engine_public_url_unconfigured")
			writeRuntimeTokenError(w, http.StatusServiceUnavailable, "engine_public_url_unconfigured", "Engine public URL is not configured for token exchange.")
			return
		}

		effectiveMaxTTL := grant.MaxTTLSec
		// Honor tighter per-binding max_ttl_override_sec ceilings without ever widening past grant.MaxTTLSec.
		if matchedBinding.MaxTTLOverrideSec != nil && *matchedBinding.MaxTTLOverrideSec < effectiveMaxTTL {
			effectiveMaxTTL = *matchedBinding.MaxTTLOverrideSec
		}

		// Build secret-free, PII-free opaque subject digest for JWT sub claim.
		subHash := sha256.Sum256([]byte(subjectVerified.Subject))
		mintedSub := "oidc:" + workloadProvider.ID.String()[:8] + ":sha256:" + hex.EncodeToString(subHash[:8])

		var expCaps []time.Time
		// Cap minted JWT lifetime to workload assertion expiry when cap_ttl_to_subject_exp is enabled.
		if grant.CapTTLToSubjectExp && !subjectVerified.ExpiresAt.IsZero() {
			expCaps = append(expCaps, subjectVerified.ExpiresAt)
		}
		// Never let an actor-bound token outlive the verified end-user actor_token.
		if !actorExp.IsZero() {
			expCaps = append(expCaps, actorExp)
		}

		resp, mintStatus, mintCode, mintMsg := mintSignedJWTFromGrant(ctx, deps.Store, deps.KeyRing, issuer, *grant, mintGrantOptions{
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

// RevokeMintedTokenHandler lets a live workload self-revoke its minted Ed25519 JWT on graceful shutdown,
// persisting to fused_revoked_tokens, evicting local caches/sessions synchronously, and broadcasting to peers.
func RevokeMintedTokenHandler(deps TokenExchangeDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.tokens.self_revoke")
		defer span.End()
		setOneTimeSecretResponseHeaders(w)

		rawToken, ok := bearerTokenFromRequest(r)
		// Self-revocation authenticates exclusively via Authorization: Bearer <minted_jwt>.
		if !ok || deps.Validator == nil {
			writeRuntimeTokenError(w, http.StatusUnauthorized, "authentication_required", "A valid minted runtime token bearer credential is required.")
			return
		}
		identity, err := deps.Validator.ValidateExecutionToken(ctx, rawToken)
		if err != nil {
			writeRuntimeTokenError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented runtime token is invalid or already inactive.")
			return
		}
		// Only minted Ed25519 JWTs support runtime self-revocation; static tokens remain controlled via DELETE /v1/tokens/{id}.
		if !identity.IsMintedJWT || identity.GrantID == nil || *identity.GrantID == uuid.Nil {
			writeRuntimeTokenError(w, http.StatusBadRequest, "invalid_token_type", "Only minted runtime JWTs may self-revoke via POST /v1/tokens/revoke.")
			return
		}
		grantStore := executionGrantStoreFrom(deps.Store)
		if grantStore == nil {
			writeRuntimeTokenError(w, http.StatusServiceUnavailable, "execution_grant_store_unavailable", "Execution Grant storage is unavailable.")
			return
		}

		now := time.Now().UTC()
		expiresAt := now.Add(time.Hour)
		if identity.ExpiresAt != nil && identity.ExpiresAt.After(now) {
			expiresAt = *identity.ExpiresAt
		}
		if err := grantStore.RevokeMintedJTI(ctx, identity.TokenID, *identity.GrantID, identity.ParentTokenID, nil, expiresAt); err != nil {
			slog.ErrorContext(ctx, "failed to persist minted JTI revocation", slog.String("error_code", "minted_jti_revoke_failed"))
			writeRuntimeTokenError(w, http.StatusInternalServerError, "token_revoke_failed", "The Engine could not revoke the runtime token.")
			return
		}

		// Synchronously evict local validator cache + /mcp sessions + SSE streams BEFORE returning HTTP 200.
		if deps.Invalidator != nil {
			deps.Invalidator.InvalidateToken(identity.TokenID)
		}
		// Broadcast JTI revocation to peer Engine replicas on the existing ExecutionTokenInvalidatedSubject.
		if deps.TokenPublisher != nil {
			_ = deps.TokenPublisher.Publish(ctx, store.ExecutionTokenRevocation{
				TokenID:       identity.TokenID,
				ParentTokenID: identity.ParentTokenID,
				RevokedAt:     now,
			})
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

// mintGrantOptions collects validated inputs for mintSignedJWTFromGrant (shared by /v1/tokens/exchange and /v1/grants/{id}/mint).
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
}

// mintSignedJWTFromGrant enforces TTL caps, optional monotonic narrowing via ValidateSubstituteNarrowing,
// actor fixed-binding resolution, and signs a compact Ed25519 runtime JWT with ZERO Postgres writes.
func mintSignedJWTFromGrant(
	ctx context.Context,
	s store.Store,
	keyRing *auth.SigningKeyRing,
	issuer string,
	grant store.ExecutionGrant,
	opts mintGrantOptions,
	now time.Time,
) (*TokenExchangeResponse, int, string, string) {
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

	hasNarrowing := len(opts.Allow) > 0 ||
		len(opts.VersionPins) > 0 ||
		opts.EventsSet ||
		len(opts.Transports) > 0 ||
		len(opts.Bindings) > 0 ||
		opts.RateLimitRPM != nil ||
		opts.ConcurrencyLimit != nil

	var narrowingClaim *oidcverify.MintedNarrowing
	var fixedBindingsClaim []oidcverify.MintedFixedBinding
	effectiveScopeOps := grant.AllowedOperations
	effectiveScopeEvents := grant.AllowedEvents

	if hasNarrowing {
		parentTok := auth.ProjectGrantToVirtualParentToken(grant, maxExpiry)
		parentFixed := make([]store.ExecutionTokenBinding, 0, len(grant.FixedBindings))
		for _, b := range grant.FixedBindings {
			parentFixed = append(parentFixed, b.ToExecutionTokenBinding())
		}

		// When caller narrowed transports/quotas/bindings without specifying allow or events, inherit Grant operations (events still default to []!).
		reqAllow := opts.Allow
		if len(reqAllow) == 0 && !opts.EventsSet {
			reqAllow = grant.AllowedOperations
		}
		reqEvents := opts.Events
		if !opts.EventsSet {
			reqEvents = []string{}
		}
		name := strings.TrimSpace(opts.Name)
		if name == "" {
			name = grant.Name
		}

		narrowReq := auth.SubstituteNarrowingRequest{
			Name:             name,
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
			repo := executionTokenRepo(s)
			if repo == nil {
				return nil, http.StatusServiceUnavailable, "binding_resolver_unavailable", "Connection binding resolution is unavailable."
			}
			inputs := make([]ExecutionTokenBindingInput, len(opts.Bindings))
			for i, b := range opts.Bindings {
				if opts.VerifiedEndUserRef != "" {
					b.EndUserRef = opts.VerifiedEndUserRef
				}
				inputs[i] = b
			}
			resolvedBindings, bErr := resolveDynamicParentSubstituteBindings(ctx, repo, scope, inputs)
			if bErr != nil {
				if errors.Is(bErr, auth.ErrNarrowingViolation) {
					return nil, http.StatusForbidden, "narrowing_violation", "One or more requested connection bindings target a service outside the narrowed allowlist."
				}
				return nil, http.StatusForbidden, "actor_binding_unavailable", "One or more requested end-user connection bindings could not be resolved in the Grant's bound bucket."
			}
			// Because minted JWTs never execute insertExecutionTokenBindingsTx, explicitly verify any non-actor
			// direct (service_id, auth_connection_id, resource_id) binding against the Grant's exact outbound bucket before sealing into fbd.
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

		narrowingClaim = &oidcverify.MintedNarrowing{
			Operations:       validated.Token.AllowedOperations,
			Events:           validated.Token.AllowedEvents,
			Transports:       validated.Token.AllowedTransports,
			VersionPins:      validated.Token.VersionPins,
			RateLimitRPM:     validated.Token.RateLimitRPM,
			ConcurrencyLimit: validated.Token.ConcurrencyLimit,
		}
		if validated.Token.BindingMode == store.ExecutionTokenBindingFixed && len(validated.Bindings) > 0 {
			fixedBindingsClaim = encodeMintedFixedBindings(validated.Bindings)
		}
		effectiveScopeOps = validated.Token.AllowedOperations
		effectiveScopeEvents = validated.Token.AllowedEvents
	}

	// When an actor_token verified an end-user identity without explicit JSON bindings (e.g. Mode A form exchange),
	// auto-resolve and seal any unambiguous OAuth connections for that verified actor in the Grant's bound buckets.
	// API-key services stay unbound (and work under actor-isolated fixed mode); unconnected OAuth services fail closed at runtime.
	if opts.VerifiedEndUserRef != "" && len(fixedBindingsClaim) == 0 {
		if grantStore := executionGrantStoreFrom(s); grantStore != nil {
			targetRefs := extractTargetSlugsFromOps(effectiveScopeOps)
			autoBindings, autoErr := grantStore.ResolveActorFixedBindingsForTargets(
				ctx, grant.DefaultBucketID, grant.ServiceBuckets, targetRefs, opts.VerifiedEndUserRef,
			)
			// Fail closed if actor connection lookup encountered a storage error rather than minting an under-bound token.
			if autoErr != nil {
				slog.ErrorContext(ctx, "failed to auto-resolve verified actor fixed bindings", slog.String("error_code", "actor_binding_lookup_failed"))
				return nil, http.StatusInternalServerError, "token_mint_failed", "The Engine could not resolve verified actor connection bindings."
			}
			if len(autoBindings) > 0 {
				fixedBindingsClaim = encodeMintedFixedBindings(autoBindings)
			}
		}
	}

	jti := uuid.New()
	claims := oidcverify.MintedJWTClaims{
		Issuer:        issuer,
		Audience:      issuer,
		JTI:           jti.String(),
		Subject:       opts.Subject,
		GrantID:       grant.ID.String(),
		GrantRev:      grant.GrantRev,
		PrincipalID:   grant.PrincipalID.String(),
		IssuedAt:      now.Unix(),
		NotBefore:     now.Unix(),
		ExpiresAt:     effectiveExpiry.Unix(),
		CanDelegate:   grant.CanDelegate,
		Actor:         opts.ActorClaim,
		FixedBindings: fixedBindingsClaim,
		Narrowing:     narrowingClaim,
	}

	signedJWT, err := keyRing.SignMintedJWT(claims)
	if errors.Is(err, oidcverify.ErrMintedJWTTooLarge) {
		return nil, http.StatusBadRequest, "narrowed_token_too_large", "The narrowed runtime token exceeded the 4096-byte wire ceiling; narrow fewer entries."
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to sign minted runtime JWT", slog.String("error_code", "minted_jwt_sign_failed"))
		return nil, http.StatusInternalServerError, "token_mint_failed", "The Engine could not sign the runtime token."
	}

	ttlSec := int64(effectiveExpiry.Sub(now).Seconds())
	if ttlSec < 1 {
		ttlSec = 1
	}
	return &TokenExchangeResponse{
		AccessToken:     signedJWT,
		IssuedTokenType: issuedExecutionTokenType,
		TokenType:       "Bearer",
		ExpiresIn:       ttlSec,
		ExpiresAt:       effectiveExpiry,
		Scope:           formatExchangeScopeString(effectiveScopeOps, effectiveScopeEvents),
		TokenID:         jti,
		GrantID:         grant.ID,
		GrantRev:        grant.GrantRev,
		PrincipalID:     grant.PrincipalID,
		CanDelegate:     grant.CanDelegate,
	}, http.StatusOK, "", ""
}

// mintDepth1SubstituteJWT signs a depth-1 narrowed Ed25519 runtime JWT from an active depth-0 minted parent JWT
// with ZERO Postgres writes and hard del=false depth-1 enforcement.
func mintDepth1SubstituteJWT(
	keyRing *auth.SigningKeyRing,
	issuer string,
	parentIdentity auth.ExecutionTokenIdentity,
	narrowed *auth.ValidatedSubstitute,
	now time.Time,
) (uuid.UUID, string, error) {
	// Require a valid signing ring, canonical issuer, and backing Grant identity on the depth-0 parent.
	if keyRing == nil || issuer == "" || parentIdentity.GrantID == nil || *parentIdentity.GrantID == uuid.Nil {
		return uuid.Nil, "", errors.New("minted substitute signing unavailable")
	}
	childExp := now.Add(time.Minute).UTC()
	if narrowed.Token.ExpiresAt != nil {
		childExp = narrowed.Token.ExpiresAt.UTC()
	} else if parentIdentity.ExpiresAt != nil {
		childExp = parentIdentity.ExpiresAt.UTC()
	}
	var parentExpUnix int64
	if parentIdentity.ExpiresAt != nil {
		parentExpUnix = parentIdentity.ExpiresAt.UTC().Unix()
	}
	var actorClaim *oidcverify.MintedActorClaim
	// Preserve verified end-user actor isolation onto depth-1 sub-agent JWTs so end-user boundaries cannot be shed.
	if strings.TrimSpace(parentIdentity.VerifiedActorFingerprint) != "" {
		actorClaim = &oidcverify.MintedActorClaim{
			ProviderID:         "inherited",
			SubjectFingerprint: parentIdentity.VerifiedActorFingerprint,
		}
	}
	childJTI := uuid.New()
	claims := oidcverify.MintedJWTClaims{
		Issuer:        issuer,
		Audience:      issuer,
		JTI:           childJTI.String(),
		GrantID:       parentIdentity.GrantID.String(),
		GrantRev:      parentIdentity.GrantRev,
		PrincipalID:   parentIdentity.PrincipalID.String(),
		IssuedAt:      now.Unix(),
		NotBefore:     now.Unix(),
		ExpiresAt:     childExp.Unix(),
		CanDelegate:   false,
		Actor:         actorClaim,
		FixedBindings: encodeMintedFixedBindings(narrowed.Bindings),
		Narrowing: &oidcverify.MintedNarrowing{
			Operations:       narrowed.Token.AllowedOperations,
			Events:           narrowed.Token.AllowedEvents,
			Transports:       narrowed.Token.AllowedTransports,
			VersionPins:      narrowed.Token.VersionPins,
			RateLimitRPM:     narrowed.Token.RateLimitRPM,
			ConcurrencyLimit: narrowed.Token.ConcurrencyLimit,
		},
		ParentTokenID:          parentIdentity.TokenID.String(),
		ParentExpiresAt:        parentExpUnix,
		ParentRateLimitRPM:     parentIdentity.RateLimitRPM,
		ParentConcurrencyLimit: parentIdentity.ConcurrencyLimit,
	}
	signed, err := keyRing.SignMintedJWT(claims)
	if err != nil {
		return uuid.Nil, "", err
	}
	return childJTI, signed, nil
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

// extractTargetSlugsFromOps collects the deduplicated lowercase target namespaces from "<target>:<activity>" allowlist entries.
func extractTargetSlugsFromOps(ops []string) []string {
	seen := make(map[string]struct{}, len(ops))
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		if target, _, ok := strings.Cut(op, ":"); ok {
			norm := strings.ToLower(strings.TrimSpace(target))
			if norm == "" {
				continue
			}
			if _, dup := seen[norm]; !dup {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	return out
}

// encodeMintedFixedBindings converts resolved store.ExecutionTokenBinding rows into compact JWT fbd entries.
func encodeMintedFixedBindings(bindings []store.ExecutionTokenBinding) []oidcverify.MintedFixedBinding {
	if len(bindings) == 0 {
		return nil
	}
	out := make([]oidcverify.MintedFixedBinding, 0, len(bindings))
	for _, b := range bindings {
		resStr := ""
		if b.ResourceID != nil && *b.ResourceID != uuid.Nil {
			resStr = b.ResourceID.String()
		}
		out = append(out, oidcverify.MintedFixedBinding{
			ServiceID:        b.ServiceID.String(),
			AuthName:         b.AuthName,
			AuthConnectionID: b.AuthConnectionID.String(),
			ResourceID:       resStr,
		})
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
