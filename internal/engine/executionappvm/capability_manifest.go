package executionappvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

const (
	// CapabilityManifestSchemaVersion pins the only accepted v1 Capability App manifest schema version.
	CapabilityManifestSchemaVersion = 1
	// CapabilityAppKind identifies pure v1 Capability App manifests and runtime globals.
	CapabilityAppKind = "capability_app"
	// CatalogCallKind identifies flat-catalog requests crossing the VM host bridge.
	CatalogCallKind = "catalog_call"

	// CapabilityIdempotencyOn enables Engine default idempotent replay when a caller supplies a key.
	CapabilityIdempotencyOn = "on"
	// CapabilityIdempotencyOff disables Engine idempotency caching for non-idempotent or read-only entries.
	CapabilityIdempotencyOff = "off"
	// CapabilityIdempotencyRequired mandates a caller-supplied Idempotency-Key before invocation.
	CapabilityIdempotencyRequired = "required"

	// MaxManifestBytes bounds inspected capability manifests independently of bundle size.
	MaxManifestBytes = 1 << 20
	// MaxCapabilityEntries bounds the number of exported entries in a single Capability App.
	MaxCapabilityEntries = 64
	// MaxOperationsPerEntry bounds the number of AST-approved catalog operations per capability entry.
	MaxOperationsPerEntry = 64
	// MaxCapabilityMemoryBytes is the hard upper ceiling for per-invocation JS heap memory.
	MaxCapabilityMemoryBytes = 64 << 20

	maxSlugAndVersionChars = 64
	// maxCatalogTargetSlugChars bounds plain (`<=64`) and provider-scoped `@<provider>/<slug>` (`<=128`) targets.
	maxCatalogTargetSlugChars = 128
	// maxCatalogTargetChars bounds `<target>` (<=128) + `@` (1) + `<version>` (<=64).
	maxCatalogTargetChars = maxCatalogTargetSlugChars + 1 + maxSlugAndVersionChars
	// maxCatalogOpChars bounds the `<operation>` segment on the right of `:`.
	maxCatalogOpChars = 128
	// maxCatalogOpTotalChars bounds `<target>` (<=193) + `:` (1) + `<op>` (<=128).
	maxCatalogOpTotalChars = maxCatalogTargetChars + 1 + maxCatalogOpChars
	maxDescriptionChars    = 2048
	maxSelectorChars       = 512
	maxIdempotencyKeyChars = 256
	maxJSONNestingDepth    = 64
)

var (
	// ErrInvalidCapabilityManifest indicates a malformed, incomplete, or legacy-field capability manifest.
	ErrInvalidCapabilityManifest = errors.New("invalid capability app manifest")
	// ErrCapabilityOperationForbidden indicates a capability attempted to invoke an unapproved operation.
	ErrCapabilityOperationForbidden = errors.New("capability operation is forbidden")
	// ErrInvalidCatalogCall indicates a malformed or non-catalog host bridge payload.
	ErrInvalidCatalogCall = errors.New("invalid capability catalog call")
	// ErrCapabilityStorageDisabled indicates DBGet/DBSet was invoked without explicit storage authority.
	ErrCapabilityStorageDisabled = errors.New("capability storage is disabled")

	appSlugPattern             = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
	semverPattern              = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	entryNamePattern           = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	plainCatalogTargetPattern  = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
	scopedCatalogTargetPattern = regexp.MustCompile(`^@[a-z0-9](?:[a-z0-9_-]{0,61}[a-z0-9])?/[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?$`)
	catalogVersionPinPattern   = regexp.MustCompile(`^(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*))?$`)
	catalogOpPattern           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*(?:/[A-Za-z0-9_][A-Za-z0-9_.-]*)*$`)
	unsignedIntPattern         = regexp.MustCompile(`^(0|[1-9]\d*)$`)

	reservedCapabilityEntryNames = map[string]struct{}{
		"__proto__":            {},
		"prototype":            {},
		"constructor":          {},
		"toString":             {},
		"valueOf":              {},
		"hasOwnProperty":       {},
		"isPrototypeOf":        {},
		"propertyIsEnumerable": {},
		"toLocaleString":       {},
		"__defineGetter__":     {},
		"__defineSetter__":     {},
		"__lookupGetter__":     {},
		"__lookupSetter__":     {},
		"then":                 {},
		"default":              {},
	}

	allowedManifestKeys = map[string]struct{}{
		"schemaVersion": {},
		"kind":          {},
		"app":           {},
		"entries":       {},
	}

	allowedManifestAppKeys = map[string]struct{}{
		"name":      {},
		"version":   {},
		"ownerTeam": {},
	}

	allowedManifestEntryKeys = map[string]struct{}{
		"description":  {},
		"idempotency":  {},
		"inputSchema":  {},
		"outputSchema": {},
		"operations":   {},
	}

	allowedCatalogCallKeys = map[string]struct{}{
		"kind":           {},
		"operation":      {},
		"input":          {},
		"selector":       {},
		"pagination":     {},
		"idempotencyKey": {},
	}

	allowedSelectorKeys = map[string]struct{}{
		"environment": {},
		"endUserRef":  {},
		"authType":    {},
		"authName":    {},
		"resourceId":  {},
	}

	allowedPaginationKeys = map[string]struct{}{
		"maxPages": {},
	}
)

// CapabilityAppIdentity identifies the immutable slug, SemVer release, and optional owning team of a Capability App.
type CapabilityAppIdentity struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	OwnerTeam string `json:"ownerTeam,omitempty"`
}

// CapabilityEntryManifest seals one exported capability entry's contract and AST-approved operations.
type CapabilityEntryManifest struct {
	Description  string          `json:"description,omitempty"`
	Idempotency  string          `json:"idempotency"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
	Operations   []string        `json:"operations"`
}

// CapabilityAppManifest is the validated v1 manifest emitted by a compiled multi-entry Capability App.
type CapabilityAppManifest struct {
	SchemaVersion int                                `json:"schemaVersion"`
	Kind          string                             `json:"kind"`
	App           CapabilityAppIdentity              `json:"app"`
	Entries       map[string]CapabilityEntryManifest `json:"entries"`
}

// CatalogCallSelector holds optional non-secret routing overrides passed through fused.call().
type CatalogCallSelector struct {
	Environment string `json:"environment,omitempty"`
	EndUserRef  string `json:"endUserRef,omitempty"`
	AuthType    string `json:"authType,omitempty"`
	AuthName    string `json:"authName,omitempty"`
	ResourceID  string `json:"resourceId,omitempty"`
}

// CatalogCallPagination holds an explicit positive upper bound on provider pagination pages.
type CatalogCallPagination struct {
	MaxPages uint32 `json:"maxPages"`
}

// CatalogCallRequest is the canonical flat-catalog host bridge payload emitted by fused.call().
type CatalogCallRequest struct {
	Kind           string                 `json:"kind"`
	Operation      string                 `json:"operation"`
	Input          json.RawMessage        `json:"input"`
	Selector       *CatalogCallSelector   `json:"selector,omitempty"`
	Pagination     *CatalogCallPagination `json:"pagination,omitempty"`
	IdempotencyKey string                 `json:"idempotencyKey,omitempty"`
}

// CapabilityEntryHost executes approved flat-catalog downstream operations on behalf of one capability entry.
type CapabilityEntryHost interface {
	CallCatalog(ctx context.Context, req CatalogCallRequest) (json.RawMessage, error)
}

// CapabilityStorageHost provides opt-in durable execution storage when an entry is explicitly configured for it.
type CapabilityStorageHost interface {
	DBGet(ctx context.Context) (json.RawMessage, error)
	DBSet(ctx context.Context, data json.RawMessage) error
}

// EntryHostOption configures optional explicit capabilities on an EntryHost wrapper.
type EntryHostOption func(*EntryHost)

// WithEntryStorage explicitly opts an EntryHost into Engine-owned execution storage.
func WithEntryStorage(storage CapabilityStorageHost) EntryHostOption {
	return func(host *EntryHost) {
		host.storage = storage
	}
}

// WithEntryPhaseObserver attaches a PhaseObserver to receive VM execution stage timings.
func WithEntryPhaseObserver(observer PhaseObserver) EntryHostOption {
	return func(host *EntryHost) {
		host.phaseObserver = observer
	}
}

// WithEntryViolationHandler registers a callback invoked immediately upon a capability policy violation.
func WithEntryViolationHandler(handler func(error)) EntryHostOption {
	return func(host *EntryHost) {
		host.onViolation = handler
	}
}

// EntryHost adapts a CapabilityEntryHost to the VM Host interface while isolating one entry's operations.
type EntryHost struct {
	allowed       map[string]struct{}
	inner         CapabilityEntryHost
	storage       CapabilityStorageHost
	phaseObserver PhaseObserver
	onViolation   func(error)

	mu        sync.Mutex
	violation error
	phases    []PhaseTiming
}

// EnforceEntryHost constructs a fail-closed VM Host restricted strictly to entry.Operations.
func EnforceEntryHost(entry CapabilityEntryManifest, inner CapabilityEntryHost, opts ...EntryHostOption) *EntryHost {
	allowed := make(map[string]struct{}, len(entry.Operations))
	for _, op := range entry.Operations {
		// Copy only syntactically valid operation keys into a private map so caller mutations cannot widen access.
		if ValidateCatalogOperation(op) == nil {
			allowed[op] = struct{}{}
		}
	}
	host := &EntryHost{
		allowed: allowed,
		inner:   inner,
	}
	for _, opt := range opts {
		// Ignore nil options so variadic builders stay resilient without skipping explicit settings.
		if opt != nil {
			opt(host)
		}
	}
	return host
}

// Fetch validates a catalog_call request, enforces per-entry operation isolation, and delegates to inner.
func (h *EntryHost) Fetch(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	req, err := h.authorizeRequest(raw)
	// Reject malformed or unapproved catalog calls before touching downstream dispatch.
	if err != nil {
		return nil, err
	}
	return h.callAuthorized(ctx, req)
}

// AuthorizeFetch synchronously validates a raw fetch payload and enforces entry.Operations before launching async work.
func (h *EntryHost) AuthorizeFetch(payload string) error {
	// Reject empty or oversized payloads before decoding JSON or mutating host state.
	if len(payload) == 0 || len(payload) > MaxInputBytes {
		return fmt.Errorf("%w: payload size out of bounds", ErrInvalidCatalogCall)
	}
	_, err := h.authorizeRequest(json.RawMessage(payload))
	return err
}

// StorageEnabled reports whether an explicit CapabilityStorageHost was configured for this entry.
func (h *EntryHost) StorageEnabled() bool {
	return h != nil && h.storage != nil
}

// authorizeRequest parses a catalog_call payload and enforces entry.Operations without spawning downstream work.
func (h *EntryHost) authorizeRequest(raw json.RawMessage) (CatalogCallRequest, error) {
	// Fail closed when constructed without a backing catalog host.
	if h == nil || h.inner == nil {
		return CatalogCallRequest{}, errors.New("capability entry host is unavailable")
	}
	req, err := ParseCatalogCallRequest(raw)
	// Reject malformed, non-catalog, or unknown-field bridge requests before touching downstream dispatch.
	if err != nil {
		return CatalogCallRequest{}, err
	}
	// Block cross-entry operation borrowing or unapproved operations before reaching inner.CallCatalog.
	if _, ok := h.allowed[req.Operation]; !ok {
		h.recordViolation(ErrCapabilityOperationForbidden)
		return CatalogCallRequest{}, ErrCapabilityOperationForbidden
	}
	return req, nil
}

// callAuthorized invokes inner.CallCatalog for an already-authorized request and records downstream policy denials.
func (h *EntryHost) callAuthorized(ctx context.Context, req CatalogCallRequest) (json.RawMessage, error) {
	resp, err := h.inner.CallCatalog(ctx, req)
	// Propagate downstream forbidden-operation enforcement as a hard policy violation as well.
	if errors.Is(err, ErrCapabilityOperationForbidden) {
		h.recordViolation(ErrCapabilityOperationForbidden)
		return nil, ErrCapabilityOperationForbidden
	}
	return resp, err
}

// DBGet rejects execution storage reads unless an explicit CapabilityStorageHost was configured.
func (h *EntryHost) DBGet(ctx context.Context) (json.RawMessage, error) {
	// Pure capability entries hold no storage authority by default.
	if h == nil || h.storage == nil {
		return nil, ErrCapabilityStorageDisabled
	}
	return h.storage.DBGet(ctx)
}

// DBSet rejects execution storage writes unless an explicit CapabilityStorageHost was configured.
func (h *EntryHost) DBSet(ctx context.Context, data json.RawMessage) error {
	// Pure capability entries hold no storage authority by default.
	if h == nil || h.storage == nil {
		return ErrCapabilityStorageDisabled
	}
	return h.storage.DBSet(ctx, data)
}

// RecordExecutionPhases retains finalized stage timings locally and forwards them to any configured observer.
func (h *EntryHost) RecordExecutionPhases(ctx context.Context, phases []PhaseTiming) {
	// Ignore phase telemetry on nil receivers defensively.
	if h == nil {
		return
	}
	copied := append([]PhaseTiming(nil), phases...)
	h.mu.Lock()
	h.phases = copied
	h.mu.Unlock()
	// Prefer an explicitly configured observer, falling back to an inner host that implements PhaseObserver.
	if h.phaseObserver != nil {
		h.phaseObserver.RecordExecutionPhases(ctx, append([]PhaseTiming(nil), copied...))
		return
	}
	if observer, ok := h.inner.(PhaseObserver); ok {
		observer.RecordExecutionPhases(ctx, append([]PhaseTiming(nil), copied...))
	}
}

// Violation returns the first capability policy violation recorded during this entry invocation.
func (h *EntryHost) Violation() error {
	// Nil hosts cannot have recorded a violation.
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.violation
}

// Phases returns a defensive copy of the recorded execution phase timings.
func (h *EntryHost) Phases() []PhaseTiming {
	// Nil hosts have no recorded execution phases.
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]PhaseTiming(nil), h.phases...)
}

// recordViolation preserves the first policy violation and triggers any registered abort callback once.
func (h *EntryHost) recordViolation(err error) {
	// Ignore empty errors so normal calls never poison the host state.
	if err == nil {
		return
	}
	h.mu.Lock()
	first := h.violation == nil
	// Keep the earliest violation so subsequent cancellation errors never mask the root policy breach.
	if first {
		h.violation = err
	}
	handler := h.onViolation
	h.mu.Unlock()
	// Abort the active VM run immediately on the first detected privilege escalation attempt.
	if first && handler != nil {
		handler(err)
	}
}

// ValidateAppSlug verifies a canonical lowercase Fused app slug used in flat-catalog addressing.
func ValidateAppSlug(name string) error {
	// Reject empty, uppercase, overly long, or double-hyphen app slugs so flat-catalog addressing stays canonical.
	if len(name) == 0 || len(name) > maxSlugAndVersionChars || !appSlugPattern.MatchString(name) || strings.Contains(name, "--") {
		return fmt.Errorf("%w: invalid app slug", ErrInvalidCapabilityManifest)
	}
	return nil
}

// ValidateAppVersion verifies a strict SemVer 2.0.0 version string for immutable app publication.
func ValidateAppVersion(version string) error {
	// Bound length and require strict SemVer 2.0.0 without leading "v" prefixes.
	if len(version) == 0 || len(version) > maxSlugAndVersionChars || !semverPattern.MatchString(version) {
		return fmt.Errorf("%w: invalid app version", ErrInvalidCapabilityManifest)
	}
	return nil
}

// ValidateCapabilityEntryName verifies an exported capability entry identifier is safe for JS and catalog routing.
func ValidateCapabilityEntryName(name string) error {
	// Reject invalid identifier shapes before allowing entry registration or dispatch.
	if !entryNamePattern.MatchString(name) {
		return fmt.Errorf("%w: invalid capability entry name", ErrInvalidCapabilityManifest)
	}
	// Reject JavaScript prototype and module reserved keys to prevent object pollution.
	if _, reserved := reservedCapabilityEntryNames[name]; reserved {
		return fmt.Errorf("%w: reserved capability entry name", ErrInvalidCapabilityManifest)
	}
	return nil
}

// splitCatalogTargetAndVersion splits `<slug>[@ver]` or `@<provider>/<slug>[@ver]` into its base target
// and optional version suffix without confusing the leading `@` of a scoped target for a version delimiter.
func splitCatalogTargetAndVersion(target string) (base, version string, hasVersion, ok bool) {
	// Provider-scoped targets start with `@<provider>/<slug>`, so an optional version `@` may appear only after `/`.
	if strings.HasPrefix(target, "@") {
		slashIdx := strings.IndexByte(target, '/')
		// Reject missing `/`, empty provider segment, or extra `@` before `/` fail-closed.
		if slashIdx <= 1 || strings.Contains(target[1:slashIdx], "@") {
			return "", "", false, false
		}
		afterSlash := target[slashIdx+1:]
		// Split optional `@<version>` suffix strictly after the `/` delimiter.
		if atOffset := strings.IndexByte(afterSlash, '@'); atOffset >= 0 {
			splitAt := slashIdx + 1 + atOffset
			return target[:splitAt], target[splitAt+1:], true, true
		}
		return target, "", false, true
	}
	// Plain targets treat the first `@` as the optional version pin delimiter.
	base, version, hasVersion = strings.Cut(target, "@")
	return base, version, hasVersion, true
}

// isValidCatalogOperationSurface reports whether s names one of Fused's closed-set secondary operation surfaces ("mcp" or "a2a").
func isValidCatalogOperationSurface(s string) bool {
	return s == "mcp" || s == "a2a"
}

// isValidCatalogTargetBase validates a plain (`<slug>[/mcp|/a2a]`) or provider-scoped (`@<provider>/<slug>[/mcp|/a2a]`) target base.
func isValidCatalogTargetBase(base string) bool {
	// Bound target slug length and forbid double hyphens or path-traversal dot segments.
	if len(base) == 0 || len(base) > maxCatalogTargetSlugChars || strings.Contains(base, "--") || strings.Contains(base, "..") {
		return false
	}
	// Apply scoped `@<provider>/<slug>[/mcp|/a2a]` rules for `@`-prefixed targets.
	if strings.HasPrefix(base, "@") {
		firstSlash := strings.IndexByte(base, '/')
		// Require a non-empty provider segment before the first '/' and at least one character after it.
		if firstSlash <= 1 || firstSlash >= len(base)-1 {
			return false
		}
		rest := base[firstSlash+1:]
		slug, surf, hasSecondSlash := strings.Cut(rest, "/")
		// Without a second '/', validate the `@<provider>/<slug>` target directly.
		if !hasSecondSlash {
			return scopedCatalogTargetPattern.MatchString(base)
		}
		// Secondary surfaces on scoped targets require a non-empty slug and closed-set "mcp" or "a2a" surface.
		if slug == "" || !isValidCatalogOperationSurface(surf) {
			return false
		}
		return scopedCatalogTargetPattern.MatchString(base[:firstSlash+1+len(slug)])
	}
	// Plain targets admit either `<slug>` or `<slug>/mcp` / `<slug>/a2a`.
	slug, surf, hasSlash := strings.Cut(base, "/")
	// Unqualified plain targets validate against the plain slug pattern directly.
	if !hasSlash {
		return plainCatalogTargetPattern.MatchString(base)
	}
	// Qualified plain targets require a valid plain slug and a closed-set "mcp" or "a2a" surface.
	return isValidCatalogOperationSurface(surf) && plainCatalogTargetPattern.MatchString(slug)
}

// isValidCatalogTarget validates a plain or scoped catalog target with optional bounded `@<version>` suffix.
func isValidCatalogTarget(target string) bool {
	// Bound total target length before slicing or regex matching untrusted strings.
	if len(target) == 0 || len(target) > maxCatalogTargetChars {
		return false
	}
	base, versionPin, hasVersion, ok := splitCatalogTargetAndVersion(target)
	// Fail closed when scoped targets omit `/` or place extra `@` before `/`.
	if !ok || !isValidCatalogTargetBase(base) {
		return false
	}
	// When an explicit version pin is present, cap length and require canonical major or major.minor.patch syntax.
	if hasVersion {
		return len(versionPin) > 0 && len(versionPin) <= maxSlugAndVersionChars && catalogVersionPinPattern.MatchString(versionPin)
	}
	return true
}

// isValidCatalogOperationKey validates a bounded operation key (allowing slash-separated segments like `repos/get`)
// while rejecting path-traversal sequences, empty slash segments, and leading/trailing slashes fail-closed.
func isValidCatalogOperationKey(opName string) bool {
	// Enforce length bounds and reject dot-traversal or consecutive-slash sequences before regex matching.
	if len(opName) == 0 || len(opName) > maxCatalogOpChars || strings.Contains(opName, "..") || strings.Contains(opName, "//") {
		return false
	}
	return catalogOpPattern.MatchString(opName)
}

// ValidateCatalogOperation verifies a flat-catalog operation key (`<target>[@version]:<operation>`).
func ValidateCatalogOperation(operation string) error {
	// Bound total length upfront before slicing or regex matching untrusted strings.
	if len(operation) == 0 || len(operation) > maxCatalogOpTotalChars {
		return fmt.Errorf("%w: invalid catalog operation", ErrInvalidCatalogCall)
	}
	target, opName, hasColon := strings.Cut(operation, ":")
	// Require exactly one colon separator to reject URLs, wildcards, and ambiguous delimiters.
	if !hasColon || strings.Contains(opName, ":") {
		return fmt.Errorf("%w: invalid catalog operation", ErrInvalidCatalogCall)
	}
	// Target slug and optional version pin must follow canonical plain or scoped `@<provider>/<slug>` grammar.
	if !isValidCatalogTarget(target) {
		return fmt.Errorf("%w: invalid catalog target", ErrInvalidCatalogCall)
	}
	// Operation key must be a bounded identifier with no path traversal segments or malformed slashes.
	if !isValidCatalogOperationKey(opName) {
		return fmt.Errorf("%w: invalid catalog operation key", ErrInvalidCatalogCall)
	}
	// Reject prototype and module reserved names as operation keys.
	if _, reserved := reservedCapabilityEntryNames[opName]; reserved {
		return fmt.Errorf("%w: reserved catalog operation key", ErrInvalidCatalogCall)
	}
	return nil
}

// ParseCapabilityAppManifest parses and strictly validates a v1 multi-entry Capability App manifest.
func ParseCapabilityAppManifest(raw []byte) (CapabilityAppManifest, error) {
	// Reject empty or oversized manifests before allocating JSON decoder state.
	if len(raw) == 0 || len(raw) > MaxManifestBytes {
		return CapabilityAppManifest{}, fmt.Errorf("%w: manifest size out of bounds", ErrInvalidCapabilityManifest)
	}
	// Reject malformed JSON, duplicate keys, deep nesting, and trailing tokens fail-closed.
	if err := validateStrictJSONDocument(raw); err != nil {
		return CapabilityAppManifest{}, fmt.Errorf("%w: %v", ErrInvalidCapabilityManifest, err)
	}
	root, err := decodeStrictJSONObject(raw, allowedManifestKeys)
	// Reject non-objects and any unknown or retired fields (bucket, useMcp, useSdk, selectedOperations, etc.).
	if err != nil {
		return CapabilityAppManifest{}, fmt.Errorf("%w: %v", ErrInvalidCapabilityManifest, err)
	}
	schemaVersion, err := decodeExactUint(root["schemaVersion"])
	// Enforce exact schemaVersion == 1 with zero v0/draft fallback.
	if err != nil || schemaVersion != CapabilityManifestSchemaVersion {
		return CapabilityAppManifest{}, fmt.Errorf("%w: unsupported schemaVersion", ErrInvalidCapabilityManifest)
	}
	kind, err := decodeStrictString(root["kind"])
	// Enforce exact kind == "capability_app" with zero legacy kind fallback.
	if err != nil || kind != CapabilityAppKind {
		return CapabilityAppManifest{}, fmt.Errorf("%w: unsupported kind", ErrInvalidCapabilityManifest)
	}
	identity, err := parseCapabilityAppIdentity(root["app"])
	// App metadata must provide valid canonical name and SemVer version without extra fields.
	if err != nil {
		return CapabilityAppManifest{}, err
	}
	entries, err := parseCapabilityEntriesMap(root["entries"])
	// At least one valid capability entry must be declared.
	if err != nil {
		return CapabilityAppManifest{}, err
	}
	return CapabilityAppManifest{
		SchemaVersion: CapabilityManifestSchemaVersion,
		Kind:          CapabilityAppKind,
		App:           identity,
		Entries:       entries,
	}, nil
}

// ValidateCapabilityEntryManifest checks an in-memory CapabilityEntryManifest before entry execution.
func ValidateCapabilityEntryManifest(entryName string, entry CapabilityEntryManifest) error {
	// Reject invalid or reserved entry names before running guest code.
	if err := ValidateCapabilityEntryName(entryName); err != nil {
		return err
	}
	// Optional descriptions must remain non-whitespace and bounded when present.
	if entry.Description != "" && (strings.TrimSpace(entry.Description) == "" || utf8.RuneCountInString(entry.Description) > maxDescriptionChars) {
		return fmt.Errorf("%w: invalid entry description", ErrInvalidCapabilityManifest)
	}
	// Require explicit canonical idempotency policy with no silent fallback.
	if !isValidIdempotencyMode(entry.Idempotency) {
		return fmt.Errorf("%w: invalid entry idempotency", ErrInvalidCapabilityManifest)
	}
	// Verify input schema is a valid, locally resolvable JSON Schema object root.
	if _, err := validateManifestSchema(entry.InputSchema); err != nil {
		return err
	}
	// Verify output schema is a valid, locally resolvable JSON Schema object root.
	if _, err := validateManifestSchema(entry.OutputSchema); err != nil {
		return err
	}
	// Verify the entry's operation allowlist is bounded, valid, and duplicate-free.
	if _, err := validateOperationSlice(entry.Operations); err != nil {
		return err
	}
	return nil
}

// ParseCatalogCallRequest decodes and validates a catalog_call payload received on __fusedHost.fetch.
func ParseCatalogCallRequest(raw []byte) (CatalogCallRequest, error) {
	// Reject empty or oversized host-bridge requests before decoding.
	if len(raw) == 0 || len(raw) > MaxInputBytes {
		return CatalogCallRequest{}, fmt.Errorf("%w: payload size out of bounds", ErrInvalidCatalogCall)
	}
	// Reject malformed JSON, duplicate keys, deep nesting, and trailing tokens fail-closed.
	if err := validateStrictJSONDocument(raw); err != nil {
		return CatalogCallRequest{}, fmt.Errorf("%w: %v", ErrInvalidCatalogCall, err)
	}
	fields, err := decodeStrictJSONObject(raw, allowedCatalogCallKeys)
	// Reject non-objects and unexpected bridge fields such as bucket or raw URL overrides.
	if err != nil {
		return CatalogCallRequest{}, fmt.Errorf("%w: %v", ErrInvalidCatalogCall, err)
	}
	kind, err := decodeStrictString(fields["kind"])
	// Enforce exact catalog_call discriminator with zero legacy request fallback.
	if err != nil || kind != CatalogCallKind {
		return CatalogCallRequest{}, fmt.Errorf("%w: unsupported bridge kind", ErrInvalidCatalogCall)
	}
	operation, err := decodeStrictString(fields["operation"])
	// Validate flat-catalog operation key syntax before authorization checks.
	if err != nil || ValidateCatalogOperation(operation) != nil {
		return CatalogCallRequest{}, fmt.Errorf("%w: invalid operation", ErrInvalidCatalogCall)
	}
	inputRaw, err := extractJSONObjectBytes(fields["input"])
	// Flat-catalog calls always carry a named JSON object input payload.
	if err != nil {
		return CatalogCallRequest{}, fmt.Errorf("%w: input must be a JSON object", ErrInvalidCatalogCall)
	}
	req := CatalogCallRequest{
		Kind:      CatalogCallKind,
		Operation: operation,
		Input:     inputRaw,
	}
	// Parse optional routing selector when supplied.
	if rawSel, present := fields["selector"]; present {
		selector, selErr := parseCatalogSelector(rawSel)
		// Abort the bridge call on any malformed or unauthorized selector field.
		if selErr != nil {
			return CatalogCallRequest{}, selErr
		}
		req.Selector = selector
	}
	// Parse optional pagination ceiling when supplied.
	if rawPage, present := fields["pagination"]; present {
		pagination, pageErr := parseCatalogPagination(rawPage)
		// Abort the bridge call when pagination bounds are out of range.
		if pageErr != nil {
			return CatalogCallRequest{}, pageErr
		}
		req.Pagination = pagination
	}
	// Parse optional step idempotency key when supplied.
	if rawKey, present := fields["idempotencyKey"]; present {
		key, keyErr := parseCatalogIdempotencyKey(rawKey)
		// Abort the bridge call when the step idempotency key violates header rules.
		if keyErr != nil {
			return CatalogCallRequest{}, keyErr
		}
		req.IdempotencyKey = key
	}
	return req, nil
}

// parseCapabilityAppIdentity validates the nested `app` metadata object inside a capability manifest.
func parseCapabilityAppIdentity(raw json.RawMessage) (CapabilityAppIdentity, error) {
	fields, err := decodeStrictJSONObject(raw, allowedManifestAppKeys)
	// Reject missing, null, non-object, or extra-key app headers.
	if err != nil {
		return CapabilityAppIdentity{}, fmt.Errorf("%w: invalid app metadata", ErrInvalidCapabilityManifest)
	}
	name, err := decodeStrictString(fields["name"])
	// Require app.name to be a JSON string before checking canonical slug syntax.
	if err != nil {
		return CapabilityAppIdentity{}, fmt.Errorf("%w: missing app name", ErrInvalidCapabilityManifest)
	}
	// Enforce canonical lowercase app slug format for flat-catalog addressing.
	if err := ValidateAppSlug(name); err != nil {
		return CapabilityAppIdentity{}, err
	}
	version, err := decodeStrictString(fields["version"])
	// Require app.version to be a JSON string before checking SemVer syntax.
	if err != nil {
		return CapabilityAppIdentity{}, fmt.Errorf("%w: missing app version", ErrInvalidCapabilityManifest)
	}
	// Enforce strict SemVer 2.0.0 versioning for immutable app releases.
	if err := ValidateAppVersion(version); err != nil {
		return CapabilityAppIdentity{}, err
	}
	var ownerTeam string
	// Optional ownerTeam must be a non-blank, bounded, control-free identifier when present.
	if rawOwnerTeam, present := fields["ownerTeam"]; present {
		parsedOwnerTeam, ownerErr := decodeStrictString(rawOwnerTeam)
		// Reject null, non-string, blank, padded, overly long, or control-character ownerTeam values fail-closed.
		if ownerErr != nil || !isValidManifestOwnerTeam(parsedOwnerTeam) {
			return CapabilityAppIdentity{}, fmt.Errorf("%w: invalid app ownerTeam", ErrInvalidCapabilityManifest)
		}
		ownerTeam = parsedOwnerTeam
	}
	return CapabilityAppIdentity{Name: name, Version: version, OwnerTeam: ownerTeam}, nil
}

// isValidManifestOwnerTeam verifies an optional app.ownerTeam slug or UUID string is bounded and safe.
func isValidManifestOwnerTeam(value string) bool {
	// Reject empty, padded, or oversized team references before passing them to team lookup paths.
	if value == "" || strings.TrimSpace(value) != value || utf8.RuneCountInString(value) > maxSlugAndVersionChars {
		return false
	}
	// Reject control characters and embedded whitespace so team slugs stay canonical.
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// parseCapabilityEntriesMap validates the non-empty, bounded `entries` map of a capability manifest.
func parseCapabilityEntriesMap(raw json.RawMessage) (map[string]CapabilityEntryManifest, error) {
	rawEntries, err := decodeJSONObjectRaw(raw)
	// Entries must be a JSON object mapping entry names to descriptors.
	if err != nil {
		return nil, fmt.Errorf("%w: invalid entries map", ErrInvalidCapabilityManifest)
	}
	// Require at least one entry and enforce the Engine per-app entry ceiling.
	if len(rawEntries) == 0 || len(rawEntries) > MaxCapabilityEntries {
		return nil, fmt.Errorf("%w: entries count out of bounds", ErrInvalidCapabilityManifest)
	}
	entries := make(map[string]CapabilityEntryManifest, len(rawEntries))
	for entryName, entryRaw := range rawEntries {
		entry, entryErr := parseCapabilityEntryManifest(entryName, entryRaw)
		// Abort manifest parsing if any single exported entry violates schema or operation rules.
		if entryErr != nil {
			return nil, entryErr
		}
		entries[entryName] = entry
	}
	return entries, nil
}

// parseCapabilityEntryManifest validates one entry descriptor inside a serialized capability manifest.
func parseCapabilityEntryManifest(entryName string, raw json.RawMessage) (CapabilityEntryManifest, error) {
	// Reject malformed or reserved entry names immediately.
	if err := ValidateCapabilityEntryName(entryName); err != nil {
		return CapabilityEntryManifest{}, err
	}
	fields, err := decodeStrictJSONObject(raw, allowedManifestEntryKeys)
	// Reject non-objects and retired or unknown entry fields.
	if err != nil {
		return CapabilityEntryManifest{}, fmt.Errorf("%w: invalid entry descriptor", ErrInvalidCapabilityManifest)
	}
	var description string
	// Description is optional, but when present must be a non-empty bounded string (never null or blank).
	if rawDesc, present := fields["description"]; present {
		desc, descErr := decodeStrictString(rawDesc)
		// Reject null, blank, non-string, or oversized descriptions.
		if descErr != nil || strings.TrimSpace(desc) == "" || utf8.RuneCountInString(desc) > maxDescriptionChars {
			return CapabilityEntryManifest{}, fmt.Errorf("%w: invalid entry description", ErrInvalidCapabilityManifest)
		}
		description = desc
	}
	idempotency, err := decodeStrictString(fields["idempotency"])
	// Require explicit canonical idempotency policy in serialized manifests with no silent default.
	if err != nil || !isValidIdempotencyMode(idempotency) {
		return CapabilityEntryManifest{}, fmt.Errorf("%w: invalid entry idempotency", ErrInvalidCapabilityManifest)
	}
	inputSchema, err := validateManifestSchema(fields["inputSchema"])
	// Reject invalid or non-object entry input schemas fail-closed.
	if err != nil {
		return CapabilityEntryManifest{}, err
	}
	outputSchema, err := validateManifestSchema(fields["outputSchema"])
	// Reject invalid or non-object entry output schemas fail-closed.
	if err != nil {
		return CapabilityEntryManifest{}, err
	}
	operations, err := parseManifestOperations(fields["operations"])
	// Reject missing, malformed, or duplicate entry operation grants fail-closed.
	if err != nil {
		return CapabilityEntryManifest{}, err
	}
	return CapabilityEntryManifest{
		Description:  description,
		Idempotency:  idempotency,
		InputSchema:  inputSchema,
		OutputSchema: outputSchema,
		Operations:   operations,
	}, nil
}

// parseManifestOperations decodes and validates an explicit JSON array of flat-catalog operation keys.
func parseManifestOperations(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	// Operations must be an explicit JSON array (empty [] is valid; omitted or null is rejected).
	if len(trimmed) < 2 || trimmed[0] != '[' {
		return nil, fmt.Errorf("%w: operations must be a JSON array", ErrInvalidCapabilityManifest)
	}
	var items []json.RawMessage
	// Fail closed if the array bytes cannot be decoded into element slices.
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("%w: invalid operations array", ErrInvalidCapabilityManifest)
	}
	// Reject oversized operation lists before decoding individual entries.
	if len(items) > MaxOperationsPerEntry {
		return nil, fmt.Errorf("%w: operations count exceeds limit", ErrInvalidCapabilityManifest)
	}
	ops := make([]string, 0, len(items))
	for _, item := range items {
		op, err := decodeStrictString(item)
		// Every element must be a JSON string rather than null, number, or object.
		if err != nil {
			return nil, fmt.Errorf("%w: operation entry must be a string", ErrInvalidCapabilityManifest)
		}
		ops = append(ops, op)
	}
	return validateOperationSlice(ops)
}

// validateOperationSlice validates, rejects duplicates in, and canonically sorts an entry's operation list.
func validateOperationSlice(ops []string) ([]string, error) {
	// Reject oversized operation lists even on in-memory manifests.
	if len(ops) > MaxOperationsPerEntry {
		return nil, fmt.Errorf("%w: operations count exceeds limit", ErrInvalidCapabilityManifest)
	}
	seen := make(map[string]struct{}, len(ops))
	canonical := make([]string, 0, len(ops))
	for _, op := range ops {
		// Every operation must satisfy flat-catalog syntax rules.
		if ValidateCatalogOperation(op) != nil {
			return nil, fmt.Errorf("%w: invalid catalog operation", ErrInvalidCapabilityManifest)
		}
		// Duplicate operation entries indicate corrupted or forged manifests.
		if _, dup := seen[op]; dup {
			return nil, fmt.Errorf("%w: duplicate catalog operation", ErrInvalidCapabilityManifest)
		}
		seen[op] = struct{}{}
		canonical = append(canonical, op)
	}
	sort.Strings(canonical)
	return canonical, nil
}

// validateManifestSchema verifies a manifest schema is a valid, locally resolvable JSON Schema object root.
func validateManifestSchema(raw json.RawMessage) (json.RawMessage, error) {
	// Bound schema size before copying or parsing even when called via in-memory ValidateCapabilityEntryManifest.
	if len(raw) == 0 || len(raw) > MaxManifestBytes {
		return nil, fmt.Errorf("%w: schema size out of bounds", ErrInvalidCapabilityManifest)
	}
	objBytes, err := extractJSONObjectBytes(raw)
	// Capability input and output schemas must always be JSON objects.
	if err != nil {
		return nil, fmt.Errorf("%w: schema must be a JSON object", ErrInvalidCapabilityManifest)
	}
	// Reject duplicate keys and excessive nesting even for caller-constructed in-memory entry manifests.
	if err := validateStrictJSONDocument(objBytes); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCapabilityManifest, err)
	}
	var schema jsonschema.Schema
	// Reject malformed JSON Schema keywords before local resolution.
	if json.Unmarshal(objBytes, &schema) != nil {
		return nil, fmt.Errorf("%w: invalid JSON schema", ErrInvalidCapabilityManifest)
	}
	// Require an explicit object root to match runtime and MCP named-field contracts.
	if schema.Type != "object" {
		return nil, fmt.Errorf("%w: schema root type must be object", ErrInvalidCapabilityManifest)
	}
	// Resolve strictly without external loaders so untrusted manifests can never trigger remote $ref fetches.
	if _, err := schema.Resolve(nil); err != nil {
		return nil, fmt.Errorf("%w: unresolvable JSON schema", ErrInvalidCapabilityManifest)
	}
	return objBytes, nil
}

// parseCatalogSelector validates optional non-secret selector overrides inside a catalog_call payload.
func parseCatalogSelector(raw json.RawMessage) (*CatalogCallSelector, error) {
	fields, err := decodeStrictJSONObject(raw, allowedSelectorKeys)
	// Reject null, non-object, or unknown selector keys fail-closed.
	if err != nil {
		return nil, fmt.Errorf("%w: invalid selector", ErrInvalidCatalogCall)
	}
	selector := &CatalogCallSelector{}
	for key, valRaw := range fields {
		val, err := decodeStrictString(valRaw)
		// Reject non-string, empty, padded, overly long, or control-character selector values.
		if err != nil || !isValidSelectorValue(val) {
			return nil, fmt.Errorf("%w: invalid selector field", ErrInvalidCatalogCall)
		}
		// Assign validated routing fields without exposing unexpected keys.
		switch key {
		case "environment":
			selector.Environment = val
		case "endUserRef":
			selector.EndUserRef = val
		case "authType":
			selector.AuthType = val
		case "authName":
			selector.AuthName = val
		case "resourceId":
			selector.ResourceID = val
		}
	}
	return selector, nil
}

// parseCatalogPagination validates the optional pagination ceiling inside a catalog_call payload.
func parseCatalogPagination(raw json.RawMessage) (*CatalogCallPagination, error) {
	fields, err := decodeStrictJSONObject(raw, allowedPaginationKeys)
	// Reject null, non-object, or unknown pagination keys fail-closed.
	if err != nil {
		return nil, fmt.Errorf("%w: invalid pagination", ErrInvalidCatalogCall)
	}
	maxPages, err := decodeExactUint(fields["maxPages"])
	// Match @fused/runtime uint32 positive bounds (1..0xffffffff).
	if err != nil || maxPages < 1 || maxPages > math.MaxUint32 {
		return nil, fmt.Errorf("%w: invalid pagination maxPages", ErrInvalidCatalogCall)
	}
	return &CatalogCallPagination{MaxPages: uint32(maxPages)}, nil
}

// parseCatalogIdempotencyKey validates an explicit caller-supplied step idempotency key.
func parseCatalogIdempotencyKey(raw json.RawMessage) (string, error) {
	key, err := decodeStrictString(raw)
	// Reject non-string, empty, overly long, whitespace-containing, or control-character keys.
	if err != nil || len(key) == 0 || len(key) > maxIdempotencyKeyChars || hasWhitespaceOrControl(key) {
		return "", fmt.Errorf("%w: invalid idempotencyKey", ErrInvalidCatalogCall)
	}
	return key, nil
}

// isValidIdempotencyMode reports whether mode is one of the three canonical v1 capability idempotency policies.
func isValidIdempotencyMode(mode string) bool {
	// Admit only the three closed-set v1 idempotency policy values.
	switch mode {
	case CapabilityIdempotencyOn, CapabilityIdempotencyOff, CapabilityIdempotencyRequired:
		return true
	default:
		return false
	}
}

// isValidSelectorValue checks selector string bounds, trimming, and ASCII control-character exclusion.
func isValidSelectorValue(value string) bool {
	// Reject empty, padded, or overly long selector strings to match @fused/runtime rules.
	if len(value) == 0 || utf8.RuneCountInString(value) > maxSelectorChars || strings.TrimSpace(value) != value {
		return false
	}
	return !hasASCIIControl(value)
}

// hasASCIIControl reports whether text contains ASCII C0 controls or DEL.
func hasASCIIControl(text string) bool {
	for i := 0; i < len(text); i++ {
		// ASCII control bytes must never enter routing headers or idempotency keys.
		if text[i] < 0x20 || text[i] == 0x7f {
			return true
		}
	}
	return false
}

// hasWhitespaceOrControl reports whether text contains any Unicode whitespace or ASCII control character.
func hasWhitespaceOrControl(text string) bool {
	// Reject ASCII control characters first in a linear byte check.
	if hasASCIIControl(text) {
		return true
	}
	for _, r := range text {
		// Reject any whitespace so replay hashing matches HTTP header rules.
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// validateStrictJSONDocument validates JSON syntax, nesting depth, duplicate-key absence, and EOF finality.
func validateStrictJSONDocument(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	// Walk every JSON value to reject duplicate keys and excessive nesting depth.
	if err := validateStrictJSONValue(dec, 0); err != nil {
		return err
	}
	// Reject trailing tokens appended after the primary JSON value.
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

// validateStrictJSONValue recursively validates one JSON token tree for duplicate keys and depth limits.
func validateStrictJSONValue(dec *json.Decoder, depth int) error {
	// Bound recursion depth to prevent stack exhaustion on adversarial payloads.
	if depth > maxJSONNestingDepth {
		return errors.New("JSON nesting depth exceeded")
	}
	tok, err := dec.Token()
	// Malformed or truncated JSON must abort strict token validation immediately.
	if err != nil {
		return errors.New("malformed JSON")
	}
	delim, ok := tok.(json.Delim)
	// Scalar primitives need no further structural recursion.
	if !ok {
		return nil
	}
	// Recurse only into JSON objects and arrays while rejecting unexpected delimiters.
	switch delim {
	case '{':
		return validateStrictJSONObjectTokens(dec, depth+1)
	case '[':
		return validateStrictJSONArrayTokens(dec, depth+1)
	default:
		return errors.New("unexpected JSON delimiter")
	}
}

// validateStrictJSONObjectTokens enforces unique own keys inside one JSON object token stream.
func validateStrictJSONObjectTokens(dec *json.Decoder, depth int) error {
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		// Fail closed on truncated or corrupted object key tokens.
		if err != nil {
			return errors.New("malformed JSON object key")
		}
		key, ok := keyTok.(string)
		// JSON object keys must always decode as strings.
		if !ok {
			return errors.New("non-string JSON object key")
		}
		// Reject duplicate object keys so shadowed fields cannot bypass validation.
		if _, dup := seen[key]; dup {
			return errors.New("duplicate JSON object key")
		}
		seen[key] = struct{}{}
		// Validate each nested value recursively under the shared nesting depth ceiling.
		if err := validateStrictJSONValue(dec, depth); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	// Ensure the object closes cleanly with a matching brace.
	if err != nil || endTok != json.Delim('}') {
		return errors.New("unterminated JSON object")
	}
	return nil
}

// validateStrictJSONArrayTokens walks all elements of one JSON array token stream under the depth ceiling.
func validateStrictJSONArrayTokens(dec *json.Decoder, depth int) error {
	for dec.More() {
		// Validate every array element recursively for duplicate nested object keys and depth bounds.
		if err := validateStrictJSONValue(dec, depth); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	// Ensure the array closes cleanly with a matching bracket.
	if err != nil || endTok != json.Delim(']') {
		return errors.New("unterminated JSON array")
	}
	return nil
}

// decodeJSONObjectRaw unmarshals a JSON object into a key-to-raw-value map while rejecting null and non-objects.
func decodeJSONObjectRaw(raw json.RawMessage) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	// Guard against JSON null or non-object tokens, which encoding/json would silently unmarshal as nil maps.
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return nil, errors.New("expected JSON object")
	}
	var fields map[string]json.RawMessage
	// Reject malformed JSON object bytes that fail map decoding.
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		return nil, errors.New("expected JSON object")
	}
	return fields, nil
}

// decodeStrictJSONObject decodes a JSON object and fails closed if any key is outside allowedKeys.
func decodeStrictJSONObject(raw json.RawMessage, allowedKeys map[string]struct{}) (map[string]json.RawMessage, error) {
	fields, err := decodeJSONObjectRaw(raw)
	// Fail closed when the raw payload is not a valid JSON object.
	if err != nil {
		return nil, err
	}
	for key := range fields {
		// Reject unknown and retired keys without echoing untrusted key strings into logs or errors.
		if _, ok := allowedKeys[key]; !ok {
			return nil, errors.New("unexpected field")
		}
	}
	return fields, nil
}

// extractJSONObjectBytes validates that raw holds a JSON object and returns a defensive trimmed copy.
func extractJSONObjectBytes(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	// Guard against missing, null, array, or scalar values before copying.
	if len(trimmed) < 2 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, errors.New("expected JSON object")
	}
	copied := make([]byte, len(trimmed))
	copy(copied, trimmed)
	return json.RawMessage(copied), nil
}

// decodeStrictString decodes a JSON string token while rejecting missing, null, or non-string values.
func decodeStrictString(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	// Guard against null or non-string JSON tokens before unmarshaling.
	if len(trimmed) < 2 || trimmed[0] != '"' {
		return "", errors.New("expected JSON string")
	}
	var out string
	// Reject invalid JSON escape sequences or malformed string literals.
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return "", errors.New("expected JSON string")
	}
	return out, nil
}

// decodeExactUint parses an exact non-negative JSON integer token while rejecting floats, negatives, and strings.
func decodeExactUint(raw json.RawMessage) (uint64, error) {
	trimmed := bytes.TrimSpace(raw)
	// Require exact base-10 unsigned integer syntax with no decimals, quotes, or sign prefixes.
	if !unsignedIntPattern.Match(trimmed) {
		return 0, errors.New("expected unsigned integer")
	}
	return strconv.ParseUint(string(trimmed), 10, 64)
}
