package api

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/connectionprofile"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/google/uuid"
)

const (
	// UnifiedAppManifestV2SchemaVersion pins the closed Manifest v2 wire contract version.
	UnifiedAppManifestV2SchemaVersion = 2
	// MaxManifestV2Operations mirrors the Engine per-app endpoint pin ceiling.
	MaxManifestV2Operations = maxUnifiedAppSelectedOperations
	// MaxManifestV2SearchablePaths bounds indexed data paths declared per Manifest v2 entry.
	MaxManifestV2SearchablePaths = 32
	// MaxManifestV2Bytes reuses the shared canonical JSON ordinary input limit (1 MiB).
	MaxManifestV2Bytes = canonicaljson.MaxInputBytes
)

const (
	ManifestV2ErrTooLarge                = "manifest_too_large"
	ManifestV2ErrInvalidJSON             = "invalid_json"
	ManifestV2ErrUnsupportedSchema       = "unsupported_schema_version"
	ManifestV2ErrUnknownField            = "unknown_field"
	ManifestV2ErrInvalidField            = "invalid_field"
	ManifestV2ErrDuplicateServiceLocalID = "duplicate_service_local_id"
	ManifestV2ErrDuplicateOperationID    = "duplicate_operation_id"
	ManifestV2ErrDuplicateOperation      = "duplicate_operation"
	ManifestV2ErrTooManyOperations       = "too_many_operations"
	ManifestV2ErrDuplicateAppLocalID     = "duplicate_app_local_id"
	ManifestV2ErrDuplicateEntryID        = "duplicate_entry_id"
	ManifestV2ErrDuplicateTriggerID      = "duplicate_trigger_id"
	ManifestV2ErrDuplicateLifecycle      = "duplicate_lifecycle_binding"
	ManifestV2ErrDanglingServiceLocalID  = "dangling_service_local_id"
	ManifestV2ErrDanglingOperationID     = "dangling_operation_id"
	ManifestV2ErrDanglingExportEntry     = "dangling_export_entry"
	ManifestV2ErrDanglingEntryID         = "dangling_entry_id"
	ManifestV2ErrDanglingAppExport       = "dangling_app_export"
	ManifestV2ErrEntryCallCycle          = "entry_call_cycle"
	ManifestV2ErrInvalidSearchablePath   = "invalid_searchable_path"
	ManifestV2ErrSnapshotWithoutRecovery = "snapshot_without_recovery"
	ManifestV2ErrProtectedDefaultHeader  = "protected_default_header"
	ManifestV2ErrInvalidDefaultHeader    = "invalid_default_header"
	ManifestV2ErrPrototypeExportKey      = "prototype_export_key"
	ManifestV2ErrInvalidExportKey        = "invalid_export_key"
	ManifestV2ErrAmbiguousExportPath     = "ambiguous_export_path"
)

// ErrUnifiedAppV2NotServable blocks live invocation of stored v2 manifests until Phase 1 enables per-entry enforcement.
var ErrUnifiedAppV2NotServable = errors.New("unified app manifest v2 is not servable before phase 1 enforcement")

var (
	manifestV2ExportPathPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)
	manifestV2PrototypeSegments = map[string]struct{}{
		"__proto__":   {},
		"constructor": {},
		"prototype":   {},
	}
	manifestV2ReservedExportControls = map[string]struct{}{
		"then":                 {},
		"toString":             {},
		"valueOf":              {},
		"hasOwnProperty":       {},
		"isPrototypeOf":        {},
		"propertyIsEnumerable": {},
		"toLocaleString":       {},
	}
)

// ManifestV2ValidationError reports a stable machine-readable rejection code alongside its field path.
type ManifestV2ValidationError struct {
	Code    string
	Field   string
	Message string
}

// Error formats a concise operator diagnostic while keeping Code authoritative for callers and fixtures.
func (e *ManifestV2ValidationError) Error() string {
	// Include field context when present so authors can locate the offending manifest member quickly.
	if e.Field != "" {
		return fmt.Sprintf("%s (%s): %s", e.Code, e.Field, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// newManifestV2Error builds a typed validation error with a stable contract code.
func newManifestV2Error(code, field, message string) error {
	return &ManifestV2ValidationError{Code: code, Field: field, Message: message}
}

// UnifiedAppManifestV2 is the immutable compiled contract for a Fused App version.
type UnifiedAppManifestV2 struct {
	SchemaVersion int                          `json:"schemaVersion"`
	App           ManifestV2AppMetadata        `json:"app"`
	Services      []ManifestV2ServiceBinding   `json:"services"`
	Operations    []ManifestV2OperationPin     `json:"operations"`
	Apps          []ManifestV2AppDependency    `json:"apps"`
	Entries       []ManifestV2EntryDefinition  `json:"entries"`
	Exports       map[string]string            `json:"exports"`
	Triggers      []ManifestV2TriggerBinding   `json:"triggers"`
	Lifecycle     []ManifestV2LifecycleBinding `json:"lifecycle"`
	Delivery      ManifestV2DeliveryConfig     `json:"delivery"`
}

// ManifestV2AppMetadata identifies the compiled app package and source provenance.
type ManifestV2AppMetadata struct {
	Name             string `json:"name"`
	Version          string `json:"version"`
	OwnerRef         string `json:"ownerRef,omitempty"`
	SourceSetDigest  string `json:"sourceSetDigest"`
	CompilerRevision string `json:"compilerRevision"`
}

// ManifestV2ServiceBinding pins one logical service alias to an immutable Registry contract version.
type ManifestV2ServiceBinding struct {
	LocalID          string            `json:"localId"`
	ServiceKey       string            `json:"serviceKey"`
	ServiceID        string            `json:"serviceId"`
	ServiceVersionID string            `json:"serviceVersionId"`
	ContractDigest   string            `json:"contractDigest"`
	ParentServiceRef string            `json:"parentServiceRef,omitempty"`
	ParentLineage    []string          `json:"parentLineage,omitempty"`
	AuthPolicy       map[string]any    `json:"authPolicy,omitempty"`
	DefaultHeaders   map[string]string `json:"defaultHeaders,omitempty"`
	DynamicHeaders   map[string]string `json:"dynamicHeaders,omitempty"`
	BucketRef        string            `json:"bucketRef,omitempty"`
	CompiledPolicy   map[string]any    `json:"compiledPolicy,omitempty"`
}

// ManifestV2OperationPin records one exact, deduplicated provider operation identity.
type ManifestV2OperationPin struct {
	ID               string         `json:"id"`
	ServiceLocalID   string         `json:"serviceLocalId"`
	Service          string         `json:"service"`
	Operation        string         `json:"operation"`
	StableKey        string         `json:"stableKey"`
	ServiceID        string         `json:"serviceId"`
	ServiceVersionID string         `json:"serviceVersionId"`
	EndpointID       string         `json:"endpointId"`
	Protocol         string         `json:"protocol"`
	ProtocolMeta     map[string]any `json:"protocolMeta,omitempty"`
	ContractDigest   string         `json:"contractDigest"`
	Selectors        map[string]any `json:"selectors,omitempty"`
	Policy           map[string]any `json:"policy,omitempty"`
}

// ManifestV2AppDependency pins one cross-app dependency and the exports this app is authorized to call.
type ManifestV2AppDependency struct {
	LocalID           string   `json:"localId"`
	Name              string   `json:"name"`
	TargetFamilyID    string   `json:"targetFamilyId"`
	VersionConstraint string   `json:"versionConstraint"`
	ContractDigest    string   `json:"contractDigest"`
	CalledExports     []string `json:"calledExports"`
}

// ManifestV2RecoveryPolicy defines bounded retry behavior for durable app entries.
type ManifestV2RecoveryPolicy struct {
	Mode           string `json:"mode"`
	MaxAttempts    int    `json:"maxAttempts"`
	BackoffSeconds int    `json:"backoffSeconds"`
}

// ManifestV2SourceSpan locates an authored entry declaration for diagnostics and review.
type ManifestV2SourceSpan struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// ManifestV2EntryDefinition describes one callable, native, trigger, or lifecycle unit inside the app.
type ManifestV2EntryDefinition struct {
	ID                     string                    `json:"id"`
	Kind                   string                    `json:"kind"`
	HandlerID              string                    `json:"handlerId,omitempty"`
	NativeOperationID      string                    `json:"nativeOperationId,omitempty"`
	InputSchema            map[string]any            `json:"inputSchema"`
	OutputSchema           map[string]any            `json:"outputSchema"`
	Description            string                    `json:"description,omitempty"`
	Searchable             []string                  `json:"searchable,omitempty"`
	Idempotency            string                    `json:"idempotency"`
	Recovery               *ManifestV2RecoveryPolicy `json:"recovery,omitempty"`
	Snapshot               bool                      `json:"snapshot,omitempty"`
	DirectOperationIds     []string                  `json:"directOperationIds"`
	TransitiveOperationIds []string                  `json:"transitiveOperationIds"`
	CalledAppExports       []string                  `json:"calledAppExports"`
	ApprovedEntryCalls     []string                  `json:"approvedEntryCalls"`
	SourceSpan             ManifestV2SourceSpan      `json:"sourceSpan"`
	DataCapabilities       []string                  `json:"dataCapabilities,omitempty"`
}

// ManifestV2TriggerBinding attaches an event or schedule source to a validated handler entry.
type ManifestV2TriggerBinding struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"`
	SourceRef      string   `json:"sourceRef"`
	EventName      string   `json:"eventName,omitempty"`
	Scope          string   `json:"scope,omitempty"`
	HandlerEntryID string   `json:"handlerEntryId"`
	OperationIDs   []string `json:"operationIds"`
}

// ManifestV2LifecycleBinding attaches a service lifecycle hook to a validated handler entry.
type ManifestV2LifecycleBinding struct {
	Phase          string   `json:"phase"`
	ServiceLocalID string   `json:"serviceLocalId"`
	HandlerEntryID string   `json:"handlerEntryId"`
	OperationIDs   []string `json:"operationIds"`
}

// ManifestV2MCPDeliveryConfig configures optional MCP exposure for the compiled public surface.
type ManifestV2MCPDeliveryConfig struct {
	Enabled     bool   `json:"enabled"`
	Description string `json:"description,omitempty"`
}

// ManifestV2SDKDeliveryConfig lists generated client SDK target languages.
type ManifestV2SDKDeliveryConfig struct {
	Languages []string `json:"languages"`
}

// ManifestV2DeliveryConfig declares the immutable delivery adapters enabled for this app version.
type ManifestV2DeliveryConfig struct {
	Rest                 bool                         `json:"rest"`
	MCP                  *ManifestV2MCPDeliveryConfig `json:"mcp,omitempty"`
	SDK                  *ManifestV2SDKDeliveryConfig `json:"sdk,omitempty"`
	PublicContractDigest string                       `json:"publicContractDigest"`
}

// UnifiedAppApprovalGrant records one approved operation binding for a single compiled entry.
type UnifiedAppApprovalGrant struct {
	EntryID            string `json:"entryId"`
	OperationID        string `json:"operationId"`
	ServiceID          string `json:"serviceId"`
	StableOperationKey string `json:"stableOperationKey"`
	GrantSource        string `json:"grantSource"`
	GrantID            string `json:"grantId,omitempty"`
}

// UnifiedAppApprovalRecord is the Engine-owned sealed approval payload attached to a v2 bundle.
// It intentionally omits approvalDigest so the digest never becomes self-referential.
type UnifiedAppApprovalRecord struct {
	SchemaVersion    int                       `json:"schemaVersion"`
	ManifestDigest   string                    `json:"manifestDigest"`
	BundleDigest     string                    `json:"bundleDigest"`
	SourceSetDigest  string                    `json:"sourceSetDigest"`
	LockDigest       string                    `json:"lockDigest"`
	CompilerRevision string                    `json:"compilerRevision"`
	OwnerType        string                    `json:"ownerType"`
	OwnerID          string                    `json:"ownerId"`
	ApprovalRevision int                       `json:"approvalRevision"`
	Grants           []UnifiedAppApprovalGrant `json:"grants"`
}

// CanonicalManifestV2Digest validates raw Manifest v2 JSON and returns its lowercase sha256 digest
// over fused-canonical-json-v1 bytes without canonicalizing the input twice.
func CanonicalManifestV2Digest(raw []byte) (string, error) {
	// Reject invalid manifests and capture the already-canonicalized wire bytes in a single pass.
	_, canonical, err := parseUnifiedAppManifestV2Canonical(raw)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(canonical)), nil
}

// ParseUnifiedAppManifestV2 strictly decodes and validates a Manifest v2 JSON document.
func ParseUnifiedAppManifestV2(raw []byte) (*UnifiedAppManifestV2, error) {
	manifest, _, err := parseUnifiedAppManifestV2Canonical(raw)
	return manifest, err
}

// parseUnifiedAppManifestV2Canonical validates raw Manifest v2 JSON and returns both the decoded contract and canonical bytes.
func parseUnifiedAppManifestV2Canonical(raw []byte) (*UnifiedAppManifestV2, []byte, error) {
	// Enforce the 1 MiB ceiling before invoking canonicalization or decoding allocations.
	if len(raw) > MaxManifestV2Bytes {
		return nil, nil, newManifestV2Error(ManifestV2ErrTooLarge, "", fmt.Sprintf("manifest exceeds %d bytes", MaxManifestV2Bytes))
	}
	// Reuse canonicaljson to enforce UTF-8, single-value, depth, number, and duplicate-key rules in one pass.
	canonical, err := canonicaljson.Canonicalize(raw)
	if err != nil {
		return nil, nil, newManifestV2Error(ManifestV2ErrInvalidJSON, "", err.Error())
	}
	// Reuse the shared header parser on raw bytes that passed canonicaljson validation so non-integer spellings fail explicitly.
	version, err := parseRawSchemaVersion(raw)
	if err != nil {
		return nil, nil, err
	}
	// Only schemaVersion 2 is accepted by the v2 manifest decoder.
	if version != UnifiedAppManifestV2SchemaVersion {
		return nil, nil, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", "schemaVersion must be integer 2")
	}
	manifest, err := parseUnifiedAppManifestV2AfterHeader(raw)
	if err != nil {
		return nil, nil, err
	}
	return manifest, canonical, nil
}

// parseUnifiedAppManifestV2AfterHeader runs strict decoding, raw optional checks, and semantic validation
// after callers have already validated byte size, canonical JSON syntax, and integer schemaVersion 2.
func parseUnifiedAppManifestV2AfterHeader(raw []byte) (*UnifiedAppManifestV2, error) {
	var manifest UnifiedAppManifestV2
	// Decode raw bytes (not canonical scientific notation) via strictjson so Go int fields receive original integer literals.
	if err := decodeStrictManifestV2(raw, &manifest); err != nil {
		return nil, err
	}
	// Inspect raw JSON keys before struct-level checks because Go drops explicit null and "" distinctions on value fields.
	if err := checkManifestV2RawOptionals(raw); err != nil {
		return nil, err
	}
	// Enforce cross-reference, uniqueness, security, and bounds invariants on the decoded contract.
	if err := validateUnifiedAppManifestV2(&manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// SealUnifiedAppApprovalRecord validates, canonicalizes, and hashes an Engine-owned approval record.
func SealUnifiedAppApprovalRecord(record UnifiedAppApprovalRecord) (json.RawMessage, string, error) {
	// Reject incomplete or non-v2 approval records before issuing a cryptographic seal.
	if err := validateUnifiedAppApprovalRecord(&record); err != nil {
		return nil, "", err
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return nil, "", fmt.Errorf("marshal approval record: %w", err)
	}
	canonical, err := canonicaljson.Canonicalize(encoded)
	if err != nil {
		return nil, "", fmt.Errorf("canonicalize approval record: %w", err)
	}
	// Hash already-canonicalized bytes directly instead of invoking canonicalization a second time.
	return json.RawMessage(canonical), fmt.Sprintf("sha256:%x", sha256.Sum256(canonical)), nil
}

// VerifyUnifiedAppApprovalRecord validates a sealed approval record and binds it to exact bundle and manifest digests.
func VerifyUnifiedAppApprovalRecord(recordJSON []byte, digest, expectedBundleDigest, expectedManifestDigest string) (*UnifiedAppApprovalRecord, error) {
	// Reject empty or oversized records before allocating JSON parser state.
	if len(recordJSON) == 0 || len(recordJSON) > canonicaljson.MaxInputBytes {
		return nil, errors.New("approval record size is invalid")
	}
	// Require canonical sha256 digest syntax on both pinned artifact identities before inspecting the record.
	if !store.IsCanonicalUnifiedAppBundleDigest(expectedBundleDigest) ||
		!store.IsCanonicalUnifiedAppBundleDigest(expectedManifestDigest) {
		return nil, errors.New("approval digest format is invalid")
	}
	// Reuse the store verifier so digest syntax, canonical JSON rules, object root shape, and constant-time equality run in one pass.
	if err := store.VerifyUnifiedAppApprovalDigest(json.RawMessage(recordJSON), digest); err != nil {
		return nil, fmt.Errorf("approval record digest verification failed: %w", err)
	}
	// Reuse the shared header parser on raw bytes that passed canonicaljson validation to enforce literal integer schemaVersion 2.
	version, err := parseRawSchemaVersion(recordJSON)
	if err != nil {
		return nil, err
	}
	// Reject non-v2 approval envelopes even when their digest verifies.
	if version != UnifiedAppManifestV2SchemaVersion {
		return nil, newManifestV2Error(ManifestV2ErrUnsupportedSchema, "schemaVersion", "schemaVersion must be integer 2")
	}
	var record UnifiedAppApprovalRecord
	// Reuse strictjson so unknown fields (including a self-referential approvalDigest) are rejected.
	if err := strictjson.Decode(recordJSON, &record, "unified app approval record"); err != nil {
		return nil, fmt.Errorf("approval record decode failed: %w", err)
	}
	if err := validateUnifiedAppApprovalRecord(&record); err != nil {
		return nil, err
	}
	// Bind the sealed record to the exact bundle bytes and compiled manifest being verified.
	if subtle.ConstantTimeCompare([]byte(record.BundleDigest), []byte(expectedBundleDigest)) != 1 {
		return nil, errors.New("approval record bundle digest mismatch")
	}
	if subtle.ConstantTimeCompare([]byte(record.ManifestDigest), []byte(expectedManifestDigest)) != 1 {
		return nil, errors.New("approval record manifest digest mismatch")
	}
	return &record, nil
}

// validateUnifiedAppApprovalRecord enforces closed schemaVersion 2, digest syntax, owner metadata, and grant fields.
func validateUnifiedAppApprovalRecord(record *UnifiedAppApprovalRecord) error {
	// Reject non-v2 approval records so future or legacy shapes cannot bypass grant checks.
	if record.SchemaVersion != UnifiedAppManifestV2SchemaVersion {
		return errors.New("approval record schemaVersion must be 2")
	}
	// Both artifact digests must use canonical sha256 syntax before constant-time comparison.
	if !store.IsCanonicalUnifiedAppBundleDigest(record.ManifestDigest) ||
		!store.IsCanonicalUnifiedAppBundleDigest(record.BundleDigest) {
		return errors.New("approval record manifestDigest and bundleDigest must be canonical sha256 digests")
	}
	// Provenance and ownership fields keep every seal attributable to one reviewed build and owner.
	if !isNonEmptyTrimmed(record.SourceSetDigest) || !isNonEmptyTrimmed(record.LockDigest) ||
		!isNonEmptyTrimmed(record.CompilerRevision) || !isNonEmptyTrimmed(record.OwnerType) ||
		!isNonEmptyTrimmed(record.OwnerID) {
		return errors.New("approval record provenance and owner fields are required")
	}
	// Revisions are strictly 1-based so zero-valued structs cannot pass validation.
	if record.ApprovalRevision < 1 {
		return errors.New("approval record approvalRevision must be >= 1")
	}
	// Require an explicit slice so omitted grants cannot masquerade as an approved zero-grant policy.
	if record.Grants == nil {
		return errors.New("approval record grants array is required")
	}
	for i, grant := range record.Grants {
		// Every grant must identify entry, operation, stable key, and grant provenance.
		if !isNonEmptyTrimmed(grant.EntryID) || !isNonEmptyTrimmed(grant.OperationID) ||
			!isNonEmptyTrimmed(grant.StableOperationKey) || !isNonEmptyTrimmed(grant.GrantSource) {
			return fmt.Errorf("approval record grants[%d] is missing required fields", i)
		}
		// Service identities are pinned strictly by UUID.
		if !isValidUUID(grant.ServiceID) {
			return fmt.Errorf("approval record grants[%d].serviceId must be a valid UUID", i)
		}
	}
	return nil
}

// joinManifestField formats a dotted diagnostic path without producing leading dots for root keys.
func joinManifestField(prefix, key string) string {
	// Root-level members omit the separator so diagnostics stay concise and match TS field paths.
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

// isRawJSONNull reports whether a raw JSON value trims to the literal null token.
func isRawJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// decodeRawObjectMap unmarshals a raw JSON value into a key-to-RawMessage map, rejecting non-objects.
func decodeRawObjectMap(raw json.RawMessage, field string) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	// Non-object or null values cannot carry keyed manifest sections.
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, newManifestV2Error(ManifestV2ErrInvalidField, field, "expected a JSON object")
	}
	return obj, nil
}

// decodeRawArrayItems unmarshals a raw JSON value into raw element slices, rejecting non-arrays.
func decodeRawArrayItems(raw json.RawMessage, field string) ([]json.RawMessage, error) {
	var items []json.RawMessage
	// Non-array or null values cannot represent required or declared list sections.
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, newManifestV2Error(ManifestV2ErrInvalidField, field, "expected an array")
	}
	return items, nil
}

// rejectRawNullKeys rejects explicit JSON null on optional structured or scalar keys.
func rejectRawNullKeys(obj map[string]json.RawMessage, field string, keys ...string) error {
	for _, key := range keys {
		raw, present := obj[key]
		// Omitted keys are valid; explicit null blurs omitted vs declared optional sections.
		if present && isRawJSONNull(raw) {
			return newManifestV2Error(ManifestV2ErrInvalidField, joinManifestField(field, key), key+" must not be null")
		}
	}
	return nil
}

// checkRawOptionalNonEmptyStrings rejects null, non-string, empty, or whitespace values on present optional strings.
func checkRawOptionalNonEmptyStrings(obj map[string]json.RawMessage, field string, keys ...string) error {
	for _, key := range keys {
		raw, present := obj[key]
		// Absent optional string keys remain valid under the schema.
		if !present {
			continue
		}
		targetField := joinManifestField(field, key)
		// Explicit null cannot substitute for omission on optional identifiers.
		if isRawJSONNull(raw) {
			return newManifestV2Error(ManifestV2ErrInvalidField, targetField, key+" must be a non-empty string")
		}
		var val string
		// Non-string or blank values violate minLength and trimmed-identifier parity with TS.
		if err := json.Unmarshal(raw, &val); err != nil || !isNonEmptyTrimmed(val) {
			return newManifestV2Error(ManifestV2ErrInvalidField, targetField, key+" must be a non-empty string")
		}
	}
	return nil
}

// checkRawOptionalNonEmptyStringSlice rejects explicit null and blank/null items on present string arrays.
func checkRawOptionalNonEmptyStringSlice(obj map[string]json.RawMessage, field, key string) error {
	raw, present := obj[key]
	// Absent optional arrays impose no entries.
	if !present {
		return nil
	}
	targetField := joinManifestField(field, key)
	items, err := decodeRawArrayItems(raw, targetField)
	// Reject explicit null or non-array payloads before element inspection.
	if err != nil {
		return err
	}
	for i, elem := range items {
		elemField := fmt.Sprintf("%s[%d]", targetField, i)
		// Go would decode JSON null into "" inside []string, so inspect raw element tokens directly.
		if isRawJSONNull(elem) {
			return newManifestV2Error(ManifestV2ErrInvalidField, elemField, "expected a non-empty string")
		}
		var val string
		// Enforce non-empty trimmed strings on every element to match TS and schema minLength.
		if err := json.Unmarshal(elem, &val); err != nil || !isNonEmptyTrimmed(val) {
			return newManifestV2Error(ManifestV2ErrInvalidField, elemField, "expected a non-empty string")
		}
	}
	return nil
}

// checkRawOptionalStringMap rejects explicit null maps and null values inside stringMap fields.
func checkRawOptionalStringMap(obj map[string]json.RawMessage, field, key string) error {
	raw, present := obj[key]
	// Absent maps impose no header bindings.
	if !present {
		return nil
	}
	targetField := joinManifestField(field, key)
	entries, err := decodeRawObjectMap(raw, targetField)
	// Reject explicit null or non-object header maps.
	if err != nil {
		return err
	}
	for _, name := range sortedMapKeys(entries) {
		// Go decodes JSON null map values as ""; reject null explicitly to match schema stringMap.
		if isRawJSONNull(entries[name]) {
			return newManifestV2Error(ManifestV2ErrInvalidField, targetField+"."+name, "expected a string")
		}
	}
	return nil
}

// checkManifestV2RawOptionals validates raw presence/null/emptiness rules that Go struct decoding cannot distinguish.
func checkManifestV2RawOptionals(raw []byte) error {
	root, err := decodeRawObjectMap(raw, "")
	// Root validity was already checked, but guard defensively if called with non-object input.
	if err != nil {
		return err
	}
	// Check optional members across each manifest section in deterministic schema order.
	if err := checkRawAppOptionals(root["app"]); err != nil {
		return err
	}
	if err := checkRawServiceOptionals(root["services"]); err != nil {
		return err
	}
	if err := checkRawOperationOptionals(root["operations"]); err != nil {
		return err
	}
	if err := checkRawEntryOptionals(root["entries"]); err != nil {
		return err
	}
	if err := checkRawTriggerOptionals(root["triggers"]); err != nil {
		return err
	}
	return checkRawDeliveryOptionals(root["delivery"])
}

// checkRawAppOptionals rejects null or empty/whitespace app.ownerRef when explicitly present.
func checkRawAppOptionals(raw json.RawMessage) error {
	// Skip when app is absent or non-object so struct-level validation reports the missing section error.
	if len(raw) == 0 || isRawJSONNull(raw) {
		return nil
	}
	obj, err := decodeRawObjectMap(raw, "app")
	if err != nil {
		return err
	}
	return checkRawOptionalNonEmptyStrings(obj, "app", "ownerRef")
}

// checkRawServiceOptionals rejects explicit null structured members and blank optional strings on services[].
func checkRawServiceOptionals(raw json.RawMessage) error {
	// Missing or null top-level services[] is reported by validateManifestV2AppAndSections.
	if len(raw) == 0 || isRawJSONNull(raw) {
		return nil
	}
	items, err := decodeRawArrayItems(raw, "services")
	if err != nil {
		return err
	}
	for i, item := range items {
		field := fmt.Sprintf("services[%d]", i)
		obj, err := decodeRawObjectMap(item, field)
		if err != nil {
			return err
		}
		// Reject explicit null on optional object/map/array fields before struct defaults hide it.
		if err := rejectRawNullKeys(obj, field, "authPolicy", "defaultHeaders", "dynamicHeaders", "compiledPolicy", "parentLineage"); err != nil {
			return err
		}
		if err := checkRawOptionalNonEmptyStrings(obj, field, "parentServiceRef", "bucketRef"); err != nil {
			return err
		}
		if err := checkRawOptionalNonEmptyStringSlice(obj, field, "parentLineage"); err != nil {
			return err
		}
		if err := checkRawOptionalStringMap(obj, field, "defaultHeaders"); err != nil {
			return err
		}
		if err := checkRawOptionalStringMap(obj, field, "dynamicHeaders"); err != nil {
			return err
		}
	}
	return nil
}

// checkRawOperationOptionals rejects explicit null on optional operation metadata objects.
func checkRawOperationOptionals(raw json.RawMessage) error {
	// Missing or null top-level operations[] is reported by validateManifestV2AppAndSections.
	if len(raw) == 0 || isRawJSONNull(raw) {
		return nil
	}
	items, err := decodeRawArrayItems(raw, "operations")
	if err != nil {
		return err
	}
	for i, item := range items {
		field := fmt.Sprintf("operations[%d]", i)
		obj, err := decodeRawObjectMap(item, field)
		if err != nil {
			return err
		}
		// Prevent explicit null from silently decoding as a nil (omitted) policy or selector map.
		if err := rejectRawNullKeys(obj, field, "protocolMeta", "selectors", "policy"); err != nil {
			return err
		}
	}
	return nil
}

// checkRawEntryOptionals rejects explicit null structured members and blank optional identifiers on entries[].
func checkRawEntryOptionals(raw json.RawMessage) error {
	// Missing or null top-level entries[] is reported by validateManifestV2AppAndSections.
	if len(raw) == 0 || isRawJSONNull(raw) {
		return nil
	}
	items, err := decodeRawArrayItems(raw, "entries")
	if err != nil {
		return err
	}
	for i, item := range items {
		field := fmt.Sprintf("entries[%d]", i)
		obj, err := decodeRawObjectMap(item, field)
		if err != nil {
			return err
		}
		// Reject explicit null on optional objects, arrays, boolean snapshot, and prose description ("" remains valid).
		if err := rejectRawNullKeys(obj, field, "recovery", "searchable", "dataCapabilities", "snapshot", "description"); err != nil {
			return err
		}
		if err := checkRawOptionalNonEmptyStrings(obj, field, "handlerId", "nativeOperationId"); err != nil {
			return err
		}
		if err := checkRawOptionalNonEmptyStringSlice(obj, field, "dataCapabilities"); err != nil {
			return err
		}
	}
	return nil
}

// checkRawTriggerOptionals rejects null or blank optional eventName/scope strings on triggers[].
func checkRawTriggerOptionals(raw json.RawMessage) error {
	// Missing or null top-level triggers[] is reported by validateManifestV2AppAndSections.
	if len(raw) == 0 || isRawJSONNull(raw) {
		return nil
	}
	items, err := decodeRawArrayItems(raw, "triggers")
	if err != nil {
		return err
	}
	for i, item := range items {
		field := fmt.Sprintf("triggers[%d]", i)
		obj, err := decodeRawObjectMap(item, field)
		if err != nil {
			return err
		}
		if err := checkRawOptionalNonEmptyStrings(obj, field, "eventName", "scope"); err != nil {
			return err
		}
	}
	return nil
}

// checkRawDeliveryOptionals rejects explicit null on delivery.mcp, delivery.sdk, and delivery.mcp.description.
func checkRawDeliveryOptionals(raw json.RawMessage) error {
	// Missing or null delivery fails in validateManifestV2Delivery when publicContractDigest is absent.
	if len(raw) == 0 || isRawJSONNull(raw) {
		return nil
	}
	obj, err := decodeRawObjectMap(raw, "delivery")
	if err != nil {
		return err
	}
	// Reject explicit null on optional delivery adapter configs.
	if err := rejectRawNullKeys(obj, "delivery", "mcp", "sdk"); err != nil {
		return err
	}
	// If mcp is present, ensure its optional description is not explicit null (empty string remains valid).
	if rawMCP, present := obj["mcp"]; present {
		mcpObj, err := decodeRawObjectMap(rawMCP, "delivery.mcp")
		if err != nil {
			return err
		}
		if err := rejectRawNullKeys(mcpObj, "delivery.mcp", "description"); err != nil {
			return err
		}
	}
	return nil
}

// decodeStrictManifestV2 unmarshals raw bytes while rejecting unknown fields and trailing tokens.
func decodeStrictManifestV2(raw []byte, target *UnifiedAppManifestV2) error {
	if err := strictjson.Decode(raw, target, "unified app manifest v2"); err != nil {
		// Classify unknown fields separately so schema drift reports a stable contract error code.
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return newManifestV2Error(ManifestV2ErrUnknownField, "", err.Error())
		}
		return newManifestV2Error(ManifestV2ErrInvalidJSON, "", err.Error())
	}
	return nil
}

// validateUnifiedAppManifestV2 enforces cross-reference, uniqueness, security, and bounds invariants.
func validateUnifiedAppManifestV2(m *UnifiedAppManifestV2) error {
	// Require every top-level section to be explicitly declared so omission cannot hide missing contracts.
	if err := validateManifestV2AppAndSections(m); err != nil {
		return err
	}
	serviceIDs, err := validateManifestV2Services(m.Services)
	if err != nil {
		return err
	}
	operationIDs, err := validateManifestV2Operations(m.Operations, serviceIDs)
	if err != nil {
		return err
	}
	appExports, err := validateManifestV2Apps(m.Apps)
	if err != nil {
		return err
	}
	entryIDs, err := validateManifestV2Entries(m.Entries, operationIDs, appExports)
	if err != nil {
		return err
	}
	if err := validateManifestV2EntryDAG(m.Entries, entryIDs); err != nil {
		return err
	}
	if err := validateManifestV2Exports(m.Exports, entryIDs); err != nil {
		return err
	}
	if err := validateManifestV2Triggers(m.Triggers, entryIDs, operationIDs); err != nil {
		return err
	}
	if err := validateManifestV2Lifecycle(m.Lifecycle, serviceIDs, entryIDs, operationIDs); err != nil {
		return err
	}
	return validateManifestV2Delivery(m.Delivery)
}

// validateManifestV2AppAndSections verifies required app metadata and non-null top-level collections.
func validateManifestV2AppAndSections(m *UnifiedAppManifestV2) error {
	// Require non-empty app provenance so compiled manifests remain attributable.
	if !isNonEmptyTrimmed(m.App.Name) || !isNonEmptyTrimmed(m.App.Version) ||
		!isNonEmptyTrimmed(m.App.SourceSetDigest) || !isNonEmptyTrimmed(m.App.CompilerRevision) {
		return newManifestV2Error(ManifestV2ErrInvalidField, "app", "app name, version, sourceSetDigest, and compilerRevision are required")
	}
	// Guard whitespace-only ownerRef even when validateUnifiedAppManifestV2 is invoked directly without raw JSON.
	if m.App.OwnerRef != "" && !isNonEmptyTrimmed(m.App.OwnerRef) {
		return newManifestV2Error(ManifestV2ErrInvalidField, "app.ownerRef", "ownerRef must be a non-empty string")
	}
	// Distinguishing explicit empty arrays/maps from null/omission keeps wire contracts closed.
	if m.Services == nil || m.Operations == nil || m.Apps == nil || m.Entries == nil ||
		m.Exports == nil || m.Triggers == nil || m.Lifecycle == nil {
		return newManifestV2Error(ManifestV2ErrInvalidField, "", "top-level sections services, operations, apps, entries, exports, triggers, and lifecycle are required")
	}
	return nil
}

// validateManifestV2Services checks uniqueness, UUID bindings, optional strings, and protected/invalid default headers.
func validateManifestV2Services(services []ManifestV2ServiceBinding) (map[string]struct{}, error) {
	seen := make(map[string]struct{}, len(services))
	for i, svc := range services {
		field := fmt.Sprintf("services[%d]", i)
		// Every service binding requires stable alias, service key, and contract digest.
		if !isNonEmptyTrimmed(svc.LocalID) || !isNonEmptyTrimmed(svc.ServiceKey) || !isNonEmptyTrimmed(svc.ContractDigest) {
			return nil, newManifestV2Error(ManifestV2ErrInvalidField, field, "localId, serviceKey, and contractDigest are required")
		}
		// Reject malformed Registry IDs before they reach Engine lookup paths.
		if !isValidUUID(svc.ServiceID) || !isValidUUID(svc.ServiceVersionID) {
			return nil, newManifestV2Error(ManifestV2ErrInvalidField, field, "serviceId and serviceVersionId must be valid UUIDs")
		}
		// Duplicate aliases make operation serviceLocalId resolution ambiguous.
		if _, dup := seen[svc.LocalID]; dup {
			return nil, newManifestV2Error(ManifestV2ErrDuplicateServiceLocalID, field+".localId", "duplicate service localId")
		}
		seen[svc.LocalID] = struct{}{}
		// Guard optional string fields against whitespace when structs are validated directly.
		if svc.ParentServiceRef != "" && !isNonEmptyTrimmed(svc.ParentServiceRef) {
			return nil, newManifestV2Error(ManifestV2ErrInvalidField, field+".parentServiceRef", "parentServiceRef must be a non-empty string")
		}
		if svc.BucketRef != "" && !isNonEmptyTrimmed(svc.BucketRef) {
			return nil, newManifestV2Error(ManifestV2ErrInvalidField, field+".bucketRef", "bucketRef must be a non-empty string")
		}
		// Every declared parentLineage element must be a non-empty identifier.
		for j, parent := range svc.ParentLineage {
			if !isNonEmptyTrimmed(parent) {
				return nil, newManifestV2Error(ManifestV2ErrInvalidField, fmt.Sprintf("%s.parentLineage[%d]", field, j), "expected a non-empty string")
			}
		}
		// Reject protected or malformed default headers before dispatch assembly.
		if err := validateManifestV2DefaultHeaders(field+".defaultHeaders", svc.DefaultHeaders); err != nil {
			return nil, err
		}
	}
	return seen, nil
}

// validateManifestV2DefaultHeaders delegates RFC token, CRLF, and protected-header checks to connectionprofile.
func validateManifestV2DefaultHeaders(field string, headers map[string]string) error {
	keys := sortedMapKeys(headers)
	for _, name := range keys {
		// Report protected transport headers with their dedicated contract code for deterministic rejection.
		if connectionprofile.IsProtectedHeader(name) {
			return newManifestV2Error(ManifestV2ErrProtectedDefaultHeader, field+"."+name, "protected transport header is not allowed in defaultHeaders")
		}
		if err := connectionprofile.ValidateResolvedHeader(name, headers[name]); err != nil {
			return newManifestV2Error(ManifestV2ErrInvalidDefaultHeader, field+"."+name, err.Error())
		}
	}
	return nil
}

// validateManifestV2Operations enforces the 64-op ceiling, uniqueness, UUID format, and service references.
func validateManifestV2Operations(operations []ManifestV2OperationPin, serviceIDs map[string]struct{}) (map[string]struct{}, error) {
	if len(operations) > MaxManifestV2Operations {
		return nil, newManifestV2Error(ManifestV2ErrTooManyOperations, "operations", fmt.Sprintf("operations exceed maximum of %d", MaxManifestV2Operations))
	}
	seenIDs := make(map[string]struct{}, len(operations))
	seenPairs := make(map[string]struct{}, len(operations))
	for i, op := range operations {
		field := fmt.Sprintf("operations[%d]", i)
		if err := validateSingleManifestV2Operation(field, op, serviceIDs, seenIDs, seenPairs); err != nil {
			return nil, err
		}
	}
	return seenIDs, nil
}

// validateSingleManifestV2Operation checks one operation pin and registers its id and (service, operation) key.
func validateSingleManifestV2Operation(field string, op ManifestV2OperationPin, serviceIDs, seenIDs, seenPairs map[string]struct{}) error {
	if !isNonEmptyTrimmed(op.ID) || !isNonEmptyTrimmed(op.ServiceLocalID) || !isNonEmptyTrimmed(op.Service) ||
		!isNonEmptyTrimmed(op.Operation) || !isNonEmptyTrimmed(op.StableKey) || !isNonEmptyTrimmed(op.Protocol) ||
		!isNonEmptyTrimmed(op.ContractDigest) {
		return newManifestV2Error(ManifestV2ErrInvalidField, field, "operation identity fields are required")
	}
	if !isValidUUID(op.ServiceID) || !isValidUUID(op.ServiceVersionID) || !isValidUUID(op.EndpointID) {
		return newManifestV2Error(ManifestV2ErrInvalidField, field, "serviceId, serviceVersionId, and endpointId must be valid UUIDs")
	}
	if _, ok := serviceIDs[op.ServiceLocalID]; !ok {
		return newManifestV2Error(ManifestV2ErrDanglingServiceLocalID, field+".serviceLocalId", "referenced serviceLocalId does not exist")
	}
	if _, dup := seenIDs[op.ID]; dup {
		return newManifestV2Error(ManifestV2ErrDuplicateOperationID, field+".id", "duplicate operation id")
	}
	// Reuse the shared collision-free pair key builder instead of duplicating delimiter logic.
	pairKey := executionOperationKey(op.Service, op.Operation)
	if _, dup := seenPairs[pairKey]; dup {
		return newManifestV2Error(ManifestV2ErrDuplicateOperation, field, "duplicate (service, operation) pin")
	}
	seenIDs[op.ID] = struct{}{}
	seenPairs[pairKey] = struct{}{}
	return nil
}

// validateManifestV2Apps registers declared cross-app dependencies and their authorized export targets.
func validateManifestV2Apps(apps []ManifestV2AppDependency) (map[string]struct{}, error) {
	seen := make(map[string]struct{}, len(apps))
	allowedExports := make(map[string]struct{})
	for i, dep := range apps {
		field := fmt.Sprintf("apps[%d]", i)
		if !isNonEmptyTrimmed(dep.LocalID) || !isNonEmptyTrimmed(dep.Name) ||
			!isNonEmptyTrimmed(dep.VersionConstraint) || !isNonEmptyTrimmed(dep.ContractDigest) || dep.CalledExports == nil {
			return nil, newManifestV2Error(ManifestV2ErrInvalidField, field, "app dependency fields are required")
		}
		if !isValidUUID(dep.TargetFamilyID) {
			return nil, newManifestV2Error(ManifestV2ErrInvalidField, field+".targetFamilyId", "targetFamilyId must be a valid UUID")
		}
		if _, dup := seen[dep.LocalID]; dup {
			return nil, newManifestV2Error(ManifestV2ErrDuplicateAppLocalID, field+".localId", "duplicate app localId")
		}
		seen[dep.LocalID] = struct{}{}
		// Index "<localId>.<export>" so entry calledAppExports can be verified in O(1).
		for _, exp := range dep.CalledExports {
			if !isNonEmptyTrimmed(exp) {
				return nil, newManifestV2Error(ManifestV2ErrInvalidField, field+".calledExports", "calledExports entries must be non-empty")
			}
			allowedExports[dep.LocalID+"."+exp] = struct{}{}
		}
	}
	return allowedExports, nil
}

// validateManifestV2Entries validates entry schemas, searchable paths, snapshot/recovery invariants, and references.
func validateManifestV2Entries(entries []ManifestV2EntryDefinition, operationIDs, appExports map[string]struct{}) (map[string]struct{}, error) {
	seen := make(map[string]struct{}, len(entries))
	for i, entry := range entries {
		field := fmt.Sprintf("entries[%d]", i)
		if err := validateSingleManifestV2Entry(field, entry, seen, operationIDs, appExports); err != nil {
			return nil, err
		}
	}
	return seen, nil
}

// validateSingleManifestV2Entry validates one entry definition without checking inter-entry edges yet.
func validateSingleManifestV2Entry(field string, entry ManifestV2EntryDefinition, seen, operationIDs, appExports map[string]struct{}) error {
	if err := validateManifestV2EntryCore(field, entry, seen); err != nil {
		return err
	}
	if err := validateManifestV2RecoveryAndSnapshot(field, entry); err != nil {
		return err
	}
	if err := validateManifestV2SearchablePaths(field+".searchable", entry.Searchable); err != nil {
		return err
	}
	return validateManifestV2EntryRefs(field, entry, operationIDs, appExports)
}

// validateManifestV2EntryCore checks ID uniqueness, enums, schemas, optional metadata, required arrays, and sourceSpan.
func validateManifestV2EntryCore(field string, entry ManifestV2EntryDefinition, seen map[string]struct{}) error {
	// Entry IDs serve as DAG nodes and export targets, so blanks are invalid.
	if !isNonEmptyTrimmed(entry.ID) {
		return newManifestV2Error(ManifestV2ErrInvalidField, field+".id", "entry id is required")
	}
	// Duplicate entry IDs make export and call graph resolution ambiguous.
	if _, dup := seen[entry.ID]; dup {
		return newManifestV2Error(ManifestV2ErrDuplicateEntryID, field+".id", "duplicate entry id")
	}
	seen[entry.ID] = struct{}{}
	// Restrict entry kinds and idempotency policies to the closed contract vocabulary.
	switch entry.Kind {
	case "function", "native", "trigger", "lifecycle":
	default:
		return newManifestV2Error(ManifestV2ErrInvalidField, field+".kind", "invalid entry kind")
	}
	// Restrict idempotency policy to supported replay semantics.
	switch entry.Idempotency {
	case "on", "off", "required":
	default:
		return newManifestV2Error(ManifestV2ErrInvalidField, field+".idempotency", "invalid idempotency mode")
	}
	// Guard whitespace-only optional handlerId even when structs are validated directly.
	if entry.HandlerID != "" && !isNonEmptyTrimmed(entry.HandlerID) {
		return newManifestV2Error(ManifestV2ErrInvalidField, field+".handlerId", "handlerId must be a non-empty string")
	}
	// Every declared data capability must be a non-empty string identifier.
	for j, capName := range entry.DataCapabilities {
		if !isNonEmptyTrimmed(capName) {
			return newManifestV2Error(ManifestV2ErrInvalidField, fmt.Sprintf("%s.dataCapabilities[%d]", field, j), "expected a non-empty string")
		}
	}
	// Require explicit schemas and reference arrays so omission cannot hide undeclared capabilities.
	if entry.InputSchema == nil || entry.OutputSchema == nil ||
		entry.DirectOperationIds == nil || entry.TransitiveOperationIds == nil ||
		entry.CalledAppExports == nil || entry.ApprovedEntryCalls == nil {
		return newManifestV2Error(ManifestV2ErrInvalidField, field, "schemas and reference arrays are required")
	}
	// Source spans must locate a real authored file and 1-based position for operator diagnostics.
	if !isNonEmptyTrimmed(entry.SourceSpan.File) || entry.SourceSpan.Line < 1 || entry.SourceSpan.Column < 1 {
		return newManifestV2Error(ManifestV2ErrInvalidField, field+".sourceSpan", "sourceSpan requires non-empty file and line/column >= 1")
	}
	return nil
}

// validateManifestV2RecoveryAndSnapshot ensures automatic snapshotting always declares a valid recovery policy.
func validateManifestV2RecoveryAndSnapshot(field string, entry ManifestV2EntryDefinition) error {
	// Snapshot replay cannot safely resume without explicit recovery limits and backoff.
	if entry.Snapshot && entry.Recovery == nil {
		return newManifestV2Error(ManifestV2ErrSnapshotWithoutRecovery, field+".snapshot", "snapshot: true requires an explicit recovery policy")
	}
	if entry.Recovery == nil {
		return nil
	}
	// Reuse the Engine recovery policy validator so v1 and v2 share one source of truth for bounds.
	if err := validateRecoveryPolicy(&store.ExecutionRecoveryPolicy{
		Mode:           entry.Recovery.Mode,
		MaxAttempts:    entry.Recovery.MaxAttempts,
		BackoffSeconds: entry.Recovery.BackoffSeconds,
	}); err != nil {
		return newManifestV2Error(ManifestV2ErrInvalidField, field+".recovery", err.Error())
	}
	return nil
}

// validateManifestV2SearchablePaths reuses Engine searchable validation and adds v2 prototype and prefix checks.
func validateManifestV2SearchablePaths(field string, paths []string) error {
	// Reuse Engine's v1 helper for path count, syntax (<= 4 identifier segments), and duplicate checks.
	if err := validateUnifiedAppSearchable(paths); err != nil {
		return newManifestV2Error(ManifestV2ErrInvalidSearchablePath, field, err.Error())
	}
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if hasPrototypeSegment(p) {
			return newManifestV2Error(ManifestV2ErrInvalidSearchablePath, field, fmt.Sprintf("invalid searchable path %q", p))
		}
		seen[p] = struct{}{}
	}
	// Prefix collisions like "order" and "order.id" make index extraction ambiguous.
	if hasDottedPrefixCollision(seen) {
		return newManifestV2Error(ManifestV2ErrInvalidSearchablePath, field, "searchable paths cannot contain prefix collisions")
	}
	return nil
}

// validateManifestV2EntryRefs checks operation and cross-app export references owned by one entry.
func validateManifestV2EntryRefs(field string, entry ManifestV2EntryDefinition, operationIDs, appExports map[string]struct{}) error {
	// Validate optional nativeOperationId syntax before lookup so blank values emit invalid_field, matching TS.
	if entry.NativeOperationID != "" {
		if !isNonEmptyTrimmed(entry.NativeOperationID) {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".nativeOperationId", "nativeOperationId must be a non-empty string")
		}
		// Native entries must reference an immutable pinned operation.
		if _, ok := operationIDs[entry.NativeOperationID]; !ok {
			return newManifestV2Error(ManifestV2ErrDanglingOperationID, field+".nativeOperationId", "referenced nativeOperationId does not exist")
		}
	}
	// Verify every direct and transitive operation reference resolves to operations[].
	if err := checkOperationRefSlice(field+".directOperationIds", entry.DirectOperationIds, operationIDs); err != nil {
		return err
	}
	if err := checkOperationRefSlice(field+".transitiveOperationIds", entry.TransitiveOperationIds, operationIDs); err != nil {
		return err
	}
	for _, target := range entry.CalledAppExports {
		// Reject blank or whitespace entries before lookup so Go matches TS invalid_field precedence.
		if !isNonEmptyTrimmed(target) {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".calledAppExports", "calledAppExports entries must be non-empty strings")
		}
		// Entries may only call cross-app exports declared in apps[].calledExports.
		if _, ok := appExports[target]; !ok {
			return newManifestV2Error(ManifestV2ErrDanglingAppExport, field+".calledAppExports", fmt.Sprintf("app export %q is not declared in apps", target))
		}
	}
	return nil
}

// validateManifestV2EntryDAG verifies all approvedEntryCalls exist and form a cycle-free directed graph.
func validateManifestV2EntryDAG(entries []ManifestV2EntryDefinition, entryIDs map[string]struct{}) error {
	adj := make(map[string][]string, len(entries))
	for i, entry := range entries {
		field := fmt.Sprintf("entries[%d].approvedEntryCalls", i)
		for _, target := range entry.ApprovedEntryCalls {
			// Reject blank or whitespace entries before lookup so Go matches TS invalid_field precedence.
			if !isNonEmptyTrimmed(target) {
				return newManifestV2Error(ManifestV2ErrInvalidField, field, "approvedEntryCalls entries must be non-empty strings")
			}
			// Reject edges pointing to missing entries so call graphs remain closed.
			if _, ok := entryIDs[target]; !ok {
				return newManifestV2Error(ManifestV2ErrDanglingEntryID, field, fmt.Sprintf("referenced entry %q does not exist", target))
			}
		}
		adj[entry.ID] = entry.ApprovedEntryCalls
	}
	// Three-color DFS detects both self-cycles and indirect call cycles in O(V+E).
	state := make(map[string]uint8, len(entries)) // 0=unvisited, 1=visiting, 2=done
	for _, entry := range entries {
		if state[entry.ID] == 0 && entryGraphHasCycle(entry.ID, adj, state) {
			return newManifestV2Error(ManifestV2ErrEntryCallCycle, "entries.approvedEntryCalls", "approvedEntryCalls contains a cycle")
		}
	}
	return nil
}

// entryGraphHasCycle performs DFS coloring to detect back edges in entry call graphs.
func entryGraphHasCycle(node string, adj map[string][]string, state map[string]uint8) bool {
	state[node] = 1
	for _, next := range adj[node] {
		// Reaching an active ancestor proves a cycle exists.
		if state[next] == 1 {
			return true
		}
		if state[next] == 0 && entryGraphHasCycle(next, adj, state) {
			return true
		}
	}
	state[node] = 2
	return false
}

// validateManifestV2Exports rejects unsafe, prototype, reserved-control, dangling, and prefix-colliding export paths.
func validateManifestV2Exports(exports map[string]string, entryIDs map[string]struct{}) error {
	keys := sortedMapKeys(exports)
	seen := make(map[string]struct{}, len(keys))
	for _, path := range keys {
		if err := validateExportKey(path); err != nil {
			return err
		}
		target := exports[path]
		// Reject blank or whitespace targets before lookup so Go matches TS invalid_field precedence.
		if !isNonEmptyTrimmed(target) {
			return newManifestV2Error(ManifestV2ErrInvalidField, "exports."+path, "export target entryId must be a non-empty string")
		}
		// Reject exports targeting missing entries so every public route resolves cleanly.
		if _, ok := entryIDs[target]; !ok {
			return newManifestV2Error(ManifestV2ErrDanglingExportEntry, "exports."+path, fmt.Sprintf("export references missing entry %q", target))
		}
		seen[path] = struct{}{}
	}
	// Reject ambiguous nesting such as exposing both "orders" and "orders.get".
	if hasDottedPrefixCollision(seen) {
		return newManifestV2Error(ManifestV2ErrAmbiguousExportPath, "exports", "export paths cannot contain ambiguous prefix collisions")
	}
	return nil
}

// validateExportKey enforces safe dotted path syntax and blocks JS prototype or reserved control names.
func validateExportKey(path string) error {
	// Restrict keys to identifier-safe dotted segments so generated SDK/MCP namespaces stay portable.
	if !manifestV2ExportPathPattern.MatchString(path) {
		return newManifestV2Error(ManifestV2ErrInvalidExportKey, "exports."+path, "export key must be a valid non-empty dotted path")
	}
	// Prototype segments enable pollution when mapped onto JS objects or proxies.
	if hasPrototypeSegment(path) {
		return newManifestV2Error(ManifestV2ErrPrototypeExportKey, "exports."+path, "export key cannot contain prototype segment")
	}
	for _, seg := range strings.Split(path, ".") {
		// Reserved JS control names break Promise resolution and Object introspection in generated clients.
		if _, reserved := manifestV2ReservedExportControls[seg]; reserved {
			return newManifestV2Error(ManifestV2ErrInvalidExportKey, "exports."+path, "export key cannot contain reserved control segment")
		}
	}
	return nil
}

// validateManifestV2Triggers ensures trigger IDs are unique and all handlers/operations exist.
func validateManifestV2Triggers(triggers []ManifestV2TriggerBinding, entryIDs, operationIDs map[string]struct{}) error {
	seen := make(map[string]struct{}, len(triggers))
	for i, trg := range triggers {
		field := fmt.Sprintf("triggers[%d]", i)
		// Require core trigger identity and explicit operationIds array.
		if !isNonEmptyTrimmed(trg.ID) || !isNonEmptyTrimmed(trg.SourceRef) || trg.OperationIDs == nil {
			return newManifestV2Error(ManifestV2ErrInvalidField, field, "trigger id, sourceRef, and operationIds are required")
		}
		// Restrict trigger kinds to supported inbound delivery sources.
		if trg.Kind != "event" && trg.Kind != "schedule" {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".kind", "trigger kind must be event or schedule")
		}
		// Guard whitespace-only optional trigger fields when structs are validated directly.
		if trg.EventName != "" && !isNonEmptyTrimmed(trg.EventName) {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".eventName", "eventName must be a non-empty string")
		}
		if trg.Scope != "" && !isNonEmptyTrimmed(trg.Scope) {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".scope", "scope must be a non-empty string")
		}
		// Duplicate trigger IDs obscure delivery routing and deduplication.
		if _, dup := seen[trg.ID]; dup {
			return newManifestV2Error(ManifestV2ErrDuplicateTriggerID, field+".id", "duplicate trigger id")
		}
		seen[trg.ID] = struct{}{}
		// Check handlerEntryId syntax before map lookup so blank values emit invalid_field, matching TS precedence.
		if !isNonEmptyTrimmed(trg.HandlerEntryID) {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".handlerEntryId", "handlerEntryId is required")
		}
		// Every trigger must dispatch into a declared handler entry.
		if _, ok := entryIDs[trg.HandlerEntryID]; !ok {
			return newManifestV2Error(ManifestV2ErrDanglingEntryID, field+".handlerEntryId", "referenced handlerEntryId does not exist")
		}
		// Every trigger operation reference must resolve to operations[].
		if err := checkOperationRefSlice(field+".operationIds", trg.OperationIDs, operationIDs); err != nil {
			return err
		}
	}
	return nil
}

// validateManifestV2Lifecycle validates lifecycle phases, uniqueness per (phase, serviceLocalId), and references.
func validateManifestV2Lifecycle(bindings []ManifestV2LifecycleBinding, serviceIDs, entryIDs, operationIDs map[string]struct{}) error {
	seen := make(map[string]struct{}, len(bindings))
	for i, lc := range bindings {
		field := fmt.Sprintf("lifecycle[%d]", i)
		// Restrict lifecycle hooks to Engine-managed phases.
		if lc.Phase != "connect" && lc.Phase != "webhook_register" && lc.Phase != "webhook_remove" {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".phase", "invalid lifecycle phase")
		}
		// Check serviceLocalId syntax before map lookup so blank values emit invalid_field, matching TS precedence.
		if !isNonEmptyTrimmed(lc.ServiceLocalID) {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".serviceLocalId", "serviceLocalId is required")
		}
		// Require an explicit operationIds array so omission cannot hide missing pins.
		if lc.OperationIDs == nil {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".operationIds", "operationIds is required")
		}
		// Every lifecycle hook must bind to a declared service alias.
		if _, ok := serviceIDs[lc.ServiceLocalID]; !ok {
			return newManifestV2Error(ManifestV2ErrDanglingServiceLocalID, field+".serviceLocalId", "referenced serviceLocalId does not exist")
		}
		// Reuse executionOperationKey as a collision-free NUL-delimited composite key for (phase, serviceLocalId).
		pair := executionOperationKey(lc.Phase, lc.ServiceLocalID)
		// At most one hook may own a given (phase, serviceLocalId) transition.
		if _, dup := seen[pair]; dup {
			return newManifestV2Error(ManifestV2ErrDuplicateLifecycle, field, "duplicate lifecycle binding for (phase, serviceLocalId)")
		}
		seen[pair] = struct{}{}
		// Check handlerEntryId syntax before map lookup so blank values emit invalid_field, matching TS precedence.
		if !isNonEmptyTrimmed(lc.HandlerEntryID) {
			return newManifestV2Error(ManifestV2ErrInvalidField, field+".handlerEntryId", "handlerEntryId is required")
		}
		// Every lifecycle hook must dispatch into a declared handler entry.
		if _, ok := entryIDs[lc.HandlerEntryID]; !ok {
			return newManifestV2Error(ManifestV2ErrDanglingEntryID, field+".handlerEntryId", "referenced handlerEntryId does not exist")
		}
		// Every lifecycle operation reference must resolve to operations[].
		if err := checkOperationRefSlice(field+".operationIds", lc.OperationIDs, operationIDs); err != nil {
			return err
		}
	}
	return nil
}

// validateManifestV2Delivery confirms the compiled public digest and optional SDK languages array are valid.
func validateManifestV2Delivery(delivery ManifestV2DeliveryConfig) error {
	// Require explicit SDK target languages array (non-nil, non-empty strings) when sdk config is present.
	if delivery.SDK != nil {
		if delivery.SDK.Languages == nil {
			return newManifestV2Error(ManifestV2ErrInvalidField, "delivery.sdk.languages", "languages array is required")
		}
		for i, lang := range delivery.SDK.Languages {
			if !isNonEmptyTrimmed(lang) {
				return newManifestV2Error(ManifestV2ErrInvalidField, fmt.Sprintf("delivery.sdk.languages[%d]", i), "expected a non-empty string")
			}
		}
	}
	// Require the public contract digest to pin exposed REST/MCP/SDK schemas.
	if !isNonEmptyTrimmed(delivery.PublicContractDigest) {
		return newManifestV2Error(ManifestV2ErrInvalidField, "delivery.publicContractDigest", "publicContractDigest is required")
	}
	return nil
}

// checkOperationRefSlice ensures every ID in a slice is non-empty and resolves to a declared operation pin.
func checkOperationRefSlice(field string, refs []string, operationIDs map[string]struct{}) error {
	for _, ref := range refs {
		// Reject blank or whitespace IDs before lookup so Go matches TS invalid_field precedence.
		if !isNonEmptyTrimmed(ref) {
			return newManifestV2Error(ManifestV2ErrInvalidField, field, "operation reference must be a non-empty string")
		}
		// Reject unresolved operation IDs so no handler can reference an undeclared endpoint.
		if _, ok := operationIDs[ref]; !ok {
			return newManifestV2Error(ManifestV2ErrDanglingOperationID, field, fmt.Sprintf("referenced operation %q does not exist", ref))
		}
	}
	return nil
}

// hasPrototypeSegment reports whether any dot-delimited segment targets JS prototype machinery.
func hasPrototypeSegment(path string) bool {
	for _, seg := range strings.Split(path, ".") {
		if _, forbidden := manifestV2PrototypeSegments[seg]; forbidden {
			return true
		}
	}
	return false
}

// hasDottedPrefixCollision detects when one dotted path is an ancestor prefix of another (e.g. "a" and "a.b").
func hasDottedPrefixCollision(paths map[string]struct{}) bool {
	for path := range paths {
		// Walk every dot boundary and fail if an ancestor path is also declared.
		for idx := strings.IndexByte(path, '.'); idx >= 0; {
			if _, collides := paths[path[:idx]]; collides {
				return true
			}
			next := strings.IndexByte(path[idx+1:], '.')
			if next < 0 {
				break
			}
			idx += 1 + next
		}
	}
	return false
}

// sortedMapKeys returns map keys in deterministic order so error reporting does not depend on map iteration.
func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// isNonEmptyTrimmed rejects empty or whitespace-only identifiers.
func isNonEmptyTrimmed(value string) bool {
	return strings.TrimSpace(value) != ""
}

// isValidUUID enforces exact UUID syntax for immutable Registry identifiers.
func isValidUUID(value string) bool {
	_, err := uuid.Parse(value)
	return err == nil
}
