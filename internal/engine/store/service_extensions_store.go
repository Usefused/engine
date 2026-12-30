package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/retrypolicy"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	// minPublishedServiceTimeoutMs matches fused_published_services CHECK constraint bounds.
	minPublishedServiceTimeoutMs = 1
	// maxPublishedServiceTimeoutMs mirrors retrypolicy and execution policy timeout ceilings (24h).
	maxPublishedServiceTimeoutMs = 86_400_000
	// publishedServiceColumns keeps SELECT/RETURNING projections aligned with scanPublishedService.
	publishedServiceColumns = `service_ref, version, owner_team_id, owner_subject_id,
		parent_service_id, parent_service_version_id, default_headers, dynamic_headers, auth_policy,
		retry_config, timeout_ms, cache_policy, operation_policies, hook_bundle,
		source_hash, created_at`
)

var (
	// ErrPublishedServiceNotFound indicates no published extension matched the requested ref/version or parent.
	ErrPublishedServiceNotFound = errors.New("published service not found")
	// ErrPublishedServiceConflict indicates an attempt to overwrite an immutable (service_ref, version) with different source content or owner.
	ErrPublishedServiceConflict = errors.New("published service version already exists with a different source hash")
	// ErrInvalidPublishedService indicates malformed ref, version, principal, parent ID, header, retry, cache, or timeout fields.
	ErrInvalidPublishedService = errors.New("invalid published service")
	// ErrPublishedServiceOwnerMismatch indicates owner_team_id disagrees with the parent workspace service's locked owner_team_id.
	ErrPublishedServiceOwnerMismatch = errors.New("published service owner team does not match parent workspace service owner team")

	// semverCorePattern parses strict major.minor.patch versions (with optional leading "v" and prerelease/build tags).
	semverCorePattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
)

// PublishedServiceSourceFile stores one validated UTF-8 source module belonging to a published service(...) package.
type PublishedServiceSourceFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// PublishedServiceHookDecl summarizes one lifecycle hook metadata entry attached to a published service.
type PublishedServiceHookDecl struct {
	Phase      string   `json:"phase"`
	Operations []string `json:"operations,omitempty"`
}

// PublishedServiceHookBundle persists immutable optional hook metadata for a published service extension.
type PublishedServiceHookBundle struct {
	EntryPath        string                       `json:"entry_path"`
	ParentServiceRef string                       `json:"parent_service_ref,omitempty"`
	RootLine         int                          `json:"root_line,omitempty"`
	RootColumn       int                          `json:"root_column,omitempty"`
	Files            []PublishedServiceSourceFile `json:"files,omitempty"`
	Declarations     []PublishedServiceHookDecl   `json:"declarations"`
}

// PublishedService stores an immutable versioned service policy extension
// anchored to a parent service version and owned by either an active team or subject.
type PublishedService struct {
	ServiceRef             string                      `json:"service_ref"`
	Version                string                      `json:"version"`
	OwnerTeamID            *uuid.UUID                  `json:"owner_team_id,omitempty"`
	OwnerSubjectID         *uuid.UUID                  `json:"owner_subject_id,omitempty"`
	ParentServiceID        uuid.UUID                   `json:"parent_service_id"`
	ParentServiceVersionID uuid.UUID                   `json:"parent_service_version_id"`
	DefaultHeaders         map[string]string           `json:"default_headers,omitempty"`
	DynamicHeaders         map[string]string           `json:"dynamic_headers,omitempty"`
	AuthPolicy             map[string]any              `json:"auth_policy,omitempty"`
	RetryConfig            *retrypolicy.Config         `json:"retry_config,omitempty"`
	TimeoutMs              *int                        `json:"timeout_ms,omitempty"`
	CachePolicy            map[string]any              `json:"cache_policy,omitempty"`
	OperationPolicies      map[string]map[string]any   `json:"operation_policies,omitempty"`
	HookBundle             *PublishedServiceHookBundle `json:"hook_bundle,omitempty"`
	SourceHash             string                      `json:"source_hash"`
	CreatedAt              time.Time                   `json:"created_at"`
}

// MatchesIdempotent reports whether two published service records share identical source content and owning principal.
func (p PublishedService) MatchesIdempotent(other PublishedService) bool {
	// Idempotent retries require both identical source digests and identical owning principal.
	return p.SourceHash == other.SourceHash &&
		equalOptionalUUIDPtr(p.OwnerTeamID, other.OwnerTeamID) &&
		equalOptionalUUIDPtr(p.OwnerSubjectID, other.OwnerSubjectID)
}

// ServiceExtensionStore persists and resolves immutable published service policy extensions.
type ServiceExtensionStore interface {
	PublishService(ctx context.Context, svc PublishedService) (*PublishedService, error)
	GetPublishedService(ctx context.Context, serviceRef, version string) (*PublishedService, error)
	ListPublishedServices(ctx context.Context, serviceRef string) ([]PublishedService, error)
	ResolveLatestCompatiblePublishedService(ctx context.Context, serviceRef, constraint string) (*PublishedService, error)
	ResolvePublishedServiceForParent(ctx context.Context, parentServiceID, parentServiceVersionID uuid.UUID, serviceSlug string) (*PublishedService, error)
}

type parsedSemver struct {
	major int
	minor int
	patch int
	pre   string
}

// parseSemver extracts numeric major/minor/patch components for deterministic compatibility matching.
func parseSemver(raw string) (parsedSemver, bool) {
	trimmed := strings.TrimSpace(raw)
	match := semverCorePattern.FindStringSubmatch(trimmed)
	// Reject non-SemVer strings so ordering and major-compatibility checks remain unambiguous.
	if match == nil {
		return parsedSemver{}, false
	}
	major, err1 := strconv.Atoi(match[1])
	minor, err2 := strconv.Atoi(match[2])
	patch, err3 := strconv.Atoi(match[3])
	// Guard integer overflow on pathologically long version components.
	if err1 != nil || err2 != nil || err3 != nil {
		return parsedSemver{}, false
	}
	pre := ""
	// Extract optional prerelease suffix so stable releases rank above prereleases of the same core.
	if idx := strings.IndexByte(trimmed, '-'); idx >= 0 {
		prePart := trimmed[idx+1:]
		// Strip build metadata before comparing prerelease tokens.
		if plus := strings.IndexByte(prePart, '+'); plus >= 0 {
			prePart = prePart[:plus]
		}
		pre = prePart
	}
	return parsedSemver{major: major, minor: minor, patch: patch, pre: pre}, true
}

// compareSemver returns >0 when a is newer than b, <0 when older, and 0 when equal in core/prerelease precedence.
func compareSemver(a, b parsedSemver) int {
	// Compare major version first because major changes denote breaking contracts.
	if a.major != b.major {
		return a.major - b.major
	}
	// Compare minor version next within the same major line.
	if a.minor != b.minor {
		return a.minor - b.minor
	}
	// Compare patch level before inspecting prerelease tags.
	if a.patch != b.patch {
		return a.patch - b.patch
	}
	// A stable release outranks any prerelease of the same major.minor.patch tuple.
	if a.pre == "" && b.pre != "" {
		return 1
	}
	// Any prerelease ranks below the matching stable release.
	if a.pre != "" && b.pre == "" {
		return -1
	}
	return strings.Compare(a.pre, b.pre)
}

// extractPublishedInt decodes bounded integer numbers from JSON-decoded policy maps.
func extractPublishedInt(raw any) (int, bool) {
	// Dispatch by Go numeric type produced by direct structs or encoding/json decoding.
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		// Reject NaN, Infinity, or fractional numbers so durations and retry counts stay exact integers.
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	case json.Number:
		parsed, err := v.Int64()
		// Reject non-integer JSON number tokens fail-closed.
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	default:
		return 0, false
	}
}

// validatePublishedStringList enforces a non-empty-string slice in JSON-decoded policy maps.
func validatePublishedStringList(raw any, label string) error {
	// Omitted list fields default to empty safely.
	if raw == nil {
		return nil
	}
	// Accept typed []string from direct Go callers alongside []any from JSON decoding.
	switch list := raw.(type) {
	case []string:
		for _, item := range list {
			// Reject blank entries so cache key selectors and clearedBy refs remain unambiguous.
			if strings.TrimSpace(item) == "" {
				return fmt.Errorf("%w: %s entries must be non-empty strings", ErrInvalidPublishedService, label)
			}
		}
		return nil
	case []any:
		for _, item := range list {
			str, ok := item.(string)
			// Reject non-string or blank array entries fail-closed.
			if !ok || strings.TrimSpace(str) == "" {
				return fmt.Errorf("%w: %s entries must be non-empty strings", ErrInvalidPublishedService, label)
			}
		}
		return nil
	default:
		return fmt.Errorf("%w: %s must be an array of strings", ErrInvalidPublishedService, label)
	}
}

// validatePublishedCachePolicyMap validates canonical cache policy fields (ttlMs, staleMs, scope, key, clearedBy).
func validatePublishedCachePolicyMap(raw map[string]any, label string) error {
	// Require positive bounded ttlMs matching the 24h cache ceiling.
	ttlMs, ok := extractPublishedInt(raw["ttlMs"])
	if !ok || ttlMs < minPublishedServiceTimeoutMs || ttlMs > maxPublishedServiceTimeoutMs {
		return fmt.Errorf("%w: %s.ttlMs must be an integer between %d and %d", ErrInvalidPublishedService, label, minPublishedServiceTimeoutMs, maxPublishedServiceTimeoutMs)
	}
	// Validate optional staleMs window against the same bounded ceiling when supplied.
	if rawStale, exists := raw["staleMs"]; exists && rawStale != nil {
		staleMs, okStale := extractPublishedInt(rawStale)
		if !okStale || staleMs < 0 || staleMs > maxPublishedServiceTimeoutMs {
			return fmt.Errorf("%w: %s.staleMs must be an integer between 0 and %d", ErrInvalidPublishedService, label, maxPublishedServiceTimeoutMs)
		}
	}
	// Restrict optional scope to the closed cache isolation vocabulary.
	if rawScope, exists := raw["scope"]; exists && rawScope != nil {
		scope, okScope := rawScope.(string)
		if !okScope || (scope != "" && scope != "global" && scope != "user" && scope != "tenant") {
			return fmt.Errorf("%w: %s.scope must be global, user, or tenant", ErrInvalidPublishedService, label)
		}
	}
	// Validate optional cache key subset and clearedBy invalidation edge lists.
	if err := validatePublishedStringList(raw["key"], label+".key"); err != nil {
		return err
	}
	return validatePublishedStringList(raw["clearedBy"], label+".clearedBy")
}

// validatePublishedOperationPolicy validates one per-operation policy override map.
func validatePublishedOperationPolicy(opName string, pol map[string]any) error {
	// Require concrete trimmed operation identifiers and non-empty policy objects.
	if strings.TrimSpace(opName) == "" || len(pol) == 0 {
		return fmt.Errorf("%w: operation_policies entries require non-empty operation names and policy objects", ErrInvalidPublishedService)
	}
	// Validate embedded per-operation cache policy when present.
	if rawCache, exists := pol["cache"]; exists && rawCache != nil {
		cacheMap, ok := rawCache.(map[string]any)
		// Reject malformed non-object cache fields fail-closed.
		if !ok {
			return fmt.Errorf("%w: operation_policies[%q].cache must be an object", ErrInvalidPublishedService, opName)
		}
		if err := validatePublishedCachePolicyMap(cacheMap, fmt.Sprintf("operation_policies[%q].cache", opName)); err != nil {
			return err
		}
	}
	// Validate embedded per-operation timeoutMs bounds when present.
	if rawTimeout, exists := pol["timeoutMs"]; exists && rawTimeout != nil {
		ms, ok := extractPublishedInt(rawTimeout)
		if !ok || ms < minPublishedServiceTimeoutMs || ms > maxPublishedServiceTimeoutMs {
			return fmt.Errorf("%w: operation_policies[%q].timeoutMs must be between %d and %d", ErrInvalidPublishedService, opName, minPublishedServiceTimeoutMs, maxPublishedServiceTimeoutMs)
		}
	}
	// Validate embedded shorthand retry attempts when present.
	if rawRetry, exists := pol["retry"]; exists && rawRetry != nil {
		retryMap, ok := rawRetry.(map[string]any)
		if !ok {
			return fmt.Errorf("%w: operation_policies[%q].retry must be an object", ErrInvalidPublishedService, opName)
		}
		attempts, okAttempts := extractPublishedInt(retryMap["attempts"])
		if !okAttempts || attempts < 0 || attempts >= retrypolicy.MaxV3Attempts {
			return fmt.Errorf("%w: operation_policies[%q].retry.attempts must be between 0 and %d", ErrInvalidPublishedService, opName, retrypolicy.MaxV3Attempts-1)
		}
	}
	// Validate embedded explicit retrypolicy v3 config when present.
	if rawRetryCfg, exists := pol["retryConfig"]; exists && rawRetryCfg != nil {
		encoded, err := json.Marshal(rawRetryCfg)
		if err != nil {
			return fmt.Errorf("%w: operation_policies[%q].retryConfig is invalid", ErrInvalidPublishedService, opName)
		}
		var cfg retrypolicy.Config
		if err := json.Unmarshal(encoded, &cfg); err != nil {
			return fmt.Errorf("%w: operation_policies[%q].retryConfig: %v", ErrInvalidPublishedService, opName, err)
		}
	}
	// Validate optional per-operation defaultHeaders against protected-header and CRLF rules.
	if rawHeaders, exists := pol["defaultHeaders"]; exists && rawHeaders != nil {
		if err := validatePublishedHeaderMap(rawHeaders, fmt.Sprintf("operation_policies[%q].defaultHeaders", opName)); err != nil {
			return err
		}
	}
	return nil
}

// validatePublishedHeaderMap validates a map[string]string or JSON map[string]any static header
// map fail-closed, rejecting case-insensitive duplicate keys, auth-smuggling names, templates, and secrets.
func validatePublishedHeaderMap(raw any, label string) error {
	// Support both typed map[string]string and JSON-decoded map[string]any header maps.
	switch headers := raw.(type) {
	case map[string]string:
		return ValidatePublishedStaticHeaders(headers, label)
	case map[string]any:
		keys := make([]string, 0, len(headers))
		for key := range headers {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		seen := make(map[string]string, len(keys))
		for _, key := range keys {
			value, ok := headers[key].(string)
			// Reject non-string header values before checking duplicates or static header safety.
			if !ok {
				return fmt.Errorf("%w: %s header %q must be a string", ErrInvalidPublishedService, label, key)
			}
			lower := strings.ToLower(strings.TrimSpace(key))
			// Reject case-insensitive duplicate header keys within the same per-operation map.
			if prev, dup := seen[lower]; dup {
				return fmt.Errorf("%w: %s contains duplicate header %q (conflicts with %q)", ErrInvalidPublishedService, label, key, prev)
			}
			seen[lower] = key
			// Enforce protected/smuggling header blocks, placeholder bans, and inline secret detection.
			if err := ValidatePublishedStaticHeader(key, value); err != nil {
				return fmt.Errorf("%w: invalid %s header %q: %v", ErrInvalidPublishedService, label, key, err)
			}
		}
		return nil
	default:
		return fmt.Errorf("%w: %s must be a header map", ErrInvalidPublishedService, label)
	}
}

// ValidatePublishedService enforces principal XOR, parent identity, header safety, retry bounds, cache rules, and timeout limits.
func ValidatePublishedService(svc *PublishedService) error {
	// Require canonical non-empty identity fields and valid SemVer version tags.
	if svc == nil || strings.TrimSpace(svc.ServiceRef) == "" || len(strings.TrimSpace(svc.ServiceRef)) > 256 {
		return fmt.Errorf("%w: service_ref must be a non-empty string up to 256 bytes", ErrInvalidPublishedService)
	}
	svc.ServiceRef = strings.TrimSpace(svc.ServiceRef)
	svc.Version = strings.TrimSpace(svc.Version)
	// Reject non-SemVer versions so major compatibility resolution remains deterministic.
	if _, ok := parseSemver(svc.Version); !ok {
		return fmt.Errorf("%w: version must be valid SemVer", ErrInvalidPublishedService)
	}
	// Match the DB principal XOR check so every published service has exactly one owner.
	if (svc.OwnerTeamID != nil) == (svc.OwnerSubjectID != nil) {
		return fmt.Errorf("%w: exactly one of owner_team_id or owner_subject_id is required", ErrInvalidPublishedService)
	}
	// Reject nil UUID values inside non-nil owner pointers before hitting foreign-key constraints.
	if (svc.OwnerTeamID != nil && *svc.OwnerTeamID == uuid.Nil) || (svc.OwnerSubjectID != nil && *svc.OwnerSubjectID == uuid.Nil) {
		return fmt.Errorf("%w: owner UUID must not be nil", ErrInvalidPublishedService)
	}
	// Parent service identity anchors inherited contracts and runtime lookup.
	if svc.ParentServiceID == uuid.Nil || svc.ParentServiceVersionID == uuid.Nil {
		return fmt.Errorf("%w: parent_service_id and parent_service_version_id are required", ErrInvalidPublishedService)
	}
	// Require source hash to detect immutable version overwrites.
	if strings.TrimSpace(svc.SourceHash) == "" {
		return fmt.Errorf("%w: source_hash is required", ErrInvalidPublishedService)
	}
	svc.SourceHash = strings.TrimSpace(svc.SourceHash)
	// Validate default headers for duplicates, smuggling names, placeholders, and inline secrets before canonical merge.
	if len(svc.DefaultHeaders) > 0 {
		// Reject invalid or duplicate static headers fail-closed before MergeDefaultHeaders collapses casing.
		if err := ValidatePublishedStaticHeaders(svc.DefaultHeaders, "default_headers"); err != nil {
			return err
		}
		svc.DefaultHeaders = models.MergeDefaultHeaders(nil, svc.DefaultHeaders)
	}
	// Validate dynamic headers for duplicates, smuggling names, closed template allowlist, and non-template secrets.
	if len(svc.DynamicHeaders) > 0 {
		// Reject disallowed templates, smuggling names, or secret literals before canonical merge.
		if err := ValidatePublishedDynamicHeaders(svc.DynamicHeaders, "dynamic_headers"); err != nil {
			return err
		}
		svc.DynamicHeaders = models.MergeDefaultHeaders(nil, svc.DynamicHeaders)
	}
	// Validate retry policy through the canonical retrypolicy v3 validator.
	if svc.RetryConfig != nil {
		if err := retrypolicy.Validate(svc.RetryConfig); err != nil {
			return fmt.Errorf("%w: invalid retry_config: %v", ErrInvalidPublishedService, err)
		}
	}
	// Enforce timeout bounds matching the database CHECK constraint.
	if svc.TimeoutMs != nil && (*svc.TimeoutMs < minPublishedServiceTimeoutMs || *svc.TimeoutMs > maxPublishedServiceTimeoutMs) {
		return fmt.Errorf("%w: timeout_ms must be between %d and %d", ErrInvalidPublishedService, minPublishedServiceTimeoutMs, maxPublishedServiceTimeoutMs)
	}
	// Validate optional service-level cache_policy structure and duration/scope bounds.
	if len(svc.CachePolicy) > 0 {
		if err := validatePublishedCachePolicyMap(svc.CachePolicy, "cache_policy"); err != nil {
			return err
		}
	}
	// Validate optional per-operation policy entries so malformed policy overrides never persist.
	for opName, pol := range svc.OperationPolicies {
		if err := validatePublishedOperationPolicy(opName, pol); err != nil {
			return err
		}
	}
	// Validate optional lifecycle hook bundles against the closed phase set and unique phase invariant.
	if svc.HookBundle != nil {
		if err := validatePublishedServiceHookBundle(svc.HookBundle); err != nil {
			return err
		}
	}
	return nil
}

// validatePublishedServiceHookBundle enforces closed lifecycle phases, unique phase bindings, and non-empty entry metadata.
func validatePublishedServiceHookBundle(bundle *PublishedServiceHookBundle) error {
	// Require at least one lifecycle hook declaration whenever a hook bundle is attached.
	if bundle == nil || len(bundle.Declarations) == 0 {
		return fmt.Errorf("%w: hook_bundle requires at least one lifecycle declaration", ErrInvalidPublishedService)
	}
	// Require a non-empty entry path when source files accompany the hook bundle.
	if len(bundle.Files) > 0 && strings.TrimSpace(bundle.EntryPath) == "" {
		return fmt.Errorf("%w: hook_bundle entry_path is required when files are present", ErrInvalidPublishedService)
	}
	seenPhases := make(map[string]struct{}, len(bundle.Declarations))
	for _, decl := range bundle.Declarations {
		// Restrict published hook declarations to the three Engine-managed service lifecycle phases.
		switch decl.Phase {
		case "connect", "webhook_register", "webhook_remove":
		default:
			return fmt.Errorf("%w: unsupported lifecycle hook phase %q", ErrInvalidPublishedService, decl.Phase)
		}
		// Reject duplicate hooks for the same phase on one published service extension.
		if _, dup := seenPhases[decl.Phase]; dup {
			return fmt.Errorf("%w: duplicate lifecycle hook phase %q", ErrInvalidPublishedService, decl.Phase)
		}
		seenPhases[decl.Phase] = struct{}{}
	}
	for _, f := range bundle.Files {
		// Reject blank module paths inside persisted hook bundles.
		if strings.TrimSpace(f.Path) == "" {
			return fmt.Errorf("%w: hook_bundle file path must not be empty", ErrInvalidPublishedService)
		}
	}
	return nil
}

// decodeOptionalPublishedJSON unmarshals non-empty, non-null JSONB column bytes into target.
func decodeOptionalPublishedJSON(raw []byte, label string, target any) error {
	// Leave optional struct fields unset when the stored JSONB column is SQL NULL or JSON null.
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	// Wrap decode failures with column context for operator diagnostics.
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("decode published service %s: %w", label, err)
	}
	return nil
}

// encodeOptionalPublishedJSON serializes present optional maps/structs to JSONB while mapping empty values to SQL NULL.
func encodeOptionalPublishedJSON(present bool, value any) ([]byte, error) {
	// Persist SQL NULL rather than empty "{}" objects when an optional policy or bundle is unset.
	if !present {
		return nil, nil
	}
	return json.Marshal(value)
}

// scanPublishedService decodes one row from fused_published_services into a typed PublishedService.
func scanPublishedService(row pgx.Row) (*PublishedService, error) {
	var svc PublishedService
	var rawHeaders, rawDynamicHeaders, rawAuthPolicy, rawRetry, rawCachePolicy, rawOpPolicies, rawHookBundle []byte
	err := row.Scan(
		&svc.ServiceRef,
		&svc.Version,
		&svc.OwnerTeamID,
		&svc.OwnerSubjectID,
		&svc.ParentServiceID,
		&svc.ParentServiceVersionID,
		&rawHeaders,
		&rawDynamicHeaders,
		&rawAuthPolicy,
		&rawRetry,
		&svc.TimeoutMs,
		&rawCachePolicy,
		&rawOpPolicies,
		&rawHookBundle,
		&svc.SourceHash,
		&svc.CreatedAt,
	)
	// Map missing rows to the typed store sentinel for consistent HTTP/GraphQL translation.
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPublishedServiceNotFound
		}
		return nil, err
	}
	// Decode each optional JSONB policy/hook column when populated.
	if err := decodeOptionalPublishedJSON(rawHeaders, "default_headers", &svc.DefaultHeaders); err != nil {
		return nil, err
	}
	if err := decodeOptionalPublishedJSON(rawDynamicHeaders, "dynamic_headers", &svc.DynamicHeaders); err != nil {
		return nil, err
	}
	if err := decodeOptionalPublishedJSON(rawAuthPolicy, "auth_policy", &svc.AuthPolicy); err != nil {
		return nil, err
	}
	// Decode optional retry policy into a heap-allocated config pointer when present.
	if len(rawRetry) > 0 && string(rawRetry) != "null" {
		var cfg retrypolicy.Config
		if err := decodeOptionalPublishedJSON(rawRetry, "retry_config", &cfg); err != nil {
			return nil, err
		}
		svc.RetryConfig = &cfg
	}
	if err := decodeOptionalPublishedJSON(rawCachePolicy, "cache_policy", &svc.CachePolicy); err != nil {
		return nil, err
	}
	if err := decodeOptionalPublishedJSON(rawOpPolicies, "operation_policies", &svc.OperationPolicies); err != nil {
		return nil, err
	}
	// Decode optional lifecycle hook bundle into a struct pointer when present.
	if len(rawHookBundle) > 0 && string(rawHookBundle) != "null" {
		var bundle PublishedServiceHookBundle
		if err := decodeOptionalPublishedJSON(rawHookBundle, "hook_bundle", &bundle); err != nil {
			return nil, err
		}
		svc.HookBundle = &bundle
	}
	return &svc, nil
}

// lockPublishedServiceOwnershipTx serializes team ownership against concurrent ArchiveTeam
// and enforces alignment with any parent fused_workspace_services.owner_team_id lock.
func lockPublishedServiceOwnershipTx(ctx context.Context, tx pgx.Tx, svc PublishedService) error {
	// Lock the owning team FOR UPDATE so ArchiveTeam cannot archive this team concurrently under READ COMMITTED.
	if svc.OwnerTeamID != nil {
		var status TeamStatus
		err := tx.QueryRow(ctx, `SELECT status FROM fused_teams WHERE id = $1 FOR UPDATE`, *svc.OwnerTeamID).Scan(&status)
		// Map missing teams cleanly so foreign key violations stay opaque.
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTeamNotFound
		}
		// Surface unexpected database lock failures fail-closed.
		if err != nil {
			return fmt.Errorf("lock published service owner team: %w", err)
		}
		// Archived teams must never acquire new published service ownership.
		if status == TeamStatusArchived {
			return ErrTeamArchived
		}
	}
	var parentOwnerTeamID *uuid.UUID
	// Lock any matching parent workspace service FOR SHARE so team ownership cannot drift during publish.
	err := tx.QueryRow(ctx, `
		SELECT owner_team_id
		FROM fused_workspace_services
		WHERE service_id = $1
		FOR SHARE
	`, svc.ParentServiceID).Scan(&parentOwnerTeamID)
	// Missing parent workspace rows (for example standalone store tests) impose no workspace owner lock.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	// Surface unexpected lock errors fail-closed rather than bypassing team ownership checks.
	if err != nil {
		return fmt.Errorf("verify parent workspace service owner team: %w", err)
	}
	// When the parent workspace service is locked to a team, published runtime policies for that service must share that owner team.
	if parentOwnerTeamID != nil && (svc.OwnerTeamID == nil || *svc.OwnerTeamID != *parentOwnerTeamID) {
		return ErrPublishedServiceOwnerMismatch
	}
	return nil
}

// PublishService inserts an immutable (service_ref, version) row or returns the existing row
// when an identical source_hash and owner principal are retried idempotently.
func (s *postgresStore) PublishService(ctx context.Context, svc PublishedService) (*PublishedService, error) {
	// Validate identity, principal XOR, headers, policies, hooks, and timeout bounds before SQL.
	if err := ValidatePublishedService(&svc); err != nil {
		return nil, err
	}
	headersJSON, err := encodeOptionalPublishedJSON(len(svc.DefaultHeaders) > 0, svc.DefaultHeaders)
	if err != nil {
		return nil, err
	}
	dynamicHeadersJSON, err := encodeOptionalPublishedJSON(len(svc.DynamicHeaders) > 0, svc.DynamicHeaders)
	if err != nil {
		return nil, err
	}
	authPolicyJSON, err := encodeOptionalPublishedJSON(len(svc.AuthPolicy) > 0, svc.AuthPolicy)
	if err != nil {
		return nil, err
	}
	retryJSON, err := encodeOptionalPublishedJSON(svc.RetryConfig != nil, svc.RetryConfig)
	if err != nil {
		return nil, err
	}
	cachePolicyJSON, err := encodeOptionalPublishedJSON(len(svc.CachePolicy) > 0, svc.CachePolicy)
	if err != nil {
		return nil, err
	}
	opPoliciesJSON, err := encodeOptionalPublishedJSON(len(svc.OperationPolicies) > 0, svc.OperationPolicies)
	if err != nil {
		return nil, err
	}
	hookBundleJSON, err := encodeOptionalPublishedJSON(svc.HookBundle != nil, svc.HookBundle)
	if err != nil {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	// Abort cleanly if a database transaction cannot be opened for atomic ownership locking.
	if err != nil {
		return nil, fmt.Errorf("begin publish service tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize against concurrent team archival and verify parent workspace service owner alignment.
	if err := lockPublishedServiceOwnershipTx(ctx, tx, svc); err != nil {
		return nil, err
	}

	inserted, err := scanPublishedService(tx.QueryRow(ctx, `
		INSERT INTO fused_published_services (
			service_ref, version, owner_team_id, owner_subject_id,
			parent_service_id, parent_service_version_id,
			default_headers, dynamic_headers, auth_policy,
			retry_config, timeout_ms, cache_policy, operation_policies, hook_bundle,
			source_hash
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (service_ref, version) DO NOTHING
		RETURNING `+publishedServiceColumns,
		svc.ServiceRef,
		svc.Version,
		svc.OwnerTeamID,
		svc.OwnerSubjectID,
		svc.ParentServiceID,
		svc.ParentServiceVersionID,
		headersJSON,
		dynamicHeadersJSON,
		authPolicyJSON,
		retryJSON,
		svc.TimeoutMs,
		cachePolicyJSON,
		opPoliciesJSON,
		hookBundleJSON,
		svc.SourceHash,
	))
	// Successful insert commits atomically and returns the freshly persisted immutable row.
	if err == nil {
		if commitErr := tx.Commit(ctx); commitErr != nil {
			return nil, fmt.Errorf("commit published service: %w", commitErr)
		}
		return inserted, nil
	}
	// Any error other than a conflict (ErrPublishedServiceNotFound from DO NOTHING) is a real DB failure.
	if !errors.Is(err, ErrPublishedServiceNotFound) {
		return nil, err
	}
	existing, err := scanPublishedService(tx.QueryRow(ctx, `
		SELECT `+publishedServiceColumns+`
		FROM fused_published_services
		WHERE service_ref = $1 AND version = $2`,
		svc.ServiceRef,
		svc.Version,
	))
	// Propagate read errors if the conflicting immutable row could not be loaded.
	if err != nil {
		return nil, err
	}
	// Allow idempotent republishing only when source content and owner match identically.
	if !existing.MatchesIdempotent(svc) {
		return nil, ErrPublishedServiceConflict
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return nil, fmt.Errorf("commit idempotent published service: %w", commitErr)
	}
	return existing, nil
}

// equalOptionalUUIDPtr compares two optional UUID pointers for value equality.
func equalOptionalUUIDPtr(left, right *uuid.UUID) bool {
	// Nil principals match only when both sides omit that principal kind.
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// GetPublishedService fetches one exact immutable (service_ref, version) extension.
func (s *postgresStore) GetPublishedService(ctx context.Context, serviceRef, version string) (*PublishedService, error) {
	return scanPublishedService(s.db.QueryRow(ctx, `
		SELECT `+publishedServiceColumns+`
		FROM fused_published_services
		WHERE service_ref = $1 AND version = $2`,
		strings.TrimSpace(serviceRef),
		strings.TrimSpace(version),
	))
}

// ListPublishedServices returns published extensions ordered deterministically by ref and newest creation time.
func (s *postgresStore) ListPublishedServices(ctx context.Context, serviceRef string) ([]PublishedService, error) {
	ref := strings.TrimSpace(serviceRef)
	var rows pgx.Rows
	var err error
	// Filter by exact service_ref when requested; otherwise return the full bounded catalogue.
	if ref != "" {
		rows, err = s.db.Query(ctx, `
			SELECT `+publishedServiceColumns+`
			FROM fused_published_services
			WHERE service_ref = $1
			ORDER BY created_at DESC, version DESC
			LIMIT 200`, ref)
	} else {
		rows, err = s.db.Query(ctx, `
			SELECT `+publishedServiceColumns+`
			FROM fused_published_services
			ORDER BY service_ref ASC, created_at DESC, version DESC
			LIMIT 200`)
	}
	// Propagate query execution failures cleanly without returning partial slices.
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PublishedService, 0)
	for rows.Next() {
		item, scanErr := scanPublishedService(rows)
		// Abort scanning immediately on corrupt JSONB or row decode errors.
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, *item)
	}
	return out, rows.Err()
}

// matchesPublishedServiceSlug reports whether candidateRef matches targetSlug directly or via bare "@provider/<slug>" suffix.
func matchesPublishedServiceSlug(candidateRef, targetSlug string) bool {
	cand := strings.ToLower(strings.TrimSpace(candidateRef))
	target := strings.ToLower(strings.TrimSpace(targetSlug))
	// Blank slugs or candidate refs never produce a slug preference match.
	if cand == "" || target == "" {
		return false
	}
	// Direct case-insensitive ref match wins immediately.
	if cand == target {
		return true
	}
	// Match bare suffix when one side carries a provider scope prefix "@provider/<slug>".
	if strings.HasPrefix(target, "@") {
		if _, bare, ok := strings.Cut(target, "/"); ok && bare != "" && cand == bare {
			return true
		}
	}
	if strings.HasPrefix(cand, "@") {
		if _, bare, ok := strings.Cut(cand, "/"); ok && bare != "" && bare == target {
			return true
		}
	}
	return false
}

// SelectPublishedServiceForParent deterministically selects the winning published service extension
// for one parent (service_id, service_version_id), preferring exact slug matches and highest SemVer.
func SelectPublishedServiceForParent(candidates []PublishedService, serviceSlug string) (*PublishedService, bool) {
	// Empty candidate sets indicate no published service policy is bound to this parent version.
	if len(candidates) == 0 {
		return nil, false
	}
	pool := make([]PublishedService, 0, len(candidates))
	// Prefer candidates whose service_ref matches the executed service slug when available.
	for _, cand := range candidates {
		if matchesPublishedServiceSlug(cand.ServiceRef, serviceSlug) {
			pool = append(pool, cand)
		}
	}
	// Fall back to all published extensions pinned to this exact parent version when ref names differ (e.g. acme-billing-managed).
	if len(pool) == 0 {
		pool = append(pool, candidates...)
	}
	sort.Slice(pool, func(i, j int) bool {
		vi, okI := parseSemver(pool[i].Version)
		vj, okJ := parseSemver(pool[j].Version)
		// Prefer higher valid SemVer releases deterministically.
		if okI && okJ {
			if cmp := compareSemver(vi, vj); cmp != 0 {
				return cmp > 0
			}
		} else if okI != okJ {
			return okI
		}
		// Tie-break equal versions by newest creation time, then deterministic service_ref order.
		if !pool[i].CreatedAt.Equal(pool[j].CreatedAt) {
			return pool[i].CreatedAt.After(pool[j].CreatedAt)
		}
		return pool[i].ServiceRef < pool[j].ServiceRef
	})
	chosen := pool[0]
	return &chosen, true
}

// ResolvePublishedServiceForParent resolves the active published service policy extension bound to
// (parentServiceID, parentServiceVersionID) for live runtime execution.
func (s *postgresStore) ResolvePublishedServiceForParent(
	ctx context.Context,
	parentServiceID, parentServiceVersionID uuid.UUID,
	serviceSlug string,
) (*PublishedService, error) {
	// Unset parent UUIDs can never match a published service extension.
	if parentServiceID == uuid.Nil || parentServiceVersionID == uuid.Nil {
		return nil, ErrPublishedServiceNotFound
	}
	rows, err := s.db.Query(ctx, `
		SELECT `+publishedServiceColumns+`
		FROM fused_published_services
		WHERE parent_service_id = $1 AND parent_service_version_id = $2
		ORDER BY created_at DESC, version DESC
		LIMIT 200`,
		parentServiceID,
		parentServiceVersionID,
	)
	// Propagate query errors fail-closed so runtime never silently bypasses published policies on DB outage.
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := make([]PublishedService, 0)
	for rows.Next() {
		item, scanErr := scanPublishedService(rows)
		// Propagate row decode errors fail-closed.
		if scanErr != nil {
			return nil, scanErr
		}
		candidates = append(candidates, *item)
	}
	// Propagate cursor iteration errors fail-closed.
	if err := rows.Err(); err != nil {
		return nil, err
	}
	chosen, ok := SelectPublishedServiceForParent(candidates, serviceSlug)
	// Return ErrPublishedServiceNotFound cleanly when no published extension targets this parent version.
	if !ok {
		return nil, ErrPublishedServiceNotFound
	}
	return chosen, nil
}

// MatchesSemverConstraint reports whether actual satisfies an exact SemVer pin,
// caret lower-bound constraint (^X.Y.Z), major selector (X / X.x / vX), or wildcard/empty constraint.
func MatchesSemverConstraint(actual, constraint string) (bool, error) {
	ver, ok := parseSemver(actual)
	// Reject non-SemVer candidate versions so compatibility checks remain deterministic.
	if !ok {
		return false, nil
	}
	rawConstraint := strings.TrimSpace(constraint)
	// Empty or wildcard constraints admit any valid SemVer release.
	if rawConstraint == "" || rawConstraint == "*" || rawConstraint == "latest" {
		return true, nil
	}
	// Exact SemVer pins compare major, minor, patch, and prerelease precedence strictly.
	if want, exact := parseSemver(rawConstraint); exact {
		return compareSemver(ver, want) == 0, nil
	}
	targetMajor, hasMajor, minSemver, hasMin, err := parseServiceVersionConstraint(rawConstraint)
	// Reject unsupported constraint syntax fail-closed.
	if err != nil {
		return false, err
	}
	return matchesParsedSemverConstraint(ver, targetMajor, hasMajor, minSemver, hasMin), nil
}

// matchesParsedSemverConstraint checks major-line equality and optional caret lower bound against ver.
func matchesParsedSemverConstraint(ver parsedSemver, targetMajor int, hasMajor bool, minSemver parsedSemver, hasMin bool) bool {
	// Enforce compatible major line when the constraint pins a major version.
	if hasMajor && ver.major != targetMajor {
		return false
	}
	// Enforce caret lower bound so ^1.2.0 never matches 1.0.0 or 1.1.9.
	if hasMin && compareSemver(ver, minSemver) < 0 {
		return false
	}
	return true
}

// ResolveLatestCompatiblePublishedService selects either an exact SemVer match or the newest
// compatible version within the requested major version line (or latest overall if empty).
func (s *postgresStore) ResolveLatestCompatiblePublishedService(ctx context.Context, serviceRef, constraint string) (*PublishedService, error) {
	ref := strings.TrimSpace(serviceRef)
	rawConstraint := strings.TrimSpace(constraint)
	// Exact SemVer pins bypass range resolution so callers always receive the pinned contract.
	if _, exact := parseSemver(rawConstraint); exact {
		return s.GetPublishedService(ctx, ref, rawConstraint)
	}
	candidates, err := s.ListPublishedServices(ctx, ref)
	// Propagate storage lookup failures directly.
	if err != nil {
		return nil, err
	}
	// Empty catalogues cannot satisfy any published service reference.
	if len(candidates) == 0 {
		return nil, ErrPublishedServiceNotFound
	}
	targetMajor, hasMajor, minSemver, hasMin, err := parseServiceVersionConstraint(rawConstraint)
	// Fail explicitly on malformed version range selectors.
	if err != nil {
		return nil, err
	}
	matched := make([]PublishedService, 0, len(candidates))
	for _, candidate := range candidates {
		ver, ok := parseSemver(candidate.Version)
		// Skip malformed legacy rows that cannot be ordered safely.
		if !ok {
			continue
		}
		// Enforce compatible major line and caret lower bound via shared constraint logic.
		if !matchesParsedSemverConstraint(ver, targetMajor, hasMajor, minSemver, hasMin) {
			continue
		}
		matched = append(matched, candidate)
	}
	// Fail explicitly when no published version satisfies the requested constraint.
	if len(matched) == 0 {
		return nil, ErrPublishedServiceNotFound
	}
	sort.Slice(matched, func(i, j int) bool {
		vi, _ := parseSemver(matched[i].Version)
		vj, _ := parseSemver(matched[j].Version)
		return compareSemver(vi, vj) > 0
	})
	chosen := matched[0]
	return &chosen, nil
}

// parseServiceVersionConstraint interprets "", "^X.Y.Z", "X.x", "X", or "vX" constraints.
func parseServiceVersionConstraint(raw string) (targetMajor int, hasMajor bool, minSemver parsedSemver, hasMin bool, err error) {
	// Omitted constraints resolve to the latest published version across all majors.
	if raw == "" || raw == "*" || raw == "latest" {
		return 0, false, parsedSemver{}, false, nil
	}
	// Caret constraints pin the major version and enforce a lower SemVer bound.
	if strings.HasPrefix(raw, "^") {
		base, ok := parseSemver(strings.TrimPrefix(raw, "^"))
		// Reject invalid SemVer following the caret operator.
		if !ok {
			return 0, false, parsedSemver{}, false, fmt.Errorf("%w: invalid version constraint %q", ErrInvalidPublishedService, raw)
		}
		return base.major, true, base, true, nil
	}
	trimmed := strings.TrimPrefix(raw, "v")
	trimmed = strings.TrimSuffix(trimmed, ".x")
	trimmed = strings.TrimSuffix(trimmed, ".X")
	trimmed = strings.TrimSuffix(trimmed, ".*")
	// Accept bare major selectors like "1" or "1.x".
	major, convErr := strconv.Atoi(trimmed)
	if convErr != nil || major < 0 {
		return 0, false, parsedSemver{}, false, fmt.Errorf("%w: unsupported version constraint %q", ErrInvalidPublishedService, raw)
	}
	return major, true, parsedSemver{}, false, nil
}

// serviceExtensionDelegate unwraps the backing ServiceExtensionStore on cachedStore.
func (s *cachedStore) serviceExtensionDelegate() (ServiceExtensionStore, error) {
	repo, ok := s.Store.(ServiceExtensionStore)
	// Fail explicitly when a delegate store lacks published-service support.
	if !ok {
		return nil, errors.New("service extension store unavailable")
	}
	return repo, nil
}

// PublishService delegates immutable service extension publishing to the backing store.
func (s *cachedStore) PublishService(ctx context.Context, svc PublishedService) (*PublishedService, error) {
	repo, err := s.serviceExtensionDelegate()
	if err != nil {
		return nil, err
	}
	return repo.PublishService(ctx, svc)
}

// GetPublishedService delegates exact extension lookup to the backing store.
func (s *cachedStore) GetPublishedService(ctx context.Context, serviceRef, version string) (*PublishedService, error) {
	repo, err := s.serviceExtensionDelegate()
	if err != nil {
		return nil, err
	}
	return repo.GetPublishedService(ctx, serviceRef, version)
}

// ListPublishedServices delegates published service listing to the backing store.
func (s *cachedStore) ListPublishedServices(ctx context.Context, serviceRef string) ([]PublishedService, error) {
	repo, err := s.serviceExtensionDelegate()
	if err != nil {
		return nil, err
	}
	return repo.ListPublishedServices(ctx, serviceRef)
}

// ResolveLatestCompatiblePublishedService delegates compatible major-version resolution to the backing store.
func (s *cachedStore) ResolveLatestCompatiblePublishedService(ctx context.Context, serviceRef, constraint string) (*PublishedService, error) {
	repo, err := s.serviceExtensionDelegate()
	if err != nil {
		return nil, err
	}
	return repo.ResolveLatestCompatiblePublishedService(ctx, serviceRef, constraint)
}

// ResolvePublishedServiceForParent delegates parent-version runtime resolution to the backing store.
func (s *cachedStore) ResolvePublishedServiceForParent(
	ctx context.Context,
	parentServiceID, parentServiceVersionID uuid.UUID,
	serviceSlug string,
) (*PublishedService, error) {
	repo, err := s.serviceExtensionDelegate()
	if err != nil {
		return nil, err
	}
	return repo.ResolvePublishedServiceForParent(ctx, parentServiceID, parentServiceVersionID, serviceSlug)
}

var _ ServiceExtensionStore = (*postgresStore)(nil)
var _ ServiceExtensionStore = (*cachedStore)(nil)
