package auth

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/google/uuid"
)

const (
	// RootExecutionTokenPrefix identifies workspace root execution tokens on the wire.
	RootExecutionTokenPrefix = "fused-tok-"
	// SubstituteExecutionTokenPrefix identifies depth-1 narrowed substitute tokens on the wire.
	SubstituteExecutionTokenPrefix = "fused-sub-"

	// ExecutionTransportRuntime permits POST /v1/execute and GET /v1/catalog access.
	ExecutionTransportRuntime = "runtime"
	// ExecutionTransportMCP permits hosted Streamable HTTP /mcp access.
	ExecutionTransportMCP = "mcp"
	// ExecutionTransportWebhooks permits inbound webhook event stream subscriptions.
	ExecutionTransportWebhooks = "webhooks"

	// OperationSurfaceMCP identifies the surface-qualified `<service>/mcp:<operation>` namespace.
	OperationSurfaceMCP = "mcp"
	// OperationSurfaceA2A identifies the surface-qualified `<service>/a2a:<action>` namespace.
	OperationSurfaceA2A = "a2a"

	executionTokenSecretBytes = 32
)

var (
	// ErrDelegationForbidden indicates the presenting token is not permitted to mint substitutes.
	ErrDelegationForbidden = errors.New("execution token delegation is forbidden")
	// ErrNarrowingViolation indicates a substitute request attempts to widen parent authority.
	ErrNarrowingViolation = errors.New("substitute token widens parent authority")
	// ErrInvalidTokenPolicy indicates malformed flat-catalog entries, pins, transports, or bounds.
	ErrInvalidTokenPolicy = errors.New("invalid execution token policy")
	// ErrParentTokenInactive indicates the parent token is already revoked or expired.
	ErrParentTokenInactive = errors.New("parent execution token is inactive")

	scopedCatalogTargetPattern = regexp.MustCompile(`^@[a-z0-9](?:[a-z0-9_-]{0,61}[a-z0-9])?/[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?$`)
	catalogActivityPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*(?:/[A-Za-z0-9_][A-Za-z0-9_.-]*)*$`)
)

// SubstituteNarrowingRequest carries the caller-supplied constraints for minting a depth-1 substitute token.
type SubstituteNarrowingRequest struct {
	Name             string
	Allow            []string
	VersionPins      map[string]string
	Events           []string
	Transports       []string
	DefaultBucketID  *uuid.UUID
	ServiceBuckets   map[string]uuid.UUID
	WebhookBuckets   map[string]uuid.UUID
	BindingMode      store.ExecutionTokenBindingMode
	Bindings         []store.ExecutionTokenBinding
	CanDelegate      bool
	ExpiresAt        *time.Time
	ExpiresIn        *time.Duration
	RateLimitRPM     *int
	ConcurrencyLimit *int
}

// ValidatedSubstitute is the fully normalized, monotonically narrowed child token ready for persistence.
type ValidatedSubstitute struct {
	Token    store.ExecutionToken
	Bindings []store.ExecutionTokenBinding
}

// NewRootExecutionToken mints a cryptographically random root execution token ("fused-tok-...")
// and returns its one-time plaintext alongside its SHA-256 hex persistence verifier.
func NewRootExecutionToken() (plaintext string, hash string, err error) {
	return generateExecutionTokenSecret(RootExecutionTokenPrefix)
}

// NewSubstituteExecutionToken mints a cryptographically random depth-1 substitute token ("fused-sub-...")
// and returns its one-time plaintext alongside its SHA-256 hex persistence verifier.
func NewSubstituteExecutionToken() (plaintext string, hash string, err error) {
	return generateExecutionTokenSecret(SubstituteExecutionTokenPrefix)
}

// generateExecutionTokenSecret draws 32 CSPRNG bytes, base64url-encodes them with the prefix,
// and derives the SHA-256 hex digest stored in PostgreSQL.
func generateExecutionTokenSecret(prefix string) (string, string, error) {
	raw := make([]byte, executionTokenSecretBytes)
	// Never issue a credential if system entropy fails.
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("generate execution token secret: %w", err)
	}
	plaintext := prefix + base64.RawURLEncoding.EncodeToString(raw)
	return plaintext, HashToken(plaintext), nil
}

// NormalizeAllowedOperations validates and canonicalizes flat-catalog operation entries ("service:op" or "app:fn").
func NormalizeAllowedOperations(operations []string) ([]string, error) {
	// Preserve empty slices cleanly so callers can check combined operations+events non-emptiness.
	if len(operations) == 0 {
		return []string{}, nil
	}
	unique := make(map[string]struct{}, len(operations))
	for _, raw := range operations {
		normalized, err := normalizeFlatOperation(raw)
		// Reject any malformed or wildcard-widening entry without exposing the raw value in errors.
		if err != nil {
			return nil, err
		}
		unique[normalized] = struct{}{}
	}
	return sortedKeys(unique), nil
}

// hasInlineVersionPin reports whether target carries an inline '@' version delimiter
// (anywhere in a plain target, or anywhere after index 0 in a scoped '@<provider>/<slug>' target).
func hasInlineVersionPin(target string) bool {
	// Provider-scoped targets reserve index 0 for '@<provider>/<slug>'; any later '@' is a disallowed version suffix.
	if strings.HasPrefix(target, "@") {
		return strings.Contains(target[1:], "@")
	}
	return strings.Contains(target, "@")
}

// normalizeFlatOperation validates one "<target>[/mcp|/a2a]:<activity>" or "@<provider>/<slug>[/mcp|/a2a]:<activity>" flat-catalog entry.
func normalizeFlatOperation(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	target, activity, hasColon := strings.Cut(trimmed, ":")
	// Flat catalog operations always require an explicit target namespace and activity delimiter.
	if !hasColon {
		return "", fmt.Errorf("%w: invalid operation target", ErrInvalidTokenPolicy)
	}
	lowerTarget := strings.ToLower(target)
	// Reject version syntax inside allow entries so version_pins remains the single authority.
	if hasInlineVersionPin(lowerTarget) {
		return "", fmt.Errorf("%w: version pins must be declared in version_pins", ErrInvalidTokenPolicy)
	}
	baseTarget, surface, _, ok := SplitOperationTarget(lowerTarget)
	// Validate plain or provider-scoped target slug and optional closed-set /mcp or /a2a surface fail-closed.
	if !ok {
		return "", fmt.Errorf("%w: invalid operation target", ErrInvalidTokenPolicy)
	}
	// Activity must be either exact "*" target wildcard or a valid activity identifier.
	if activity != "*" && !isValidCatalogActivity(activity) {
		return "", fmt.Errorf("%w: invalid operation activity", ErrInvalidTokenPolicy)
	}
	return FormatOperationTarget(baseTarget, surface) + ":" + activity, nil
}

// IsValidOperationSurface reports whether s names one of Fused's closed-set secondary operation surfaces ("mcp" or "a2a").
func IsValidOperationSurface(s string) bool {
	return s == OperationSurfaceMCP || s == OperationSurfaceA2A
}

// FormatOperationTarget reconstructs the canonical lowercase operation target from a validated base target and optional surface.
func FormatOperationTarget(baseTarget, surface string) string {
	// Primary API contracts and Capability Apps omit a surface suffix.
	if surface == "" {
		return baseTarget
	}
	return baseTarget + "/" + surface
}

// splitQualifiedCatalogTarget splits a plain or `@<provider>/<slug>` target with an optional trailing `/<subtarget>` segment
// (such as a closed-set operation surface or a named webhook), validating both segments fail-closed.
func splitQualifiedCatalogTarget(
	raw string,
	rejectInlineAt bool,
	validSubtarget func(string) bool,
) (baseTarget, subtarget string, hasSubtarget, ok bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	// Reject empty inputs and disallowed inline '@' version pins fail-closed.
	if lower == "" || (rejectInlineAt && hasInlineVersionPin(lower)) {
		return "", "", false, false
	}
	// Provider-scoped targets reserve the first '/' for `@<provider>/<slug>` and admit at most one trailing subtarget segment.
	if strings.HasPrefix(lower, "@") {
		firstSlash := strings.IndexByte(lower, '/')
		// Require a non-empty provider segment before the first '/' and at least one character after it.
		if firstSlash <= 1 || firstSlash >= len(lower)-1 {
			return "", "", false, false
		}
		slug, sub, hasSecondSlash := strings.Cut(lower[firstSlash+1:], "/")
		// Without a second '/', the full string is an unqualified `@<provider>/<slug>` target.
		if !hasSecondSlash {
			// Reject malformed scoped targets fail-closed.
			if !isValidCatalogTarget(lower) {
				return "", "", false, false
			}
			return lower, "", false, true
		}
		// Trailing subtargets require a non-empty slug and must satisfy the caller's closed-set or identifier predicate.
		if slug == "" || !validSubtarget(sub) {
			return "", "", false, false
		}
		svc := lower[:firstSlash+1+len(slug)]
		// Validate the extracted `@<provider>/<slug>` base target before admitting the subtarget.
		if !isValidCatalogTarget(svc) {
			return "", "", false, false
		}
		return svc, sub, true, true
	}
	// Plain targets admit zero slashes (`<slug>`) or one trailing subtarget slash (`<slug>/<subtarget>`).
	svc, sub, hasSlash := strings.Cut(lower, "/")
	// Base target slug is mandatory and must conform to plain catalog target grammar.
	if !isValidPlainCatalogTarget(svc) {
		return "", "", false, false
	}
	// Unqualified targets address the base service or app directly.
	if !hasSlash {
		return svc, "", false, true
	}
	// Validate the trailing subtarget against the caller's predicate (rejecting extra slashes or unknown values).
	if !validSubtarget(sub) {
		return "", "", false, false
	}
	return svc, sub, true, true
}

// SplitCatalogTargetAndPin splits `<slug>[/<surface>][@<pin>]` or `@<provider>/<slug>[/<surface>][@<pin>]`
// without confusing the leading `@` of a provider-scoped target for an inline version pin delimiter.
func SplitCatalogTargetAndPin(rawTarget string) (rawBase, inlinePin string, hasPin, ok bool) {
	// Provider-scoped targets start with `@<provider>/<slug>`, so an inline version `@` may appear only after `/`.
	if strings.HasPrefix(rawTarget, "@") {
		slashIdx := strings.IndexByte(rawTarget, '/')
		// Reject missing `/`, empty provider segment, or extra `@` before `/` fail-closed.
		if slashIdx <= 1 || strings.Contains(rawTarget[1:slashIdx], "@") {
			return "", "", false, false
		}
		afterSlash := rawTarget[slashIdx+1:]
		// Split optional `@<pin>` suffix strictly after the provider/slug `/` delimiter.
		if atOffset := strings.IndexByte(afterSlash, '@'); atOffset >= 0 {
			splitAt := slashIdx + 1 + atOffset
			pin := rawTarget[splitAt+1:]
			// Reject extra `@` delimiters inside the inline version pin suffix.
			if strings.Contains(pin, "@") {
				return "", "", false, false
			}
			return rawTarget[:splitAt], pin, true, true
		}
		return rawTarget, "", false, true
	}
	// Plain targets split optional `@<pin>` on the first `@` while rejecting extra `@` characters.
	rawBase, inlinePin, hasPin = strings.Cut(rawTarget, "@")
	// Reject extra `@` delimiters inside the inline version pin suffix.
	if hasPin && strings.Contains(inlinePin, "@") {
		return "", "", false, false
	}
	return rawBase, inlinePin, hasPin, true
}

// BaseTargetFromOperation extracts the canonical lowercase base target (`<slug>` or `@<provider>/<slug>`)
// from a `<target>[/mcp|/a2a][@<pin>]:<activity>` flat-catalog operation string.
func BaseTargetFromOperation(rawOp string) (string, bool) {
	rawTarget, _, hasColon := strings.Cut(strings.TrimSpace(rawOp), ":")
	// Require a ':' delimiter and non-empty target prefix before stripping optional pins or surfaces.
	if !hasColon || rawTarget == "" {
		return "", false
	}
	rawBase, _, _, splitOK := SplitCatalogTargetAndPin(rawTarget)
	// Reject malformed scoped targets or duplicate '@' pin markers fail-closed.
	if !splitOK {
		return "", false
	}
	baseTarget, _, _, valid := SplitOperationTarget(rawBase)
	// Return only syntactically valid plain or provider-scoped base targets.
	if !valid {
		return "", false
	}
	return baseTarget, true
}

// SplitOperationTarget parses a catalog operation target (`<slug>`, `<slug>/mcp`, `<slug>/a2a`,
// `@<provider>/<slug>`, `@<provider>/<slug>/mcp`, or `@<provider>/<slug>/a2a`) into its validated
// lowercase base target and optional closed-set surface ("mcp" or "a2a"), failing closed on unknown surfaces.
func SplitOperationTarget(target string) (baseTarget, surface string, hasSurface, ok bool) {
	return splitQualifiedCatalogTarget(target, true, IsValidOperationSurface)
}

// IsValidOperationTarget reports whether s is a canonical lowercase operation target with optional `/mcp` or `/a2a` surface.
func IsValidOperationTarget(s string) bool {
	// Require already-canonical lowercase trimmed spelling so callers reject unnormalized target keys.
	if s == "" || s != strings.ToLower(strings.TrimSpace(s)) {
		return false
	}
	_, _, _, ok := SplitOperationTarget(s)
	return ok
}

// NormalizeAllowedEvents validates and canonicalizes flat-catalog event grants ("svc:event" or "svc/hook:event").
func NormalizeAllowedEvents(events []string) ([]string, error) {
	// Preserve empty slices cleanly because substitute tokens default to zero events.
	if len(events) == 0 {
		return []string{}, nil
	}
	unique := make(map[string]struct{}, len(events))
	for _, raw := range events {
		normalized, err := normalizeFlatEvent(raw)
		// Reject malformed event selectors before persistence or narrowing.
		if err != nil {
			return nil, err
		}
		unique[normalized] = struct{}{}
	}
	return sortedKeys(unique), nil
}

// normalizeFlatEvent validates one "<service>:<event>" or "<service>/<hook>:<event>" selector.
func normalizeFlatEvent(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	source, eventName, hasColon := strings.Cut(trimmed, ":")
	// Event entries require a non-empty source and event name separated by ':'.
	if !hasColon || source == "" || eventName == "" {
		return "", fmt.Errorf("%w: invalid event selector", ErrInvalidTokenPolicy)
	}
	normalizedSource, err := normalizeEventSource(source)
	// Reject invalid service or named-webhook segments.
	if err != nil {
		return "", err
	}
	// Event names allow either exact "*" source wildcard or a valid event identifier.
	if eventName != "*" && !isValidCatalogActivity(eventName) {
		return "", fmt.Errorf("%w: invalid event name", ErrInvalidTokenPolicy)
	}
	return normalizedSource + ":" + eventName, nil
}

// SplitEventSource parses a normalized event source (`<service>`, `<service>/<webhook_name>`,
// `@<provider>/<slug>`, or `@<provider>/<slug>/<webhook_name>`) into validated lowercase service
// and optional named-webhook segments, rejecting extra slashes or malformed targets fail-closed.
func SplitEventSource(source string) (serviceTarget, hookName string, hasHook, ok bool) {
	return splitQualifiedCatalogTarget(source, false, isValidPlainCatalogTarget)
}

// normalizeEventSource parses `<service>`, `<service>/<webhook_name>`, `@<provider>/<slug>`,
// or `@<provider>/<slug>/<webhook_name>` and normalizes lowercase.
func normalizeEventSource(source string) (string, error) {
	service, hook, hasHook, ok := SplitEventSource(source)
	// Reject invalid service targets, extra slashes, or malformed named-webhook segments fail-closed.
	if !ok {
		return "", fmt.Errorf("%w: invalid event service or webhook target", ErrInvalidTokenPolicy)
	}
	// Unqualified event selectors refer to the service directly.
	if !hasHook {
		return service, nil
	}
	return service + "/" + hook, nil
}

// NormalizeVersionPins validates target keys and major ("1") or exact semver ("1.0.0") pins.
func NormalizeVersionPins(pins map[string]string) (map[string]string, error) {
	result := make(map[string]string, len(pins))
	for rawKey, rawPin := range pins {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		pin := strings.TrimSpace(rawPin)
		// Every pin key must be a valid catalog target slug and carry a valid version pin.
		if !isValidCatalogTarget(key) || !isValidVersionPin(pin) {
			return nil, fmt.Errorf("%w: invalid version pin", ErrInvalidTokenPolicy)
		}
		// Reject conflicting pins introduced by mixed-case duplicate keys.
		if existing, exists := result[key]; exists && existing != pin {
			return nil, fmt.Errorf("%w: conflicting duplicate version pin", ErrInvalidTokenPolicy)
		}
		result[key] = pin
	}
	return result, nil
}

// NormalizeAllowedTransports validates transports against the closed set {runtime, mcp, webhooks}.
func NormalizeAllowedTransports(transports []string, defaultIfNil bool) ([]string, error) {
	// Root creation defaults omitted transports to runtime+mcp matching the database schema.
	if transports == nil && defaultIfNil {
		return []string{ExecutionTransportMCP, ExecutionTransportRuntime}, nil
	}
	// Explicit empty slices cannot authorize any transport and fail closed.
	if len(transports) == 0 {
		return nil, fmt.Errorf("%w: at least one transport is required", ErrInvalidTokenPolicy)
	}
	unique := make(map[string]struct{}, len(transports))
	for _, raw := range transports {
		t := strings.ToLower(strings.TrimSpace(raw))
		switch t {
		case ExecutionTransportRuntime, ExecutionTransportMCP, ExecutionTransportWebhooks:
			unique[t] = struct{}{}
		default:
			return nil, fmt.Errorf("%w: unsupported transport", ErrInvalidTokenPolicy)
		}
	}
	return sortedKeys(unique), nil
}

// NormalizeBucketMap normalizes service/webhook bucket map keys and rejects nil UUID values.
func NormalizeBucketMap(buckets map[string]uuid.UUID) (map[string]uuid.UUID, error) {
	result := make(map[string]uuid.UUID, len(buckets))
	for rawKey, bucketID := range buckets {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		// Keys must be valid target slugs or UUIDs and bucket values must be non-nil UUIDs.
		if key == "" || bucketID == uuid.Nil || (!isValidCatalogTarget(key) && !isUUIDString(key)) {
			return nil, fmt.Errorf("%w: invalid bucket map entry", ErrInvalidTokenPolicy)
		}
		// Reject mixed-case duplicate keys pointing at different buckets.
		if existing, exists := result[key]; exists && existing != bucketID {
			return nil, fmt.Errorf("%w: conflicting duplicate bucket map key", ErrInvalidTokenPolicy)
		}
		result[key] = bucketID
	}
	return result, nil
}

// ValidatedSubstituteScope holds the monotonically narrowed non-binding token dimensions
// validated purely in memory before any database lookup of end-user bindings occurs.
type ValidatedSubstituteScope struct {
	Name              string
	DefaultBucketID   *uuid.UUID
	ServiceBuckets    map[string]uuid.UUID
	WebhookBuckets    map[string]uuid.UUID
	AllowedOperations []string
	VersionPins       map[string]string
	AllowedEvents     []string
	AllowedTransports []string
	RateLimitRPM      *int
	ConcurrencyLimit  *int
	ExpiresAt         *time.Time
}

// ValidateSubstituteScopeAndLimits enforces dimensions (a), (b), (c), (d), (f), and (g) purely in memory
// so HTTP handlers reject all widening attempts before resolving any end-user bindings against Postgres.
func ValidateSubstituteScopeAndLimits(
	parent store.ExecutionToken,
	req SubstituteNarrowingRequest,
	now time.Time,
) (*ValidatedSubstituteScope, error) {
	// Dimension (a): Depth = 1 hard ceiling and active delegable root verification.
	if err := validateParentDelegationEligibility(parent, req.CanDelegate, now); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.Name)
	// Every substitute token needs a non-empty audit label.
	if name == "" {
		return nil, fmt.Errorf("%w: substitute token name is required", ErrInvalidTokenPolicy)
	}

	// Dimensions (b) and (c): Operations, events, and version pins.
	childOps, childEvents, childPins, err := narrowOperationsEventsAndPins(parent, req)
	// Abort immediately on unauthorized operations, events, or loosened version pins.
	if err != nil {
		return nil, err
	}

	// Dimension (d): Bucket bindings (default, service_buckets, webhook_buckets).
	childDefaultBucket, childServiceBuckets, childWebhookBuckets, err := narrowSubstituteBuckets(parent, req, childOps, childEvents)
	// Abort immediately on foreign buckets or silent override redirections.
	if err != nil {
		return nil, err
	}

	// Dimension (f): Allowed transports strict subset.
	childTransports, err := narrowSubstituteTransports(parent.AllowedTransports, req.Transports)
	// Abort immediately on ungranted transports.
	if err != nil {
		return nil, err
	}

	// Dimension (g): Expiry ceiling (parent.ExpiresAt & parent.MaxChildTTLSec) and RPM/concurrency caps.
	childExpiry, childRPM, childConcurrency, err := narrowSubstituteLimits(parent, req, now)
	// Abort immediately on widened expiry or quota ceilings.
	if err != nil {
		return nil, err
	}

	return &ValidatedSubstituteScope{
		Name:              name,
		DefaultBucketID:   childDefaultBucket,
		ServiceBuckets:    childServiceBuckets,
		WebhookBuckets:    childWebhookBuckets,
		AllowedOperations: childOps,
		VersionPins:       childPins,
		AllowedEvents:     childEvents,
		AllowedTransports: childTransports,
		RateLimitRPM:      childRPM,
		ConcurrencyLimit:  childConcurrency,
		ExpiresAt:         childExpiry,
	}, nil
}

// ValidateSubstituteNarrowing enforces the depth-1 ceiling and all 7 monotonic narrowing dimensions
// when deriving a substitute execution token from an active delegable root token.
func ValidateSubstituteNarrowing(
	parent store.ExecutionToken,
	parentBindings []store.ExecutionTokenBinding,
	req SubstituteNarrowingRequest,
	now time.Time,
) (*ValidatedSubstitute, error) {
	scope, err := ValidateSubstituteScopeAndLimits(parent, req, now)
	// Fail before touching fixed bindings whenever depth, scope, buckets, transports, or limits violate monotonicity.
	if err != nil {
		return nil, err
	}

	// Dimension (e): Dynamic vs fixed end-user connection and resource bindings.
	childBindingMode, childBindings, err := narrowSubstituteBindings(parent.BindingMode, parentBindings, req.BindingMode, req.Bindings)
	// Reject widening fixed parents or mutating pinned connections/resources.
	if err != nil {
		return nil, err
	}

	parentID := parent.ID
	return &ValidatedSubstitute{
		Token: store.ExecutionToken{
			Name:              scope.Name,
			ParentTokenID:     &parentID,
			PrincipalID:       parent.PrincipalID,
			DefaultBucketID:   scope.DefaultBucketID,
			ServiceBuckets:    scope.ServiceBuckets,
			WebhookBuckets:    scope.WebhookBuckets,
			AllowedOperations: scope.AllowedOperations,
			VersionPins:       scope.VersionPins,
			AllowedEvents:     scope.AllowedEvents,
			AllowedTransports: scope.AllowedTransports,
			BindingMode:       childBindingMode,
			CanDelegate:       false,
			MaxChildTTLSec:    nil,
			RateLimitRPM:      scope.RateLimitRPM,
			ConcurrencyLimit:  scope.ConcurrencyLimit,
			ExpiresAt:         scope.ExpiresAt,
		},
		Bindings: childBindings,
	}, nil
}

// validateParentDelegationEligibility enforces dimension (a): root-only, can_delegate, active parent, non-delegating child.
func validateParentDelegationEligibility(parent store.ExecutionToken, childRequestsDelegate bool, now time.Time) error {
	// Substitute tokens can never mint grandchildren, and children can never claim can_delegate.
	if parent.ParentTokenID != nil || !parent.CanDelegate || childRequestsDelegate {
		return ErrDelegationForbidden
	}
	// Revoked or expired parents cannot authorize any new substitute derivation.
	if parent.RevokedAt != nil || (parent.ExpiresAt != nil && !parent.ExpiresAt.After(now)) {
		return ErrParentTokenInactive
	}
	return nil
}

// narrowOperationsEventsAndPins enforces dimensions (b) and (c) across flat-catalog operations, events, and version pins.
func narrowOperationsEventsAndPins(parent store.ExecutionToken, req SubstituteNarrowingRequest) ([]string, []string, map[string]string, error) {
	parentOps, err := NormalizeAllowedOperations(parent.AllowedOperations)
	// Reject malformed parent grants defensively so bad stored data never widens access.
	if err != nil {
		return nil, nil, nil, err
	}
	parentEvents, err := NormalizeAllowedEvents(parent.AllowedEvents)
	if err != nil {
		return nil, nil, nil, err
	}
	parentPins, err := NormalizeVersionPins(parent.VersionPins)
	if err != nil {
		return nil, nil, nil, err
	}

	childOps, err := NormalizeAllowedOperations(req.Allow)
	if err != nil {
		return nil, nil, nil, err
	}
	// Every requested operation must already be authorized by the parent allowlist without expanding wildcards.
	for _, op := range childOps {
		if !operationAuthorizedByParent(parentOps, op) {
			return nil, nil, nil, fmt.Errorf("%w: operation not authorized by parent", ErrNarrowingViolation)
		}
	}

	// Dimension (c): Events default to empty [] when omitted so substitute tokens never silently inherit webhooks.
	childEvents := []string{}
	if len(req.Events) > 0 {
		childEvents, err = NormalizeAllowedEvents(req.Events)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, ev := range childEvents {
			// Every requested event must be covered by the parent's allowed events.
			if !eventAuthorizedByParent(parentEvents, ev) {
				return nil, nil, nil, fmt.Errorf("%w: event not authorized by parent", ErrNarrowingViolation)
			}
		}
	}

	// Enforce the non-empty capability invariant matching the database CHECK constraint.
	if len(childOps) == 0 && len(childEvents) == 0 {
		return nil, nil, nil, fmt.Errorf("%w: at least one allowed operation or event is required", ErrInvalidTokenPolicy)
	}

	childPins, err := narrowVersionPins(parentPins, req.VersionPins, childOps, childEvents)
	if err != nil {
		return nil, nil, nil, err
	}
	return childOps, childEvents, childPins, nil
}

// narrowVersionPins enforces that child version pins inherit ALL parent pins (including transitive Capability App pins)
// and never loosen exact pins, cross majors, or attach brand-new pins for ungranted targets.
func narrowVersionPins(parentPins, requestedPins map[string]string, childOps, childEvents []string) (map[string]string, error) {
	reqPins, err := NormalizeVersionPins(requestedPins)
	if err != nil {
		return nil, err
	}
	referencedTargets := collectCatalogTargets(childOps, childEvents)
	resolved := make(map[string]string, len(referencedTargets)+len(parentPins))

	// Inherit EVERY parent pin (direct and transitive Capability App targets alike) so narrowing never strips transitive pins.
	for target, parentPin := range parentPins {
		resolved[target] = parentPin
	}

	for target, reqPin := range reqPins {
		_, granted := referencedTargets[target]
		parentPin, inherited := parentPins[target]
		// Reject brand-new version pins targeting services or apps not granted to the substitute token (while admitting carried-forward parent transitive pins).
		if !granted && !inherited {
			return nil, fmt.Errorf("%w: version pin target is not in child scope", ErrNarrowingViolation)
		}
		// When the parent pinned this target (direct or transitive), the child pin must stay equal or strictly narrow major -> exact.
		if inherited {
			if !versionPinNarrows(parentPin, reqPin) {
				return nil, fmt.Errorf("%w: version pin widens parent pin", ErrNarrowingViolation)
			}
		}
		resolved[target] = reqPin
	}
	return resolved, nil
}

// narrowSubstituteBuckets enforces dimension (d): a child may only inherit or omit parent bucket bindings,
// never attach a foreign bucket or redirect an active service/webhook to a different bucket.
func narrowSubstituteBuckets(
	parent store.ExecutionToken,
	req SubstituteNarrowingRequest,
	childOps, childEvents []string,
) (*uuid.UUID, map[string]uuid.UUID, map[string]uuid.UUID, error) {
	parentServiceBuckets, err := NormalizeBucketMap(parent.ServiceBuckets)
	if err != nil {
		return nil, nil, nil, err
	}
	parentWebhookBuckets, err := NormalizeBucketMap(parent.WebhookBuckets)
	if err != nil {
		return nil, nil, nil, err
	}

	// Default bucket is inherited when omitted; when specified it must match the parent's exact default bucket.
	var childDefault *uuid.UUID
	if req.DefaultBucketID == nil {
		if parent.DefaultBucketID != nil {
			copied := *parent.DefaultBucketID
			childDefault = &copied
		}
	} else {
		// Reject nil UUID or any bucket ID that differs from the parent's default bucket.
		if *req.DefaultBucketID == uuid.Nil || parent.DefaultBucketID == nil || *req.DefaultBucketID != *parent.DefaultBucketID {
			return nil, nil, nil, fmt.Errorf("%w: default_bucket_id widens or alters parent bucket", ErrNarrowingViolation)
		}
		copied := *req.DefaultBucketID
		childDefault = &copied
	}

	childServiceBuckets, err := narrowBucketOverrides(
		parent.DefaultBucketID, parentServiceBuckets, req.ServiceBuckets,
		childDefault, collectOperationTargets(childOps), true,
	)
	if err != nil {
		return nil, nil, nil, err
	}

	// When a substitute has no events and omits webhook_buckets, drop webhook bucket references cleanly.
	inheritWebhooksWhenNil := len(childEvents) > 0
	childWebhookBuckets, err := narrowBucketOverrides(
		parent.DefaultBucketID, parentWebhookBuckets, req.WebhookBuckets,
		childDefault, collectEventServiceTargets(childEvents), inheritWebhooksWhenNil,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	return childDefault, childServiceBuckets, childWebhookBuckets, nil
}

// narrowBucketOverrides checks one bucket map (service_buckets or webhook_buckets) against parent bindings.
// It conservatively prevents silent bucket redirection via UUID-keyed aliases or transitive App capabilities.
func narrowBucketOverrides(
	parentDefault *uuid.UUID,
	parentMap map[string]uuid.UUID,
	requested map[string]uuid.UUID,
	childDefault *uuid.UUID,
	activeTargets map[string]struct{},
	inheritWhenNil bool,
) (map[string]uuid.UUID, error) {
	// Omitted maps either inherit parent bindings or collapse to empty when no grants use them.
	if requested == nil {
		// Drop unused webhook bucket references when the substitute holds zero event grants.
		if !inheritWhenNil {
			return map[string]uuid.UUID{}, nil
		}
		return cloneUUIDMap(parentMap), nil
	}
	normalizedReq, err := NormalizeBucketMap(requested)
	// Reject malformed map keys or nil UUIDs before evaluating parent subset rules.
	if err != nil {
		return nil, err
	}

	// Detect whether parentMap has UUID or slug overrides differing from parentDefault
	// so callers cannot alias a parent override under the opposite identifier form to redirect it to parentDefault.
	hasDistinctUUIDParent, hasDistinctSlugParent := detectDistinctParentOverrideKinds(parentDefault, parentMap)

	// Every explicitly requested target->bucket entry must match the parent's exact unambiguous bucket for that target.
	for target, reqBucketID := range normalizedReq {
		if parentBucketID, exists := parentMap[target]; exists {
			// Exact key overrides must match the parent's exact bucket UUID.
			if reqBucketID != parentBucketID {
				return nil, fmt.Errorf("%w: bucket binding does not match parent override", ErrNarrowingViolation)
			}
			continue
		}
		// Keys absent from parentMap may only pin to parentDefault when no cross-kind alias ambiguity exists.
		if parentDefault == nil || reqBucketID != *parentDefault {
			return nil, fmt.Errorf("%w: bucket binding is not authorized by parent", ErrNarrowingViolation)
		}
		// Reject mapping a slug to parentDefault while parentMap holds a distinct UUID override (could alias that UUID),
		// and reject mapping a UUID to parentDefault while parentMap holds a distinct slug override.
		if (!isUUIDString(target) && hasDistinctUUIDParent) || (isUUIDString(target) && hasDistinctSlugParent) {
			return nil, fmt.Errorf("%w: bucket binding could alias a distinct parent override", ErrNarrowingViolation)
		}
	}

	// Whenever childDefault is set and the child retains active capabilities in this dimension,
	// dropping any parent override whose bucket differs from childDefault could silently redirect a
	// UUID-aliased target or a service reached transitively by an App capability to childDefault.
	if childDefault != nil && len(activeTargets) > 0 {
		for target, parentBucketID := range parentMap {
			// Overrides explicitly retained in the child map preserve the parent's exact routing.
			if _, kept := normalizedReq[target]; kept {
				continue
			}
			// Dropping an override that differs from childDefault is rejected fail-closed.
			if *childDefault != parentBucketID {
				return nil, fmt.Errorf("%w: omitting parent bucket override may redirect target to default bucket", ErrNarrowingViolation)
			}
		}
	}
	return normalizedReq, nil
}

// detectDistinctParentOverrideKinds reports whether parentMap holds UUID-keyed or slug-keyed overrides
// whose bucket differs from parentDefault.
func detectDistinctParentOverrideKinds(parentDefault *uuid.UUID, parentMap map[string]uuid.UUID) (hasUUID, hasSlug bool) {
	for key, bucketID := range parentMap {
		// Overrides matching parentDefault cannot cause bucket redirection if aliased.
		if parentDefault != nil && bucketID == *parentDefault {
			continue
		}
		if isUUIDString(key) {
			hasUUID = true
		} else {
			hasSlug = true
		}
	}
	return hasUUID, hasSlug
}

// narrowSubstituteBindings enforces dimension (e): dynamic parents may stay dynamic or lock fixed;
// fixed parents must remain fixed with identical auth_connection_id and non-widening resource_id.
func narrowSubstituteBindings(
	parentMode store.ExecutionTokenBindingMode,
	parentBindings []store.ExecutionTokenBinding,
	reqMode store.ExecutionTokenBindingMode,
	reqBindings []store.ExecutionTokenBinding,
) (store.ExecutionTokenBindingMode, []store.ExecutionTokenBinding, error) {
	// Normalize omitted child binding_mode from parent mode and presence of explicit bindings.
	mode := reqMode
	if mode == "" {
		if parentMode == store.ExecutionTokenBindingFixed || len(reqBindings) > 0 {
			mode = store.ExecutionTokenBindingFixed
		} else {
			mode = store.ExecutionTokenBindingDynamic
		}
	}
	if !mode.Valid() {
		return "", nil, fmt.Errorf("%w: invalid binding_mode", ErrInvalidTokenPolicy)
	}

	// A fixed parent can never be widened back to dynamic end-user resolution.
	if parentMode == store.ExecutionTokenBindingFixed && mode == store.ExecutionTokenBindingDynamic {
		return "", nil, fmt.Errorf("%w: cannot widen fixed parent to dynamic binding mode", ErrNarrowingViolation)
	}

	// Dynamic child from dynamic parent carries zero bindings.
	if mode == store.ExecutionTokenBindingDynamic {
		if len(reqBindings) > 0 {
			return "", nil, fmt.Errorf("%w: dynamic binding mode cannot include fixed bindings", ErrInvalidTokenPolicy)
		}
		return store.ExecutionTokenBindingDynamic, nil, nil
	}

	// Fixed child: omitted bindings inherit parent's exact bindings when parent is already fixed
	// (including actor-locked minted JWT parents with zero OAuth bindings on API-key services).
	if reqBindings == nil {
		if parentMode == store.ExecutionTokenBindingFixed {
			return store.ExecutionTokenBindingFixed, cloneTokenBindings(parentBindings), nil
		}
		return "", nil, fmt.Errorf("%w: fixed binding mode requires at least one binding", ErrInvalidTokenPolicy)
	}
	// Explicitly empty binding lists are never valid in fixed mode.
	if len(reqBindings) == 0 {
		return "", nil, fmt.Errorf("%w: fixed binding mode requires at least one binding", ErrInvalidTokenPolicy)
	}

	return mergeAndVerifyFixedBindings(parentMode, parentBindings, reqBindings)
}

// mergeAndVerifyFixedBindings validates requested fixed bindings against parent bindings and
// preserves any parent fixed bindings not explicitly narrowed so none can be dropped.
// When parentMode is already fixed, no brand-new (service_id, auth_name) slot may be invented.
func mergeAndVerifyFixedBindings(
	parentMode store.ExecutionTokenBindingMode,
	parentBindings, reqBindings []store.ExecutionTokenBinding,
) (store.ExecutionTokenBindingMode, []store.ExecutionTokenBinding, error) {
	type bindingKey struct {
		serviceID uuid.UUID
		authName  string
	}
	parentByKey := make(map[bindingKey]store.ExecutionTokenBinding, len(parentBindings))
	for _, pb := range parentBindings {
		parentByKey[bindingKey{serviceID: pb.ServiceID, authName: pb.AuthName}] = pb
	}

	seen := make(map[bindingKey]struct{}, len(reqBindings))
	merged := make([]store.ExecutionTokenBinding, 0, len(reqBindings)+len(parentBindings))
	for _, b := range reqBindings {
		// Every requested binding requires valid non-nil service and connection identities.
		if b.ServiceID == uuid.Nil || b.AuthConnectionID == uuid.Nil || (b.ResourceID != nil && *b.ResourceID == uuid.Nil) {
			return "", nil, fmt.Errorf("%w: invalid fixed binding identity", ErrInvalidTokenPolicy)
		}
		key := bindingKey{serviceID: b.ServiceID, authName: b.AuthName}
		// Reject duplicate (service_id, auth_name) pairs in the substitute request.
		if _, dup := seen[key]; dup {
			return "", nil, fmt.Errorf("%w: duplicate fixed binding", ErrInvalidTokenPolicy)
		}
		seen[key] = struct{}{}

		pb, exists := parentByKey[key]
		// A fixed-mode parent defines a closed set of pinned (service_id, auth_name) slots;
		// children cannot introduce extra unbound service/auth bindings.
		if parentMode == store.ExecutionTokenBindingFixed && !exists {
			return "", nil, fmt.Errorf("%w: fixed parent cannot add unbound service/auth binding", ErrNarrowingViolation)
		}
		// Enforce strict immutability/narrowing whenever the parent already pinned this (service, auth_name).
		if exists {
			if b.AuthConnectionID != pb.AuthConnectionID {
				return "", nil, fmt.Errorf("%w: cannot switch fixed auth_connection_id", ErrNarrowingViolation)
			}
			// If parent pinned a specific resource_id, child cannot widen to nil or switch to another resource.
			if pb.ResourceID != nil {
				if b.ResourceID == nil || *b.ResourceID != *pb.ResourceID {
					return "", nil, fmt.Errorf("%w: cannot widen or switch fixed resource_id", ErrNarrowingViolation)
				}
			}
		}
		merged = append(merged, cloneTokenBinding(b))
	}

	// Carry forward any parent fixed bindings not repeated in the request so a child can never drop a parent lock.
	for _, pb := range parentBindings {
		key := bindingKey{serviceID: pb.ServiceID, authName: pb.AuthName}
		if _, covered := seen[key]; !covered {
			merged = append(merged, cloneTokenBinding(pb))
		}
	}
	return store.ExecutionTokenBindingFixed, merged, nil
}

// narrowSubstituteTransports enforces dimension (f): child transports must be a non-empty strict subset of parent.
func narrowSubstituteTransports(parentTransports, reqTransports []string) ([]string, error) {
	normParent, err := NormalizeAllowedTransports(parentTransports, false)
	if err != nil {
		return nil, err
	}
	// Inherit parent transports when omitted from the substitute request.
	if reqTransports == nil {
		return normParent, nil
	}
	normChild, err := NormalizeAllowedTransports(reqTransports, false)
	if err != nil {
		return nil, err
	}
	parentSet := make(map[string]struct{}, len(normParent))
	for _, t := range normParent {
		parentSet[t] = struct{}{}
	}
	// Reject any transport not already granted to the parent token.
	for _, t := range normChild {
		if _, ok := parentSet[t]; !ok {
			return nil, fmt.Errorf("%w: transport not authorized by parent", ErrNarrowingViolation)
		}
	}
	return normChild, nil
}

// narrowSubstituteLimits enforces dimension (g): expiry ceiling and positive non-widening RPM/concurrency caps.
func narrowSubstituteLimits(parent store.ExecutionToken, req SubstituteNarrowingRequest, now time.Time) (*time.Time, *int, *int, error) {
	// Reject ambiguous expiry specifications providing both expires_at and expires_in.
	if req.ExpiresAt != nil && req.ExpiresIn != nil {
		return nil, nil, nil, fmt.Errorf("%w: specify either expires_at or expires_in, not both", ErrInvalidTokenPolicy)
	}
	var reqExpiry *time.Time
	if req.ExpiresIn != nil {
		// Positive relative TTL is mandatory.
		if *req.ExpiresIn <= 0 {
			return nil, nil, nil, fmt.Errorf("%w: expires_in must be positive", ErrInvalidTokenPolicy)
		}
		t := now.Add(*req.ExpiresIn).UTC()
		reqExpiry = &t
	} else if req.ExpiresAt != nil {
		// Absolute expiry must be strictly in the future relative to issuance time.
		if !req.ExpiresAt.After(now) {
			return nil, nil, nil, fmt.Errorf("%w: expires_at must be in the future", ErrInvalidTokenPolicy)
		}
		t := req.ExpiresAt.UTC()
		reqExpiry = &t
	}

	// Compute the tightest expiry ceiling from parent.ExpiresAt and parent.MaxChildTTLSec.
	maxExpiry := parentExpiryCeiling(parent, now)
	var childExpiry *time.Time
	if reqExpiry == nil {
		childExpiry = maxExpiry
	} else {
		// Requested expiry cannot exceed either parent expiry or parent max_child_ttl_sec.
		if maxExpiry != nil && reqExpiry.After(*maxExpiry) {
			return nil, nil, nil, fmt.Errorf("%w: substitute expiry exceeds parent ceiling", ErrNarrowingViolation)
		}
		childExpiry = reqExpiry
	}

	childRPM, err := narrowOptionalCeiling(parent.RateLimitRPM, req.RateLimitRPM)
	if err != nil {
		return nil, nil, nil, err
	}
	childConcurrency, err := narrowOptionalCeiling(parent.ConcurrencyLimit, req.ConcurrencyLimit)
	if err != nil {
		return nil, nil, nil, err
	}
	return childExpiry, childRPM, childConcurrency, nil
}

// parentExpiryCeiling computes min(parent.ExpiresAt, now + parent.MaxChildTTLSec) when either is set.
func parentExpiryCeiling(parent store.ExecutionToken, now time.Time) *time.Time {
	var ceiling *time.Time
	// Start from parent's absolute expiry when bounded.
	if parent.ExpiresAt != nil {
		t := parent.ExpiresAt.UTC()
		ceiling = &t
	}
	// Apply parent's max_child_ttl_sec whenever it yields an earlier cutoff.
	if parent.MaxChildTTLSec != nil && *parent.MaxChildTTLSec > 0 {
		ttlCap := now.Add(time.Duration(*parent.MaxChildTTLSec) * time.Second).UTC()
		if ceiling == nil || ttlCap.Before(*ceiling) {
			ceiling = &ttlCap
		}
	}
	return ceiling
}

// narrowOptionalCeiling enforces child <= parent whenever both integer ceilings are specified.
func narrowOptionalCeiling(parentLimit, childLimit *int) (*int, error) {
	// Omitting a child limit delegates accounting cleanly to the parent's shared quota ceiling.
	if childLimit == nil {
		return nil, nil
	}
	// Zero or negative limits are structurally invalid.
	if *childLimit <= 0 {
		return nil, fmt.Errorf("%w: quota ceiling must be positive", ErrInvalidTokenPolicy)
	}
	// Reject any child limit exceeding the parent's own ceiling.
	if parentLimit != nil && *childLimit > *parentLimit {
		return nil, fmt.Errorf("%w: substitute quota ceiling exceeds parent ceiling", ErrNarrowingViolation)
	}
	copied := *childLimit
	return &copied, nil
}

// operationAuthorizedByParent returns true if parentOps grants op directly, via matching "<target>:*",
// or via a base-service "<service>:*" wildcard when op targets "<service>/mcp:*" or "<service>/a2a:*".
// Explicit parent entries and surface-specific wildcards ("<service>/mcp:*") can never widen to "<service>:*".
func operationAuthorizedByParent(parentOps []string, op string) bool {
	target, _, ok := strings.Cut(op, ":")
	// Malformed operations fail closed.
	if !ok {
		return false
	}
	baseTarget, _, hasSurface, valid := SplitOperationTarget(target)
	// Reject invalid operation targets fail-closed during narrowing evaluation.
	if !valid {
		return false
	}
	targetWild := target + ":*"
	baseWild := baseTarget + ":*"
	for _, p := range parentOps {
		// Exact match or same-target wildcard covers any matching explicit or wildcard child entry.
		if p == op || p == targetWild {
			return true
		}
		// A base-service wildcard ("<service>:*") covers narrowed surface entries ("<service>/mcp:*", "<service>/a2a:*").
		if hasSurface && p == baseWild {
			return true
		}
	}
	return false
}

// eventAuthorizedByParent returns true if parentEvents grants ev directly or via "<source>:*".
func eventAuthorizedByParent(parentEvents []string, ev string) bool {
	source, _, ok := strings.Cut(ev, ":")
	// Malformed events fail closed.
	if !ok {
		return false
	}
	sourceWild := source + ":*"
	for _, p := range parentEvents {
		// Exact match or matching source wildcard without allowing hook-scoped entries to widen to unqualified services.
		if p == ev || p == sourceWild {
			return true
		}
	}
	return false
}

// versionPinNarrows reports whether childPin is equal to or strictly narrower than parentPin.
func versionPinNarrows(parentPin, childPin string) bool {
	// Identical pins always preserve monotonicity.
	if parentPin == childPin {
		return true
	}
	parentMajor, parentExact := parseVersionPin(parentPin)
	childMajor, childExact := parseVersionPin(childPin)
	// Exact parent pins cannot be loosened to a major pin or switched to another exact version.
	if parentExact {
		return false
	}
	// A major parent pin can only be narrowed to an exact pin sharing the same major version.
	return childExact && childMajor == parentMajor
}

// isValidVersionPin validates major ("1") or exact semver ("1.0.0", optional "-prerelease").
func isValidVersionPin(pin string) bool {
	// Reject empty or whitespace-bearing version pins.
	if pin == "" || strings.ContainsAny(pin, " \t\r\n") {
		return false
	}
	// Major-only pin check (e.g., "1", "2").
	if isCanonicalUint(pin) {
		return true
	}
	// Exact semver pin check: major.minor.patch with optional -prerelease.
	core, prerelease, hasPre := strings.Cut(pin, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 || !isCanonicalUint(parts[0]) || !isCanonicalUint(parts[1]) || !isCanonicalUint(parts[2]) {
		return false
	}
	// Reject empty or malformed prerelease suffixes when '-' is present.
	if hasPre {
		if prerelease == "" {
			return false
		}
		for i := 0; i < len(prerelease); i++ {
			c := prerelease[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-') {
				return false
			}
		}
	}
	return true
}

// parseVersionPin extracts the major version string and reports whether the pin is exact semver.
func parseVersionPin(pin string) (major string, isExact bool) {
	dot := strings.IndexByte(pin, '.')
	// Absence of '.' means this is a major-only pin.
	if dot < 0 {
		return pin, false
	}
	return pin[:dot], true
}

// isCanonicalUint validates a non-negative base-10 integer with no leading zeros on multi-digit values.
func isCanonicalUint(s string) bool {
	if len(s) == 0 || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isValidPlainCatalogTarget validates lowercase plain service, app, or webhook slugs (no '@' or '/').
func isValidPlainCatalogTarget(s string) bool {
	// Bound length and reject path-traversal or consecutive-hyphen sequences upfront.
	if len(s) == 0 || len(s) > 128 || strings.Contains(s, "..") || strings.Contains(s, "--") {
		return false
	}
	// Targets must start with an ASCII lowercase letter or digit so wildcards and punctuation are rejected.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= '0' && s[0] <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		// Allow only lowercase alphanumerics plus '-', '_', and '.' inside plain catalog targets.
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// IsValidCatalogTarget validates lowercase plain or provider-scoped (`@<provider>/<slug>`) catalog targets.
func IsValidCatalogTarget(s string) bool {
	return isValidCatalogTarget(s)
}

// isValidCatalogTarget validates lowercase plain or provider-scoped (`@<provider>/<slug>`) catalog targets.
func isValidCatalogTarget(s string) bool {
	// Bound total target length and reject traversal or double-hyphen sequences fail-closed.
	if len(s) == 0 || len(s) > 128 || strings.Contains(s, "..") || strings.Contains(s, "--") {
		return false
	}
	// Scoped provider targets must conform strictly to `@<provider>/<slug>` without version suffixes or extra slashes.
	if strings.HasPrefix(s, "@") {
		return scopedCatalogTargetPattern.MatchString(s)
	}
	return isValidPlainCatalogTarget(s)
}

// IsValidCatalogActivity validates operation, function, or event names on the right of ':'.
func IsValidCatalogActivity(s string) bool {
	return isValidCatalogActivity(s)
}

// isValidCatalogActivity validates operation, function, or event names on the right of ':'
// while rejecting path-traversal sequences, empty slash segments, and leading/trailing slashes fail-closed.
func isValidCatalogActivity(s string) bool {
	// Enforce length bounds and reject dot-traversal or consecutive-slash sequences before regex matching.
	if len(s) == 0 || len(s) > 128 || strings.Contains(s, "..") || strings.Contains(s, "//") {
		return false
	}
	return catalogActivityPattern.MatchString(s)
}

// isUUIDString reports whether s parses as a non-nil UUID string.
func isUUIDString(s string) bool {
	parsed, err := uuid.Parse(s)
	return err == nil && parsed != uuid.Nil
}

// effectiveBucketForTarget resolves the bucket bound to target via map override or default fallback.
func effectiveBucketForTarget(defaultBucket *uuid.UUID, overrides map[string]uuid.UUID, target string) (uuid.UUID, bool) {
	if bkt, ok := overrides[target]; ok && bkt != uuid.Nil {
		return bkt, true
	}
	if defaultBucket != nil && *defaultBucket != uuid.Nil {
		return *defaultBucket, true
	}
	return uuid.Nil, false
}

// collectCatalogTargets extracts all unique service/app target keys referenced across ops and events.
func collectCatalogTargets(ops, events []string) map[string]struct{} {
	targets := collectOperationTargets(ops)
	for svc := range collectEventServiceTargets(events) {
		targets[svc] = struct{}{}
	}
	return targets
}

// collectOperationTargets extracts base service/app target slugs from normalized "<target>[/<surface>]:<activity>" entries.
func collectOperationTargets(ops []string) map[string]struct{} {
	targets := make(map[string]struct{}, len(ops))
	for _, op := range ops {
		// Retain only syntactically valid base service or app targets so version_pins and service_buckets stay keyed on base targets.
		if baseTarget, ok := BaseTargetFromOperation(op); ok {
			targets[baseTarget] = struct{}{}
		}
	}
	return targets
}

// collectEventServiceTargets extracts service slugs from normalized `<svc>:<ev>`, `<svc>/<hook>:<ev>`,
// `@<provider>/<slug>:<ev>`, or `@<provider>/<slug>/<hook>:<ev>` entries.
func collectEventServiceTargets(events []string) map[string]struct{} {
	targets := make(map[string]struct{}, len(events))
	for _, ev := range events {
		// Split on ':' and extract the full service target without truncating scoped `@<provider>/<slug>` prefixes.
		if source, _, ok := strings.Cut(ev, ":"); ok && source != "" {
			// Retain only syntactically valid service targets.
			if svc, _, _, valid := SplitEventSource(source); valid {
				targets[svc] = struct{}{}
			}
		}
	}
	return targets
}

// sortedKeys converts a string set into a deterministic ascending slice.
func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// cloneUUIDMap returns a defensive copy of a string-to-UUID map.
func cloneUUIDMap(src map[string]uuid.UUID) map[string]uuid.UUID {
	out := make(map[string]uuid.UUID, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// cloneTokenBindings returns a deep copy of a fixed-binding slice.
func cloneTokenBindings(src []store.ExecutionTokenBinding) []store.ExecutionTokenBinding {
	if src == nil {
		return nil
	}
	out := make([]store.ExecutionTokenBinding, len(src))
	for i, b := range src {
		out[i] = cloneTokenBinding(b)
	}
	return out
}

// cloneTokenBinding deep-copies one fixed binding including its optional ResourceID pointer.
func cloneTokenBinding(b store.ExecutionTokenBinding) store.ExecutionTokenBinding {
	if b.ResourceID != nil {
		copied := *b.ResourceID
		b.ResourceID = &copied
	}
	return b
}
