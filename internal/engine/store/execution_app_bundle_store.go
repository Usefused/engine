package store

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/strictjson"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	maxUnifiedAppBundleBytes = 2 << 20
	// UnifiedAppApprovalSchemaVersion pins the closed schemaVersion for Engine-sealed v2 approval records.
	UnifiedAppApprovalSchemaVersion = 2
)

var (
	ErrUnifiedAppBundleNotFound       = errors.New("unified app bundle not found")
	ErrUnifiedAppBundleImmutable      = errors.New("unified app bundle is immutable")
	ErrUnifiedAppBundleDigestMismatch = errors.New("unified app bundle digest does not match planned version")
	// ErrManifestRootNotObject distinguishes non-object JSON roots from malformed schemaVersion fields.
	ErrManifestRootNotObject = errors.New("manifest root must be a JSON object")
)

var canonicalUnifiedAppBundleDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// IsCanonicalUnifiedAppBundleDigest admits only the exact hash syntax shared by compiler and Engine.
func IsCanonicalUnifiedAppBundleDigest(digest string) bool {
	return canonicalUnifiedAppBundleDigest.MatchString(digest)
}

// UnifiedAppBundleDigest identifies exact compiled bytes, independent of caller source labels or manifest claims.
func UnifiedAppBundleDigest(script []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(script))
}

// UnifiedAppBundle belongs to one exact immutable app version, identified by AppID.
type UnifiedAppBundle struct {
	AppID          uuid.UUID
	SourceHash     string
	BundleJS       string
	Manifest       json.RawMessage
	ApprovalRecord json.RawMessage
	ApprovalDigest string
	CreatedAt      time.Time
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

// UnifiedAppBundleStore is the narrow persistence contract for hosted capability bundles.
type UnifiedAppBundleStore interface {
	CreateUnifiedAppBundle(context.Context, UnifiedAppBundle) error
	GetUnifiedAppBundle(context.Context, uuid.UUID) (*UnifiedAppBundle, error)
}

// CreateUnifiedAppBundle writes one exact app bundle and treats identical retries as idempotent.
// Production publication commits bundles via createUnifiedAppBundleTx inside ApplyAppConfigPlan;
// this direct entry point is retained for Postgres-backed store and recovery integration tests.
func (s *postgresStore) CreateUnifiedAppBundle(ctx context.Context, bundle UnifiedAppBundle) error {
	// Reject invalid or oversized core bundle fields before opening a DB transaction;
	// approval record/digest sealing is verified once inside createUnifiedAppBundleTx.
	if err := validateUnifiedAppBundleCore(bundle); err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	// Bundle storage and traffic promotion must commit together.
	if err != nil {
		return fmt.Errorf("create unified app bundle: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	var familyID uuid.UUID
	err = tx.QueryRow(ctx, `
		SELECT family.app_family_id
		FROM fused_apps app
		JOIN fused_app_families family ON family.app_family_id = app.app_family_id
		WHERE app.app_id = $1 AND family.kind = 'unified_app' AND family.archived_at IS NULL
		FOR UPDATE OF family
	`, bundle.AppID).Scan(&familyID)
	// Only an existing Unified App family can receive an authored bundle.
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnifiedAppBundleNotFound
	}
	// Other lookup failures cannot be treated as a missing family.
	if err != nil {
		return fmt.Errorf("create unified app bundle: lock family: %w", err)
	}
	if err := createUnifiedAppBundleTx(ctx, tx, bundle); err != nil {
		return err
	}
	if err := promoteUnifiedAppVersionTx(ctx, tx, familyID, bundle.AppID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// createUnifiedAppBundleTx preserves immutable bytes while the caller owns promotion's family lock.
func createUnifiedAppBundleTx(ctx context.Context, tx pgx.Tx, bundle UnifiedAppBundle) error {
	// Reject unsealed Manifest v2 bundles and tampered approval payloads before inserting even when called from ApplyAppConfigPlan.
	if err := verifyPersistedUnifiedAppBundleApproval(bundle); err != nil {
		return fmt.Errorf("%w: %v", ErrUnifiedAppBundleDigestMismatch, err)
	}
	digest := UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	var approvalRecordParam any
	var approvalDigestParam any
	// Keep both columns SQL NULL for legacy bundles that do not carry an Engine-sealed approval record.
	if len(bundle.ApprovalRecord) > 0 {
		approvalRecordParam = bundle.ApprovalRecord
		approvalDigestParam = bundle.ApprovalDigest
	}
	var inserted uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO fused_unified_app_bundles (app_id, source_hash, bundle_js, manifest, approval_record, approval_digest)
		SELECT app_id, $2, $3, $4::jsonb, $6::jsonb, $7
		FROM fused_apps
		WHERE app_id = $1 AND source_hash = $2 AND bundle_digest = $5 AND status = 'active'
		ON CONFLICT (app_id) DO NOTHING
		RETURNING app_id
	`, bundle.AppID, bundle.SourceHash, bundle.BundleJS, bundle.Manifest, digest, approvalRecordParam, approvalDigestParam).Scan(&inserted)
	// The app row predicate keeps active status and source identity authoritative at write time.
	if err == nil {
		return nil
	}
	// Only a unique-key conflict permits an idempotency comparison; SQL failures remain failures.
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("create unified app bundle: %w", err)
	}
	var identical bool
	err = tx.QueryRow(ctx, `
		SELECT artifact.source_hash = $2
		   AND artifact.bundle_js = $3
		   AND artifact.manifest = $4::jsonb
		   AND app.bundle_digest = $5
		   AND artifact.approval_record IS NOT DISTINCT FROM $6::jsonb
		   AND artifact.approval_digest IS NOT DISTINCT FROM $7
		FROM fused_unified_app_bundles artifact
		JOIN fused_apps app ON app.app_id = artifact.app_id
		WHERE artifact.app_id = $1 AND app.status = 'active'
	`, bundle.AppID, bundle.SourceHash, bundle.BundleJS, bundle.Manifest, digest, approvalRecordParam, approvalDigestParam).Scan(&identical)
	// A concurrently removed exact version cannot be treated as a successful retry.
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnifiedAppBundleNotFound
	}
	// Database comparison errors must not be misreported as immutable conflicts.
	if err != nil {
		return fmt.Errorf("compare unified app bundle: %w", err)
	}
	// A source, compiled bundle, manifest, or approval change requires a new app version.
	if !identical {
		return ErrUnifiedAppBundleImmutable
	}
	return nil
}

// promoteUnifiedAppVersionTx selects one ready immutable version for all new calls in its family.
func promoteUnifiedAppVersionTx(ctx context.Context, tx pgx.Tx, familyID, appID uuid.UUID) error {
	result, err := tx.Exec(ctx, `
		UPDATE fused_app_families family
		SET unified_active_app_id = app.app_id,
		    unified_target_initialized = true,
		    mcp_stable_app_id = CASE WHEN app.hosted_mcp THEN app.app_id ELSE NULL END,
		    mcp_stable_route_initialized = true,
		    updated_at = CASE WHEN family.unified_active_app_id IS DISTINCT FROM app.app_id THEN NOW() ELSE family.updated_at END
		FROM fused_apps app
		JOIN fused_unified_app_bundles bundle ON bundle.app_id = app.app_id
		WHERE family.app_family_id = $1 AND family.kind = 'unified_app'
		  AND family.archived_at IS NULL AND app.app_id = $2
		  AND app.app_family_id = family.app_family_id
		  AND app.status IN ('active', 'deprecated')
	`, familyID, appID)
	// Failed readiness checks must roll back attachment instead of disabling the previous target.
	if err != nil {
		return fmt.Errorf("promote unified app version: %w", err)
	}
	// Zero affected rows means the app version, bundle, or active family predicate was no longer satisfied.
	if result.RowsAffected() != 1 {
		return ErrUnifiedAppBundleNotFound
	}
	// Sessions pinned to a prior version cannot continue using its raw MCP tools.
	if _, err := tx.Exec(ctx, `
		UPDATE fused_mcp_sessions session
		SET ended_at = COALESCE(session.ended_at, NOW())
		FROM fused_apps app
		WHERE app.app_id = session.app_id AND app.app_family_id = $1
		  AND app.app_id <> $2 AND session.ended_at IS NULL
	`, familyID, appID); err != nil {
		return fmt.Errorf("retire previous unified app sessions: %w", err)
	}
	return nil
}

// GetUnifiedAppBundle loads the authored bundle for exactly one app version ID.
func (s *postgresStore) GetUnifiedAppBundle(ctx context.Context, appID uuid.UUID) (*UnifiedAppBundle, error) {
	// Empty identities cannot select a retained app version.
	if appID == uuid.Nil {
		return nil, ErrUnifiedAppBundleNotFound
	}
	var bundle UnifiedAppBundle
	var pinnedDigest string
	var approvalRecord []byte
	var approvalDigest *string
	err := s.db.QueryRow(ctx, `
		SELECT artifact.app_id, artifact.source_hash, artifact.bundle_js, artifact.manifest,
		       artifact.approval_record, artifact.approval_digest, artifact.created_at, app.bundle_digest
		FROM fused_unified_app_bundles artifact
		JOIN fused_apps app ON app.app_id = artifact.app_id
		WHERE artifact.app_id = $1 AND app.bundle_digest IS NOT NULL
	`, appID).Scan(&bundle.AppID, &bundle.SourceHash, &bundle.BundleJS, &bundle.Manifest, &approvalRecord, &approvalDigest, &bundle.CreatedAt, &pinnedDigest)
	// Absence is part of the bundle lookup contract, including removed app versions.
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUnifiedAppBundleNotFound
	}
	// Persistence failures must remain distinguishable from an absent version.
	if err != nil {
		return nil, fmt.Errorf("get unified app bundle: %w", err)
	}
	// Corrupted stored bytes must not execute even if the version and source label still match.
	if UnifiedAppBundleDigest([]byte(bundle.BundleJS)) != pinnedDigest {
		return nil, ErrUnifiedAppBundleDigestMismatch
	}
	// Retain nil/empty approval columns for legacy v1 bundles that carry no Engine-sealed approval metadata.
	if len(approvalRecord) > 0 {
		bundle.ApprovalRecord = json.RawMessage(approvalRecord)
	}
	if approvalDigest != nil {
		bundle.ApprovalDigest = *approvalDigest
	}
	// Reject unsealed Manifest v2 bundles and half-sealed or tampered approval records read back from PostgreSQL.
	if err := verifyPersistedUnifiedAppBundleApproval(bundle); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnifiedAppBundleDigestMismatch, err)
	}
	return &bundle, nil
}

// validateUnifiedAppBundleCore enforces core immutable bundle bounds before persistence.
func validateUnifiedAppBundleCore(bundle UnifiedAppBundle) error {
	// Every bundle must be attached to one exact app version and source identity.
	if bundle.AppID == uuid.Nil || strings.TrimSpace(bundle.SourceHash) == "" {
		return errors.New("unified app bundle identity is incomplete")
	}
	// The compiled script has the same fixed size limit as its database column.
	if len(bundle.BundleJS) == 0 || len(bundle.BundleJS) > maxUnifiedAppBundleBytes {
		return errors.New("unified app bundle exceeds the allowed size or is empty")
	}
	var manifest map[string]json.RawMessage
	// A manifest is an object so runtime admission can inspect its capability declarations.
	if err := json.Unmarshal(bundle.Manifest, &manifest); err != nil || manifest == nil {
		return errors.New("unified app bundle manifest must be a JSON object")
	}
	return nil
}

// validateUnifiedAppBundle verifies both core bundle fields and paired approval seal integrity.
func validateUnifiedAppBundle(bundle UnifiedAppBundle) error {
	if err := validateUnifiedAppBundleCore(bundle); err != nil {
		return err
	}
	// When an approval seal is already attached prior to transaction start, verify full v2 binding or pair integrity.
	if len(bundle.ApprovalRecord) > 0 || bundle.ApprovalDigest != "" {
		return verifyPersistedUnifiedAppBundleApproval(bundle)
	}
	return nil
}

// SealUnifiedAppApprovalRecord validates, canonicalizes, and hashes an Engine-owned approval record.
func SealUnifiedAppApprovalRecord(record UnifiedAppApprovalRecord) (json.RawMessage, string, error) {
	// Reject incomplete or non-v2 approval records before issuing a cryptographic seal.
	if err := validateUnifiedAppApprovalRecord(&record); err != nil {
		return nil, "", err
	}
	encoded, err := json.Marshal(record)
	// Abort sealing if Go JSON encoding fails unexpectedly.
	if err != nil {
		return nil, "", fmt.Errorf("marshal approval record: %w", err)
	}
	canonical, err := canonicaljson.Canonicalize(encoded)
	// Abort sealing if canonicalization fails bounds or UTF-8 validation.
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
	if !IsCanonicalUnifiedAppBundleDigest(expectedBundleDigest) ||
		!IsCanonicalUnifiedAppBundleDigest(expectedManifestDigest) {
		return nil, errors.New("approval digest format is invalid")
	}
	// Verify digest syntax, canonical JSON rules, object root shape, and constant-time equality in one pass.
	if err := VerifyUnifiedAppApprovalDigest(json.RawMessage(recordJSON), digest); err != nil {
		return nil, fmt.Errorf("approval record digest verification failed: %w", err)
	}
	version, hasVersion, err := ParseManifestSchemaVersion(recordJSON)
	// Reject malformed or missing literal integer schemaVersion headers before struct decoding.
	if err != nil {
		return nil, err
	}
	// Reject non-v2 approval envelopes even when their outer digest verifies.
	if !hasVersion || version != UnifiedAppApprovalSchemaVersion {
		return nil, errors.New("approval record schemaVersion must be integer 2")
	}
	var wire struct {
		SchemaVersion    int                       `json:"schemaVersion"`
		ManifestDigest   string                    `json:"manifestDigest"`
		BundleDigest     string                    `json:"bundleDigest"`
		SourceSetDigest  string                    `json:"sourceSetDigest"`
		LockDigest       string                    `json:"lockDigest"`
		CompilerRevision string                    `json:"compilerRevision"`
		OwnerType        string                    `json:"ownerType"`
		OwnerID          string                    `json:"ownerId"`
		ApprovalRevision json.Number               `json:"approvalRevision"`
		Grants           []UnifiedAppApprovalGrant `json:"grants"`
	}
	// Reuse strictjson so unknown fields (including a self-referential approvalDigest) are rejected,
	// while decoding approvalRevision via json.Number because fused-canonical-json-v1 emits scientific notation (e.g. 1.4e1) for integers >= 10.
	if err := strictjson.Decode(recordJSON, &wire, "unified app approval record"); err != nil {
		return nil, fmt.Errorf("approval record decode failed: %w", err)
	}
	approvalRevision, err := parseExactCanonicalJSONInt(wire.ApprovalRevision)
	// Reject non-integral, malformed, or out-of-range approvalRevision tokens fail-closed.
	if err != nil {
		return nil, fmt.Errorf("approval record decode failed: %w", err)
	}
	record := UnifiedAppApprovalRecord{
		SchemaVersion:    wire.SchemaVersion,
		ManifestDigest:   wire.ManifestDigest,
		BundleDigest:     wire.BundleDigest,
		SourceSetDigest:  wire.SourceSetDigest,
		LockDigest:       wire.LockDigest,
		CompilerRevision: wire.CompilerRevision,
		OwnerType:        wire.OwnerType,
		OwnerID:          wire.OwnerID,
		ApprovalRevision: approvalRevision,
		Grants:           wire.Grants,
	}
	// Validate required provenance, revision bounds, and per-grant fields.
	if err := validateUnifiedAppApprovalRecord(&record); err != nil {
		return nil, err
	}
	// Bind the sealed record to the exact compiled bundle bytes under constant-time comparison.
	if subtle.ConstantTimeCompare([]byte(record.BundleDigest), []byte(expectedBundleDigest)) != 1 {
		return nil, errors.New("approval record bundle digest mismatch")
	}
	// Bind the sealed record to the exact canonical manifest bytes under constant-time comparison.
	if subtle.ConstantTimeCompare([]byte(record.ManifestDigest), []byte(expectedManifestDigest)) != 1 {
		return nil, errors.New("approval record manifest digest mismatch")
	}
	return &record, nil
}

// parseExactCanonicalJSONInt converts a decimal or fused-canonical-json-v1 scientific integer
// (such as "14" or "1.4e1") into a Go int using exact rational arithmetic, rejecting fractions or overflow.
func parseExactCanonicalJSONInt(num json.Number) (int, error) {
	trimmed := strings.TrimSpace(string(num))
	// Reject empty number tokens before invoking rational parsing.
	if trimmed == "" {
		return 0, errors.New("integer number is required")
	}
	rat, ok := new(big.Rat).SetString(trimmed)
	// Reject malformed numeric syntax or non-integral fractional values (such as 1.5 or 1.45e1).
	if !ok || !rat.IsInt() {
		return 0, fmt.Errorf("invalid integer number %q", trimmed)
	}
	val := rat.Num()
	// Bound parsed integer values to Go int limits on the running architecture.
	if !val.IsInt64() || val.Int64() < int64(math.MinInt) || val.Int64() > int64(math.MaxInt) {
		return 0, fmt.Errorf("integer number %q out of range", trimmed)
	}
	return int(val.Int64()), nil
}

// validateUnifiedAppApprovalRecord enforces closed schemaVersion 2, digest syntax, owner metadata, and grant fields.
func validateUnifiedAppApprovalRecord(record *UnifiedAppApprovalRecord) error {
	// Reject non-v2 approval records so future or legacy shapes cannot bypass grant checks.
	if record.SchemaVersion != UnifiedAppApprovalSchemaVersion {
		return errors.New("approval record schemaVersion must be 2")
	}
	// Both artifact digests must use canonical sha256 syntax before constant-time comparison.
	if !IsCanonicalUnifiedAppBundleDigest(record.ManifestDigest) ||
		!IsCanonicalUnifiedAppBundleDigest(record.BundleDigest) {
		return errors.New("approval record manifestDigest and bundleDigest must be canonical sha256 digests")
	}
	// Provenance and ownership fields keep every seal attributable to one reviewed build and owner.
	if strings.TrimSpace(record.SourceSetDigest) == "" || strings.TrimSpace(record.LockDigest) == "" ||
		strings.TrimSpace(record.CompilerRevision) == "" || strings.TrimSpace(record.OwnerType) == "" ||
		strings.TrimSpace(record.OwnerID) == "" {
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
		if strings.TrimSpace(grant.EntryID) == "" || strings.TrimSpace(grant.OperationID) == "" ||
			strings.TrimSpace(grant.StableOperationKey) == "" || strings.TrimSpace(grant.GrantSource) == "" {
			return fmt.Errorf("approval record grants[%d] is missing required fields", i)
		}
		// Service identities are pinned strictly by UUID.
		if _, err := uuid.Parse(grant.ServiceID); err != nil {
			return fmt.Errorf("approval record grants[%d].serviceId must be a valid UUID", i)
		}
	}
	return nil
}

// ParseManifestSchemaVersion extracts a literal non-negative integer schemaVersion when present on a JSON object.
func ParseManifestSchemaVersion(raw []byte) (int, bool, error) {
	var envelope map[string]json.RawMessage
	// Non-object roots cannot represent a valid manifest or approval envelope.
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope == nil {
		return 0, false, ErrManifestRootNotObject
	}
	rawVersion, ok := envelope["schemaVersion"]
	// Omitted schemaVersion is reported distinctly so legacy v1 fixtures remain distinguishable.
	if !ok {
		return 0, false, nil
	}
	versionText := strings.TrimSpace(string(rawVersion))
	// Reject empty, string, float, signed, or boolean schemaVersion tokens so 2.0/"2" cannot bypass v2 enforcement.
	if versionText == "" {
		return 0, false, errors.New("schemaVersion must be an integer")
	}
	for i := 0; i < len(versionText); i++ {
		// Only ASCII decimal digits represent a canonical non-negative integer literal.
		if versionText[i] < '0' || versionText[i] > '9' {
			return 0, false, errors.New("schemaVersion must be an integer")
		}
	}
	version, err := strconv.Atoi(versionText)
	// Reject integer literals overflowing Go int rather than wrapping silently.
	if err != nil {
		return 0, false, errors.New("schemaVersion integer out of range")
	}
	return version, true, nil
}

// verifyPersistedUnifiedAppBundleApproval enforces strict non-null digest-bound VerifyUnifiedAppApprovalRecord
// on every Manifest v2 (schemaVersion == 2) bundle while keeping legacy v1 test fixtures backward-compatible.
func verifyPersistedUnifiedAppBundleApproval(bundle UnifiedAppBundle) error {
	// Reject malformed JSON, duplicate keys, or oversized manifests before reading schemaVersion.
	if _, err := canonicaljson.Canonicalize(bundle.Manifest); err != nil {
		return fmt.Errorf("manifest canonicalization failed: %w", err)
	}
	version, hasVersion, err := ParseManifestSchemaVersion(bundle.Manifest)
	// Fail closed on non-object manifests or non-integer schemaVersion spellings.
	if err != nil {
		return err
	}
	// Legacy v1 test fixtures (schemaVersion != 2) retain paired approval digest verification.
	if !hasVersion || version != UnifiedAppApprovalSchemaVersion {
		return validateUnifiedAppApprovalPair(bundle.ApprovalRecord, bundle.ApprovalDigest)
	}
	manifestHex, err := canonicaljson.HexSHA256(bundle.Manifest)
	// Manifest canonical hashing must succeed before comparing against the sealed approval record.
	if err != nil {
		return fmt.Errorf("manifest digest computation failed: %w", err)
	}
	expectedManifestDigest := "sha256:" + manifestHex
	expectedBundleDigest := UnifiedAppBundleDigest([]byte(bundle.BundleJS))
	_, err = VerifyUnifiedAppApprovalRecord(bundle.ApprovalRecord, bundle.ApprovalDigest, expectedBundleDigest, expectedManifestDigest)
	return err
}

// VerifyUnifiedAppApprovalDigest enforces canonical digest syntax, canonical JSON integrity,
// JSON-object root shape, and constant-time equality against the fused-canonical-json-v1 SHA-256 of record.
func VerifyUnifiedAppApprovalDigest(record json.RawMessage, digest string) error {
	// Reject non-canonical digest syntax before spending CPU canonicalizing untrusted bytes.
	if !IsCanonicalUnifiedAppBundleDigest(digest) {
		return errors.New("unified app approval digest format is invalid")
	}
	// Canonicalize and hash first so size bounds, UTF-8, trailing tokens, and duplicate keys fail before unmarshaling.
	hexDigest, err := canonicaljson.HexSHA256(record)
	if err != nil {
		return fmt.Errorf("unified app approval record canonicalization failed: %w", err)
	}
	var object map[string]json.RawMessage
	// Approval payloads must be JSON objects so downstream verification can enforce strict field rules.
	if err := json.Unmarshal(record, &object); err != nil || object == nil {
		return errors.New("unified app approval record must be a JSON object")
	}
	computed := "sha256:" + hexDigest
	// Constant-time comparison verifies the stored record matches its canonical seal.
	if subtle.ConstantTimeCompare([]byte(computed), []byte(digest)) != 1 {
		return errors.New("unified app approval digest does not match approval record")
	}
	return nil
}

// validateUnifiedAppApprovalPair enforces that persisted approval records and digests are either both absent or cryptographically matched.
func validateUnifiedAppApprovalPair(record json.RawMessage, digest string) error {
	hasRecord := len(record) > 0
	hasDigest := digest != ""
	// Legacy v1 bundles omit both columns and remain valid during Phase 0.
	if !hasRecord && !hasDigest {
		return nil
	}
	// Half-sealed bundles cannot prove approval integrity.
	if !hasRecord || !hasDigest {
		return errors.New("unified app approval record and digest must both be present")
	}
	return VerifyUnifiedAppApprovalDigest(record, digest)
}

// CreateUnifiedAppBundle preserves narrow bundle access through the cached store wrapper.
func (s *cachedStore) CreateUnifiedAppBundle(ctx context.Context, bundle UnifiedAppBundle) error {
	repository, ok := s.Store.(UnifiedAppBundleStore)
	// A wrapper without bundle persistence cannot silently discard an immutable app artifact.
	if !ok {
		return errors.New("unified app bundle store unavailable")
	}
	return repository.CreateUnifiedAppBundle(ctx, bundle)
}

// GetUnifiedAppBundle delegates exact version lookup without caching mutable script bytes.
func (s *cachedStore) GetUnifiedAppBundle(ctx context.Context, appID uuid.UUID) (*UnifiedAppBundle, error) {
	repository, ok := s.Store.(UnifiedAppBundleStore)
	// A missing delegate must not be mistaken for an absent app version.
	if !ok {
		return nil, errors.New("unified app bundle store unavailable")
	}
	return repository.GetUnifiedAppBundle(ctx, appID)
}

var _ UnifiedAppBundleStore = (*postgresStore)(nil)
var _ UnifiedAppBundleStore = (*cachedStore)(nil)
