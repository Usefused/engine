package models

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
)

// AppSDKArtifactGeneratorVersion identifies the thin zero-gRPC v2 app SDK generator contract.
const AppSDKArtifactGeneratorVersion = "app-sdk-v2-generator-v1"

// AppSDKArtifactPackage states track staging leases separately from ready retention.
const (
	AppSDKArtifactStateStaged   = "staged"
	AppSDKArtifactStateReady    = "ready"
	AppSDKArtifactStateDeleting = "deleting"
	AppSDKArtifactStateDeleted  = "deleted"
)

// AppSDKArtifactLanguage values admitted for thin v2 HTTP app SDK generation.
const (
	AppSDKArtifactLanguageTypeScript = "typescript"
	AppSDKArtifactLanguagePython     = "python"
	AppSDKArtifactLanguageGo         = "go"
)

// NormalizeAppSDKArtifactLanguage canonicalizes accepted language spellings to the stored CHECK values.
func NormalizeAppSDKArtifactLanguage(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ts", AppSDKArtifactLanguageTypeScript:
		// Canonicalize shorthand so TS aliases cannot fragment per-language cache keys.
		return AppSDKArtifactLanguageTypeScript, true
	case "py", AppSDKArtifactLanguagePython:
		// Canonicalize Python aliases to the database CHECK value.
		return AppSDKArtifactLanguagePython, true
	case AppSDKArtifactLanguageGo:
		return AppSDKArtifactLanguageGo, true
	default:
		return "", false
	}
}

// ValidAppSDKArtifactLanguage reports whether language is one of the canonical persisted values.
func ValidAppSDKArtifactLanguage(language string) bool {
	// Require exact canonical values at persistence boundaries to match the SQL CHECK constraint.
	return language == AppSDKArtifactLanguageTypeScript ||
		language == AppSDKArtifactLanguagePython ||
		language == AppSDKArtifactLanguageGo
}

// AppSDKArtifactOperation describes one publicly exported operation from a v2 app contract.
// Private operations, source code, grants, and credentials never cross this boundary.
type AppSDKArtifactOperation struct {
	ExportPath   string          `json:"export_path"`
	EntryID      string          `json:"entry_id,omitempty"`
	Summary      string          `json:"summary,omitempty"`
	Description  string          `json:"description,omitempty"`
	Idempotency  string          `json:"idempotency,omitempty"`
	InputSchema  json.RawMessage `json:"input_schema"`
	OutputSchema json.RawMessage `json:"output_schema"`
}

// AppSDKArtifactGenerationRequest is the wire payload for POST /app-sdk-artifacts/generate.
type AppSDKArtifactGenerationRequest struct {
	Name                 string                    `json:"name"`
	Description          string                    `json:"description,omitempty"`
	Version              string                    `json:"version,omitempty"`
	AppFamilyID          uuid.UUID                 `json:"app_family_id"`
	AppID                uuid.UUID                 `json:"app_id"`
	PublicContractDigest string                    `json:"public_contract_digest"`
	GeneratorVersion     string                    `json:"generator_version"`
	TargetLanguage       string                    `json:"target_language"`
	DefaultEngineURL     string                    `json:"default_engine_url,omitempty"`
	IdempotencyKey       string                    `json:"idempotency_key"`
	WebhooksEnabled      bool                      `json:"webhooks_enabled,omitempty"`
	Operations           []AppSDKArtifactOperation `json:"operations"`
}

// AppSDKArtifactGenerationResult is the durable job response returned for v2 artifact builds.
type AppSDKArtifactGenerationResult struct {
	JobID                string    `json:"job_id"`
	AppFamilyID          uuid.UUID `json:"app_family_id"`
	AppID                uuid.UUID `json:"app_id"`
	AccountID            uuid.UUID `json:"account_id,omitempty"`
	EngineID             uuid.UUID `json:"-"`
	PublicContractDigest string    `json:"public_contract_digest"`
	GeneratorVersion     string    `json:"generator_version"`
	TargetLanguage       string    `json:"target_language"`
	Status               string    `json:"status"`
	FailureCode          string    `json:"failure_code,omitempty"`
	RequestHash          string    `json:"-"`
}

// AppSDKArtifactPackageEntry mirrors one row in app_sdk_artifact_packages.
type AppSDKArtifactPackageEntry struct {
	ID                   uuid.UUID  `json:"id" db:"id"`
	AccountID            uuid.UUID  `json:"account_id" db:"account_id"`
	EngineID             uuid.UUID  `json:"engine_id" db:"engine_id"`
	AppFamilyID          uuid.UUID  `json:"app_family_id" db:"app_family_id"`
	AppID                uuid.UUID  `json:"app_id" db:"app_id"`
	Version              string     `json:"version" db:"version"`
	PublicContractDigest string     `json:"public_contract_digest" db:"public_contract_digest"`
	GeneratorVersion     string     `json:"generator_version" db:"generator_version"`
	TargetLanguage       string     `json:"target_language" db:"target_language"`
	ObjectKey            string     `json:"-" db:"object_key"`
	ChecksumSHA256       string     `json:"checksum_sha256" db:"checksum_sha256"`
	SizeBytes            int64      `json:"size_bytes" db:"size_bytes"`
	State                string     `json:"state" db:"state"`
	LeaseExpiresAt       time.Time  `json:"lease_expires_at" db:"lease_expires_at"`
	GraceExpiresAt       *time.Time `json:"grace_expires_at,omitempty" db:"grace_expires_at"`
	ActiveDownloads      int        `json:"-" db:"active_downloads"`
	CreatedAt            time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at" db:"updated_at"`
	DeletedAt            *time.Time `json:"deleted_at,omitempty" db:"deleted_at"`
}

// AppSDKArtifactLeaseRenewal identifies one per-language artifact whose retention lease is renewed.
type AppSDKArtifactLeaseRenewal struct {
	AppID          uuid.UUID `json:"app_id"`
	AppFamilyID    uuid.UUID `json:"app_family_id"`
	TargetLanguage string    `json:"target_language"`
}

// AppSDKArtifactLeaseRequest is the wire payload for POST /app-sdk-artifacts/leases/renew.
type AppSDKArtifactLeaseRequest struct {
	Apps []AppSDKArtifactLeaseRenewal `json:"apps"`
}

// AppSDKArtifactLeaseResponse reports how many artifact leases were extended.
type AppSDKArtifactLeaseResponse struct {
	Renewed        int64     `json:"renewed"`
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
}
